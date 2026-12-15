package github_test

import (
	"context"
	"errors"

	gogithub "github.com/google/go-github/v90/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	svcgithub "github.com/Flashgap/marvin/internal/service/github"
	"github.com/Flashgap/marvin/internal/service/reviewload"
	mock_reviewload "github.com/Flashgap/marvin/internal/service/reviewload/mock"
	pkggithub "github.com/Flashgap/marvin/pkg/github"
	mock_github "github.com/Flashgap/marvin/pkg/github/mock"
	"github.com/Flashgap/marvin/pkg/utils"
)

var _ = Describe("FindAndAssignReviewers", func() {
	const (
		prNumber      = 77
		defaultBranch = "main"
	)

	var (
		mockCtrl         *gomock.Controller
		mockClient       *mock_github.MockClient
		svc              svcgithub.Service
		pr               *gogithub.PullRequest
		event            *gogithub.PullRequestEvent
		requiredReview   int
		currentReviewers []*gogithub.User
		openPRs          []pkggithub.OpenPRReviewLoad
	)

	member := func(login string) *gogithub.User {
		return &gogithub.User{Login: utils.Ptr(login)}
	}

	BeforeEach(func() {
		requiredReview = 3
		currentReviewers = nil
		openPRs = []pkggithub.OpenPRReviewLoad{}

		mockCtrl = gomock.NewController(GinkgoT())
		mockClient = mock_github.NewMockClient(mockCtrl)
		// No .gitattributes file: review load counts every file of openPRs
		gitattributes := mock_reviewload.NewMockGitattributes(mockCtrl)
		gitattributes.EXPECT().Gitattributes(gomock.Any()).Return(nil).AnyTimes()
		svc = svcgithub.NewService(mockClient, reviewload.NewService(mockClient, gitattributes))
		pr = &gogithub.PullRequest{
			Number: utils.Ptr(prNumber),
			User:   &gogithub.User{Login: utils.Ptr("dave")},
		}
		event = &gogithub.PullRequestEvent{
			Repo: &gogithub.Repository{
				Name:          utils.Ptr("infra"),
				Owner:         &gogithub.User{Login: utils.Ptr("hector-finance")},
				DefaultBranch: utils.Ptr(defaultBranch),
			},
			PullRequest: pr,
		}

		mockClient.EXPECT().ListReviews(gomock.Any(), event, prNumber, gomock.Any()).
			Return([]*gogithub.PullRequestReview{}, &gogithub.Response{}, nil)
		mockClient.EXPECT().ListReviewers(gomock.Any(), event, prNumber, gomock.Any()).
			DoAndReturn(func(context.Context, pkggithub.RepoSenderGetter, int, *gogithub.ListOptions) (*gogithub.Reviewers, *gogithub.Response, error) {
				return &gogithub.Reviewers{Users: currentReviewers}, nil, nil
			})
		mockClient.EXPECT().GetBranchProtection(gomock.Any(), event, defaultBranch).
			DoAndReturn(func(context.Context, pkggithub.RepoSenderGetter, string) (*gogithub.Protection, *gogithub.Response, error) {
				return &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{RequiredApprovingReviewCount: requiredReview},
				}, nil, nil
			})
		mockClient.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), event).
			DoAndReturn(func(context.Context, pkggithub.RepoSenderGetter) ([]pkggithub.OpenPRReviewLoad, error) {
				return openPRs, nil
			})
	})

	AfterEach(func() { mockCtrl.Finish() })

	When("multiple teams match a PR", func() {
		It("pools and dedupes members across every matched team before requesting reviewers", func(ctx SpecContext) {
			mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "backend-team", gomock.Any()).
				Return([]*gogithub.User{member("alice"), member("bob")}, nil, nil)
			mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "data-team", gomock.Any()).
				Return([]*gogithub.User{member("bob"), member("carol")}, nil, nil)

			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ pkggithub.RepoSenderGetter, _ int, reviewers []string) (*gogithub.PullRequest, *gogithub.Response, error) {
					Expect(reviewers).To(ConsistOf("alice", "bob", "carol"))
					return pr, nil, nil
				})

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team", "data-team"}, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})
	})

	When("the PR is stacked", func() {
		// Review load of each team member: the lower, the sooner they get picked by load
		loads := map[string]int{"alice": 0, "bob": 10, "carol": 20, "maxime": 30, "clem": 1000}

		expectRequested := func(reviewers ...string) {
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, reviewers).Return(pr, nil, nil)
		}

		stackLayers := func(layers ...pkggithub.StackLayer) {
			mockClient.EXPECT().ListStackLayers(gomock.Any(), event, prNumber).Return(layers, nil)
		}

		BeforeEach(func() {
			requiredReview = 1
			pr.Stack = &gogithub.PullRequestStack{Number: utils.Ptr(15), Position: utils.Ptr(3), Size: utils.Ptr(3)}
			for login, load := range loads {
				openPRs = append(openPRs, pkggithub.OpenPRReviewLoad{Number: 1, Additions: load, Reviewers: map[string]struct{}{login: {}}})
			}
			mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "backend-team", gomock.Any()).
				Return([]*gogithub.User{member("alice"), member("bob"), member("carol"), member("maxime"), member("clem"), member("dave")}, nil, nil)
		})

		It("takes the reviewer of the nearest layer below, whatever their load", func(ctx SpecContext) {
			stackLayers(
				pkggithub.StackLayer{Number: 75, Position: 1, Reviewers: []string{"maxime"}},
				pkggithub.StackLayer{Number: 76, Position: 2, Reviewers: []string{"clem"}},
				pkggithub.StackLayer{Number: prNumber, Position: 3},
			)
			expectRequested("clem")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("prefers a layer below over a layer above", func(ctx SpecContext) {
			stackLayers(
				pkggithub.StackLayer{Number: 75, Position: 1, Reviewers: []string{"maxime"}},
				pkggithub.StackLayer{Number: prNumber, Position: 2},
				pkggithub.StackLayer{Number: 78, Position: 3, Reviewers: []string{"clem"}},
			)
			expectRequested("maxime")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("falls back to the nearest layer above when no layer below has reviewers", func(ctx SpecContext) {
			stackLayers(
				pkggithub.StackLayer{Number: 75, Position: 1},
				pkggithub.StackLayer{Number: prNumber, Position: 2},
				pkggithub.StackLayer{Number: 78, Position: 3, Reviewers: []string{"clem"}},
				pkggithub.StackLayer{Number: 79, Position: 4, Reviewers: []string{"bob"}},
			)
			expectRequested("clem")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("ignores AI bots, people outside the teams and the PR author on a layer", func(ctx SpecContext) {
			stackLayers(
				pkggithub.StackLayer{Number: 75, Position: 1, Reviewers: []string{"maxime"}},
				pkggithub.StackLayer{Number: 76, Position: 2, Reviewers: []string{"coderabbitai[bot]", "outsider", "dave"}},
				pkggithub.StackLayer{Number: prNumber, Position: 3},
			)
			expectRequested("maxime")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("does not count a stack reviewer already reviewing the PR twice", func(ctx SpecContext) {
			requiredReview = 2
			currentReviewers = []*gogithub.User{member("clem")}
			stackLayers(
				pkggithub.StackLayer{Number: 75, Position: 1, Reviewers: []string{"maxime"}},
				pkggithub.StackLayer{Number: 76, Position: 2, Reviewers: []string{"clem"}},
				pkggithub.StackLayer{Number: prNumber, Position: 3},
			)
			expectRequested("maxime")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("picks the least loaded stack reviewers when the layer has more than needed", func(ctx SpecContext) {
			stackLayers(
				pkggithub.StackLayer{Number: 76, Position: 2, Reviewers: []string{"clem", "maxime"}},
				pkggithub.StackLayer{Number: prNumber, Position: 3},
			)
			expectRequested("maxime")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("fills the slots stack reviewers leave open by review load", func(ctx SpecContext) {
			requiredReview = 3
			stackLayers(
				pkggithub.StackLayer{Number: 76, Position: 2, Reviewers: []string{"clem"}},
				pkggithub.StackLayer{Number: prNumber, Position: 3},
			)
			expectRequested("clem", "alice", "bob")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("falls back to review load when the stack cannot be read", func(ctx SpecContext) {
			mockClient.EXPECT().ListStackLayers(gomock.Any(), event, prNumber).Return(nil, errors.New("boom"))
			expectRequested("alice")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("ignores the stack when the feature is disabled", func(ctx SpecContext) {
			// No ListStackLayers expectation: the strict mock fails the spec if the stack is read
			expectRequested("alice")

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})
	})

	It("requests one more reviewer than the branch requires for a PR labelled Extra careful", func(ctx SpecContext) {
		requiredReview = 1
		pr.Labels = []*gogithub.Label{{Name: svcgithub.LabelReadyForReview}, {Name: svcgithub.LabelExtraCareful}}
		mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "backend-team", gomock.Any()).
			Return([]*gogithub.User{member("alice"), member("bob"), member("carol")}, nil, nil)
		mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ pkggithub.RepoSenderGetter, _ int, reviewers []string) (*gogithub.PullRequest, *gogithub.Response, error) {
				Expect(reviewers).To(HaveLen(2))
				return pr, nil, nil
			})

		ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
	})

	It("does not read any stack for a PR outside of one", func(ctx SpecContext) {
		// No ListStackLayers expectation: the strict mock fails the spec if the stack is read
		requiredReview = 1
		openPRs = []pkggithub.OpenPRReviewLoad{{Number: 1, Additions: 10, Reviewers: map[string]struct{}{"bob": {}}}}
		mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "backend-team", gomock.Any()).
			Return([]*gogithub.User{member("alice"), member("bob")}, nil, nil)
		mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"alice"}).Return(pr, nil, nil)

		ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
	})

	When("busy reviewers are skipped", func() {
		busy := func(logins ...string) {
			set := make(map[string]struct{}, len(logins))
			for _, login := range logins {
				set[login] = struct{}{}
			}
			mockClient.EXPECT().ListBusyMembers(gomock.Any(), event).Return(set, nil)
		}

		BeforeEach(func() {
			// Review load: alice is the least loaded, then bob, then carol
			for login, load := range map[string]int{"alice": 0, "bob": 10, "carol": 20} {
				openPRs = append(openPRs, pkggithub.OpenPRReviewLoad{Number: 1, Additions: load, Reviewers: map[string]struct{}{login: {}}})
			}
			mockClient.EXPECT().ListTeamMembers(gomock.Any(), event, "backend-team", gomock.Any()).
				Return([]*gogithub.User{member("alice"), member("bob"), member("carol")}, nil, nil)
		})

		It("requests the least loaded member who isn't busy", func(ctx SpecContext) {
			requiredReview = 1
			busy("alice")
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"bob"}).Return(pr, nil, nil)

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("keeps counting a busy member who is already reviewing", func(ctx SpecContext) {
			requiredReview = 2
			currentReviewers = []*gogithub.User{member("alice")}
			busy("alice")
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"bob"}).Return(pr, nil, nil)

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("requests who it can and reports failure when too many members are busy", func(ctx SpecContext) {
			requiredReview = 2
			busy("alice", "bob")
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"carol"}).Return(pr, nil, nil)

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeFalse())
		})

		It("skips nobody when the statuses can't be read", func(ctx SpecContext) {
			requiredReview = 1
			mockClient.EXPECT().ListBusyMembers(gomock.Any(), event).Return(nil, errors.New("boom"))
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"alice"}).Return(pr, nil, nil)

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})

		It("doesn't keep a busy reviewer of the stack", func(ctx SpecContext) {
			requiredReview = 1
			pr.Stack = &gogithub.PullRequestStack{Number: utils.Ptr(15), Position: utils.Ptr(2), Size: utils.Ptr(2)}
			mockClient.EXPECT().ListStackLayers(gomock.Any(), event, prNumber).Return([]pkggithub.StackLayer{
				{Number: 76, Position: 1, Reviewers: []string{"carol"}},
				{Number: prNumber, Position: 2},
			}, nil)
			busy("carol")
			mockClient.EXPECT().RequestReviewers(gomock.Any(), event, prNumber, []string{"alice"}).Return(pr, nil, nil)

			ok, err := svc.FindAndAssignReviewers(ctx, event, pr, []string{"backend-team"}, true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		})
	})
})
