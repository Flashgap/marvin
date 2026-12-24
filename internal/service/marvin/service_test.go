package marvin_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	gogithub "github.com/google/go-github/v90/github"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	"github.com/Flashgap/marvin/internal/service/github"
	mock_jira "github.com/Flashgap/marvin/internal/service/jira/mock"
	"github.com/Flashgap/marvin/internal/service/marvin"
	"github.com/Flashgap/marvin/internal/service/reviewload"
	mock_slack "github.com/Flashgap/marvin/internal/service/slack/mock"
	pkggithub "github.com/Flashgap/marvin/pkg/github"
	"github.com/Flashgap/marvin/pkg/github/githubtest"
	mock_github "github.com/Flashgap/marvin/pkg/github/mock"
	"github.com/Flashgap/marvin/pkg/linear"
	mock_linear "github.com/Flashgap/marvin/pkg/linear/mock"
	"github.com/Flashgap/marvin/pkg/utils"
)

const (
	repoName = "test-repo"
)

var testPRParserConfig = github.PRParserConfig{
	Prefixes: github.NewPrefixCache("your-org", []string{"ENG", "APP", "BUG", "PRO"}, nil),
}

func Test(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Marvin service test suite")
}

var _ = Describe("Service tests", func() {
	var svc marvin.Service
	var mockCtrl *gomock.Controller
	var mockGithub *mock_github.MockClient
	var githubService github.Service
	var mockSlack *mock_slack.MockService
	var mockLinear *mock_linear.MockClient
	var mockJira *mock_jira.MockService

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockGithub = mock_github.NewMockClient(mockCtrl)
		mockSlack = mock_slack.NewMockService(mockCtrl)
		mockLinear = mock_linear.NewMockClient(mockCtrl)
		githubService = github.NewService(mockGithub, reviewload.NewService(mockGithub, marvin.StaticRepoConfigProvider{}))
		mockJira = mock_jira.NewMockService(mockCtrl)
	})

	Context("Auto approve", func() {
		prNumber := 410
		branchName := utils.Ptr("some branch")
		requiredApprovingReviewCount := 2
		cfg := marvin.GitHubRepositoryConfiguration{
			AutoApprove: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		reviewEvent := &gogithub.PullRequestReviewEvent{
			Action: utils.Ptr(pkggithub.EventPullRequestReviewActionSubmitted),
			Repo: &gogithub.Repository{
				Name: utils.Ptr(repoName),
			},
			Review: &gogithub.PullRequestReview{
				State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
			},
			PullRequest: &gogithub.PullRequest{
				Number: utils.Ptr(prNumber),
				User:   &gogithub.User{Login: utils.Ptr("octocat")},
				Base: &gogithub.PullRequestBranch{
					Ref: branchName,
				},
			},
		}

		protection := &gogithub.Protection{
			RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
				RequiredApprovingReviewCount: requiredApprovingReviewCount,
			},
		}

		mxUser := &gogithub.User{Login: utils.Ptr("mx")}
		marvinUser := &gogithub.User{Login: utils.Ptr("marvin")}

		BeforeEach(func() {
			mockGithub.EXPECT().GetBranchProtection(gomock.Any(), reviewEvent, *branchName).Return(protection, nil, nil)
		})

		When("It doesn't have enough reviewers", func() {
			It("should be false", func(ctx SpecContext) {
				reviews := []*gogithub.PullRequestReview{
					{
						User:  mxUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
					{
						User:  marvinUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
					// should ignore duplicate ACK
					{
						User:  mxUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},

					// it should only take the last review
					{
						User:  marvinUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},
				}

				mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return(reviews, nil, nil)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequestReview(ctx, reviewEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("It has enough reviewers", func() {
			It("should approve the PR", func(ctx SpecContext) {
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelApproved},
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				}, nil, nil).Times(3)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), reviewEvent, prNumber, []string{github.LabelApproved}).Times(1).Return(nil, nil, nil)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelReadyForReview).Times(1).Return(nil, nil)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelChangesRequired).Times(1).Return(nil, nil)

				reviews := []*gogithub.PullRequestReview{
					{
						User:  marvinUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},

					{
						User:  mxUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
					// it should only take the last review
					{
						User:  marvinUser,
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
				}

				mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return(reviews, nil, nil)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequestReview(ctx, reviewEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("Auto merge", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			AutoMerge: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		When("User adds merge label", func() {
			mergeGHLabel := &gogithub.Label{Name: github.LabelMerge}

			prEvent := gogithub.PullRequestEvent{
				Action: utils.Ptr("labeled"),
				Label:  mergeGHLabel,
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Name: utils.Ptr("mx-test"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Number: utils.Ptr(900),
					Title:  utils.Ptr("PR to test merge with label"),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("my branch"),
						SHA: utils.Ptr("my branch"),
					},
					Labels: []*gogithub.Label{mergeGHLabel},
				},
			}

			When("PR doesn't have Marvin checks", func() {
				BeforeEach(func() {
					marvinCheck := gogithub.ListCheckRunsResults{
						CheckRuns: []*gogithub.CheckRun{
							{
								Name:       utils.Ptr(marvin.CheckName),
								Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
								Conclusion: utils.Ptr("error"),
							},
						},
					}

					mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&marvinCheck, nil, nil)
					svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				})

				It("should not merge and remove merge label", func(ctx SpecContext) {
					mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
					mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).Return(nil, nil).Times(1)
					mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil).Times(1)

					prBody := githubtest.BuildPrBody(githubtest.PrData{
						TimeSpent:   "0.25",
						LinearLink:  "https://linear.app/your-org/issue/ENG-353",
						Description: "- hello world",
					})

					prEvent.PullRequest.Body = &prBody

					err := svc.OnPullRequest(ctx, &prEvent)
					Expect(err).NotTo(HaveOccurred())
				})
			})

			When("PR is ready to be merged", func() {
				BeforeEach(func() {
					marvinCheck := gogithub.ListCheckRunsResults{
						CheckRuns: []*gogithub.CheckRun{
							{
								Name:       utils.Ptr(marvin.CheckName),
								Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
								Conclusion: utils.Ptr(pkggithub.CheckRunConclusionSuccess),
							},
						},
					}

					mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&marvinCheck, nil, nil)
					svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				})

				It("should merge", func(ctx SpecContext) {
					prBody := githubtest.BuildPrBody(githubtest.PrData{
						TimeSpent:  "0.25",
						LinearLink: "https://linear.app/your-org/issue/ENG-353",
						Description: `
- hello world
<!--
High level summary of what this pull request does and why.

blabla
-->
`,
					})

					prBody = fmt.Sprintf("%s%s", `
<!-- If necessary, assign reviewers that know the area or changes well. Feel free to tag any additional reviewers you see fit. -->
`, prBody)

					prEvent.PullRequest.Body = &prBody
					mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(&gogithub.PullRequest{MergeableState: utils.Ptr(pkggithub.MergeableStateClean)}, nil, nil)
					mockGithub.EXPECT().MergePRAsync(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Cond(func(body pkggithub.PullRequestMergeAsyncRequest) bool {
						return body.GetCommitMessage() == "- hello world"
					})).Return(&pkggithub.PullRequestMergeAsyncResult{Status: utils.Ptr(pkggithub.MergeAsyncStatusMerged)}, nil, nil)
					err := svc.OnPullRequest(ctx, &prEvent)
					Expect(err).NotTo(HaveOccurred())
				})

				It("should not merge if description is a mess", func(ctx SpecContext) {
					// Extra safety, Marvin checks are ok BUT description is a mess
					prBody := githubtest.BuildPrBody(githubtest.PrData{
						TimeSpent:   "0.25",
						LinearLink:  "https://linear.app/your-org/issue/ENG-353",
						Description: `something wrong`,
					})

					prBody = fmt.Sprintf("%s%s", `
<!-- If necessary, assign reviewers that know the area or changes well. Feel free to tag any additional reviewers you see fit. -->
`, prBody)

					prEvent.PullRequest.Body = &prBody
					mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(&gogithub.PullRequest{MergeableState: utils.Ptr(pkggithub.MergeableStateClean)}, nil, nil)
					mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
					mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).Return(nil, nil).Times(1)
					mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil).Times(1)

					err := svc.OnPullRequest(ctx, &prEvent)
					Expect(err).To(HaveOccurred())
				})

				When("PR cannot be merge due to Github", func() {
					It("should not merge", func(ctx SpecContext) {
						// i.e: tests are not done
						// it should not remove the merge label in that case.
						prBody := githubtest.BuildPrBody(githubtest.PrData{
							TimeSpent:   "0.25",
							LinearLink:  "https://linear.app/your-org/issue/ENG-353",
							Description: "- hello world",
						})

						prEvent.PullRequest.Body = &prBody
						mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
							Return(&gogithub.PullRequest{MergeableState: utils.Ptr(pkggithub.MergeableStateClean)}, nil, nil)
						mockGithub.EXPECT().MergePRAsync(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, errors.New("some kind of error"))
						mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
						err := svc.OnPullRequest(ctx, &prEvent)
						Expect(err).NotTo(HaveOccurred())
					})
				})

				When("GitHub reports the PR as not mergeable", func() {
					prBody := githubtest.BuildPrBody(githubtest.PrData{
						TimeSpent:   "0.25",
						LinearLink:  "https://linear.app/your-org/issue/ENG-353",
						Description: "- hello world",
					})

					DescribeTable("cancels the merge and explains why",
						func(ctx SpecContext, state string, expectedComment string) {
							prEvent.PullRequest.Body = &prBody

							mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&gogithub.PullRequest{MergeableState: utils.Ptr(state)}, nil, nil)
							mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).
								Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
							mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
								Return(nil, nil).Times(1)
							mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
								gomock.Cond(func(comment *gogithub.IssueComment) bool {
									return strings.Contains(comment.GetBody(), expectedComment)
								})).Return(nil, nil, nil).Times(1)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).NotTo(HaveOccurred())
						},
						Entry("conflicts", pkggithub.MergeableStateDirty, "merge conflicts"),
						Entry("draft", pkggithub.MergeableStateDraft, "still a draft"),
						Entry("out of date", pkggithub.MergeableStateBehind, "out of date"),
					)

					It("still triggers the deferred cleanup when cancelMerge fails to remove the label", func(ctx SpecContext) {
						// Regression test: the MergeableStateDirty/Draft/Behind branches must assign
						// to attemptMerge's local err instead of returning cancelMerge's result
						// directly, otherwise a transient failure inside cancelMerge (here,
						// RemovePRLabel returning an error) never reaches the deferred cleanup and
						// the PR is left labelled with no comment at all.
						prEvent.PullRequest.Body = &prBody

						mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
							Return(&gogithub.PullRequest{MergeableState: utils.Ptr(pkggithub.MergeableStateDirty)}, nil, nil)
						mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).
							Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(2)
						// The first RemovePRLabel attempt (inside the Dirty case's cancelMerge) fails,
						// the second (inside the deferred cleanup's own cancelMerge call) succeeds.
						mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
							Return(nil, errors.New("some kind of error")).Times(1)
						mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
							Return(nil, nil).Times(1)
						mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
							gomock.Cond(func(comment *gogithub.IssueComment) bool {
								return strings.Contains(comment.GetBody(), "Unexpected error.")
							})).Return(nil, nil, nil).Times(1)

						err := svc.OnPullRequest(ctx, &prEvent)
						Expect(err).To(HaveOccurred())
					})

					DescribeTable("merges anyway",
						func(ctx SpecContext, state string) {
							prEvent.PullRequest.Body = &prBody

							mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&gogithub.PullRequest{MergeableState: utils.Ptr(state)}, nil, nil)
							mockGithub.EXPECT().MergePRAsync(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&pkggithub.PullRequestMergeAsyncResult{
									Status: utils.Ptr(pkggithub.MergeAsyncStatusMerged),
								}, nil, nil)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).NotTo(HaveOccurred())
						},
						// unknown means GitHub has not computed mergeability yet, and unstable means the
						// PR is mergeable with a non-required check failing. Neither may stop a merge.
						Entry("unknown", pkggithub.MergeableStateUnknown),
						Entry("unstable", pkggithub.MergeableStateUnstable),
						Entry("clean", pkggithub.MergeableStateClean),
						Entry("has hooks", pkggithub.MergeableStateHasHooks),
					)

					When("the PR is blocked", func() {
						BeforeEach(func() {
							prEvent.PullRequest.Body = &prBody
							mockGithub.EXPECT().PR(gomock.Any(), gomock.Any(), gomock.Any()).Return(
								&gogithub.PullRequest{
									MergeableState: utils.Ptr(pkggithub.MergeableStateBlocked),
									Base:           &gogithub.PullRequestBranch{Ref: utils.Ptr("master")},
								}, nil, nil)
						})

						It("keeps the label and waits when checks are still running", func(ctx SpecContext) {
							mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&gogithub.ListCheckRunsResults{
									CheckRuns: []*gogithub.CheckRun{
										{Name: utils.Ptr("build"), Status: utils.Ptr("in_progress")},
									},
								}, nil, nil)
							mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
								gomock.Cond(func(comment *gogithub.IssueComment) bool {
									return strings.Contains(comment.GetBody(), "I'll try when all status check succeed")
								})).Return(nil, nil, nil).Times(1)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).NotTo(HaveOccurred())
						})

						It("cancels the merge and lists the branch requirements when checks are done", func(ctx SpecContext) {
							mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&gogithub.ListCheckRunsResults{
									CheckRuns: []*gogithub.CheckRun{
										{Name: utils.Ptr("build"), Status: utils.Ptr(pkggithub.CheckRunStatusCompleted)},
									},
								}, nil, nil)
							mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), "master").
								Return(nil, nil, gogithub.ErrBranchNotProtected)
							mockGithub.EXPECT().GetRulesForBranch(gomock.Any(), gomock.Any(), "master").
								Return(&gogithub.BranchRules{
									PullRequest: []*gogithub.PullRequestBranchRule{
										{
											Parameters: gogithub.PullRequestRuleParameters{
												RequiredReviewThreadResolution: true,
												RequiredApprovingReviewCount:   1,
											},
										},
									},
								}, nil, nil)
							mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).
								Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
							mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
								Return(nil, nil).Times(1)
							mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
								gomock.Cond(func(comment *gogithub.IssueComment) bool {
									body := comment.GetBody()
									return strings.Contains(body, "The master branch requires:") &&
										strings.Contains(body, "- conversation resolution on all review threads") &&
										strings.Contains(body, "- 1 approving review")
								})).Return(nil, nil, nil).Times(1)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).NotTo(HaveOccurred())
						})

						It("falls back to a generic explanation when the branch has no readable rules", func(ctx SpecContext) {
							mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
								Return(&gogithub.ListCheckRunsResults{
									CheckRuns: []*gogithub.CheckRun{
										{Name: utils.Ptr("build"), Status: utils.Ptr(pkggithub.CheckRunStatusCompleted)},
									},
								}, nil, nil)
							mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), "master").
								Return(nil, nil, errors.New("no access"))
							mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).
								Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
							mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
								Return(nil, nil).Times(1)
							mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
								gomock.Cond(func(comment *gogithub.IssueComment) bool {
									return strings.Contains(comment.GetBody(), "an unresolved review conversation")
								})).Return(nil, nil, nil).Times(1)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).NotTo(HaveOccurred())
						})

						It("removes the label and comments when checking whether checks are done fails", func(ctx SpecContext) {
							// The first ListCheckRunsForRef expectation (declared in the enclosing
							// BeforeEach) covers Marvin's own check run; gomock matches expectations
							// in declaration order, so this second one is the AreAllCheckRunsDone call.
							mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
								Return(nil, nil, errors.New("some kind of error"))
							mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).
								Return([]*gogithub.Label{mergeGHLabel}, nil, nil).Times(1)
							mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), gomock.Any(), github.LabelMerge).
								Return(nil, nil).Times(1)
							mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(),
								gomock.Cond(func(comment *gogithub.IssueComment) bool {
									return strings.Contains(comment.GetBody(), "Unexpected error.")
								})).Return(nil, nil, nil).Times(1)

							err := svc.OnPullRequest(ctx, &prEvent)
							Expect(err).To(HaveOccurred())
						})
					})
				})
			})
		})
	})

	Context("Check title", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			CheckTitle: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		var prEvent gogithub.PullRequestEvent
		BeforeEach(func() {
			prEvent = gogithub.PullRequestEvent{
				Action: utils.Ptr("opened"),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Name: utils.Ptr("mx-test"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Number: utils.Ptr(500),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("my branch"),
						SHA: utils.Ptr("my branch"),
					},
				},
			}
		})

		When("wrong title", func() {
			It("should warn", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{
					LinearLink: "https://linear.app/your-org/issue/ENG-583/new-authentication-middleware",
				})

				prEvent.PullRequest.Title = utils.Ptr("my title without issue id")
				prEvent.PullRequest.Body = utils.Ptr(prBody)

				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any())

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("valid title", func() {
			It("should be ok", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{
					LinearLink: "https://linear.app/your-org/issue/ENG-583/new-authentication-middleware",
				})
				prEvent.PullRequest.Title = utils.Ptr("ENG-583: my title")
				prEvent.PullRequest.Body = utils.Ptr(prBody)

				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "my branch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				})

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("Marvin generated events", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			CheckTitle: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		getMarvinEvent := func(action string) gogithub.PullRequestEvent {
			return gogithub.PullRequestEvent{
				Action: utils.Ptr(action),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Login: utils.Ptr("marvin[bot]"),
					Type:  utils.Ptr("Bot"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Number: utils.Ptr(550),
					Title:  utils.Ptr("ENG-583: my title"),
					Body: utils.Ptr(githubtest.BuildPrBody(githubtest.PrData{
						LinearLink: "https://linear.app/your-org/issue/ENG-583/new-authentication-middleware",
					})),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("mybranch"),
						SHA: utils.Ptr("rebased-sha"),
					},
				},
			}
		}

		When("GitHub rebases the upper PR of a stack after Marvin merged the one below", func() {
			It("should create the Marvin check run on the new head", func(ctx SpecContext) {
				prEvent := getMarvinEvent(pkggithub.EventPullRequestActionSynchronize)

				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "rebased-sha",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				}).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should assign the PR author, not Marvin, when the PR has no assignee", func(ctx SpecContext) {
				autoAssigneeCfgs := marvin.StaticRepoConfigProvider{
					repoName: &marvin.GitHubRepositoryConfiguration{
						AutoAssignee: true,
					},
				}

				prEvent := getMarvinEvent(pkggithub.EventPullRequestActionSynchronize)
				prEvent.PullRequest.User = &gogithub.User{Login: utils.Ptr("dana")}

				mockGithub.EXPECT().AddAssignees(gomock.Any(), gomock.Any(), 550, []string{"dana"}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, autoAssigneeCfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("Marvin edits the PR", func() {
			It("should ignore the event", func(ctx SpecContext) {
				prEvent := getMarvinEvent(pkggithub.EventPullRequestActionEdited)

				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("Check Linear project", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			CheckLinearProject: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		var prEvent gogithub.PullRequestEvent
		BeforeEach(func() {
			prEvent = gogithub.PullRequestEvent{
				Action: utils.Ptr("opened"),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				PullRequest: &gogithub.PullRequest{
					State: utils.Ptr("open"),
					Title: utils.Ptr("ENG-583: my title"),
					Body: utils.Ptr(githubtest.BuildPrBody(githubtest.PrData{
						LinearLink: "https://linear.app/your-org/issue/ENG-583/new-authentication-middleware",
					})),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("my branch"),
						SHA: utils.Ptr("my branch"),
					},
				},
			}
		})

		When("missing Linear project ID", func() {
			BeforeEach(func() {
				mockLinear.EXPECT().Issue(gomock.Any(), gomock.Any()).Return(&linear.Issue{
					ProjectID: "",
				}, nil).Times(1)
			})

			It("should warn", func(ctx SpecContext) {
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("Linear project set", func() {
			BeforeEach(func() {
				mockLinear.EXPECT().Issue(gomock.Any(), gomock.Any()).Return(&linear.Issue{
					ProjectID: "my-linear-project",
				}, nil).Times(1)
			})

			It("should be ok", func(ctx SpecContext) {
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "my branch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				}).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("Update title", func() {
		getSvc := func(hasLinearTitle bool, hasLinearLink bool, hasLinearBranch bool) (marvin.StaticRepoConfigProvider, gogithub.PullRequestEvent) {
			cfg := marvin.GitHubRepositoryConfiguration{
				CheckTitle:  true,
				UpdateTitle: true,
			}
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &cfg,
			}

			title := "new authn middleware"
			if hasLinearTitle {
				title = "ENG-583: new authn middleware"
			}

			linearLink := ""
			if hasLinearLink {
				linearLink = "https://linear.app/your-org/issue/ENG-583/new-authentication-middleware"
			}

			branchName := "something"
			if hasLinearBranch {
				branchName = "feature/eng-583-new-authentication-middleware"
			}

			prBody := githubtest.BuildPrBody(githubtest.PrData{
				Description:    "- something",
				TimeSpent:      "1,5",
				LinearLink:     linearLink,
				ReviewersNotes: "Please read me",
				Tests:          "trust me!",
			})

			prEvent := gogithub.PullRequestEvent{
				Action: utils.Ptr("opened"),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Name: utils.Ptr("mx-test"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Title:  utils.Ptr(title),
					Body:   utils.Ptr(prBody),
					Number: utils.Ptr(500),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr(branchName),
						SHA: utils.Ptr(branchName),
					},
				},
			}

			return cfgs, prEvent
		}

		When("PR title doesn't contain issue ID", func() {
			It("should get issue id from linear link", func(ctx SpecContext) {
				mockGithub.EXPECT().EditPR(
					gomock.Any(),
					gomock.Any(),
					gomock.Any(),
					&gogithub.PullRequest{
						Title: utils.Ptr("ENG-583: new authn middleware"),
					},
				).Times(1)
				// it also should put its check to ok
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "feature/eng-583-new-authentication-middleware",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				})
				// it should not add any comments
				// issue ID isn't find in the title, but it's updated.

				cfgs, prEvent := getSvc(false, true, true)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should get issue id from git branch", func(ctx SpecContext) {
				mockGithub.EXPECT().EditPR(
					gomock.Any(),
					gomock.Any(),
					gomock.Any(),
					&gogithub.PullRequest{
						Title: utils.Ptr("ENG-583: new authn middleware"),
					},
				).Times(1)
				// it also should put its check to ok
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "feature/eng-583-new-authentication-middleware",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				})
				// it should not add any comments
				// issue ID isn't find in the title, but it's updated.

				cfgs, prEvent := getSvc(false, true, true)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("PR doesn't contain linear link and git branch doesn't contain issue ID", func() {
			It("should not be able to update title", func(ctx SpecContext) {
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any())

				cfgs, prEvent := getSvc(false, false, false)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("PR title already contains issue ID", func() {
			It("should not update the title", func(ctx SpecContext) {
				// it also should put its check to ok
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "feature/eng-583-new-authentication-middleware",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				})

				cfgs, prEvent := getSvc(true, true, true)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Update linear link", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			// to verify that it doesn't raise error if we can update
			CheckLinearLink:  true,
			UpdateLinearLink: true,
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}

		When("git branch contains issue ID", func() {
			It("should update linear link", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{})

				prEvent := gogithub.PullRequestEvent{
					Action: utils.Ptr("opened"),
					Repo: &gogithub.Repository{
						Name: utils.Ptr(repoName),
					},
					Sender: &gogithub.User{
						Name: utils.Ptr("mx-test"),
					},
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Title:  utils.Ptr("my title"),
						Body:   utils.Ptr(prBody),
						Number: utils.Ptr(500),
						Head: &gogithub.PullRequestBranch{
							Ref: utils.Ptr("feature/eng-583-new-authentication-middleware"),
							SHA: utils.Ptr("feature/eng-583-new-authentication-middleware"),
						},
					},
				}

				mockGithub.EXPECT().EditPR(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "feature/eng-583-new-authentication-middleware",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
				})

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("git branch doesn't contain issue ID", func() {
			It("should not update linear link", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{})

				prEvent := gogithub.PullRequestEvent{
					Action: utils.Ptr("opened"),
					Repo: &gogithub.Repository{
						Name: utils.Ptr(repoName),
					},
					Sender: &gogithub.User{
						Name: utils.Ptr("mx-test"),
					},
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Title:  utils.Ptr("my title"),
						Body:   utils.Ptr(prBody),
						Number: utils.Ptr(500),
						Head: &gogithub.PullRequestBranch{
							Ref: utils.Ptr("mybranch"),
							SHA: utils.Ptr("mybranch"),
						},
					},
				}

				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any())
				// as we can't update, comment should be created about missing linear link
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

		})
	})

	Context("HasMergeLabels", func() {
		DescribeTable("tests", func(labels []*gogithub.Label, success bool) {
			err := marvin.IsMergeable(labels)

			if success {
				Expect(err).ToNot(HaveOccurred())
			} else {
				Expect(err).To(HaveOccurred())
			}
		},
			Entry(
				"it should be ok with merge, dependencies, approved",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
					{Name: github.LabelDependencies},
					{Name: github.LabelApproved},
				},
				true,
			),
			Entry(
				"it should be ok with merge, hotfix",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
					{Name: github.LabelHotfix},
				},
				true,
			),
			Entry(
				"it should be ok with merge, approved",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
					{Name: github.LabelApproved},
				},
				true,
			),
			Entry(
				"it should be ok with merge, dependencies",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
					{Name: github.LabelDependencies},
				},
				true,
			),
			Entry("it should be ok with merge only",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
				},
				true,
			),
			Entry("it should not be ok with merge and ready to be reviewed",
				[]*gogithub.Label{
					{Name: github.LabelMerge},
					{Name: github.LabelReadyForReview},
				},
				false,
			),
			Entry("it should not be ok with ready to be reviewed",
				[]*gogithub.Label{
					{Name: github.LabelReadyForReview},
				},
				false,
			),
			Entry("it should not be ok with hotfix",
				[]*gogithub.Label{
					{Name: github.LabelHotfix},
				},
				false,
			),
		)
	})

	Context("Notify", func() {
		cfg := marvin.GitHubRepositoryConfiguration{
			// to verify that it doesn't raise error if we can update
			SlackNotify:   true,
			GithubToSlack: map[string]string{"marvin": "U1234W5678"},
		}
		cfgs := marvin.StaticRepoConfigProvider{
			repoName: &cfg,
		}
		When("someone gets assigned to a PR", func() {
			It("should notify them on Slack", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{})

				prEvent := gogithub.PullRequestEvent{
					Action: utils.Ptr("review_requested"),
					Repo: &gogithub.Repository{
						Name: utils.Ptr(repoName),
					},
					Sender: &gogithub.User{
						Name: utils.Ptr("mx-test"),
					},
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Title:  utils.Ptr("my title"),
						Body:   utils.Ptr(prBody),
						Number: utils.Ptr(500),
						Head: &gogithub.PullRequestBranch{
							Ref: utils.Ptr("mybranch"),
							SHA: utils.Ptr("mybranch"),
						},
					},
					RequestedReviewer: &gogithub.User{
						Login: utils.Ptr("marvin"),
						Name:  utils.Ptr("marvin user"),
					},
				}

				mockGithub.EXPECT().ListReviews(gomock.Any(), &prEvent, 500, gomock.Any()).Return(nil, nil, nil)
				mockSlack.EXPECT().SendDM(gomock.Any(), "U1234W5678", "You've been assigned to PR #500\nmy title\n").Return(nil).Times(1)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("someone is re-requested to review a PR after they requested changes", func() {
			It("should notify them that changes were addressed instead of a plain assignment", func(ctx SpecContext) {
				prBody := githubtest.BuildPrBody(githubtest.PrData{})

				prEvent := gogithub.PullRequestEvent{
					Action: utils.Ptr("review_requested"),
					Repo: &gogithub.Repository{
						Name: utils.Ptr(repoName),
					},
					Sender: &gogithub.User{
						Name: utils.Ptr("mx-test"),
					},
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Title:  utils.Ptr("my title"),
						Body:   utils.Ptr(prBody),
						Number: utils.Ptr(500),
						Head: &gogithub.PullRequestBranch{
							Ref: utils.Ptr("mybranch"),
							SHA: utils.Ptr("mybranch"),
						},
					},
					RequestedReviewer: &gogithub.User{
						Login: utils.Ptr("marvin"),
						Name:  utils.Ptr("marvin user"),
					},
				}

				mockGithub.EXPECT().ListReviews(gomock.Any(), &prEvent, 500, gomock.Any()).Return([]*gogithub.PullRequestReview{
					{
						User:  &gogithub.User{Login: utils.Ptr("marvin")},
						State: utils.Ptr("changes_requested"),
					},
				}, nil, nil)
				mockSlack.EXPECT().SendDM(gomock.Any(), "U1234W5678", "Changes addressed — please re-review PR #500\nmy title\n").Return(nil).Times(1)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Notify approval", func() {
		const prNumber = 510
		const approvalMessage = "alice approved your PR #510\nmy title\nhttps://github.com/acme/test-repo/pull/510"
		githubToSlack := map[string]string{"marvin": "U1234W5678"}

		reviewEvent := &gogithub.PullRequestReviewEvent{
			Action: utils.Ptr(pkggithub.EventPullRequestReviewActionSubmitted),
			Repo:   &gogithub.Repository{Name: utils.Ptr(repoName)},
			Sender: &gogithub.User{Login: utils.Ptr("alice")},
			Review: &gogithub.PullRequestReview{State: utils.Ptr(pkggithub.PullRequestReviewStateApproved)},
			PullRequest: &gogithub.PullRequest{
				Number:  utils.Ptr(prNumber),
				Title:   utils.Ptr("my title"),
				HTMLURL: utils.Ptr("https://github.com/acme/test-repo/pull/510"),
				Body:    utils.Ptr(githubtest.BuildPrBody(githubtest.PrData{Description: "- hello world"})),
				User:    &gogithub.User{Login: utils.Ptr("Marvin")},
				Base:    &gogithub.PullRequestBranch{Ref: utils.Ptr("main")},
				// Hotfix: the merge doesn't wait for Marvin's own check run
				Labels: []*gogithub.Label{{Name: github.LabelMerge}, {Name: github.LabelHotfix}},
			},
		}

		It("sends the author a DM, without auto_approve or auto_merge", func(ctx SpecContext) {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{SlackNotifyApproval: true, GithubToSlack: githubToSlack},
			}
			mockSlack.EXPECT().SendDM(gomock.Any(), "U1234W5678", approvalMessage).Return(nil)

			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			Expect(svc.OnPullRequestReview(ctx, reviewEvent)).To(Succeed())
		})

		It("sends the DM even when GitHub fails to list the approvals", func(ctx SpecContext) {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{
					SlackNotifyApproval: true,
					GithubToSlack:       githubToSlack,
					AutoApprove:         true,
				},
			}
			githubErr := errors.New("github is down")
			mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return(nil, nil, githubErr)
			mockSlack.EXPECT().SendDM(gomock.Any(), "U1234W5678", approvalMessage).Return(nil)

			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			Expect(svc.OnPullRequestReview(ctx, reviewEvent)).To(MatchError(githubErr))
		})

		It("still changes the labels and merges when Slack refuses the DM", func(ctx SpecContext) {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{
					SlackNotifyApproval: true,
					GithubToSlack:       githubToSlack,
					AutoApprove:         true,
					AutoMerge:           true,
				},
			}
			slackErr := errors.New("slack is down")
			mockSlack.EXPECT().SendDM(gomock.Any(), "U1234W5678", approvalMessage).Return(slackErr)

			mockGithub.EXPECT().GetBranchProtection(gomock.Any(), reviewEvent, "main").Return(&gogithub.Protection{
				RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{RequiredApprovingReviewCount: 1},
			}, nil, nil)
			mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return([]*gogithub.PullRequestReview{
				{User: &gogithub.User{Login: utils.Ptr("alice")}, State: utils.Ptr(pkggithub.PullRequestReviewStateApproved)},
			}, nil, nil)
			mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
				{Name: github.LabelApproved},
				{Name: github.LabelReadyForReview},
				{Name: github.LabelChangesRequired},
			}, nil, nil).Times(3)
			mockGithub.EXPECT().AddPRLabels(gomock.Any(), reviewEvent, prNumber, []string{github.LabelApproved}).Return(nil, nil, nil)
			mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelReadyForReview).Return(nil, nil)
			mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelChangesRequired).Return(nil, nil)
			mockGithub.EXPECT().PR(gomock.Any(), reviewEvent, prNumber).
				Return(&gogithub.PullRequest{MergeableState: utils.Ptr(pkggithub.MergeableStateClean)}, nil, nil)
			mockGithub.EXPECT().MergePRAsync(gomock.Any(), reviewEvent, prNumber, gomock.Any()).
				Return(&pkggithub.PullRequestMergeAsyncResult{Status: utils.Ptr(pkggithub.MergeAsyncStatusMerged)}, nil, nil)

			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			Expect(svc.OnPullRequestReview(ctx, reviewEvent)).To(MatchError(slackErr))
		})
	})

	Context("Path labels", func() {
		prNumber := 700

		// Draft PRs are dropped by the WIP guard right after path labels are applied, so these
		// events only reach the path labels code.
		getEvent := func(action string, labels ...string) gogithub.PullRequestEvent {
			prLabels := make([]*gogithub.Label, 0, len(labels))
			for _, label := range labels {
				prLabels = append(prLabels, &gogithub.Label{Name: label})
			}

			return gogithub.PullRequestEvent{
				Action: utils.Ptr(action),
				Repo:   &gogithub.Repository{Name: utils.Ptr(repoName)},
				Sender: &gogithub.User{Login: utils.Ptr("mx-test")},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Number: utils.Ptr(prNumber),
					Draft:  utils.Ptr(true),
					Labels: prLabels,
				},
			}
		}

		getConfig := func() marvin.StaticRepoConfigProvider {
			return marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{
					PathLabels:   true,
					DefaultLabel: "misc",
					ReviewRules: []marvin.PathReviewRule{
						{Pattern: "go/**", Team: "backend-team", Label: "go"},
						{Pattern: "py/**", Team: "data-team", Label: "ai"},
						{Pattern: "py/**", Team: "ml-team", Label: "ai"},
						{Pattern: "infra/**", Team: "platform"},
					},
				},
			}
		}

		expectChangedFiles := func(files ...string) {
			commitFiles := make([]*gogithub.CommitFile, 0, len(files))
			for _, file := range files {
				commitFiles = append(commitFiles, &gogithub.CommitFile{Filename: utils.Ptr(file)})
			}
			mockGithub.EXPECT().ListPRFiles(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(commitFiles, &gogithub.Response{}, nil).Times(1)
		}

		repoLabels := []*gogithub.Label{{Name: "good first issue"}, {Name: "go"}, {Name: "ai"}, {Name: "misc"}}

		It("adds the deduped labels of every rule matching a changed file, by exact name", func(ctx SpecContext) {
			expectChangedFiles("go/main.go", "py/app.py", "py/model.py", "infra/main.tf")
			mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return(repoLabels, nil, nil).Times(2)
			mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{"go"}).Return(nil, nil, nil).Times(1)
			mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{"ai"}).Return(nil, nil, nil).Times(1)

			prEvent := getEvent(pkggithub.EventPullRequestActionOpened)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, getConfig(), testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})

		It("adds the default label when no rule with a label matches a changed file", func(ctx SpecContext) {
			expectChangedFiles("infra/main.tf", "README.md")
			mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return(repoLabels, nil, nil).Times(1)
			mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{"misc"}).Return(nil, nil, nil).Times(1)

			prEvent := getEvent(pkggithub.EventPullRequestActionSynchronize)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, getConfig(), testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})

		It("skips labels the PR already has", func(ctx SpecContext) {
			expectChangedFiles("go/main.go")

			prEvent := getEvent(pkggithub.EventPullRequestActionSynchronize, "Go")
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, getConfig(), testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})

		It("comments on the PR when a label doesn't exist in the repository", func(ctx SpecContext) {
			expectChangedFiles("go/main.go", "py/app.py")
			mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{{Name: "good first issue"}, {Name: "ai"}}, nil, nil).Times(2)
			mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{"ai"}).Return(nil, nil, nil).Times(1)
			mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).DoAndReturn(
				func(_ context.Context, _ pkggithub.RepoSenderGetter, _ int, comment *gogithub.IssueComment) (*gogithub.IssueComment, *gogithub.Response, error) {
					Expect(comment.GetBody()).To(ContainSubstring("`go`"))
					Expect(comment.GetBody()).To(ContainSubstring(marvin.RepoConfigFileName))
					return nil, nil, nil
				}).Times(1)

			prEvent := getEvent(pkggithub.EventPullRequestActionOpened)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, getConfig(), testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})

		It("doesn't comment again about a missing label on a new push", func(ctx SpecContext) {
			expectChangedFiles("go/main.go")
			mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{{Name: "good first issue"}}, nil, nil).Times(1)

			prEvent := getEvent(pkggithub.EventPullRequestActionSynchronize)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, getConfig(), testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})

		It("does nothing when path_labels is disabled", func(ctx SpecContext) {
			cfgs := getConfig()
			cfgs[repoName].PathLabels = false

			prEvent := getEvent(pkggithub.EventPullRequestActionOpened)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})
	})

	Context("Cap report", func() {
		It("should call the linear API on a merged PR event", func(ctx SpecContext) {
			cfg := marvin.GitHubRepositoryConfiguration{
				AutoCapReport: true,
			}

			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &cfg,
			}

			prBody := githubtest.BuildPrBody(githubtest.PrData{})

			prEvent := gogithub.PullRequestEvent{
				Action: utils.Ptr("closed"),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Name: utils.Ptr("mx-test"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Title:  utils.Ptr("my title"),
					Body:   utils.Ptr(prBody),
					Number: utils.Ptr(500),
					Merged: utils.Ptr(true),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("feature/eng-583-new-authentication-middleware"),
						SHA: utils.Ptr("feature/eng-583-new-authentication-middleware"),
					},
				},
			}

			mockLinear.EXPECT().Issue(gomock.Any(), gomock.Any()).Return(&linear.Issue{ProjectID: uuid.NewString()}, nil).Times(1)
			mockJira.EXPECT().DoCapReportWorkflow(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
			svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			Expect(svc.OnPullRequest(ctx, &prEvent)).To(Succeed())
		})
	})

	Context("Auto draft labels", func() {
		prNumber := 600

		getDraftEvent := func(action string, draft bool) gogithub.PullRequestEvent {
			return gogithub.PullRequestEvent{
				Action: utils.Ptr(action),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Name: utils.Ptr("mx-test"),
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Title:  utils.Ptr("my title"),
					Number: utils.Ptr(prNumber),
					Draft:  utils.Ptr(draft),
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("mybranch"),
						SHA: utils.Ptr("mybranch"),
					},
				},
			}
		}

		When("PR is opened as draft", func() {
			It("should add the Work in progress label when AutoDraftLabels is enabled", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels: true,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionOpened, true)

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
				}, nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should do nothing when AutoDraftLabels is disabled", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionOpened, true)

				// No mocks expected; current behavior ignores draft PRs
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("PR is opened as non-draft", func() {
			It("should not add labels and should run normal checks", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels: true,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionOpened, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "mybranch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
					Output: &gogithub.CheckRunOutput{
						Title:   utils.Ptr("Hotfix PR"),
						Summary: utils.Ptr("This is a hotfix PR, Marvin's checks are bypassed."),
					},
				}).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("PR is converted to draft", func() {
			It("should add Work in progress and remove Ready for review", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels: true,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionConvertedToDraft, true)

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("PR is marked as ready for review", func() {
			It("should remove Work in progress, add Ready for review, run checks and assign reviewers", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:  true,
					AutoReviewAssign: true,
					DefaultTeam:      "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				protection := &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
						RequiredApprovingReviewCount: 1,
					},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "mybranch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
					Output: &gogithub.CheckRunOutput{
						Title:   utils.Ptr("Hotfix PR"),
						Summary: utils.Ptr("This is a hotfix PR, Marvin's checks are bypassed."),
					},
				}).Times(1)
				// FindAndAssignReviewers
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should assign reviewers from the union of every team whose path rule matches a changed file", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:  true,
					AutoReviewAssign: true,
					ReviewRules: []marvin.PathReviewRule{
						{Pattern: "go/**", Team: "backend-team"},
						{Pattern: "py/**", Team: "data-team"},
					},
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				protection := &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
						RequiredApprovingReviewCount: 2,
					},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "mybranch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
					Output: &gogithub.CheckRunOutput{
						Title:   utils.Ptr("Hotfix PR"),
						Summary: utils.Ptr("This is a hotfix PR, Marvin's checks are bypassed."),
					},
				}).Times(1)
				// resolveReviewTeams: two changed files, each matching a different rule
				mockGithub.EXPECT().ListPRFiles(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return([]*gogithub.CommitFile{
					{Filename: utils.Ptr("go/main.go")},
					{Filename: utils.Ptr("py/app.py")},
				}, &gogithub.Response{}, nil).Times(1)
				// FindAndAssignReviewers, pooling both matched teams
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "backend-team", gomock.Any()).
					Return([]*gogithub.User{{Login: utils.Ptr("alice")}}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "data-team", gomock.Any()).
					Return([]*gogithub.User{{Login: utils.Ptr("bob")}}, nil, nil).Times(1)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ pkggithub.RepoSenderGetter, _ int, reviewers []string) (*gogithub.PullRequest, *gogithub.Response, error) {
						Expect(reviewers).To(ConsistOf("alice", "bob"))
						return nil, nil, nil
					}).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should keep the reviewer of the layer below on a stacked PR when sticky_stack_reviewers is enabled", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:      true,
					AutoReviewAssign:     true,
					StickyStackReviewers: true,
					DefaultTeam:          "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}
				prEvent.PullRequest.Stack = &gogithub.PullRequestStack{Number: utils.Ptr(15), Position: utils.Ptr(2), Size: utils.Ptr(2)}

				protection := &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
						RequiredApprovingReviewCount: 1,
					},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
				// FindAndAssignReviewers: bob reviews the layer below, so he is kept whatever his load
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).
					Return([]*gogithub.User{{Login: utils.Ptr("alice")}, {Login: utils.Ptr("bob")}}, nil, nil).Times(1)
				mockGithub.EXPECT().ListStackLayers(gomock.Any(), gomock.Any(), prNumber).Return([]pkggithub.StackLayer{
					{Number: prNumber - 1, Position: 1, Reviewers: []string{"bob"}},
					{Number: prNumber, Position: 2},
				}, nil).Times(1)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return([]pkggithub.OpenPRReviewLoad{
					{Number: prNumber + 1, Additions: 500, Reviewers: map[string]struct{}{"bob": {}}},
				}, nil).Times(1)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), prNumber, []string{"bob"}).Return(nil, nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should block reviewer assignment and never flip to Ready for review when require_ai_review is enabled and no AI review is found", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:  true,
					AutoReviewAssign: true,
					RequireAIReview:  true,
					DefaultTeam:      "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "mybranch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
					Output: &gogithub.CheckRunOutput{
						Title:   utils.Ptr("Hotfix PR"),
						Summary: utils.Ptr("This is a hotfix PR, Marvin's checks are bypassed."),
					},
				}).Times(1)
				// aiReviewGatePassed: no AI review found on this PR
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return([]*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("some-human")},
						State:    utils.Ptr("approved"),
						CommitID: utils.Ptr("mybranch"),
					},
				}, nil, nil).Times(1)
				// gate blocked: the WIP -> Ready for review swap never happens, only the defensive
				// revert (Ready for review was never added, so this is a no-op on GitHub's side) and
				// the explanatory comment.
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should assign reviewers when require_ai_review is enabled and an AI review is found on the current commit", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:  true,
					AutoReviewAssign: true,
					RequireAIReview:  true,
					AIReviewerLogins: marvin.DefaultAIReviewerLogins,
					DefaultTeam:      "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				protection := &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
						RequiredApprovingReviewCount: 1,
					},
				}
				aiReviews := []*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("coderabbitai[bot]")},
						State:    utils.Ptr("commented"),
						CommitID: utils.Ptr("mybranch"),
					},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gogithub.CreateCheckRunOptions{
					Name:       marvin.CheckName,
					HeadSHA:    "mybranch",
					Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
					Conclusion: utils.Ptr("success"),
					Output: &gogithub.CheckRunOutput{
						Title:   utils.Ptr("Hotfix PR"),
						Summary: utils.Ptr("This is a hotfix PR, Marvin's checks are bypassed."),
					},
				}).Times(1)
				// aiReviewGatePassed (finds the AI review) + FindAndAssignReviewers's ListAllReviewers both call ListReviews
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(aiReviews, nil, nil).Times(2)
				// FindAndAssignReviewers
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should assign reviewers when no AI review is found but a CodeRabbit success status is present", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoDraftLabels:        true,
					AutoReviewAssign:       true,
					RequireAIReview:        true,
					AIReviewerLogins:       marvin.DefaultAIReviewerLogins,
					AIReviewStatusContexts: marvin.DefaultAIReviewStatusContexts,
					DefaultTeam:            "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
				prEvent.PullRequest.Labels = []*gogithub.Label{
					{Name: github.LabelHotfix},
				}

				protection := &gogithub.Protection{
					RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
						RequiredApprovingReviewCount: 1,
					},
				}
				// No AI review submitted on the PR (only a human), so the gate falls back to statuses.
				noAIReviews := []*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("alice")},
						State:    utils.Ptr("commented"),
						CommitID: utils.Ptr("mybranch"),
					},
				}

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelWorkInProgress},
					{Name: github.LabelReadyForReview},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
				// checkAndFormatPR (hotfix path)
				mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
				// aiReviewGatePassed: HasAIReviewed finds no AI review, then falls back to the status check.
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(noAIReviews, nil, nil).Times(2)
				mockGithub.EXPECT().GetCombinedStatus(gomock.Any(), gomock.Any(), "mybranch", gomock.Any()).Return(&gogithub.CombinedStatus{
					Statuses: []*gogithub.RepoStatus{
						{Context: utils.Ptr("CodeRabbit"), State: utils.Ptr("success")},
					},
				}, nil, nil).Times(1)
				// gate passed: reviewer assignment proceeds, and the PR is NOT reverted to WIP.
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Times(0)
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			Context("when no AI review or commit status is found and require_ai_review is enabled", func() {
				var cfgs marvin.StaticRepoConfigProvider
				var prEvent gogithub.PullRequestEvent

				expectCheckRun := func(name, conclusion string) {
					mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), fmt.Sprintf("pull/%d/head", prNumber), gomock.Any()).Return(&gogithub.ListCheckRunsResults{
						CheckRuns: []*gogithub.CheckRun{{
							Name:       utils.Ptr(name),
							Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
							Conclusion: utils.Ptr(conclusion),
						}},
					}, nil, nil).Times(1)
				}

				BeforeEach(func() {
					cfgs = marvin.StaticRepoConfigProvider{
						repoName: &marvin.GitHubRepositoryConfiguration{
							AutoDraftLabels:        true,
							AutoReviewAssign:       true,
							RequireAIReview:        true,
							AIReviewerLogins:       marvin.DefaultAIReviewerLogins,
							AIReviewStatusContexts: marvin.DefaultAIReviewStatusContexts,
							DefaultTeam:            "my-team",
						},
					}

					prEvent = getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)
					prEvent.PullRequest.Labels = []*gogithub.Label{
						{Name: github.LabelHotfix},
					}

					mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
						{Name: github.LabelWorkInProgress},
						{Name: github.LabelReadyForReview},
					}, nil, nil).Times(2)
					// checkAndFormatPR (hotfix path)
					mockGithub.EXPECT().CreateCheckRun(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
					mockGithub.EXPECT().GetCombinedStatus(gomock.Any(), gomock.Any(), "mybranch", gomock.Any()).Return(&gogithub.CombinedStatus{}, nil, nil).Times(1)
				})

				DescribeTable("should assign reviewers on a success check run with a known name",
					func(ctx SpecContext, checkRunName string) {
						protection := &gogithub.Protection{
							RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
								RequiredApprovingReviewCount: 1,
							},
						}

						// aiReviewGatePassed + FindAndAssignReviewers's ListAllReviewers both call ListReviews
						mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(2)
						expectCheckRun(checkRunName, pkggithub.CheckRunConclusionSuccess)
						// gate passed: the label swap happens and reviewer assignment proceeds
						mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelWorkInProgress).Return(nil, nil).Times(1)
						mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelReadyForReview}).Return(nil, nil, nil).Times(1)
						mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil).Times(1)
						mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{}, nil, nil).Times(1)
						mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).Return(nil, nil, nil).Times(1)
						mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)

						svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
						err := svc.OnPullRequest(ctx, &prEvent)
						Expect(err).ToNot(HaveOccurred())
					},
					Entry("with the exact name", "CodeRabbit"),
					Entry("with another case", "coderabbit"),
				)

				It("should block reviewer assignment on a skipped check run", func(ctx SpecContext) {
					mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)
					expectCheckRun("CodeRabbit", "skipped")
					// gate blocked: only the defensive revert and the explanatory comment
					mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)
					mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
					mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)

					svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
					err := svc.OnPullRequest(ctx, &prEvent)
					Expect(err).ToNot(HaveOccurred())
				})
			})

			It("should do nothing when AutoDraftLabels is disabled", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getDraftEvent(pkggithub.EventPullRequestActionReadyForReview, false)

				// No mocks expected; falls through to default case
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Require AI review", func() {
		prNumber := 700

		getLabeledEvent := func(labels []*gogithub.Label) gogithub.PullRequestEvent {
			return gogithub.PullRequestEvent{
				Action: utils.Ptr(pkggithub.EventPullRequestActionLabeled),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Login: utils.Ptr("mx-test"),
				},
				Label: &gogithub.Label{
					Name: github.LabelReadyForReview,
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Title:  utils.Ptr("my title"),
					Number: utils.Ptr(prNumber),
					Labels: labels,
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("mybranch"),
						SHA: utils.Ptr("mybranch"),
					},
				},
			}
		}

		When("Ready for review is manually re-applied", func() {
			It("blocks reviewer assignment via labelActions when no AI review is found on the current commit", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					RequireAIReview:  true,
					AutoReviewAssign: true,
					DefaultTeam:      "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
				})

				// aiReviewGatePassed: no AI review found on the current commit
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return([]*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("alice")},
						State:    utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
						CommitID: utils.Ptr("some-older-sha"),
					},
				}, nil, nil).Times(1)

				// gate blocked: revert to WIP and comment
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelWorkInProgress},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)

				// FindAndAssignReviewers must NOT run since the gate is blocked
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Times(0)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("tags the PR author instead of the sender when the label was applied by a bot", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					RequireAIReview:  true,
					AutoReviewAssign: true,
					DefaultTeam:      "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
				})
				prEvent.Sender = &gogithub.User{
					Login: utils.Ptr("some-automation[bot]"),
					Type:  utils.Ptr("Bot"),
				}
				prEvent.PullRequest.User = &gogithub.User{Login: utils.Ptr("dana")}

				// aiReviewGatePassed: no AI review found on the current commit
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return([]*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("alice")},
						State:    utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
						CommitID: utils.Ptr("some-older-sha"),
					},
				}, nil, nil).Times(1)

				// gate blocked: revert to WIP and comment, tagging the PR author (not the bot sender)
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelWorkInProgress},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, &gogithub.IssueComment{
					Body: utils.Ptr("Hey @dana, this repository requires an AI review before a human reviewer is assigned. Please request an AI review and wait for it to complete on the latest commit, then re-apply the *Ready for review* label."),
				}).Return(nil, nil, nil).Times(1)

				// FindAndAssignReviewers must NOT run since the gate is blocked
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Times(0)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Auto changes required", func() {
		prNumber := 700

		getLabeledEvent := func(labels []*gogithub.Label) gogithub.PullRequestEvent {
			return gogithub.PullRequestEvent{
				Action: utils.Ptr(pkggithub.EventPullRequestActionLabeled),
				Repo: &gogithub.Repository{
					Name: utils.Ptr(repoName),
				},
				Sender: &gogithub.User{
					Login: utils.Ptr("mx-test"),
				},
				Label: &gogithub.Label{
					Name: github.LabelReadyForReview,
				},
				PullRequest: &gogithub.PullRequest{
					State:  utils.Ptr("open"),
					Title:  utils.Ptr("my title"),
					Number: utils.Ptr(prNumber),
					Labels: labels,
					Head: &gogithub.PullRequestBranch{
						Ref: utils.Ptr("mybranch"),
						SHA: utils.Ptr("mybranch"),
					},
				},
			}
		}

		When("Ready for review is re-applied while Changes required is present", func() {
			It("removes Changes required and re-requests the human reviewers whose latest review requested changes", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoChangesRequired: true,
					AIReviewerLogins:    marvin.DefaultAIReviewerLogins,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				})

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelChangesRequired},
				}, nil, nil).Times(1)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelChangesRequired).Return(nil, nil).Times(1)

				reviews := []*gogithub.PullRequestReview{
					{
						User:  &gogithub.User{Login: utils.Ptr("alice")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},
					{
						User:  &gogithub.User{Login: utils.Ptr("coderabbitai[bot]")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},
					{
						User:  &gogithub.User{Login: utils.Ptr("bob")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
				}
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(reviews, nil, nil).Times(1)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), prNumber, []string{"alice"}).Return(nil, nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("does not re-request a reviewer whose changes_requested review was later superseded by an approval", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoChangesRequired: true,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				})

				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelChangesRequired},
				}, nil, nil).Times(1)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelChangesRequired).Return(nil, nil).Times(1)

				// bob first requested changes, then changed his mind and approved: his
				// LATEST state is "approved", so he must not be re-requested even though
				// a changes_requested review exists earlier in the chronological history.
				reviews := []*gogithub.PullRequestReview{
					{
						User:  &gogithub.User{Login: utils.Ptr("alice")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},
					{
						User:  &gogithub.User{Login: utils.Ptr("bob")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
					},
					{
						User:  &gogithub.User{Login: utils.Ptr("bob")},
						State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
					},
				}
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(reviews, nil, nil).Times(1)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), prNumber, []string{"alice"}).Return(nil, nil, nil).Times(1)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("does nothing when AutoChangesRequired is disabled", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				})

				// No mocks expected: AutoChangesRequired is disabled and AutoReviewAssign is disabled
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})

			It("does not trigger the swap when RequireAIReview is enabled but AutoChangesRequired is not", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					RequireAIReview: true,
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				})

				// No swap: AutoChangesRequired is disabled, and AutoReviewAssign is disabled too
				// so labelActions falls into the else-if branch, which must not fire.
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelChangesRequired).Times(0)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		When("Ready for review is re-applied while Changes required is present and AutoReviewAssign is enabled", func() {
			It("does not remove Changes required or re-request reviewers when the AI review gate is blocked", func(ctx SpecContext) {
				cfg := marvin.GitHubRepositoryConfiguration{
					AutoChangesRequired: true,
					RequireAIReview:     true,
					AutoReviewAssign:    true,
					DefaultTeam:         "my-team",
				}
				cfgs := marvin.StaticRepoConfigProvider{
					repoName: &cfg,
				}

				prEvent := getLabeledEvent([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				})

				// aiReviewGatePassed: no AI review found on the current commit
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return([]*gogithub.PullRequestReview{
					{
						User:     &gogithub.User{Login: utils.Ptr("alice")},
						State:    utils.Ptr(pkggithub.PullRequestReviewStateChangesRequested),
						CommitID: utils.Ptr("some-older-sha"),
					},
				}, nil, nil).Times(1)

				// gate blocked: revert to WIP and comment
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelReadyForReview},
					{Name: github.LabelWorkInProgress},
				}, nil, nil).Times(2)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelReadyForReview).Return(nil, nil).Times(1)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), gomock.Any(), prNumber, []string{github.LabelWorkInProgress}).Return(nil, nil, nil).Times(1)
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil).Times(1)

				// The changes-required swap and FindAndAssignReviewers must NOT run since the gate is blocked
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), gomock.Any(), prNumber, github.LabelChangesRequired).Times(0)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Times(0)

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				err := svc.OnPullRequest(ctx, &prEvent)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Extra careful", func() {
		prNumber := 800
		extraCareful := &gogithub.Label{Name: github.LabelExtraCareful}
		readyForReview := &gogithub.Label{Name: github.LabelReadyForReview}
		protection := &gogithub.Protection{
			RequiredPullRequestReviews: &gogithub.PullRequestReviewsEnforcement{
				RequiredApprovingReviewCount: 1,
			},
		}

		approvals := func(logins ...string) []*gogithub.PullRequestReview {
			reviews := make([]*gogithub.PullRequestReview, 0, len(logins))
			for _, login := range logins {
				reviews = append(reviews, &gogithub.PullRequestReview{
					User:  &gogithub.User{Login: utils.Ptr(login)},
					State: utils.Ptr(pkggithub.PullRequestReviewStateApproved),
				})
			}
			return reviews
		}

		When("a PR labelled Extra careful gets approved", func() {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{AutoApprove: true},
			}

			reviewEvent := &gogithub.PullRequestReviewEvent{
				Action: utils.Ptr(pkggithub.EventPullRequestReviewActionSubmitted),
				Repo:   &gogithub.Repository{Name: utils.Ptr(repoName)},
				Review: &gogithub.PullRequestReview{State: utils.Ptr(pkggithub.PullRequestReviewStateApproved)},
				PullRequest: &gogithub.PullRequest{
					Number: utils.Ptr(prNumber),
					Base:   &gogithub.PullRequestBranch{Ref: utils.Ptr("main")},
					Labels: []*gogithub.Label{readyForReview, extraCareful},
				},
			}

			BeforeEach(func() {
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), reviewEvent, "main").Return(protection, nil, nil)
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			})

			It("does not approve it with only the approvals the branch requires", func(ctx SpecContext) {
				mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return(approvals("alice"), nil, nil)

				Expect(svc.OnPullRequestReview(ctx, reviewEvent)).To(Succeed())
			})

			It("approves it with one more approval than the branch requires", func(ctx SpecContext) {
				mockGithub.EXPECT().ListReviews(gomock.Any(), reviewEvent, prNumber, gomock.Any()).Return(approvals("alice", "bob"), nil, nil)
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{
					{Name: github.LabelApproved},
					{Name: github.LabelReadyForReview},
					{Name: github.LabelChangesRequired},
				}, nil, nil).Times(3)
				mockGithub.EXPECT().AddPRLabels(gomock.Any(), reviewEvent, prNumber, []string{github.LabelApproved}).Return(nil, nil, nil)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelReadyForReview).Return(nil, nil)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), reviewEvent, prNumber, github.LabelChangesRequired).Return(nil, nil)

				Expect(svc.OnPullRequestReview(ctx, reviewEvent)).To(Succeed())
			})
		})

		When("the Extra careful label is added", func() {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{AutoReviewAssign: true, DefaultTeam: "my-team"},
			}

			labeledEvent := func(labels ...*gogithub.Label) *gogithub.PullRequestEvent {
				return &gogithub.PullRequestEvent{
					Action: utils.Ptr(pkggithub.EventPullRequestActionLabeled),
					Repo:   &gogithub.Repository{Name: utils.Ptr(repoName)},
					Sender: &gogithub.User{Login: utils.Ptr("mx-test")},
					Label:  extraCareful,
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Number: utils.Ptr(prNumber),
						User:   &gogithub.User{Login: utils.Ptr("dave")},
						Labels: labels,
					},
				}
			}

			BeforeEach(func() {
				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
			})

			It("requests the extra reviewer on a PR already ready for review", func(ctx SpecContext) {
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), gomock.Any(), gomock.Any()).Return(protection, nil, nil)
				mockGithub.EXPECT().ListReviews(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(nil, nil, nil)
				mockGithub.EXPECT().ListReviewers(gomock.Any(), gomock.Any(), prNumber, gomock.Any()).Return(&gogithub.Reviewers{
					Users: []*gogithub.User{{Login: utils.Ptr("alice")}},
				}, nil, nil)
				mockGithub.EXPECT().ListTeamMembers(gomock.Any(), gomock.Any(), "my-team", gomock.Any()).Return([]*gogithub.User{
					{Login: utils.Ptr("alice")}, {Login: utils.Ptr("bob")},
				}, nil, nil)
				mockGithub.EXPECT().ListOpenPRsWithReviewers(gomock.Any(), gomock.Any()).Return(nil, nil)
				mockGithub.EXPECT().RequestReviewers(gomock.Any(), gomock.Any(), prNumber, []string{"bob"}).Return(nil, nil, nil)

				Expect(svc.OnPullRequest(ctx, labeledEvent(readyForReview, extraCareful))).To(Succeed())
			})

			It("waits for the PR to be ready for review", func(ctx SpecContext) {
				// No mocks expected: reviewers are assigned once Ready for review is added
				Expect(svc.OnPullRequest(ctx, labeledEvent(extraCareful))).To(Succeed())
			})
		})

		When("the merge label is added to a PR labelled Extra careful", func() {
			cfgs := marvin.StaticRepoConfigProvider{
				repoName: &marvin.GitHubRepositoryConfiguration{AutoMerge: true},
			}
			mergeLabel := &gogithub.Label{Name: github.LabelMerge}

			It("cancels the merge without one more approval than the branch requires", func(ctx SpecContext) {
				prEvent := &gogithub.PullRequestEvent{
					Action: utils.Ptr(pkggithub.EventPullRequestActionLabeled),
					Repo:   &gogithub.Repository{Name: utils.Ptr(repoName)},
					Sender: &gogithub.User{Login: utils.Ptr("mx-test")},
					Label:  mergeLabel,
					PullRequest: &gogithub.PullRequest{
						State:  utils.Ptr("open"),
						Number: utils.Ptr(prNumber),
						Head:   &gogithub.PullRequestBranch{Ref: utils.Ptr("mybranch"), SHA: utils.Ptr("mybranch")},
						Base:   &gogithub.PullRequestBranch{Ref: utils.Ptr("main")},
						Labels: []*gogithub.Label{mergeLabel, extraCareful},
					},
				}

				mockGithub.EXPECT().ListCheckRunsForRef(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&gogithub.ListCheckRunsResults{
					CheckRuns: []*gogithub.CheckRun{{
						Name:       utils.Ptr(marvin.CheckName),
						Status:     utils.Ptr(pkggithub.CheckRunStatusCompleted),
						Conclusion: utils.Ptr(pkggithub.CheckRunConclusionSuccess),
					}},
				}, nil, nil)
				mockGithub.EXPECT().ListReviews(gomock.Any(), prEvent, prNumber, gomock.Any()).Return(approvals("alice"), nil, nil)
				mockGithub.EXPECT().GetBranchProtection(gomock.Any(), prEvent, "main").Return(protection, nil, nil)
				mockGithub.EXPECT().ListLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*gogithub.Label{mergeLabel}, nil, nil)
				mockGithub.EXPECT().RemovePRLabel(gomock.Any(), prEvent, prNumber, github.LabelMerge).Return(nil, nil)
				mockGithub.EXPECT().CreatePRComment(gomock.Any(), prEvent, prNumber, gomock.Any()).
					DoAndReturn(func(_ context.Context, _ pkggithub.RepoSenderGetter, _ int, comment *gogithub.IssueComment) (*gogithub.IssueComment, *gogithub.Response, error) {
						Expect(comment.GetBody()).To(ContainSubstring("Extra careful"))
						return nil, nil, nil
					})

				svc = marvin.NewService(githubService, mockJira, mockLinear, mockSlack, cfgs, testPRParserConfig)
				Expect(svc.OnPullRequest(ctx, prEvent)).To(Succeed())
			})
		})
	})
})
