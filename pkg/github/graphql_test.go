package github

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"

	gogithub "github.com/google/go-github/v90/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/shurcooL/graphql"
)

// This test lives in package github so it can point the GraphQL client at a fake server: decoding and
// mapping the response is what mocking the Client interface skips, and a mistake there fails silently.
var _ = Describe("ListStackLayers", func() {
	It("returns every layer with its deduped reviewers, merged layers included", func(ctx context.Context) {
		// Shape captured from the real stack #15 of Flashgap/marvin, plus a pending request, a team request
		// (no login) and a repeat reviewer
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"stack":{"entries":{"nodes":[
				{"position":1,"pullRequest":{"number":13,
					"reviews":{"nodes":[{"author":{"login":"Dal-Papa"}},{"author":{"login":"Dal-Papa"}}]},
					"reviewRequests":{"nodes":[]}}},
				{"position":2,"pullRequest":{"number":14,
					"reviews":{"nodes":[{"author":{"login":"Dal-Papa"}}]},
					"reviewRequests":{"nodes":[{"requestedReviewer":{"login":"clem"}},{"requestedReviewer":{}}]}}}
			]}}}}}}`))
		}))
		DeferCleanup(server.Close)

		c := &client{graphql: graphql.NewClient(server.URL, server.Client())}
		webhook := &gogithub.PullRequestEvent{Repo: &gogithub.Repository{
			Name:  gogithub.Ptr("marvin"),
			Owner: &gogithub.User{Login: gogithub.Ptr("Flashgap")},
		}}

		layers, err := c.ListStackLayers(ctx, webhook, 14)
		Expect(err).NotTo(HaveOccurred())
		Expect(layers).To(Equal([]StackLayer{
			{Number: 13, Position: 1, Reviewers: []string{"Dal-Papa"}},
			{Number: 14, Position: 2, Reviewers: []string{"Dal-Papa", "clem"}},
		}))
	})
})

var _ = Describe("ListOpenPRsWithReviewers", func() {
	It("only asks for reviews with a verdict, merges them with pending requests and sizes each file", func(ctx context.Context) {
		var body string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{"nodes":[
				{"number":286,"additions":120,
					"files":{"nodes":[{"path":"go/api.go","additions":20},{"path":"go/api.pb.go","additions":100}],
						"pageInfo":{"hasNextPage":false}},
					"reviews":{"nodes":[{"author":{"login":"Dal-Papa"}},{"author":{"login":"Dal-Papa"}}]},
					"reviewRequests":{"nodes":[{"requestedReviewer":{"login":"clem"}},{"requestedReviewer":{}}]}},
				{"number":290,"additions":5000,
					"files":{"nodes":[{"path":"go/user.pb.go","additions":40}],"pageInfo":{"hasNextPage":true}},
					"reviews":{"nodes":[]},"reviewRequests":{"nodes":[]}},
				{"number":291,"additions":30,"files":null,"reviews":{"nodes":[]},"reviewRequests":{"nodes":[]}}
			]}}}}`))
		}))
		DeferCleanup(server.Close)

		c := &client{graphql: graphql.NewClient(server.URL, server.Client())}
		webhook := &gogithub.PullRequestEvent{Repo: &gogithub.Repository{
			Name:  gogithub.Ptr("backend"),
			Owner: &gogithub.User{Login: gogithub.Ptr("hector-finance")},
		}}

		prs, err := c.ListOpenPRsWithReviewers(ctx, webhook)
		Expect(err).NotTo(HaveOccurred())
		// COMMENTED reviews are filtered by GitHub: the author replying in a thread, or a drive-by comment
		Expect(body).To(ContainSubstring("reviews(first: 100, states: [APPROVED, CHANGES_REQUESTED, DISMISSED])"))
		Expect(prs).To(Equal([]OpenPRReviewLoad{
			{
				Number: 286, Additions: 120,
				Files:     []FileAdditions{{Path: "go/api.go", Additions: 20}, {Path: "go/api.pb.go", Additions: 100}},
				Reviewers: map[string]struct{}{"Dal-Papa": {}, "clem": {}},
			},
			{
				Number: 290, Additions: 5000,
				Files:     []FileAdditions{{Path: "go/user.pb.go", Additions: 40}},
				MoreFiles: true,
				Reviewers: map[string]struct{}{},
			},
			{Number: 291, Additions: 30, MoreFiles: true, Reviewers: map[string]struct{}{}},
		}))
	})
})

var _ = Describe("ListBusyMembers", func() {
	It("returns the busy members of the repository's organization, across pages, leaving out expired statuses", func(ctx context.Context) {
		var bodies []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			w.Header().Set("Content-Type", "application/json")
			if len(bodies) == 1 {
				_, _ = w.Write([]byte(`{"data":{"organization":{"memberStatuses":{"nodes":[
					{"user":{"login":"alice"},"indicatesLimitedAvailability":true,"expiresAt":null},
					{"user":{"login":"bob"},"indicatesLimitedAvailability":false,"expiresAt":null},
					{"user":{"login":"carol"},"indicatesLimitedAvailability":true,"expiresAt":"2000-01-01T00:00:00Z"}
				],"pageInfo":{"hasNextPage":true,"endCursor":"page2"}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"memberStatuses":{"nodes":[
				{"user":{"login":"dave"},"indicatesLimitedAvailability":true,"expiresAt":"2999-01-01T00:00:00Z"}
			],"pageInfo":{"hasNextPage":false,"endCursor":"page3"}}}}}`))
		}))
		DeferCleanup(server.Close)

		c := &client{graphql: graphql.NewClient(server.URL, server.Client())}
		webhook := &gogithub.PullRequestEvent{Repo: &gogithub.Repository{
			Name:  gogithub.Ptr("backend"),
			Owner: &gogithub.User{Login: gogithub.Ptr("hector-finance")},
		}}

		busy, err := c.ListBusyMembers(ctx, webhook)
		Expect(err).NotTo(HaveOccurred())
		Expect(busy).To(Equal(map[string]struct{}{"alice": {}, "dave": {}}))
		Expect(bodies).To(HaveLen(2))
		Expect(bodies[0]).To(ContainSubstring(`"org":"hector-finance"`))
		Expect(bodies[0]).To(ContainSubstring(`"cursor":null`))
		Expect(bodies[1]).To(ContainSubstring(`"cursor":"page2"`))
	})
})
