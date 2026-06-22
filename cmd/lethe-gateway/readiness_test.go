package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/mapping"
)

// TestNewStoreReadiness_BoltAlwaysReady proves the bolt backend's readiness
// checker has no pool to ping and reports ready while the store is open — no
// Docker / DB required.
func TestNewStoreReadiness_BoltAlwaysReady(t *testing.T) {
	store, err := mapping.Open(filepath.Join(t.TempDir(), "mapping.db"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	chk := newStoreReadiness(store)
	require.NotNil(t, chk)
	assert.NoError(t, chk.Ready(context.Background()), "bolt store readiness is ready while open")
}

// TestStoreReadiness_NilPingPool covers the storeReadiness.Ready nil-pingPool
// branch directly.
func TestStoreReadiness_NilPingPool(t *testing.T) {
	assert.NoError(t, storeReadiness{pingPool: nil}.Ready(context.Background()))
}

// TestStoreReadiness_PingPropagates proves a pinging checker surfaces the pool
// error (the postgres-degraded → 503 signal at the gateway).
func TestStoreReadiness_PingPropagates(t *testing.T) {
	sentinel := assertErr("pool down")
	chk := storeReadiness{pingPool: func(context.Context) error { return sentinel }}
	assert.ErrorIs(t, chk.Ready(context.Background()), sentinel)
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
