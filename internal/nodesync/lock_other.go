//go:build !unix

package nodesync

import (
	"context"
	"errors"
)

func acquireLock(context.Context, string) (func() error, error) {
	return nil, errors.New("nodesync: locking mirrors is unsupported on this platform")
}
