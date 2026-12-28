//go:build unix

package nodesync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAcquireLockWaitsForHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	release, err := acquireLock(t.Context(), path)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = acquireLock(ctx, path)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond)

	require.NoError(t, release())
	again, err := acquireLock(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, again())
}
