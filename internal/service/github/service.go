package github

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	gogithub "github.com/google/go-github/v90/github"

	"github.com/Flashgap/marvin/internal/middlewares"
	"github.com/Flashgap/marvin/internal/service/reviewload"
	"github.com/Flashgap/marvin/pkg/github"
	"github.com/Flashgap/marvin/pkg/utils"
)

const (
	CommitTitleSizeLimit = 72
	MinTimeSpent         = 0.25
)

var (
	ErrSectionNotFound      = errors.New("cannot find section")
	ErrInvalidDescription   = errors.New("wrong description section")
	ErrLinearLink           = errors.New("wrong issue link")
	ErrTimeSpent            = errors.New("wrong time spent")
	ErrIssueNotFoundInTitle = errors.New("issue not in title")
	ErrBranchFormat         = errors.New("wrong branch format")
	ErrInconsistentIssueID  = errors.New("inconsistent issue ID between PR, title, git branch")
	ErrMerge                = errors.New("error during merge")
	ErrLabelNotFound        = errors.New("label not found in repository")
)

type Service interface {
	github.Client // This could be removed by defining the interface on the requesters side
	FindAndAssignReviewers(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, fromTeams []string, preferStackReviewers, skipBusyReviewers bool) (bool, error)
	AddLabel(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, label string, match LabelMatch) error
	RemoveLabel(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, label string) error
	UpdateAndMergePR(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest) error
	AddCheckRun(ctx context.Context, webhook github.RepoSenderGetter, name string, headSHA string, success bool, output *gogithub.CheckRunOutput) error
	HasCheckRunSucceeded(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, checkName string) (bool, error)
	AreAllCheckRunsDone(ctx context.Context, webhook github.RepoSenderGetter, prNumber int) (bool, error)
	HasEnoughApprovals(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest) (bool, error)
	BranchRequirements(ctx context.Context, webhook github.RepoSenderGetter, branch string) ([]string, error)
	HasAIReviewed(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, aiLogins []string) (bool, error)
	HasAIReviewStatusSucceeded(ctx context.Context, webhook github.RepoSenderGetter, ref string, contexts []string) (bool, error)
	ReRequestChangesRequested(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, aiLogins []string) ([]string, error)
}

type service struct {
	github.Client
	reviewLoad reviewload.Service
}

// NewService returns a new GitHub service, ranking reviewers to assign with reviewLoad
func NewService(githubClient github.Client, reviewLoad reviewload.Service) Service {
	return &service{
		Client:     githubClient,
		reviewLoad: reviewLoad,
	}
}

func (s *service) labelByString(ctx context.Context, webhook github.RepoSenderGetter, label string, match LabelMatch) (*gogithub.Label, error) {
	var found *gogithub.Label
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		ghLabels, res, err := s.ListLabels(ctx, webhook, opts)
		if err != nil {
			return res, false, fmt.Errorf("error listing labels: %w", err)
		}

		for _, ghLabel := range ghLabels {
			if (match == LabelMatchExact && strings.EqualFold(ghLabel.GetName(), label)) ||
				(match == LabelMatchPrefix && github.IsLabel(ghLabel, label)) {
				found = ghLabel
				return res, false, nil
			}
		}

		return res, true, nil
	})
	if err != nil {
		return nil, err
	}

	if found == nil {
		return nil, fmt.Errorf("%w: no label found matching %q", ErrLabelNotFound, label)
	}

	return found, nil
}

// ListAllReviewers returns a map where keys are the GitHub logins of all people who have either left a review or have a review pending on the PR
func (s *service) ListAllReviewers(ctx context.Context, webhook github.RepoSenderGetter, prNumber int) (map[string]struct{}, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.ListAllReviewers")

	allReviewers := make(map[string]struct{})

	// List finished reviews
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		reviews, res, err := s.ListReviews(ctx, webhook, prNumber, opts)
		if err != nil {
			return nil, false, fmt.Errorf("error listing reviews: %w", err)
		}

		for _, reviewer := range reviews {
			allReviewers[reviewer.GetUser().GetLogin()] = struct{}{}
		}

		return res, true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("error listing paginated reviews: %w", err)
	}

	log.Infof("%+v added a review to this PR", allReviewers)

	// List pending reviews
	reviewers, _, err := s.ListReviewers(ctx, webhook, prNumber, nil)
	if err != nil {
		return nil, fmt.Errorf("error listing reviewers: %w", err)
	}

	for _, reviewer := range reviewers.Users {
		reviewerLogin := reviewer.GetLogin()
		log.Infof("PR has requested reviewer: %s", reviewerLogin)
		allReviewers[reviewerLogin] = struct{}{}
	}

	return allReviewers, nil
}

// requiredReviewCount returns the number of required approving reviews for the given branch.
// It first tries the classic branch protection API and falls back to repository rulesets on 404.
func (s *service) requiredReviewCount(ctx context.Context, webhook github.RepoSenderGetter, branch string) (int, error) {
	protection, _, err := s.GetBranchProtection(ctx, webhook, branch)
	if err != nil {
		if !errors.Is(err, gogithub.ErrBranchNotProtected) {
			return 0, fmt.Errorf("error getting branch protection: %w", err)
		}
		// Branch uses rulesets instead of classic branch protection
		return s.requiredReviewCountFromRuleset(ctx, webhook, branch)
	}
	if rpr := protection.GetRequiredPullRequestReviews(); rpr != nil {
		return rpr.RequiredApprovingReviewCount, nil
	}
	return 1, nil
}

// requiredReviewCountForPR returns the number of approving reviews the given PR needs before Marvin
// considers it reviewed: what the branch requires, plus one when the PR is labelled Extra careful.
func (s *service) requiredReviewCountForPR(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, branch string) (int, error) {
	count, err := s.requiredReviewCount(ctx, webhook, branch)
	if err != nil {
		return 0, err
	}
	if github.IsLabelInList(pr.Labels, LabelExtraCareful) {
		count++
	}
	return count, nil
}

// requiredReviewCountFromRuleset looks for a pull_request rule in the branch's active rulesets
// and returns its required approving review count. Defaults to 1 if no rule is found.
func (s *service) requiredReviewCountFromRuleset(ctx context.Context, webhook github.RepoSenderGetter, branch string) (int, error) {
	rules, _, err := s.GetRulesForBranch(ctx, webhook, branch)
	if err != nil {
		return 0, fmt.Errorf("error getting rules for branch: %w", err)
	}
	for _, rule := range rules.PullRequest {
		return rule.Parameters.RequiredApprovingReviewCount, nil
	}
	return 1, nil
}

// FindAndAssignReviewers attempts to assign reviewers to the given PR. It returns true if it succeeded
// All members of the given teams are pooled together and considered after being ranked by current review load.
// With preferStackReviewers, a stacked PR first takes the team members reviewing the nearest layer of its stack.
// With skipBusyReviewers, team members whose GitHub status is set to Busy are never requested; those already
// reviewing still count.
// Succeeding in assigning reviewers means that we found and assigned at least enough reviewers to satisfy the main branch protection
// (plus one for a PR labelled Extra careful)
func (s *service) FindAndAssignReviewers(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, fromTeams []string, preferStackReviewers, skipBusyReviewers bool) (bool, error) {
	prNumber := pr.GetNumber()
	prOwner := pr.GetUser().GetLogin()

	log := middlewares.LoggerFromGHContext(ctx, "github.FindAndAssignReviewers")

	allReviewers, err := s.ListAllReviewers(ctx, webhook, pr.GetNumber())
	if err != nil {
		return false, fmt.Errorf("error listing current reviewers: %w", err)
	}

	log.Infof("PR has total reviewers: %v", allReviewers)

	// Pool members across every matched team, deduping logins that belong to more than one
	teamMembersSet := make(map[string]struct{})
	for _, fromTeam := range fromTeams {
		teamMembers, _, err := s.ListTeamMembers(ctx, webhook, fromTeam, nil)
		if err != nil {
			return false, fmt.Errorf("error listing team members for team %q: %w", fromTeam, err)
		}

		log.Infof("found %d developers in team %s", len(teamMembers), fromTeam)
		for _, teamMember := range teamMembers {
			teamMembersSet[teamMember.GetLogin()] = struct{}{}
		}
	}

	// Prune reviewer list, considering only team members and ignoring PR opener
	consideredReviewers := make(map[string]struct{})
	teamMembersLogins := make([]string, 0, len(teamMembersSet))
	for login := range teamMembersSet {
		if _, ok := allReviewers[login]; ok && login != prOwner {
			consideredReviewers[login] = struct{}{}
		}

		// Also take the opportunity to fill this slice that is needed below
		teamMembersLogins = append(teamMembersLogins, login)
	}

	log.Infof("PR has reviewers in teams %v: %v", fromTeams, consideredReviewers)

	requiredReviewers, err := s.requiredReviewCountForPR(ctx, webhook, pr, webhook.GetRepo().GetDefaultBranch())
	if err != nil {
		return false, fmt.Errorf("error getting required reviewer count: %w", err)
	}
	if len(consideredReviewers) >= requiredReviewers {
		log.Infof("PR has enough reviewers: %d / %d", len(consideredReviewers), requiredReviewers)
		return true, nil
	}

	nbReviewersToFind := requiredReviewers - len(consideredReviewers)
	log.Infof("PR is ready to be reviewed but doesn't have enough reviewers: %d needs to request: %d reviewers", len(consideredReviewers), requiredReviewers)

	var busy map[string]struct{}
	if skipBusyReviewers {
		busy = s.busyMembers(ctx, webhook)
		log.Infof("busy members, never requested: %v", slices.Sorted(maps.Keys(busy)))
	}

	var stackReviewers []string
	if preferStackReviewers && pr.GetStack() != nil {
		candidates := make(map[string]struct{}, len(teamMembersSet))
		for login := range teamMembersSet {
			_, alreadyReviewer := consideredReviewers[login]
			_, isBusy := busy[login]
			if !alreadyReviewer && !isBusy && login != prOwner {
				candidates[login] = struct{}{}
			}
		}
		stackReviewers = s.reviewersFromStack(ctx, webhook, pr, candidates)
	}

	rankedReviewers, err := s.reviewLoad.Rank(ctx, webhook, teamMembersLogins)
	if err != nil {
		return false, fmt.Errorf("error ranking devs by review load: %w", err)
	}
	log.Infof("review load of team members: %+v", rankedReviewers)

	rankedDevs := make([]string, len(rankedReviewers))
	for i, reviewer := range rankedReviewers {
		rankedDevs[i] = reviewer.Login
	}

	addedReviewers := make([]string, 0, nbReviewersToFind)
	for _, dev := range preferredFirst(rankedDevs, stackReviewers) {
		_, alreadyReviewer := consideredReviewers[dev]
		_, isBusy := busy[dev]
		if !alreadyReviewer && !isBusy && dev != prOwner {
			addedReviewers = append(addedReviewers, dev)
		}

		if len(addedReviewers) >= nbReviewersToFind {
			break
		}
	}

	if len(addedReviewers) > 0 {
		if _, _, err = s.RequestReviewers(ctx, webhook, prNumber, addedReviewers); err != nil {
			return false, fmt.Errorf("error requesting reviewers: %w", err)
		}
		log.Infof("reviewers requested")
	}

	return len(addedReviewers) >= nbReviewersToFind, nil
}

// RemoveLabel attempts to match the label given with existing labels in the repository by case-insensitive prefix.
// If found, it removes the label from the PR
func (s *service) RemoveLabel(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, label string) error {
	ghLabel, err := s.labelByString(ctx, webhook, label, LabelMatchPrefix)
	if err != nil {
		return fmt.Errorf("error getting label %q: %w", label, err)
	}

	if _, err = s.RemovePRLabel(ctx, webhook, prNumber, ghLabel.GetName()); err != nil {
		var apiErr *gogithub.ErrorResponse
		if errors.As(err, &apiErr) && apiErr.Response.StatusCode == http.StatusNotFound { //nolint:revive // Check is done in order
			// Ignore not found errors, the label is already gone
			return nil
		}

		return fmt.Errorf("error removing label %q: %w", ghLabel.GetName(), err)
	}

	return nil
}

// AddLabel attempts to match the label given with existing labels in the repository, by case-insensitive
// prefix or exact name depending on match. If found, it adds the label to the PR, otherwise it returns
// an error wrapping ErrLabelNotFound.
func (s *service) AddLabel(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, label string, match LabelMatch) error {
	ghLabel, err := s.labelByString(ctx, webhook, label, match)
	if err != nil {
		return fmt.Errorf("error getting label %q: %w", label, err)
	}

	if _, _, err = s.AddPRLabels(ctx, webhook, prNumber, []string{ghLabel.GetName()}); err != nil {
		var apiErr *gogithub.ErrorResponse
		if errors.As(err, &apiErr) && apiErr.Response.StatusCode == http.StatusUnprocessableEntity { //nolint:revive // Check is done in order
			// Ignore unprocessable entity errors, the label is already there
			return nil
		}

		return fmt.Errorf("error adding label %q: %w", ghLabel.GetName(), err)
	}

	return nil
}

// UpdateAndMergePR updates the title (or description if the title is too long) with the PR number and merges the PR
// It errors with ErrMerge if the GitHub merge request failed (most probably due to unsatisfied main branch protection constraints)
// The merge goes through GitHub's asynchronous endpoint, the only one accepting stacked PRs.
func (s *service) UpdateAndMergePR(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest) error {
	log := middlewares.LoggerFromGHContext(ctx, "github.UpdateAndMergePR")

	body := RemoveHTMLComments(pr.GetBody())
	prDescription, err := ExtractDescription(body)
	if err != nil {
		return fmt.Errorf("error parsing PR description: %w", err)
	}

	log.Infof("got this description: %q", prDescription)
	commitTitle, commitDescription := TitleOrDescriptionWithPRNumber(pr.GetTitle(), prDescription, pr.GetNumber())
	log.Infof("merging PR, title: %q description: %q", commitTitle, commitDescription)

	res, _, err := s.MergePRAsync(ctx, webhook, pr.GetNumber(), github.PullRequestMergeAsyncRequest{
		CommitTitle:   utils.Ptr(commitTitle),
		CommitMessage: utils.Ptr(commitDescription),
		MergeMethod:   utils.Ptr("squash"),
		MergeAction:   utils.Ptr(github.MergeActionDirect),
		// Pinning the head we ran our checks against: GitHub cancels the merge if the branch moved.
		SHA: utils.Ptr(pr.GetHead().GetSHA()),
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMerge, err)
	}

	// GitHub only runs basic state checks (closed, draft, head moved) before answering; branch
	// protections and repository rules are evaluated later, while the merge runs in the background.
	// Whether the PR actually landed is therefore reported by the pull_request "closed" webhook, not
	// here, and a merge still running is not an error.
	details := res.GetDetails()

	switch res.GetStatus() {
	case github.MergeAsyncStatusMerged:
		log.Infof("PR merged as %s: %s", details.GetSHA(), details.GetMessage())
	case github.MergeAsyncStatusEnqueued:
		log.Infof("PR added to the merge queue: %s", details.GetMessage())
	case github.MergeAsyncStatusPending:
		log.Infof("merge request %s accepted, GitHub is merging the PR: %s", details.GetUUID(), details.GetMessage())
	case github.MergeAsyncStatusFailed:
		return fmt.Errorf("%w: %s", ErrMerge, details.GetMessage())
	default:
		return fmt.Errorf("%w: unknown merge status %q", ErrMerge, res.GetStatus())
	}

	return nil
}

// AddCheckRun adds a check run to the given commit.
func (s *service) AddCheckRun(
	ctx context.Context,
	webhook github.RepoSenderGetter,
	name string,
	headSHA string,
	success bool,
	output *gogithub.CheckRunOutput,
) error {
	conclusion := github.CheckRunConclusionActionRequired
	if success {
		conclusion = github.CheckRunConclusionSuccess
	}

	_, _, err := s.CreateCheckRun(
		ctx,
		webhook,
		gogithub.CreateCheckRunOptions{
			Name:       name,
			HeadSHA:    headSHA,
			Status:     utils.Ptr(github.CheckRunStatusCompleted),
			Conclusion: &conclusion,
			Output:     output,
		},
	)

	return err
}

// HasCheckRunSucceeded returns true if the check run under the given checkName (case-insensitive) has succeeded on the HEAD commit of the given PR
func (s *service) HasCheckRunSucceeded(ctx context.Context, webhook github.RepoSenderGetter, prNumber int, checkName string) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.HasCheckRunSucceeded")

	checkRuns, _, err := s.ListCheckRunsForRef(
		ctx,
		webhook,
		fmt.Sprintf("pull/%d/head", prNumber),
		nil)
	if err != nil {
		return false, fmt.Errorf("error listing check runs: %w", err)
	}

	for _, cr := range checkRuns.CheckRuns {
		log.Infof("checkRun %q status: %q conclusion: %q", cr.GetName(), cr.GetStatus(), cr.GetConclusion())
		if strings.EqualFold(cr.GetName(), checkName) &&
			cr.GetStatus() == github.CheckRunStatusCompleted &&
			cr.GetConclusion() == github.CheckRunConclusionSuccess {
			return true, nil
		}
	}

	return false, nil
}

// AreAllCheckRunsDone returns true if all check runs on the HEAD commit of the given PR are done
func (s *service) AreAllCheckRunsDone(ctx context.Context, webhook github.RepoSenderGetter, prNumber int) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.AreAllCheckRunsDone")

	checkRuns, _, err := s.ListCheckRunsForRef(
		ctx,
		webhook,
		fmt.Sprintf("pull/%d/head", prNumber),
		nil)
	if err != nil {
		return false, fmt.Errorf("cannot list check runs: %w", err)
	}

	// Check if all check runs are in a completed state
	for _, checkRun := range checkRuns.CheckRuns {
		if checkRun.GetStatus() != github.CheckRunStatusCompleted {
			log.Infof("%s check is not completed yet: %s", checkRun.GetName(), checkRun.GetStatus())
			return false, nil
		}
	}

	return true, nil
}

// HasEnoughApprovals returns true if the given PR has sufficient approved reviews to satisfy the main branch protection constraint
// (plus one for a PR labelled Extra careful)
func (s *service) HasEnoughApprovals(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.HasEnoughApprovals")

	reviews := make([]*gogithub.PullRequestReview, 0, github.MaxPerPage)
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		r, res, err := s.ListReviews(ctx, webhook, pr.GetNumber(), opts)
		if err != nil {
			return nil, false, fmt.Errorf("error listing reviews: %w", err)
		}

		reviews = append(reviews, r...)
		return res, true, nil
	})
	if err != nil {
		return false, fmt.Errorf("error listing all reviews: %w", err)
	}

	log.Infof("found %d reviews", len(reviews))

	// The list of reviews returns in chronological order.
	// Here we take the last review state given by every developer.
	devReview := make(map[string]struct{})
	for _, review := range reviews {
		reviewState := review.GetState()
		reviewerLogin := review.GetUser().GetLogin()
		log.Infof("review from %s in state: %s at %q", reviewerLogin, reviewState, review.GetSubmittedAt())
		if strings.EqualFold(reviewState, github.PullRequestReviewStateApproved) {
			devReview[reviewerLogin] = struct{}{}
		} else if strings.EqualFold(reviewState, github.PullRequestReviewStateChangesRequested) {
			delete(devReview, reviewerLogin)
		}
	}

	log.Infof("found %d approvals: %+v", len(devReview), devReview)

	mergeBranch := pr.GetBase().GetRef()
	requiredReviewers, err := s.requiredReviewCountForPR(ctx, webhook, pr, mergeBranch)
	if err != nil {
		return false, fmt.Errorf("error getting required reviewer count: %w", err)
	}
	log.Infof("%q branch requires %d reviews", mergeBranch, requiredReviewers)

	if len(devReview) < requiredReviewers {
		log.Info("not enough required ACK to add the approved label")
		return false, nil
	}

	return true, nil
}

// HasAIReviewed returns true if a known AI-review bot (see IsAIReviewerLogin) has submitted at least
// one review on the PR.
//
// It intentionally does not check which commit was reviewed. An AI reviewer (e.g. CodeRabbit)
// legitimately declines to re-review commits that add no reviewable changes — most commonly a merge
// of the base branch — so requiring a review on the exact HEAD commit is too strict. We only require
// that an AI review happened at least once and rely on the author to request a fresh one when needed.
func (s *service) HasAIReviewed(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, aiLogins []string) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.HasAIReviewed")

	var found bool
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		reviews, res, err := s.ListReviews(ctx, webhook, pr.GetNumber(), opts)
		if err != nil {
			return nil, false, fmt.Errorf("error listing reviews: %w", err)
		}

		for _, review := range reviews {
			login := review.GetUser().GetLogin()
			if IsAIReviewerLogin(login, aiLogins) {
				log.Infof("found AI review from %s", login)
				found = true
				return res, false, nil
			}
		}

		return res, true, nil
	})
	if err != nil {
		return false, fmt.Errorf("error listing paginated reviews: %w", err)
	}

	return found, nil
}

// HasAIReviewStatusSucceeded returns true if a successful commit status whose context matches one of
// contexts (case-insensitive) is present on ref.
//
// This complements HasAIReviewed: some AI reviewers (e.g. CodeRabbit) skip submitting a formal review
// on trivial or no-op diffs but can still publish a success status named after themselves.
func (s *service) HasAIReviewStatusSucceeded(ctx context.Context, webhook github.RepoSenderGetter, ref string, contexts []string) (bool, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.HasAIReviewStatusSucceeded")

	if len(contexts) == 0 {
		return false, nil
	}

	var found bool
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		combined, res, err := s.GetCombinedStatus(ctx, webhook, ref, opts)
		if err != nil {
			return nil, false, fmt.Errorf("error getting combined status: %w", err)
		}

		for _, status := range combined.Statuses {
			if status.GetState() != github.CheckRunConclusionSuccess {
				continue
			}
			if IsAIReviewerLogin(status.GetContext(), contexts) {
				log.Infof("found successful AI review status %q on %s", status.GetContext(), ref)
				found = true
				return res, false, nil
			}
		}

		return res, true, nil
	})
	if err != nil {
		return false, fmt.Errorf("error listing paginated combined status: %w", err)
	}

	return found, nil
}

// ReRequestChangesRequested finds reviewers whose latest review on the PR requested changes and
// re-requests their review. It returns the logins that were re-requested.
func (s *service) ReRequestChangesRequested(ctx context.Context, webhook github.RepoSenderGetter, pr *gogithub.PullRequest, aiLogins []string) ([]string, error) {
	log := middlewares.LoggerFromGHContext(ctx, "github.ReRequestChangesRequested")

	reviews := make([]*gogithub.PullRequestReview, 0, github.MaxPerPage)
	err := github.ConsumePaginatedResource(github.MaxPerPage, func(opts *gogithub.ListOptions) (*gogithub.Response, bool, error) {
		r, res, err := s.ListReviews(ctx, webhook, pr.GetNumber(), opts)
		if err != nil {
			return nil, false, fmt.Errorf("error listing reviews: %w", err)
		}
		reviews = append(reviews, r...)
		return res, true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("error listing all reviews: %w", err)
	}

	// The list of reviews returns in chronological order; track the latest state per reviewer.
	latestState := make(map[string]string)
	for _, review := range reviews {
		login := review.GetUser().GetLogin()
		if IsAIReviewerLogin(login, aiLogins) {
			continue
		}
		latestState[login] = review.GetState()
	}

	toReRequest := make([]string, 0, len(latestState))
	for login, state := range latestState {
		if strings.EqualFold(state, github.PullRequestReviewStateChangesRequested) {
			toReRequest = append(toReRequest, login)
		}
	}

	if len(toReRequest) == 0 {
		return nil, nil
	}

	log.Infof("re-requesting review from: %v", toReRequest)
	if _, _, err = s.RequestReviewers(ctx, webhook, pr.GetNumber(), toReRequest); err != nil {
		return nil, fmt.Errorf("error re-requesting reviewers: %w", err)
	}

	return toReRequest, nil
}
