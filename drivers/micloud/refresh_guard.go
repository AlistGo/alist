package micloud

import (
	"context"
	"errors"
	"sync"
)

// refreshGuard serializes storage edits against background token rotation.
type refreshGuard struct {
	mu sync.RWMutex
}

type storageEditKey struct{}

// BeginStorageEdit returns the context to use for reinitializing the driver.
// The new configuration may itself need a token exchange before the edit ends.
func (g *refreshGuard) BeginStorageEdit(ctx context.Context) (context.Context, func()) {
	g.mu.Lock()
	return context.WithValue(ctx, storageEditKey{}, g), g.mu.Unlock
}

func (g *refreshGuard) beginRefresh(ctx context.Context) (func(), error) {
	if ctx.Value(storageEditKey{}) == g {
		return func() {}, nil
	}
	// Drop may be waiting for this operation to finish. Never block a running
	// request behind the editor while it holds a driver's lifecycle lock.
	if !g.mu.TryRLock() {
		return nil, errors.New("storage credentials are being updated, retry this request")
	}
	return g.mu.RUnlock, nil
}
