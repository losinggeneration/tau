//go:build !unix

package nodesync

import (
	"context"
	"errors"
)

var errLockUnsupported = errors.New("nodesync: locking mirrors is unsupported on this platform")

func acquireLock(context.Context, string) (func() error, error) {
	return nil, errLockUnsupported
}

func acquireSharedLock(context.Context, string) (func() error, error) {
	return nil, errLockUnsupported
}
