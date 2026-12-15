package github

import (
	"context"

	"github.com/Flashgap/marvin/internal/middlewares"
	"github.com/Flashgap/marvin/pkg/github"
)

// busyMembers returns the members of the organization owning the repository whose GitHub status is set to
// Busy. Reading statuses is best effort: failing to read them must never block assignment, so it returns
// nil, skipping nobody.
func (s *service) busyMembers(ctx context.Context, webhook github.RepoSenderGetter) map[string]struct{} {
	log := middlewares.LoggerFromGHContext(ctx, "github.busyMembers")

	busy, err := s.ListBusyMembers(ctx, webhook)
	if err != nil {
		log.Warnf("cannot read the statuses of the members of %s, skipping nobody: %v", webhook.GetRepo().GetOwner().GetLogin(), err)
		return nil
	}

	return busy
}
