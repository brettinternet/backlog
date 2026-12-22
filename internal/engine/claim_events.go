package engine

import (
	"context"
	"crypto/rand"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

type claimEventsKey struct{}

func WithClaimEvents(ctx context.Context, cfg project.Config) context.Context {
	return context.WithValue(ctx, claimEventsKey{}, cfg)
}
func recordClaimEvent(ctx context.Context, item model.Item, kind string, result *model.ClaimResult) {
	claimID := ""
	if result.Claim != nil {
		claimID = result.Claim.ID
	}
	recordClaimEventWithID(ctx, item, kind, claimID, result)
}

func recordClaimEventWithID(ctx context.Context, item model.Item, kind, claimID string, result *model.ClaimResult) {
	recordClaimEventWithChanges(ctx, item, kind, claimID, nil, result)
}

func recordClaimEventWithChanges(ctx context.Context, item model.Item, kind, claimID string, changes map[string]hooks.Change, result *model.ClaimResult) {
	cfg, ok := ctx.Value(claimEventsKey{}).(project.Config)
	if !ok || cfg.Paths.StateDir == "" {
		return
	}
	origin := "cli"
	if e, ok := ctx.Value(eventContextKey{}).(eventContext); ok {
		origin = e.Origin
	}
	versions := []string{rand.Text()}
	if claimID != "" {
		versions = []string{claimID}
	}
	e := makeEvent(ctx, cfg, item, kind, origin, versions)
	if len(changes) > 0 {
		e.Changes = changes
	}
	err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(ctx, func(tx *hooks.Transaction) error { _, err := tx.Append(e); return err })
	if err != nil {
		result.EventError = err.Error()
	}
}
