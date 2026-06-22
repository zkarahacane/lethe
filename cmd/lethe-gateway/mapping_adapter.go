// mapping_adapter.go assembles the concrete api.MappingService (Phase 17, Plan
// 02) over the two real backends the management API needs:
//
//   - mapcfg.MapcfgRepo — per-repo / org-default config + stats persistence
//     (GetConfig / UpsertConfig / GetStats), satisfied directly.
//   - the per-tenant engine.Store view (mapping.PostgresStore.ForTenant) — the
//     bijection list/reveal accessors (ListEntries / RevealEntry). The bijection
//     has NO repo dimension (the per-tenant store view is shared across a tenant's
//     repos, D-06), so repoID is accepted for scoping symmetry/audit but the
//     entries are tenant-wide.
//
// This is the consumer-side adapter Plan 03 documented as the missing seam: the
// internal/api MappingService interface is defined there and builds standalone;
// this file (in cmd, which already imports api + mapcfg + mapping) supplies the
// concrete implementation and injects it into api.Deps.MappingConfig.
//
// SECURITY: ListEntries returns full bijection entries (the handler masks the
// original by type before serializing); RevealEntry is the ONLY method that
// surfaces an original, and its single API caller is admin-only + audit-logged.
// Neither path can delete a mapping — the bijection stays append-only.
package main

import (
	"context"
	"fmt"

	"github.com/zkarahacane/lethe/internal/mapcfg"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/types"
)

// mappingServiceAdapter satisfies api.MappingService over a *mapcfg.MapcfgRepo
// (config/stats) and a *mapping.PostgresStore (the bijection list/reveal via the
// per-tenant store view). It holds no mutable state and is safe for concurrent
// use (both backends are pool-backed and concurrency-safe).
type mappingServiceAdapter struct {
	cfg     *mapcfg.MapcfgRepo
	pgStore *mapping.PostgresStore
}

// newMappingServiceAdapter wires the adapter. Both backends are required.
func newMappingServiceAdapter(cfg *mapcfg.MapcfgRepo, pgStore *mapping.PostgresStore) *mappingServiceAdapter {
	return &mappingServiceAdapter{cfg: cfg, pgStore: pgStore}
}

// GetConfig delegates to the mapcfg repo (repoID nil → org-default row).
func (a *mappingServiceAdapter) GetConfig(ctx context.Context, tenantID string, repoID *string) (*mapcfg.Config, bool, error) {
	return a.cfg.GetConfig(ctx, tenantID, repoID)
}

// UpsertConfig delegates to the mapcfg repo (repoID nil → org-default row).
func (a *mappingServiceAdapter) UpsertConfig(ctx context.Context, tenantID string, repoID *string, cfg mapcfg.Config) error {
	return a.cfg.UpsertConfig(ctx, tenantID, repoID, cfg)
}

// GetStats delegates to the mapcfg repo (the per-repo substitution stats written
// by the production counting wrapper on each git op).
func (a *mappingServiceAdapter) GetStats(ctx context.Context, tenantID, repoID string) (*mapcfg.Stats, bool, error) {
	return a.cfg.GetStats(ctx, tenantID, repoID)
}

// ListEntries returns the per-tenant bijection entries the MASKED list renders.
// It reads through the per-tenant store view's List(); the handler copies only
// fake+category (never original). repoID is accepted for symmetry but the
// bijection is tenant-wide (no repo dimension, D-06). A nil store view (empty
// tenant id) fails closed.
func (a *mappingServiceAdapter) ListEntries(ctx context.Context, tenantID, repoID string) ([]types.Entry, error) {
	view := a.pgStore.ForTenant(tenantID)
	if view == nil {
		return nil, fmt.Errorf("gateway: mapping list: empty tenant id")
	}
	entries, err := view.List()
	if err != nil {
		return nil, fmt.Errorf("gateway: mapping list: %w", err)
	}
	return entries, nil
}

// RevealEntry resolves ONE fake back to its original via the per-tenant store
// view's GetReverse (the admin-only, audit-logged reveal). found=false when the
// fake is unknown. This is the ONLY method that surfaces a real original.
func (a *mappingServiceAdapter) RevealEntry(ctx context.Context, tenantID, repoID, fake string) (original string, found bool, err error) {
	view := a.pgStore.ForTenant(tenantID)
	if view == nil {
		return "", false, fmt.Errorf("gateway: mapping reveal: empty tenant id")
	}
	original, found, err = view.GetReverse(fake)
	if err != nil {
		return "", false, fmt.Errorf("gateway: mapping reveal: %w", err)
	}
	return original, found, nil
}
