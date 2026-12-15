package github

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/shurcooL/graphql"
)

// OpenPRReviewLoad holds, for one open pull request, its size and the logins of everyone who has
// either given it a verdict or is currently requested to review it.
type OpenPRReviewLoad struct {
	Number    int
	Additions int             // Lines added, across every file, generated and vendored ones included
	Files     []FileAdditions // Lines added per file, for the first 100 files only
	MoreFiles bool            // Files doesn't hold every file of the PR: ListPRFiles lists them all
	Reviewers map[string]struct{}
}

// FileAdditions is a file changed by a pull request, with the number of lines the pull request adds to it.
type FileAdditions struct {
	Path      string
	Additions int
}

// userLogin is embedded (not named) in query structs so the shurcooL/graphql decoder recognizes it
// as an inline fragment's field set rather than a regular named field: a struct field tagged
// `graphql:"... on X"` is deliberately unmatchable by name during decoding, its fields are matched
// instead. See shurcooL/graphql internal/jsonutil.hasGraphQLName.
type userLogin struct {
	Login graphql.String
}

type openPRsWithReviewersQuery struct {
	Repository struct {
		PullRequests struct {
			Nodes []struct {
				Number    graphql.Int
				Additions graphql.Int
				Files     *struct {
					Nodes []struct {
						Path      graphql.String
						Additions graphql.Int
					}
					PageInfo struct {
						HasNextPage graphql.Boolean
					}
				} `graphql:"files(first: 100)"`
				Reviews struct {
					Nodes []struct {
						Author struct {
							Login graphql.String
						}
					}
				} `graphql:"reviews(first: 100, states: [APPROVED, CHANGES_REQUESTED, DISMISSED])"`
				ReviewRequests struct {
					Nodes []struct {
						RequestedReviewer struct {
							userLogin `graphql:"... on User"`
						}
					}
				} `graphql:"reviewRequests(first: 100)"`
			}
		} `graphql:"pullRequests(states: OPEN, first: 100)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// ListOpenPRsWithReviewers returns, for every open PR of the repository, its size (lines added, in total
// and in each of its first 100 files) and the set of logins who have given it a verdict or are requested to
// review it.
// COMMENTED reviews are left out: any line comment creates one, including from the PR author replying in
// a review thread or from someone who isn't assigned.
func (h *client) ListOpenPRsWithReviewers(ctx context.Context, webhook RepoSenderGetter) ([]OpenPRReviewLoad, error) {
	var query openPRsWithReviewersQuery
	variables := map[string]any{
		"owner": graphql.String(webhook.GetRepo().GetOwner().GetLogin()),
		"name":  graphql.String(webhook.GetRepo().GetName()),
	}

	if err := h.graphql.Query(ctx, &query, variables); err != nil {
		return nil, fmt.Errorf("error performing graphQL query: %w", err)
	}

	nodes := query.Repository.PullRequests.Nodes
	prs := make([]OpenPRReviewLoad, 0, len(nodes))
	for _, node := range nodes {
		reviewers := make(map[string]struct{})
		for _, review := range node.Reviews.Nodes {
			if login := string(review.Author.Login); login != "" {
				reviewers[login] = struct{}{}
			}
		}
		for _, reviewRequest := range node.ReviewRequests.Nodes {
			if login := string(reviewRequest.RequestedReviewer.Login); login != "" {
				reviewers[login] = struct{}{}
			}
		}

		// files is nullable: without it, the PR's files are left to ListPRFiles rather than counted as none
		var files []FileAdditions
		moreFiles := true
		if node.Files != nil {
			for _, file := range node.Files.Nodes {
				files = append(files, FileAdditions{Path: string(file.Path), Additions: int(file.Additions)})
			}
			moreFiles = bool(node.Files.PageInfo.HasNextPage)
		}

		prs = append(prs, OpenPRReviewLoad{
			Number:    int(node.Number),
			Additions: int(node.Additions),
			Files:     files,
			MoreFiles: moreFiles,
			Reviewers: reviewers,
		})
	}

	return prs, nil
}

// StackLayer is one pull request of a stack, with the logins of everyone who has either given it a verdict
// or is currently requested to review it. Merged layers stay in their stack and keep their reviews.
type StackLayer struct {
	Number    int
	Position  int // 1-based, 1 being the bottom of the stack
	Reviewers []string
}

type stackLayersQuery struct {
	Repository struct {
		PullRequest struct {
			Stack *struct {
				Entries struct {
					Nodes []struct {
						Position    graphql.Int
						PullRequest struct {
							Number  graphql.Int
							Reviews struct {
								Nodes []struct {
									Author struct {
										Login graphql.String
									}
								}
							} `graphql:"reviews(first: 100, states: [APPROVED, CHANGES_REQUESTED, DISMISSED])"`
							ReviewRequests struct {
								Nodes []struct {
									RequestedReviewer struct {
										userLogin `graphql:"... on User"`
									}
								}
							} `graphql:"reviewRequests(first: 100)"`
						}
					}
				} `graphql:"entries(first: 100)"`
			}
		} `graphql:"pullRequest(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// ListStackLayers returns every layer of the stack the given PR belongs to, or nil when it isn't stacked.
// Each layer's reviewers are deduped and sorted. Only reviews with a verdict count: COMMENTED ones include
// authors replying in review threads, and DISMISSED keeps approvals dismissed by a later push, which is
// common once a stack gets rebased.
func (h *client) ListStackLayers(ctx context.Context, webhook RepoSenderGetter, prNumber int) ([]StackLayer, error) {
	var query stackLayersQuery
	variables := map[string]any{
		"owner":  graphql.String(webhook.GetRepo().GetOwner().GetLogin()),
		"name":   graphql.String(webhook.GetRepo().GetName()),
		"number": graphql.Int(prNumber), //nolint:gosec // PR numbers fit in an int32
	}

	if err := h.graphql.Query(ctx, &query, variables); err != nil {
		return nil, fmt.Errorf("error performing graphQL query: %w", err)
	}

	stack := query.Repository.PullRequest.Stack
	if stack == nil {
		return nil, nil
	}

	layers := make([]StackLayer, 0, len(stack.Entries.Nodes))
	for _, entry := range stack.Entries.Nodes {
		reviewers := make([]string, 0, len(entry.PullRequest.Reviews.Nodes)+len(entry.PullRequest.ReviewRequests.Nodes))
		for _, review := range entry.PullRequest.Reviews.Nodes {
			if login := string(review.Author.Login); login != "" {
				reviewers = append(reviewers, login)
			}
		}
		for _, reviewRequest := range entry.PullRequest.ReviewRequests.Nodes {
			if login := string(reviewRequest.RequestedReviewer.Login); login != "" {
				reviewers = append(reviewers, login)
			}
		}
		slices.Sort(reviewers)
		reviewers = slices.Compact(reviewers)

		layers = append(layers, StackLayer{
			Number:    int(entry.PullRequest.Number),
			Position:  int(entry.Position),
			Reviewers: reviewers,
		})
	}

	return layers, nil
}

type memberStatusesQuery struct {
	Organization struct {
		MemberStatuses struct {
			Nodes []struct {
				User                         userLogin
				IndicatesLimitedAvailability graphql.Boolean
				ExpiresAt                    *time.Time
			}
			PageInfo struct {
				HasNextPage graphql.Boolean
				EndCursor   graphql.String
			}
		} `graphql:"memberStatuses(first: 100, after: $cursor)"`
	} `graphql:"organization(login: $org)"`
}

// ListBusyMembers returns the logins of the members of the organization owning the repository whose GitHub
// status is set to Busy and hasn't expired. It's one query for the whole organization, unless more than 100
// of its members have a status set: GitHub only returns the statuses of the members who set one.
func (h *client) ListBusyMembers(ctx context.Context, webhook RepoSenderGetter) (map[string]struct{}, error) {
	variables := map[string]any{
		"org":    graphql.String(webhook.GetRepo().GetOwner().GetLogin()),
		"cursor": (*graphql.String)(nil),
	}

	now := time.Now()
	busy := make(map[string]struct{})
	for {
		var query memberStatusesQuery
		if err := h.graphql.Query(ctx, &query, variables); err != nil {
			return nil, fmt.Errorf("error performing graphQL query: %w", err)
		}

		statuses := query.Organization.MemberStatuses
		for _, status := range statuses.Nodes {
			login := string(status.User.Login)
			// GitHub clears expired statuses on its own schedule: don't trust one past its expiry
			expired := status.ExpiresAt != nil && !status.ExpiresAt.After(now)
			if login != "" && bool(status.IndicatesLimitedAvailability) && !expired {
				busy[login] = struct{}{}
			}
		}

		if !statuses.PageInfo.HasNextPage {
			return busy, nil
		}
		variables["cursor"] = graphql.NewString(statuses.PageInfo.EndCursor)
	}
}
