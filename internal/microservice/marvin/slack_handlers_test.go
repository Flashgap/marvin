package marvin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	gogithub "github.com/google/go-github/v90/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/slack-go/slack"
	"go.uber.org/mock/gomock"

	"github.com/Flashgap/marvin/internal/microservice/marvin"
	marvinroute "github.com/Flashgap/marvin/internal/route/marvin"
	"github.com/Flashgap/marvin/internal/service/github"
	mock_jira "github.com/Flashgap/marvin/internal/service/jira/mock"
	"github.com/Flashgap/marvin/internal/service/lock"
	mock_lock "github.com/Flashgap/marvin/internal/service/lock/mock"
	mock_marvin "github.com/Flashgap/marvin/internal/service/marvin/mock"
	"github.com/Flashgap/marvin/internal/service/reviewload"
	mock_reviewload "github.com/Flashgap/marvin/internal/service/reviewload/mock"
	mock_github "github.com/Flashgap/marvin/pkg/github/mock"
	"github.com/Flashgap/marvin/pkg/testenv"
)

func buildLockTest(ctx SpecContext, lockSvc lock.Service) *testenv.HTTPEnv {
	cfg := marvin.Config{}
	cfg.IsDevEnv = true // bypass Slack signing in tests

	mockCtrl := gomock.NewController(GinkgoT())
	services := &marvin.Services{
		MarvinService: mock_marvin.NewMockService(mockCtrl),
		GithubService: github.NewService(mock_github.NewMockClient(mockCtrl), nil),
		JiraService:   mock_jira.NewMockService(mockCtrl),
		LockService:   lockSvc,
	}
	server, err := marvin.NewServer(ctx, &cfg, services)
	Expect(err).ToNot(HaveOccurred())
	return testenv.NewHTTPEnv(server.Handler)
}

func form(values map[string]string) string {
	v := url.Values{}
	for k, val := range values {
		v.Set(k, val)
	}
	return v.Encode()
}

var slackFormHeaders = map[string]any{"Content-Type": "application/x-www-form-urlencoded"}

var _ = Describe("POST /marvin/_webhook/slack/lock", func() {
	path := marvinroute.Paths.WebHooks + "/slack/lock"

	It("returns 501 when the lock service isn't wired in", func(ctx SpecContext) {
		env := buildLockTest(ctx, nil)
		env.ServeHTTPRequest(http.MethodPost, path, slackFormHeaders,
			form(map[string]string{"user_id": "U1", "text": "<@U2|x>"}),
			http.StatusNotImplemented)
	})

	It("dispatches to Lock when text is a mention", func(ctx SpecContext) {
		mockCtrl := gomock.NewController(GinkgoT())
		mockLock := mock_lock.NewMockService(mockCtrl)
		mockLock.EXPECT().
			Lock(gomock.Any(), slack.SlashCommand{UserID: "UVICTIM", UserName: "victim", Text: "<@UFINDER|finder>"}).
			Return(&slack.Msg{ResponseType: slack.ResponseTypeEphemeral, Text: "ok"}, nil)

		env := buildLockTest(ctx, mockLock)
		rec := env.ServeHTTPRequest(http.MethodPost, path, slackFormHeaders,
			form(map[string]string{"user_id": "UVICTIM", "user_name": "victim", "text": "<@UFINDER|finder>"}),
			http.StatusOK)

		var body slack.Msg
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body.ResponseType).To(Equal(slack.ResponseTypeEphemeral))
		Expect(body.Text).To(Equal("ok"))
	})

	It("dispatches to Leaderboard when text is empty", func(ctx SpecContext) {
		mockCtrl := gomock.NewController(GinkgoT())
		mockLock := mock_lock.NewMockService(mockCtrl)
		mockLock.EXPECT().Leaderboard(gomock.Any()).Return(&slack.Msg{ResponseType: slack.ResponseTypeEphemeral, Text: "top..."}, nil)

		env := buildLockTest(ctx, mockLock)
		rec := env.ServeHTTPRequest(http.MethodPost, path, slackFormHeaders,
			form(map[string]string{"user_id": "UVICTIM", "user_name": "victim", "text": ""}),
			http.StatusOK)

		var body slack.Msg
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Text).To(Equal("top..."))
	})
})

var _ = Describe("POST /marvin/_webhook/slack/review-load", func() {
	path := marvinroute.Paths.WebHooks + "/slack/review-load"

	var (
		mockReviewLoad *mock_reviewload.MockService
		env            *testenv.HTTPEnv
		responseURL    string
		posted         chan []byte
	)

	BeforeEach(func(ctx SpecContext) {
		posted = make(chan []byte, 1)
		slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			body, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			posted <- body
		}))
		DeferCleanup(slackServer.Close)
		responseURL = slackServer.URL

		mockCtrl := gomock.NewController(GinkgoT())
		mockReviewLoad = mock_reviewload.NewMockService(mockCtrl)

		cfg := marvin.Config{}
		cfg.IsDevEnv = true // bypass Slack signing in tests
		server, err := marvin.NewServer(ctx, &cfg, &marvin.Services{
			MarvinService: mock_marvin.NewMockService(mockCtrl),
			GithubService: github.NewService(mock_github.NewMockClient(mockCtrl), nil),
			JiraService:   mock_jira.NewMockService(mockCtrl),
			ReviewLoad:    mockReviewLoad,
		})
		Expect(err).ToNot(HaveOccurred())
		env = testenv.NewHTTPEnv(server.Handler)
	})

	// respond runs the slash command, checks it's acknowledged at once, and returns what is then posted to its
	// response_url.
	respond := func(ctx SpecContext, text string) slack.Msg {
		rec := env.ServeHTTPRequest(http.MethodPost, path, slackFormHeaders,
			form(map[string]string{"user_id": "U1", "text": text, "response_url": responseURL}), http.StatusOK)

		var ack slack.Msg
		Expect(json.Unmarshal(rec.Body.Bytes(), &ack)).To(Succeed())
		Expect(ack.ResponseType).To(Equal(slack.ResponseTypeEphemeral))
		Expect(ack.Text).To(Equal("Computing the review load…"))

		var body []byte
		Eventually(ctx, posted).Should(Receive(&body))
		var msg slack.Msg
		Expect(json.Unmarshal(body, &msg)).To(Succeed())
		Expect(msg.ResponseType).To(Equal(slack.ResponseTypeEphemeral))
		return msg
	}

	backend := &gogithub.Repository{
		Name:     gogithub.Ptr("backend"),
		FullName: gogithub.Ptr("hector-finance/backend"),
		HTMLURL:  gogithub.Ptr("https://github.com/hector-finance/backend"),
	}
	frontend := &gogithub.Repository{
		Name:     gogithub.Ptr("frontend"),
		FullName: gogithub.Ptr("hector-finance/frontend"),
		HTMLURL:  gogithub.Ptr("https://github.com/hector-finance/frontend"),
	}

	pr := func(repo string, number int) reviewload.PullRequest {
		return reviewload.PullRequest{Number: number, URL: fmt.Sprintf("https://github.com/hector-finance/%s/pull/%d", repo, number)}
	}

	It("lists reviewers in a table with links to their PRs, marking busy ones", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().RepoReviewLoad(gomock.Any(), "backend").Return(backend, []reviewload.Reviewer{
			{Login: "0rax", Score: 90, PRs: []reviewload.PullRequest{pr("backend", 320)}, Busy: true},
			{Login: "lebascou", Score: 154, PRs: []reviewload.PullRequest{pr("backend", 371), pr("backend", 373)}},
		}, nil)

		msg := respond(ctx, " backend ")
		Expect(msg.Text).To(Equal("*Review load of hector-finance/backend*"))
		Expect(msg.Blocks.BlockSet).To(HaveLen(2))

		table, err := json.Marshal(msg.Blocks.BlockSet[1])
		Expect(err).NotTo(HaveOccurred())
		Expect(table).To(MatchJSON(`{
			"type": "table",
			"column_settings": [
				{"align": "left", "is_wrapped": false},
				{"align": "right", "is_wrapped": false},
				{"align": "left", "is_wrapped": true}
			],
			"rows": [
				[{"type": "raw_text", "text": "Reviewer"}, {"type": "raw_text", "text": "Score"}, {"type": "raw_text", "text": "PRs"}],
				[
					{"type": "raw_text", "text": "0rax ⛔️"},
					{"type": "raw_text", "text": "90"},
					{"type": "rich_text", "elements": [{"type": "rich_text_section", "elements": [
						{"type": "link", "url": "https://github.com/hector-finance/backend/pull/320", "text": "#320"}
					]}]}
				],
				[
					{"type": "raw_text", "text": "lebascou"},
					{"type": "raw_text", "text": "154"},
					{"type": "rich_text", "elements": [{"type": "rich_text_section", "elements": [
						{"type": "link", "url": "https://github.com/hector-finance/backend/pull/371", "text": "#371"},
						{"type": "text", "text": ", "},
						{"type": "link", "url": "https://github.com/hector-finance/backend/pull/373", "text": "#373"}
					]}]}
				]
			]
		}`))
	}, SpecTimeout(10*time.Second))

	It("says when nobody is reviewing", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().RepoReviewLoad(gomock.Any(), "backend").Return(backend, nil, nil)

		Expect(respond(ctx, "backend").Text).To(Equal("Nobody is reviewing an open PR of *hector-finance/backend*."))
	}, SpecTimeout(10*time.Second))

	It("ranks every repository in one table, naming each repository on its first row", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().ReviewLoad(gomock.Any()).Return([]reviewload.RepositoryReviewers{
			{Repo: backend, Reviewers: []reviewload.Reviewer{
				{Login: "0rax", Score: 90, PRs: []reviewload.PullRequest{pr("backend", 320)}},
				{Login: "lebascou", Score: 154, PRs: []reviewload.PullRequest{pr("backend", 371)}},
			}},
			{Repo: frontend, Reviewers: []reviewload.Reviewer{{Login: "Jane", Score: 307, PRs: []reviewload.PullRequest{pr("frontend", 211)}}}},
		}, nil)

		msg := respond(ctx, " ")
		Expect(msg.Text).To(Equal("*Review load of every repository*"))
		Expect(msg.Blocks.BlockSet).To(HaveLen(2))

		table, err := json.Marshal(msg.Blocks.BlockSet[1])
		Expect(err).NotTo(HaveOccurred())
		Expect(table).To(MatchJSON(`{
			"type": "table",
			"column_settings": [
				{"align": "left", "is_wrapped": false},
				{"align": "left", "is_wrapped": false},
				{"align": "right", "is_wrapped": false},
				{"align": "left", "is_wrapped": true}
			],
			"rows": [
				[{"type": "raw_text", "text": "Repository"}, {"type": "raw_text", "text": "Reviewer"}, {"type": "raw_text", "text": "Score"}, {"type": "raw_text", "text": "PRs"}],
				[
					{"type": "raw_text", "text": "backend"},
					{"type": "raw_text", "text": "0rax"},
					{"type": "raw_text", "text": "90"},
					{"type": "rich_text", "elements": [{"type": "rich_text_section", "elements": [
						{"type": "link", "url": "https://github.com/hector-finance/backend/pull/320", "text": "#320"}
					]}]}
				],
				[
					{"type": "raw_text", "text": " "},
					{"type": "raw_text", "text": "lebascou"},
					{"type": "raw_text", "text": "154"},
					{"type": "rich_text", "elements": [{"type": "rich_text_section", "elements": [
						{"type": "link", "url": "https://github.com/hector-finance/backend/pull/371", "text": "#371"}
					]}]}
				],
				[
					{"type": "raw_text", "text": "frontend"},
					{"type": "raw_text", "text": "Jane"},
					{"type": "raw_text", "text": "307"},
					{"type": "rich_text", "elements": [{"type": "rich_text_section", "elements": [
						{"type": "link", "url": "https://github.com/hector-finance/frontend/pull/211", "text": "#211"}
					]}]}
				]
			]
		}`))
	}, SpecTimeout(10*time.Second))

	It("says when nobody is reviewing in any repository", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().ReviewLoad(gomock.Any()).Return(nil, nil)

		Expect(respond(ctx, "").Text).To(Equal("Nobody is reviewing an open PR of *every repository*."))
	}, SpecTimeout(10*time.Second))

	It("rejects an unknown repository", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().RepoReviewLoad(gomock.Any(), "frontend").
			Return(nil, nil, &reviewload.UnknownRepositoryError{Name: "frontend", Repositories: []string{"backend", "marvin"}})

		Expect(respond(ctx, "frontend").Text).To(Equal("Unknown repository `frontend`. Usage: `/review-load [repository]`, all repositories when omitted. Repositories: `backend`, `marvin`"))
	}, SpecTimeout(10*time.Second))

	It("acknowledges before the review load is computed, which outlives the request", func(ctx SpecContext) {
		computed := make(chan struct{})
		mockReviewLoad.EXPECT().ReviewLoad(gomock.Any()).DoAndReturn(func(reviewCtx context.Context) ([]reviewload.RepositoryReviewers, error) {
			// A handler waiting for the review load to answer hangs here until the spec times out
			select {
			case <-computed:
			case <-ctx.Done():
			}
			return nil, reviewCtx.Err()
		})

		// net/http cancels a request's context once its handler returns: https://pkg.go.dev/net/http#Request.Context
		reqCtx, cancel := context.WithCancel(ctx)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, path,
			strings.NewReader(form(map[string]string{"user_id": "U1", "text": "", "response_url": responseURL})))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		env.Handler.ServeHTTP(rec, req)
		cancel()
		Expect(rec.Code).To(Equal(http.StatusOK))
		close(computed)

		var body []byte
		Eventually(ctx, posted).Should(Receive(&body))
		var msg slack.Msg
		Expect(json.Unmarshal(body, &msg)).To(Succeed())
		Expect(msg.Text).To(Equal("Nobody is reviewing an open PR of *every repository*."))
	}, SpecTimeout(10*time.Second))

	It("says it failed on GitHub errors", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().RepoReviewLoad(gomock.Any(), "backend").Return(nil, nil, errors.New("boom"))

		Expect(respond(ctx, "backend").Text).To(Equal("Couldn't compute the review load. Try again in a moment."))
	}, SpecTimeout(10*time.Second))

	It("says it failed when computing the review load panics", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().RepoReviewLoad(gomock.Any(), "backend").DoAndReturn(
			func(context.Context, string) (*gogithub.Repository, []reviewload.Reviewer, error) {
				panic("boom")
			})

		Expect(respond(ctx, "backend").Text).To(Equal("Couldn't compute the review load. Try again in a moment."))
	}, SpecTimeout(10*time.Second))

	It("says it failed on GitHub errors across repositories", func(ctx SpecContext) {
		mockReviewLoad.EXPECT().ReviewLoad(gomock.Any()).Return(nil, errors.New("boom"))

		Expect(respond(ctx, "").Text).To(Equal("Couldn't compute the review load. Try again in a moment."))
	}, SpecTimeout(10*time.Second))
})
