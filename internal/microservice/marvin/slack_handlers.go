package marvin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/slack-go/slack"

	"github.com/Flashgap/marvin/internal/service/reviewload"
	weberrors "github.com/Flashgap/marvin/internal/web/errors"
	"github.com/Flashgap/marvin/pkg/logger"
	stderror "github.com/Flashgap/marvin/pkg/stderr"
)

func (ctrl *Controller) lockHandler(c *gin.Context) {
	if ctrl.lockService == nil {
		c.AbortWithStatusJSON(http.StatusNotImplemented, weberrors.GenericNotImplementedError)
		return
	}

	cmd, err := slack.SlashCommandParse(c.Request)
	if err != nil {
		ctrl.Error(c, fmt.Errorf("%w: parsing slash command: %w", stderror.ErrParsing, err))
		return
	}
	cmd.Text = strings.TrimSpace(cmd.Text)

	var resp *slack.Msg
	if cmd.Text == "" {
		resp, err = ctrl.lockService.Leaderboard(c.Request.Context())
	} else {
		resp, err = ctrl.lockService.Lock(c.Request.Context(), cmd)
	}
	if ctrl.Error(c, err) {
		return
	}

	c.JSON(http.StatusOK, resp)
}

const (
	reviewLoadTimeout = time.Minute
	// Separate from reviewLoadTimeout, so an error can still be posted once that one is over
	responseURLTimeout = 5 * time.Second
)

// reviewLoadHandler answers at once and posts the review load to the response_url later: Slack shows
// operation_timeout after 3 seconds, which the GitHub queries can take.
// https://docs.slack.dev/interactivity/implementing-slash-commands
func (ctrl *Controller) reviewLoadHandler(c *gin.Context) {
	cmd, err := slack.SlashCommandParse(c.Request)
	if err != nil {
		ctrl.Error(c, fmt.Errorf("%w: parsing slash command: %w", stderror.ErrParsing, err))
		return
	}

	ctx := context.WithoutCancel(c.Copy())
	go ctrl.postReviewLoad(ctx, cmd.ResponseURL, strings.TrimSpace(cmd.Text))

	c.JSON(http.StatusOK, ephemeral("Computing the review load…"))
}

func (ctrl *Controller) postReviewLoad(ctx context.Context, responseURL, name string) {
	log := logger.WithContext(ctx).WithPrefix("[postReviewLoad]")

	computeCtx, cancelCompute := context.WithTimeout(ctx, reviewLoadTimeout)
	defer cancelCompute()
	msg, err := ctrl.reviewLoadResponse(computeCtx, name)
	if errors.Is(computeCtx.Err(), context.DeadlineExceeded) {
		// The service only warns on some failures: past the deadline, msg may be a wrong table
		err = fmt.Errorf("review load took over %s: %w", reviewLoadTimeout, computeCtx.Err())
	}
	if err != nil {
		log.Errorf("computing the review load: %v", err)
		msg = ephemeral("Couldn't compute the review load. Try again in a moment.")
	}

	webhookMsg := &slack.WebhookMessage{Text: msg.Text, ResponseType: msg.ResponseType}
	if len(msg.Blocks.BlockSet) > 0 {
		webhookMsg.Blocks = &msg.Blocks
	}

	postCtx, cancelPost := context.WithTimeout(ctx, responseURLTimeout)
	defer cancelPost()
	if err := slack.PostWebhookContext(postCtx, responseURL, webhookMsg); err != nil {
		log.Errorf("posting the review load to the response URL: %v", err)
	}
}

func (ctrl *Controller) reviewLoadResponse(ctx context.Context, name string) (*slack.Msg, error) {
	if name == "" {
		repos, err := ctrl.reviewLoad.ReviewLoad(ctx)
		if err != nil {
			return nil, err
		}

		return reviewLoadMessage("every repository", repos, true), nil
	}

	repo, reviewers, err := ctrl.reviewLoad.RepoReviewLoad(ctx, name)
	if unknownRepo, ok := errors.AsType[*reviewload.UnknownRepositoryError](err); ok {
		return ephemeral(reviewLoadUsage(unknownRepo)), nil
	}
	if err != nil {
		return nil, err
	}

	var repos []reviewload.RepositoryReviewers
	if len(reviewers) > 0 {
		repos = []reviewload.RepositoryReviewers{{Repo: repo, Reviewers: reviewers}}
	}

	return reviewLoadMessage(repo.GetFullName(), repos, false), nil
}

// maxTableRows is Slack's limit on a table block's rows, header included.
const maxTableRows = 100

// reviewLoadMessage renders repos as a single table block, Slack allowing only one per message: one row
// per reviewer with links to their PRs. With repoColumn, a first column names each repository on its
// first row.
func reviewLoadMessage(scope string, repos []reviewload.RepositoryReviewers, repoColumn bool) *slack.Msg {
	if len(repos) == 0 {
		return ephemeral(fmt.Sprintf("Nobody is reviewing an open PR of *%s*.", scope))
	}

	columns := []slack.ColumnSetting{
		{Align: slack.ColumnAlignmentLeft},
		{Align: slack.ColumnAlignmentRight},
		{Align: slack.ColumnAlignmentLeft, IsWrapped: true},
	}
	header := []slack.TableCell{
		slack.NewTableRawTextCell("Reviewer"), slack.NewTableRawTextCell("Score"), slack.NewTableRawTextCell("PRs"),
	}
	if repoColumn {
		columns = append([]slack.ColumnSetting{{Align: slack.ColumnAlignmentLeft}}, columns...)
		header = append([]slack.TableCell{slack.NewTableRawTextCell("Repository")}, header...)
	}
	table := slack.NewTableBlock("").WithColumnSettings(columns...).AddRow(header...)

	truncated := false
	for _, repo := range repos {
		for i, r := range repo.Reviewers {
			if len(table.Rows) == maxTableRows {
				truncated = true
				break
			}

			links := make([]slack.RichTextSectionElement, 0, 2*len(r.PRs))
			for j, pr := range r.PRs {
				if j > 0 {
					links = append(links, slack.NewRichTextSectionTextElement(", ", nil))
				}
				links = append(links, slack.NewRichTextSectionLinkElement(pr.URL, fmt.Sprintf("#%d", pr.Number), nil))
			}

			login := r.Login
			if r.Busy {
				login += " ⛔️"
			}
			row := []slack.TableCell{
				slack.NewTableRawTextCell(login),
				slack.NewTableRawTextCell(strconv.Itoa(r.Score)),
				slack.NewTableRichTextCell(slack.NewRichTextSection(links...)),
			}
			if repoColumn {
				// Slack rejects empty text: a space blanks the repository on its following rows
				repoName := " "
				if i == 0 {
					repoName = repo.Repo.GetName()
				}
				row = append([]slack.TableCell{slack.NewTableRawTextCell(repoName)}, row...)
			}
			table.AddRow(row...)
		}
	}

	title := fmt.Sprintf("*Review load of %s*", scope)
	if truncated {
		title += fmt.Sprintf(" (first %d rows)", maxTableRows-1)
	}

	msg := ephemeral(title)
	msg.Blocks = slack.Blocks{BlockSet: []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, title, false, false), nil, nil),
		table,
	}}

	return msg
}

func reviewLoadUsage(err *reviewload.UnknownRepositoryError) string {
	names := make([]string, 0, len(err.Repositories))
	for _, name := range err.Repositories {
		names = append(names, "`"+name+"`")
	}

	return fmt.Sprintf("Unknown repository `%s`. Usage: `/review-load [repository]`, all repositories when omitted. Repositories: %s",
		err.Name, strings.Join(names, ", "))
}

func ephemeral(text string) *slack.Msg {
	return &slack.Msg{ResponseType: slack.ResponseTypeEphemeral, Text: text}
}
