//go:build unix

package nodesync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/flock"
)

const lockRetry = 10 * time.Millisecond

// acquireLock takes an exclusive flock on path, creating the file when
// missing, and retries until ctx ends. The returned function releases it.
func acquireLock(ctx context.Context, path string) (func() error, error) {
	return takeLock(ctx, path, (*flock.Flock).TryLockContext)
}

// acquireSharedLock is acquireLock for a shared flock, which coexists with
// other shared ones and excludes an exclusive one.
func acquireSharedLock(ctx context.Context, path string) (func() error, error) {
	return takeLock(ctx, path, (*flock.Flock).TryRLockContext)
}

func takeLock(ctx context.Context, path string, try func(*flock.Flock, context.Context, time.Duration) (bool, error)) (func() error, error) {
	lock := flock.New(path, flock.SetPermissions(0o600))
	locked, err := try(lock, ctx, lockRetry)
	if err == nil && !locked {
		err = errors.New("not acquired")
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), lock.Close())
	}
	return lock.Close, nil
}
