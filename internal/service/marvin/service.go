package marvin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Flashgap/logrus"
	gogithub "github.com/google/go-github/v90/github"

	"github.com/Flashgap/marvin/internal/middlewares"
	"github.com/Flashgap/marvin/internal/service/github"
	"github.com/Flashgap/marvin/internal/service/jira"
	slacksvc "github.com/Flashgap/marvin/internal/service/slack"
	pkggithub "github.com/Flashgap/marvin/pkg/github"
	"github.com/Flashgap/marvin/pkg/linear"
	"github.com/Flashgap/marvin/pkg/utils"
)

const (
	CheckName     = "🤖 Marvin checks"
	GitHubAppName = "marvin"
	githubCopilot = "copilot"

	// approvalDMTimeout is the same as for the /lock DM.
	approvalDMTimeout = 5 * time.Second

	timeSpentToCheckAfterCommits   = 3
	timeSpentToCheckAfterAdditions = 50

	// comments on PR
	commentNotMergeable = `Hey @%s, you added the merge label but the PR is not ready to be merged yet. 
I removed this label, please add it back when the PR is ready to be merged!`
	commentNotMergeableYet = "Hey @%s, you added the merge label but the PR is not ready to be merged yet. I'll try when all status check succeed."
	commentMergeBlocked    = `GitHub is refusing to merge this PR. This usually means one of:
- an unresolved review conversation
- not enough approvals
- a required status check that hasn't passed
- a branch ruleset restriction

Check the merge box at the bottom of the PR for the exact reason, then re-apply the label.`
	commentMergeBlockedHeader     = "GitHub is refusing to merge this PR. The %s branch requires:\n"
	commentMergeBlockedFooter     = "\nCheck which of these isn't satisfied, then re-apply the label."
	commentExtraCareful           = "This PR is labelled *Extra careful* and needs one more approval than the base branch requires."
	commentCheckTimeSpent         = "Hey @%s, you added the merge label but you might forgot to update the time spent. Please take a look at it."
	commentErrorsToFix            = "Hey @%s, thanks for your PR! It contains some errors to fix:\n %s"
	commentNotEnoughReviewers     = "Hey @%s, I didn't find enough reviewers for your PR. Please take a look at it!"
	commentBusyReviewersSkipped   = "Team members whose GitHub status is set to *Busy* were left out."
	commentRequireAIReview        = "Hey @%s, this repository requires an AI review before a human reviewer is assigned. Please request an AI review and wait for it to complete on the latest commit, then re-apply the *Ready for review* label."
	commentReadyToMerge           = "Hey @%s, your PR is ready to be merged."
	commentInvalidTitle           = "Invalid PR title, should contain Linear ticket and Linear ticket should be in PR"
	commentMissingLinearURL       = "Invalid PR, should contain Linear url."
	commentMissingLinearProjectID = "Invalid PR, Linear ticket should be in a project."
	commentMissingTimeSpent       = "Invalid PR, should contain time spent."
	commentWrongDescription       = "Description should only be composed by bullet points."
	commentTitleTooLong           = "Invalid PR title, it's too long. It contains %d characters, it should be less than %d."
	commentChanglogNotUpdated     = "PR should update the %s and contain a reference to this PR."
	commentInvalidRepoConfig      = "Hey, I ran into a problem with this repository's %s: %s"

	// check runs
	checkRunTitleHotfix   = "Hotfix PR"
	checkRunSummaryHotfix = "This is a hotfix PR, Marvin's checks are bypassed."
	checkRunSummaryFailed = "Marvin checks failed."
)

type service struct {
	githubService      github.Service
	jiraService        jira.Service
	linearClient       linear.Client
	slackService       slacksvc.Service
	repoConfigProvider RepoConfigProvider
	prParserConfig     github.PRParserConfig
}

func NewService(
	githubService github.Service,
	jiraService jira.Service,
	linearClient linear.Client,
	slackService slacksvc.Service,
	repoConfigProvider RepoConfigProvider,
	prParserConfig github.PRParserConfig,
) Service {
	return &service{
		githubService:      githubService,
		jiraService:        jiraService,
		linearClient:       linearClient,
		slackService:       slackService,
		repoConfigProvider: repoConfigProvider,
		prParserConfig:     prParserConfig,
	}
}

// The Marvin Service is a GitHub webhook manager

func (s *service) OnPullRequest(ctx context.Context, event *gogithub.PullRequestEvent) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.OnPullRequest")
	config, warning := s.repoConfigProvider.Get(event)

	if warning != nil {
		s.reportConfigWarning(ctx, event, event.GetPullRequest().GetNumber(), warning, log)
	}

	if config == nil {
		return nil
	}

	action := event.GetAction()
	pr := event.GetPullRequest()

	log.Infof("Got a pull request webhook with action %q", action)

	// Path labels say who a PR affects, drafts and WIPs included, so they're applied before the
	// draft handling and the WIP guard below. A failure is logged rather than returned so that it
	// never blocks the PR checks.
	if config.PathLabels && (action == pkggithub.EventPullRequestActionOpened ||
		action == pkggithub.EventPullRequestActionReopened ||
		action == pkggithub.EventPullRequestActionSynchronize) {
		if err := s.applyPathLabels(ctx, event, pr, config, action == pkggithub.EventPullRequestActionSynchronize); err != nil {
			log.Errorf("error applying path labels: %v", err)
		}
	}

	// Handle draft/ready-for-review transitions before the WIP guard so that
	// draft PRs can be labeled before IsWorkInProgress drops the event.
	if handled, err := s.handleDraftTransition(ctx, event, pr, config); err != nil {
		return err
	} else if handled {
		return nil
	}

	// Do nothing on closed PRs (unless it's the actual closed event) and WIPs
	if (pr.GetState() == pkggithub.PullRequestStateClosed && action != pkggithub.EventPullRequestActionClosed) ||
		github.IsWorkInProgress(pr) {
		log.Info("Ignoring event as the PR is closed or WIP")
		return nil
	}

	// Ignore Marvin generated events that are not review requests (auto assign), closes (auto merge)
	// or synchronizes. Marvin never pushes code, but when it merges the lower PR of a stack, GitHub
	// rebases the PR above and attributes that push to Marvin: its checks must run on the new head.
	if isMarvinEvent(event) {
		if action != pkggithub.EventPullRequestActionReviewRequested &&
			action != pkggithub.EventPullRequestActionClosed &&
			action != pkggithub.EventPullRequestActionSynchronize {
			log.Info("Ignoring marvin generated event")
			return nil
		}
	}

	switch action {
	case pkggithub.EventPullRequestActionOpened,
		pkggithub.EventPullRequestActionReopened,
		pkggithub.EventPullRequestActionEdited,
		pkggithub.EventPullRequestActionSynchronize:
		return s.checkAndFormatPR(ctx, event, action, pr, config, action == pkggithub.EventPullRequestActionSynchronize)
	case pkggithub.EventPullRequestActionUnlabeled:
		if pkggithub.IsLabel(event.GetLabel(), github.LabelWorkInProgress) {
			return s.checkAndFormatPR(ctx, event, action, pr, config, false)
		}
	case pkggithub.EventPullRequestActionLabeled:
		return s.labelActions(ctx, event, pr, event.GetLabel(), config)
	case pkggithub.EventPullRequestActionReviewRequested:
		return s.notifyReviewRequestBySlack(ctx, event, pr, event.GetRequestedReviewer().GetLogin(), config)
	case pkggithub.EventPullRequestActionClosed:
		// Merges are asynchronous on GitHub's side, so this event is where we learn that a PR we
		// asked to merge actually landed.
		if pr.GetMerged() {
			log.Infof("PR merged as %s", pr.GetMergeCommitSHA())
		}

		if config.AutoCapReport && pr.GetMerged() {
			return s.reportCapitalization(ctx, pr)
		}
	default:
		log.Info("Nothing to do for this event")
	}

	return nil
}

// reportConfigWarning surfaces a non-fatal RepoConfigProvider.Get warning (invalid .marvin.yaml,
// or a GitHub error while fetching it) both in the logs and as a PR comment, so repo owners notice
// a broken config without Marvin silently going quiet.
func (s *service) reportConfigWarning(ctx context.Context, webhook pkggithub.RepoSenderGetter, prNumber int, warning *ConfigWarning, log *logrus.Entry) {
	log.Warnf("repository config warning: %s", warning.Message)

	if _, _, err := s.githubService.CreatePRComment(ctx, webhook, prNumber, &gogithub.IssueComment{
		Body: utils.Ptr(fmt.Sprintf(commentInvalidRepoConfig, RepoConfigFileName, warning.Message)),
	}); err != nil {
		log.Errorf("error posting repository config warning comment: %v", err)
	}
}

// handleDraftTransition manages the "action:Work in progress" and "action:Ready for review"
// labels based on GitHub's native draft state transitions. It returns true when the event
// was fully handled and no further processing is required.
func (s *service) handleDraftTransition(ctx context.Context, event *gogithub.PullRequestEvent, pr *gogithub.PullRequest, config *GitHubRepositoryConfiguration) (bool, error) {
	if !config.AutoDraftLabels {
		return false, nil
	}

	action := event.GetAction()

	switch action {
	case pkggithub.EventPullRequestActionOpened, pkggithub.EventPullRequestActionReopened:
		if !pr.GetDraft() {
			return false, nil
		}
		return true, s.githubService.AddLabel(ctx, event, pr.GetNumber(), github.LabelWorkInProgress, github.LabelMatchPrefix)
	case pkggithub.EventPullRequestActionConvertedToDraft:
		var errs error
		if err := s.githubService.AddLabel(ctx, event, pr.GetNumber(), github.LabelWorkInProgress, github.LabelMatchPrefix); err != nil {
			errs = errors.Join(errs, err)
		}
		if err := s.githubService.RemoveLabel(ctx, event, pr.GetNumber(), github.LabelReadyForReview); err != nil {
			errs = errors.Join(errs, err)
		}
		return true, errs
	case pkggithub.EventPullRequestActionReadyForReview:
		if err := s.checkAndFormatPR(ctx, event, action, pr, config, false); err != nil {
			return true, err
		}

		// When an AI review is required, check the gate before flipping the label to Ready for
		// review: otherwise the label flips WIP -> Ready for review -> WIP within the same webhook
		// handling the moment the gate blocks, which is confusing to watch happen on GitHub.
		if config.AutoReviewAssign {
			proceed, err := s.aiReviewGatePassed(ctx, event, pr, config)
			if err != nil {
				return true, err
			}
			if !proceed {
				return true, nil
			}
		}

		var errs error
		if err := s.githubService.RemoveLabel(ctx, event, pr.GetNumber(), github.LabelWorkInProgress); err != nil {
			errs = errors.Join(errs, err)
		}
		if err := s.githubService.AddLabel(ctx, event, pr.GetNumber(), github.LabelReadyForReview, github.LabelMatchPrefix); err != nil {
			errs = errors.Join(errs, err)
		}
		if errs != nil {
			return true, errs
		}

		if config.AutoReviewAssign {
			reviewTeams, err := s.resolveReviewTeams(ctx, event, pr.GetNumber(), config)
			if err != nil {
				return true, err
			}
			if _, err := s.githubService.FindAndAssignReviewers(ctx, event, pr, reviewTeams, config.StickyStackReviewers, config.SkipBusyReviewers); err != nil {
				return true, err
			}
		}
		return true, nil
	}

	return false, nil
}

func (s *service) OnCheckRun(ctx context.Context, event *gogithub.CheckRunEvent) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.OnCheckRun")

	config, warning := s.repoConfigProvider.Get(event)
	if warning != nil {
		// No PR number resolved yet at this point (a check run can cover several PRs), so this is
		// log-only; OnPullRequest/OnPullRequestReview already surface the same warning as a comment.
		log.Warnf("repository config warning: %s", warning.Message)
	}
	if config == nil || !config.AutoMerge {
		return nil
	}

	action := event.GetAction()

	log.Infof("Got a check run webhook with action %q", action)

	switch action {
	case pkggithub.EventCheckRunActionCompleted:
		for _, checkPR := range event.GetCheckRun().PullRequests {
			if checkPR == nil {
				continue
			}
			prNumber := checkPR.GetNumber()

			middlewares.AmendGHContextIdentifier(ctx, prNumber)
			log = middlewares.LoggerFromGHContext(ctx, "marvin.OnCheckRun")

			if ok, err := s.githubService.AreAllCheckRunsDone(ctx, event, prNumber); err != nil {
				return fmt.Errorf("error fetching PR #%d checks: %w", prNumber, err)
			} else if !ok {
				log.Infof("Not all checks are completed, returning")
				return nil
			}

			// Getting the PR info as is not fully populated in the check run event payload
			pr, _, err := s.githubService.PR(ctx, event, prNumber)
			if err != nil {
				return fmt.Errorf("error fetching PR #%d details: %w", prNumber, err)
			}

			if err = s.attemptMerge(ctx, event, pr, config); err != nil {
				if errors.Is(err, github.ErrMerge) {
					log.Errorf("cannot merge PR, cancel merge: %v", err)
					// Cannot merge, remove the label so user can retry
					return s.cancelMerge(ctx, event, prNumber, "The PR could not be merged. This is likely due to a merge conflict or a branch protection rule.")
				}
				return fmt.Errorf("error during merge: %w", err)
			}
		}
	default:
		log.Info("Nothing to do for this event")
	}

	return nil
}

func (s *service) OnPullRequestReview(ctx context.Context, event *gogithub.PullRequestReviewEvent) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.OnPullRequestReview")
	config, warning := s.repoConfigProvider.Get(event)

	if warning != nil {
		s.reportConfigWarning(ctx, event, event.GetPullRequest().GetNumber(), warning, log)
	}

	if config == nil {
		return nil
	}

	action := event.GetAction()
	pr := event.GetPullRequest()

	log.Infof("Got a pull request review webhook with action %q and state %q", action, event.GetReview().GetState())

	switch action {
	case pkggithub.EventPullRequestReviewActionSubmitted:
		switch {
		case strings.EqualFold(event.GetReview().GetState(), pkggithub.PullRequestReviewStateChangesRequested):
			if config.AutoChangesRequired {
				var errs error
				if err := s.notifyAuthorBySlack(ctx, event.GetSender().GetLogin(), "requested changes to", pr, pr.GetUser().GetLogin(), config); err != nil {
					errs = errors.Join(errs, err)
				}
				if err := s.githubService.AddLabel(ctx, event, pr.GetNumber(), github.LabelChangesRequired, github.LabelMatchPrefix); err != nil {
					errs = errors.Join(errs, err)
				}

				return errs
			}
		case strings.EqualFold(event.GetReview().GetState(), pkggithub.PullRequestReviewStateApproved):
			if config.SlackNotifyApproval {
				// Best effort: a slow or failing Slack must not affect the labels and the merge.
				go func() { //nolint:gosec,contextcheck // detached context is intentional: the DM may still need to send once the webhook is answered
					dmCtx, cancel := context.WithTimeout(context.Background(), approvalDMTimeout)
					defer cancel()

					if err := s.notifyAuthorBySlack(dmCtx, event.GetSender().GetLogin(), "approved", pr, pr.GetUser().GetLogin(), config); err != nil {
						log.Warnf("cannot notify the author of the approval: %v", err)
					}
				}()
			}

			if config.AutoApprove || config.AutoMerge {
				ok, err := s.githubService.HasEnoughApprovals(ctx, event, pr)
				if err != nil {
					return fmt.Errorf("error checking for approval: %w", err)
				}
				if !ok {
					return nil
				}

				if config.AutoApprove {
					if err = s.githubService.AddLabel(ctx, event, pr.GetNumber(), github.LabelApproved, github.LabelMatchPrefix); err != nil {
						return fmt.Errorf("error adding approved label: %w", err)
					}

					if err = s.githubService.RemoveLabel(ctx, event, pr.GetNumber(), github.LabelReadyForReview); err != nil {
						return fmt.Errorf("error removing ready for review label: %w", err)
					}

					if err = s.githubService.RemoveLabel(ctx, event, pr.GetNumber(), github.LabelChangesRequired); err != nil {
						return fmt.Errorf("error removing changes required label: %w", err)
					}
				}

				return s.attemptMerge(ctx, event, pr, config)
			}
		default:
			log.Info("Nothing to do for this event")
		}
	default:
		log.Info("Nothing to do for this event")
	}

	return nil
}

func (s *service) checkAndFormatPR(ctx context.Context, webhook pkggithub.RepoSenderGetter, action string, pr *gogithub.PullRequest, config *GitHubRepositoryConfiguration, silent bool) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.checkAndFormatPR")

	if pkggithub.IsLabelInList(pr.Labels, github.LabelHotfix) {
		log.Info("Skipping checks for hotfix PR")
		return s.githubService.AddCheckRun(ctx, webhook, CheckName, pr.GetHead().GetSHA(), true, &gogithub.CheckRunOutput{
			Title:   utils.Ptr(checkRunTitleHotfix),
			Summary: utils.Ptr(checkRunSummaryHotfix),
		})
	}

	comments, parsedPRContent := s.parsePRErrors(pr, config)
	if len(comments) > 0 {
		log.Warnf("PR errors found: %v", comments)
	}

	if config.CheckChangelog && action == pkggithub.EventPullRequestActionSynchronize {
		if ok, err := s.hasChangelogBeenUpdated(ctx, webhook, pr.GetNumber(), config.ChangelogFile); err != nil {
			return fmt.Errorf("error checking if backlog is updated: %w", err)
		} else if !ok {
			// change log not updated, it's an error
			comments = append(comments, fmt.Sprintf(commentChanglogNotUpdated, config.ChangelogFile))
			log.Warn("error: changelog not updated")
		}
	}

	log.Infof("Parsed contents: %+v\nComments: %+v", parsedPRContent, comments)

	// Take actions
	var errs error
	var err error
	if config.AutoAssignee && pr.GetAssignee() == nil {
		// A bot can't own the PR (e.g. Marvin itself on a stack rebase), so fall back to the PR author.
		assigneeLogin := webhook.GetSender().GetLogin()
		if webhook.GetSender().GetType() == "Bot" {
			assigneeLogin = pr.GetUser().GetLogin()
		}
		log.Infof("Assigning %s to this PR", assigneeLogin)

		_, _, err = s.githubService.AddAssignees(
			ctx,
			webhook,
			pr.GetNumber(),
			[]string{assigneeLogin})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("error adding assignee: %w", err))
		}
	}

	if config.UpdateTitle && parsedPRContent.AddTitleIssueID {
		log.Infof("Updating PR title from: %s to %s", parsedPRContent.Title, parsedPRContent.CleanedTitle)
		if _, _, err = s.githubService.EditPR(ctx, webhook, pr.GetNumber(), &gogithub.PullRequest{
			Title: utils.Ptr(parsedPRContent.CleanedTitle),
		}); err != nil {
			errs = errors.Join(errs, fmt.Errorf("error editing PR title: %w", err))
		}
	}

	if config.UpdateLinearLink && parsedPRContent.AddLinearLink {
		log.Infof("Updating PR body to add linear link")
		if _, _, err = s.githubService.EditPR(ctx, webhook, pr.GetNumber(), &gogithub.PullRequest{
			Body: utils.Ptr(parsedPRContent.CleanedBody),
		}); err != nil {
			errs = errors.Join(errs, fmt.Errorf("error editing PR body: %w", err))
		}
	}

	linearIssueID := parsedPRContent.LinearLinkIssueID
	if linearIssueID == "" {
		linearIssueID = parsedPRContent.BranchIssueID
	}

	// Check for missing Linear project ID. It can be from the linear link or the branch name:
	if config.CheckLinearProject && linearIssueID != "" {
		issue, err := s.linearClient.Issue(ctx, linearIssueID)
		if err != nil {
			return fmt.Errorf("error querying linear issue: %w", err)
		}
		log.Infof("Found Linear issue %s with project ID %q", issue.ID, issue.ProjectID)

		if issue.ProjectID == "" {
			comments = append(comments, commentMissingLinearProjectID)
			log.Warn("error: missing linear project ID")
		}
	}

	// Create check run with results
	var crOutput *gogithub.CheckRunOutput
	var crSuccess bool

	if len(comments) > 0 {
		var commentBuilder strings.Builder
		for _, comment := range comments {
			_, _ = fmt.Fprintf(&commentBuilder, "- %s\n", comment)
		}
		comment := commentBuilder.String()
		comment = fmt.Sprintf(commentErrorsToFix, webhook.GetSender().GetLogin(), comment)

		if !silent {
			if _, _, err = s.githubService.CreatePRComment(ctx, webhook, pr.GetNumber(), &gogithub.IssueComment{
				Body: utils.Ptr(comment),
			}); err != nil {
				errs = errors.Join(errs, err)
			}
		}

		crOutput = &gogithub.CheckRunOutput{
			Title:   utils.Ptr(CheckName),
			Summary: utils.Ptr(checkRunSummaryFailed),
			Text:    utils.Ptr(comment),
		}
		crSuccess = false
		log.Warn("PR has errors, check run will be marked as failed")
	} else {
		log.Info("No errors found, PR is ready to be merged")
		crSuccess = true
	}

	if err = s.githubService.AddCheckRun(ctx, webhook, CheckName, pr.GetHead().GetSHA(), crSuccess, crOutput); err != nil {
		errs = errors.Join(errs, err)
		log.Errorf("error adding check run: %v", err)
	} else {
		log.Info("check run added successfully")
	}

	return errs
}

// aiReviewGatePassed returns true if reviewer assignment should proceed. When RequireAIReview is
// disabled it always returns true. When enabled, it looks for a formal review from a known AI
// reviewer, then for a success commit status, then for a success check run with a known name on the
// PR's current HEAD commit; if none is found, it reverts the PR to Work in progress, removes the
// Ready for review label, and comments explaining why, then returns false.
func (s *service) aiReviewGatePassed(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest, config *GitHubRepositoryConfiguration) (bool, error) {
	if !config.RequireAIReview {
		return true, nil
	}

	log := middlewares.LoggerFromGHContext(ctx, "marvin.aiReviewGatePassed")

	reviewed, err := s.githubService.HasAIReviewed(ctx, webhook, pr, config.AIReviewerLogins)
	if err != nil {
		return false, fmt.Errorf("error checking for AI review: %w", err)
	}
	if reviewed {
		return true, nil
	}

	// No formal review found. Some AI reviewers skip submitting a review on trivial/no-op diffs but
	// still report a success commit status or check run; accept either as evidence of a completed
	// review.
	statusOK, err := s.githubService.HasAIReviewStatusSucceeded(ctx, webhook, pr.GetHead().GetSHA(), config.AIReviewStatusContexts)
	if err != nil {
		return false, fmt.Errorf("error checking for AI review status: %w", err)
	}
	if statusOK {
		return true, nil
	}

	for _, name := range config.AIReviewStatusContexts {
		checkRunOK, err := s.githubService.HasCheckRunSucceeded(ctx, webhook, pr.GetNumber(), name)
		if err != nil {
			return false, fmt.Errorf("error checking for AI review check run: %w", err)
		}
		if checkRunOK {
			return true, nil
		}
	}

	log.Info("require_ai_review is enabled and no AI review was found on the current commit, blocking reviewer assignment")

	// Tag whoever triggered this (they're the one who just tried to move the PR to ready), unless
	// that's a bot/automation account that can't act on an @-mention, in which case fall back to
	// the PR author.
	notifyLogin := webhook.GetSender().GetLogin()
	if webhook.GetSender().GetType() == "Bot" {
		notifyLogin = pr.GetUser().GetLogin()
	}

	var errs error
	if err := s.githubService.RemoveLabel(ctx, webhook, pr.GetNumber(), github.LabelReadyForReview); err != nil {
		errs = errors.Join(errs, err)
	}
	if err := s.githubService.AddLabel(ctx, webhook, pr.GetNumber(), github.LabelWorkInProgress, github.LabelMatchPrefix); err != nil {
		errs = errors.Join(errs, err)
	}
	if _, _, err := s.githubService.CreatePRComment(ctx, webhook, pr.GetNumber(), &gogithub.IssueComment{
		Body: utils.Ptr(fmt.Sprintf(commentRequireAIReview, notifyLogin)),
	}); err != nil {
		errs = errors.Join(errs, err)
	}

	return false, errs
}

func (s *service) labelActions(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest, addedLabel *gogithub.Label, config *GitHubRepositoryConfiguration) error {
	var err error

	log := middlewares.LoggerFromGHContext(ctx, "marvin.labelActions")
	log.Infof("Performing actions associated with label %q", addedLabel.GetName())

	switch {
	case pkggithub.IsLabel(addedLabel, github.LabelReadyForReview):
		hasChangesRequired := pkggithub.IsLabelInList(pr.Labels, github.LabelChangesRequired)

		if config.AutoReviewAssign {
			proceed, err := s.aiReviewGatePassed(ctx, webhook, pr, config)
			if err != nil {
				return err
			}
			if proceed {
				if config.AutoChangesRequired && hasChangesRequired {
					if err := s.githubService.RemoveLabel(ctx, webhook, pr.GetNumber(), github.LabelChangesRequired); err != nil {
						return fmt.Errorf("error removing changes required label: %w", err)
					}
					if _, err := s.githubService.ReRequestChangesRequested(ctx, webhook, pr, config.AIReviewerLogins); err != nil {
						return fmt.Errorf("error re-requesting reviewers: %w", err)
					}
				}

				reviewTeams, err := s.resolveReviewTeams(ctx, webhook, pr.GetNumber(), config)
				if err != nil {
					return err
				}

				success, err := s.githubService.FindAndAssignReviewers(ctx, webhook, pr, reviewTeams, config.StickyStackReviewers, config.SkipBusyReviewers)
				if err != nil {
					return err
				}
				if !success {
					log.Info("didn't get enough reviewers to request")
					if _, _, err := s.githubService.CreatePRComment(ctx, webhook, pr.GetNumber(), &gogithub.IssueComment{
						Body: utils.Ptr(
							notEnoughReviewersComment(webhook.GetSender().GetLogin(), config),
						),
					}); err != nil {
						return fmt.Errorf("cannot add comment to ask for reviewers: %w", err)
					}
				}
			}
		} else if config.AutoChangesRequired && hasChangesRequired {
			if err := s.githubService.RemoveLabel(ctx, webhook, pr.GetNumber(), github.LabelChangesRequired); err != nil {
				return fmt.Errorf("error removing changes required label: %w", err)
			}
			if _, err := s.githubService.ReRequestChangesRequested(ctx, webhook, pr, config.AIReviewerLogins); err != nil {
				return fmt.Errorf("error re-requesting reviewers: %w", err)
			}
		}
	case pkggithub.IsLabel(addedLabel, github.LabelExtraCareful):
		// A PR labelled Extra careful before being ready for review gets its extra reviewer when it becomes ready
		if !config.AutoReviewAssign || !pkggithub.IsLabelInList(pr.Labels, github.LabelReadyForReview) {
			return nil
		}

		reviewTeams, err := s.resolveReviewTeams(ctx, webhook, pr.GetNumber(), config)
		if err != nil {
			return err
		}

		success, err := s.githubService.FindAndAssignReviewers(ctx, webhook, pr, reviewTeams, config.StickyStackReviewers, config.SkipBusyReviewers)
		if err != nil {
			return err
		}
		if !success {
			log.Info("didn't get enough reviewers to request")
			if _, _, err := s.githubService.CreatePRComment(ctx, webhook, pr.GetNumber(), &gogithub.IssueComment{
				Body: utils.Ptr(
					notEnoughReviewersComment(webhook.GetSender().GetLogin(), config),
				),
			}); err != nil {
				return fmt.Errorf("cannot add comment to ask for reviewers: %w", err)
			}
		}
	case pkggithub.IsLabel(addedLabel, github.LabelMerge):
		if err = s.attemptMerge(ctx, webhook, pr, config); err != nil {
			if errors.Is(err, github.ErrMerge) {
				log.Errorf("cannot merge PR, delaying merge: %v", err)
				return s.delayMerge(ctx, webhook, pr.GetNumber())
			}
			return err
		}
	default:
		log.Info("Nothing to do for this label")
	}

	return nil
}

func (s *service) attemptMerge(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest, config *GitHubRepositoryConfiguration) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.attemptMerge")

	if !config.AutoMerge {
		log.Info("Auto merge is disabled")
		return nil
	}

	if err := IsMergeable(pr.Labels); err != nil {
		log.Infof("PR is not mergeable: %v", err)

		return nil
	}

	// Non-critical reminder for the dev to update their time logged
	if config.CheckTimeSpent && pkggithub.IsLabelInList(pr.Labels, github.LabelMerge) {
		log.Info("Checking if developper should update their time logged on the PR ")
		isTimeSpentOutdated, err := s.isTimeSpentOutdated(ctx, webhook, pr)
		if err != nil {
			log.Errorf("error checking for time spent: %v", err)
		}

		if isTimeSpentOutdated {
			log.Infof("time spent outdated, ask the user to update it")
			if _, _, err = s.githubService.CreatePRComment(ctx, webhook, pr.GetNumber(), &gogithub.IssueComment{
				Body: utils.Ptr(
					fmt.Sprintf(commentCheckTimeSpent, utils.SafeVal(webhook.GetSender().Login)),
				),
			}); err != nil {
				log.Errorf("error creating PR comment: %v", err)
			}
		}
	}

	var err error
	defer func() {
		if err != nil && !errors.Is(err, github.ErrMerge) {
			log.Warnf("got an error preventing merge, removing merge label: %v", err)
			if rmError := s.cancelMerge(ctx, webhook, pr.GetNumber(), "Unexpected error."); rmError != nil {
				log.Errorf("error removing merge label: %v", rmError)
			}
		}
	}()

	// Marvin's checks are not performed on hotfixes
	if !pkggithub.IsLabelInList(pr.Labels, github.LabelHotfix) {
		log.Info("Checking for Marvin's check run success before merging")
		var ok bool
		ok, err = s.githubService.HasCheckRunSucceeded(ctx, webhook, pr.GetNumber(), CheckName)
		if err != nil {
			err = fmt.Errorf("error checking for Marvin's approval: %w", err)
			return err
		}

		if !ok {
			errs, _ := s.parsePRErrors(pr, config)
			var desc string
			if len(errs) > 0 {
				var b strings.Builder
				fmt.Fprintf(&b, "Marvin's checks failed. Here is why:\n")
				for _, e := range errs {
					fmt.Fprintf(&b, "- %s\n", e)
				}
				desc = b.String()
			} else {
				desc = "Marvin's checks failed."
			}
			return s.cancelMerge(ctx, webhook, pr.GetNumber(), desc)
		}
	}

	// Branch protection only knows about the approvals the branch requires: the extra one asked for
	// by the Extra careful label is Marvin's to enforce.
	if pkggithub.IsLabelInList(pr.Labels, github.LabelExtraCareful) {
		var ok bool
		ok, err = s.githubService.HasEnoughApprovals(ctx, webhook, pr)
		if err != nil {
			err = fmt.Errorf("error checking for approvals: %w", err)
			return err
		}

		if !ok {
			err = s.cancelMerge(ctx, webhook, pr.GetNumber(), commentExtraCareful)
			return err
		}
	}

	// GitHub's async merge endpoint only runs basic state checks before accepting the request:
	// branch protections and rulesets are evaluated later, in the background, and a rejection
	// there reaches us as nothing at all. Read the merge state up front so a blocked PR gets a
	// comment instead of sitting labelled and untouched.
	//
	// The pull request handed to us cannot be trusted for this: mergeable_state is computed
	// lazily by GitHub and only populated on a single-PR GET, so a webhook payload almost always
	// carries "unknown". The refreshed PR is read-only here — the merge below keeps using the
	// original one, whose head SHA is the revision Marvin ran its checks against.
	freshPR, _, prErr := s.githubService.PR(ctx, webhook, pr.GetNumber())
	if prErr != nil {
		err = fmt.Errorf("error fetching PR state before merge: %w", prErr)
		return err
	}

	mergeableState := freshPR.GetMergeableState()
	log.Infof("PR mergeable state is %q", mergeableState)

	// Every branch below assigns to err rather than returning directly: the deferred cleanup only
	// sees failures through that variable, and a transient error inside cancelMerge would otherwise
	// leave the PR labelled and silent — the very thing this check exists to prevent.
	switch mergeableState {
	case pkggithub.MergeableStateDirty:
		err = s.cancelMerge(ctx, webhook, pr.GetNumber(), "This PR has merge conflicts with the base branch.")
		return err
	case pkggithub.MergeableStateDraft:
		err = s.cancelMerge(ctx, webhook, pr.GetNumber(), "This PR is still a draft.")
		return err
	case pkggithub.MergeableStateBehind:
		err = s.cancelMerge(ctx, webhook, pr.GetNumber(), "This branch is out of date with the base branch.")
		return err
	case pkggithub.MergeableStateBlocked:
		// The base branch comes from the refreshed PR: a webhook payload does not always carry one.
		err = s.handleBlockedMerge(ctx, webhook, pr, freshPR.GetBase().GetRef())
		return err
	}

	log.Infof("Merging the PR")
	// Purposefully assigning to err so our deferred function can catch it
	err = s.githubService.UpdateAndMergePR(ctx, webhook, pr)
	return err
}

// handleBlockedMerge reacts to a PR that GitHub reports as blocked.
//
// A required status check that has not finished yet is also reported as blocked, and that case
// resolves itself: the check run completing re-enters attemptMerge through OnCheckRun. Anything
// else — an unresolved conversation, a missing approval — will never re-trigger a merge on its own,
// so the label comes off and the developer gets told what to look at.
func (s *service) handleBlockedMerge(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest, baseBranch string) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.handleBlockedMerge")

	allChecksDone, err := s.githubService.AreAllCheckRunsDone(ctx, webhook, pr.GetNumber())
	if err != nil {
		return fmt.Errorf("error checking whether all check runs are done: %w", err)
	}

	if !allChecksDone {
		log.Info("PR is blocked while checks are still running, delaying the merge")
		return s.delayMerge(ctx, webhook, pr.GetNumber())
	}

	log.Info("PR is blocked and all checks are done, cancelling the merge")
	return s.cancelMerge(ctx, webhook, pr.GetNumber(), s.blockedMergeDescription(ctx, webhook, baseBranch))
}

// blockedMergeDescription lists what the base branch requires, so the developer knows where to
// look. It never fails: a branch whose rules Marvin cannot read still yields a useful checklist,
// because a vague explanation beats cancelling a merge without one.
func (s *service) blockedMergeDescription(ctx context.Context, webhook pkggithub.RepoSenderGetter, branch string) string {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.blockedMergeDescription")

	requirements, err := s.githubService.BranchRequirements(ctx, webhook, branch)
	if err != nil {
		log.Warnf("cannot read the requirements of branch %q, falling back to a generic explanation: %v", branch, err)
		return commentMergeBlocked
	}

	if len(requirements) == 0 {
		log.Infof("branch %q has no reportable requirements, falling back to a generic explanation", branch)
		return commentMergeBlocked
	}

	var b strings.Builder
	fmt.Fprintf(&b, commentMergeBlockedHeader, branch)
	for _, requirement := range requirements {
		fmt.Fprintf(&b, "- %s\n", requirement)
	}
	b.WriteString(commentMergeBlockedFooter)

	return b.String()
}

func (s *service) cancelMerge(
	ctx context.Context,
	webhook pkggithub.RepoSenderGetter,
	prNumber int,
	description ...string,
) error {
	if err := s.githubService.RemoveLabel(ctx, webhook, prNumber, github.LabelMerge); err != nil {
		return fmt.Errorf("error removing merge label: %w", err)
	}

	desc := strings.Join(description, ".")
	comment := commentNotMergeable + ".\n" + desc
	if _, _, err := s.githubService.CreatePRComment(ctx, webhook, prNumber, &gogithub.IssueComment{
		Body: utils.Ptr(
			fmt.Sprintf(comment, webhook.GetSender().GetLogin()),
		),
	}); err != nil {
		return fmt.Errorf("error adding comment on merge abort: %w", err)
	}

	return nil
}

func (s *service) delayMerge(ctx context.Context, webhook pkggithub.RepoSenderGetter, prNumber int) error {
	if _, _, err := s.githubService.CreatePRComment(ctx, webhook, prNumber, &gogithub.IssueComment{
		Body: utils.Ptr(
			fmt.Sprintf(commentNotMergeableYet, webhook.GetSender().GetLogin()),
		),
	}); err != nil {
		return fmt.Errorf("error adding comment on merge delay: %w", err)
	}

	return nil
}

func (s *service) hasChangelogBeenUpdated(ctx context.Context, webhook pkggithub.RepoSenderGetter, prNumber int, changelogFile string) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.hasChangelogBeenUpdated")

	var changelogUpdated bool
	err := pkggithub.ConsumePaginatedResource(100, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		files, res, err := s.githubService.ListPRFiles(ctx, webhook, prNumber, opts)
		if err != nil {
			return res, false, fmt.Errorf("cannot list pr files: %w", err)
		}

		for _, file := range files {
			if file.GetFilename() != changelogFile {
				continue
			}

			if file.GetStatus() == "added" || file.GetStatus() == "modified" {
				changes := github.ExtractPatchModifications(*file.Patch)
				if strings.Contains(changes, fmt.Sprintf("#%d", prNumber)) {
					changelogUpdated = true
					return res, false, nil
				}
			}

			// CHANGELOG doesn't mention this PR, stop checking for other files
			return res, false, nil
		}

		// CHANGELOG not found, continue to consume PR updated files
		return res, true, nil
	})
	if err != nil {
		return false, err
	}

	if changelogUpdated {
		log.Info("Change log has been updated")
	} else {
		log.Info("Change log has not been updated")
	}

	return changelogUpdated, nil
}

func (s *service) isTimeSpentOutdated(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.isTimeSpentOutdated")

	commits, _, err := s.githubService.ListPRCommits(ctx, webhook, pr.GetNumber(), nil)
	if err != nil {
		return false, fmt.Errorf("cannot list PR commits: %w", err)
	}
	log.Infof("%d commits found for this PR", len(commits))

	var prTime time.Time
	if !pr.GetUpdatedAt().IsZero() {
		prTime = pr.GetUpdatedAt().Time
	} else {
		log.Info("PR not updated, taking creation time")
		prTime = pr.CreatedAt.Time
	}

	log.Infof("PR last edited at %s", prTime)

	commitsAfterPR := 0
	totalAdditions := 0
	for _, commit := range commits {
		commitDate := commit.GetCommit().GetAuthor().GetDate().Time
		log.Infof("commit %s date: %s", commit.GetCommit().GetSHA(), commitDate)
		if commitDate.UTC().After(prTime.UTC()) {
			log.Info("commit done after last PR edit")
			commitDetails, _, err := s.githubService.GetCommit(
				ctx,
				webhook,
				commit.GetSHA(),
				nil)
			if err != nil {
				log.Warnf("cannot get details for commit %s: %v", commit.GetCommit().GetMessage(), err)
			} else {
				additions := commitDetails.GetStats().GetAdditions()
				totalAdditions += additions
			}

			commitsAfterPR++
		} else {
			log.Info("commit done before last PR edit")
		}
	}

	log.Infof("commits after PR last edit: %d and total additions: %d", commitsAfterPR, totalAdditions)
	if commitsAfterPR > timeSpentToCheckAfterCommits || totalAdditions > timeSpentToCheckAfterAdditions {
		return true, nil
	}

	return false, nil
}

func (s *service) notifyReviewRequestBySlack(ctx context.Context, webhook pkggithub.RepoSenderGetter, pr *gogithub.PullRequest, ghLogin string, config *GitHubRepositoryConfiguration) error {
	if ghLogin != "" && ghLogin != githubCopilot {
		// in config, keys are in lowercase.
		ghLogin = strings.ToLower(ghLogin)
		slackID, ok := config.GithubToSlack[ghLogin]
		if !ok {
			return fmt.Errorf("no slack ID mapping for github user %q", ghLogin)
		}

		isReRequest, err := s.reviewerLastRequestedChanges(ctx, webhook, pr.GetNumber(), ghLogin)
		if err != nil {
			return fmt.Errorf("error checking review history for %q: %w", ghLogin, err)
		}

		msg := fmt.Sprintf("You've been assigned to PR #%d\n%s\n%s", pr.GetNumber(), pr.GetTitle(), pr.GetHTMLURL())
		if isReRequest {
			msg = fmt.Sprintf("Changes addressed — please re-review PR #%d\n%s\n%s", pr.GetNumber(), pr.GetTitle(), pr.GetHTMLURL())
		}

		if err := s.slackService.SendDM(ctx, slackID, msg); err != nil {
			return fmt.Errorf("error sending slack message: %w", err)
		}
	}

	return nil
}

// reviewerLastRequestedChanges returns true if ghLogin's most recent review on the PR requested
// changes, meaning a fresh review_requested event for them is a re-request rather than a first ask.
func (s *service) reviewerLastRequestedChanges(ctx context.Context, webhook pkggithub.RepoSenderGetter, prNumber int, ghLogin string) (bool, error) {
	var lastState string
	err := pkggithub.ConsumePaginatedResource(pkggithub.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		reviews, res, err := s.githubService.ListReviews(ctx, webhook, prNumber, opts)
		if err != nil {
			return nil, false, fmt.Errorf("error listing reviews: %w", err)
		}

		for _, review := range reviews {
			if strings.EqualFold(review.GetUser().GetLogin(), ghLogin) {
				lastState = review.GetState()
			}
		}

		return res, true, nil
	})
	if err != nil {
		return false, fmt.Errorf("error listing all reviews: %w", err)
	}

	return strings.EqualFold(lastState, pkggithub.PullRequestReviewStateChangesRequested), nil
}

// notifyAuthorBySlack sends the author "<senderLogin> <action> your PR #<number>".
func (s *service) notifyAuthorBySlack(ctx context.Context, senderLogin, action string, pr *gogithub.PullRequest, ghLogin string, config *GitHubRepositoryConfiguration) error {
	if ghLogin != "" {
		ghLogin = strings.ToLower(ghLogin)
		slackID, ok := config.GithubToSlack[ghLogin]
		if !ok {
			return fmt.Errorf("no slack ID mapping for github user %q", ghLogin)
		}

		msg := fmt.Sprintf("%s %s your PR #%d\n%s\n%s", senderLogin, action, pr.GetNumber(), pr.GetTitle(), pr.GetHTMLURL())

		if err := s.slackService.SendDM(ctx, slackID, msg); err != nil {
			return fmt.Errorf("error sending slack message: %w", err)
		}
	}

	return nil
}

func (s *service) parsePRErrors(pr *gogithub.PullRequest, config *GitHubRepositoryConfiguration) ([]string, github.PRInfo) {
	parsedPRContent, err := github.ParsePRContents(pr.GetTitle(), pr.GetBody(), pr.GetHead().GetRef(), s.prParserConfig)
	var comments []string

	if config.CheckLinearLink && errors.Is(err, github.ErrLinearLink) {
		if !config.UpdateLinearLink || (config.UpdateLinearLink && !parsedPRContent.AddLinearLink) {
			comments = append(comments, commentMissingLinearURL)
		}
	}

	if config.CheckTimeSpent && errors.Is(err, github.ErrTimeSpent) {
		comments = append(comments, commentMissingTimeSpent)
	}

	if config.CheckDescription && errors.Is(err, github.ErrInvalidDescription) {
		comments = append(comments, commentWrongDescription)
	}

	if config.CheckTitle && errors.Is(err, github.ErrIssueNotFoundInTitle) {
		if !config.UpdateTitle || (config.UpdateTitle && !parsedPRContent.AddTitleIssueID) {
			comments = append(comments, commentInvalidTitle)
		}
	}

	if config.AutoMerge {
		titleToCheck := []rune(parsedPRContent.Title)
		if config.UpdateTitle {
			titleToCheck = []rune(parsedPRContent.CleanedTitle)
		}
		if len(titleToCheck) >= github.CommitTitleSizeLimit {
			comments = append(comments, fmt.Sprintf(commentTitleTooLong, len(titleToCheck), github.CommitTitleSizeLimit))
		}
	}

	return comments, parsedPRContent
}

func (s *service) reportCapitalization(ctx context.Context, pr *gogithub.PullRequest) error {
	log := middlewares.LoggerFromGHContext(ctx, "marvin.reportCapitalization")

	// We're ignoring errors here as the PR is not supposed to have been merged if this didn't succeed, see checkAndFormatPR
	parsedPRContent, _ := github.ParsePRContents(pr.GetTitle(), pr.GetBody(), pr.GetHead().GetRef(), s.prParserConfig)

	var linearIssueID string
	switch {
	case parsedPRContent.LinearLinkIssueID != "":
		linearIssueID = parsedPRContent.LinearLinkIssueID
	case parsedPRContent.TitleIssue != "":
		linearIssueID = parsedPRContent.TitleIssue
	case parsedPRContent.BranchIssueID != "":
		linearIssueID = parsedPRContent.BranchIssueID
	default:
		return fmt.Errorf("could not find linear issue ID in PR")
	}

	issue, err := s.linearClient.Issue(ctx, linearIssueID)
	if err != nil {
		return fmt.Errorf("error querying linear for project ID: %w", err)
	}

	if issue == nil || issue.ProjectID == "" {
		log.Infof("Issue %q is not linked to a project. Aborting cap report automation", linearIssueID)
		return nil
	}

	return s.jiraService.DoCapReportWorkflow(ctx, issueLinearToJira(issue), parsedPRContent.TimeSpent)
}

// notEnoughReviewersComment asks login to find reviewers for their PR, telling them when busy team members
// may be why there weren't enough.
func notEnoughReviewersComment(login string, config *GitHubRepositoryConfiguration) string {
	comment := fmt.Sprintf(commentNotEnoughReviewers, login)
	if config.SkipBusyReviewers {
		comment += " " + commentBusyReviewersSkipped
	}

	return comment
}
