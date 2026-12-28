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
	lock := flock.New(path, flock.SetPermissions(0o600))
	locked, err := lock.TryLockContext(ctx, lockRetry)
	if err == nil && !locked {
		err = errors.New("not acquired")
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), lock.Close())
	}
	return lock.Close, nil
}
