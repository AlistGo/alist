package fs

import (
	"context"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
)

type quotaEntry struct {
	modified time.Time
	value    model.StorageQuota
	err      error
	until    time.Time
	ready    chan struct{}
}

// Reloads may replace a driver, while account edits may reuse the same instance.
var quotaCache = struct {
	sync.Mutex
	entries map[*model.Storage]*quotaEntry
}{entries: make(map[*model.Storage]*quotaEntry)}

func Quota(ctx context.Context, path string) (model.StorageQuota, error) {
	return resolveQuota(ctx, path, op.GetSingleStorage)
}

func resolveQuota(ctx context.Context, path string, lookup func(string) driver.Driver) (model.StorageQuota, error) {
	seen := make(map[*model.Storage]bool)
	for path != "" {
		if err := ctx.Err(); err != nil {
			return model.StorageQuota{}, err
		}
		d := lookup(path)
		if d == nil {
			break
		}
		key := d.GetStorage()
		if key == nil || key.Disabled || seen[key] || (key.Status != "" && key.Status != op.WORK) {
			break
		}
		src, ok := d.(driver.QuotaSource)
		if !ok {
			return storageQuota(ctx, d)
		}
		seen[key] = true
		path = src.QuotaSource()
	}
	return model.StorageQuota{}, errs.NotSupport
}

const quotaTimeout = 10 * time.Second

func storageQuota(ctx context.Context, d driver.Driver) (model.StorageQuota, error) {
	getter, ok := d.(driver.Quota)
	if !ok {
		return model.StorageQuota{}, errs.NotSupport
	}
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	key := d.GetStorage()
	quotaCache.Lock()
	now := time.Now()
	for k, e := range quotaCache.entries {
		if e.ready == nil && !now.Before(e.until) {
			delete(quotaCache.entries, k)
		}
	}
	e := quotaCache.entries[key]
	if e == nil || !e.modified.Equal(key.Modified) {
		e = &quotaEntry{modified: key.Modified, ready: make(chan struct{})}
		quotaCache.entries[key] = e
		// A canceled PROPFIND must not poison the shared result for other clients.
		go e.load(context.WithoutCancel(ctx), getter)
	}
	ready := e.ready
	quotaCache.Unlock()
	if ready != nil {
		// Some storage SDKs ignore cancellation. Keep at most one in-flight query
		// per storage, but never make a WebDAV client wait indefinitely for it.
		wait, cancel := context.WithTimeout(ctx, quotaTimeout)
		defer cancel()
		select {
		case <-wait.Done():
			return model.StorageQuota{}, wait.Err()
		case <-ready:
		}
	}
	return e.value, e.err
}

func (e *quotaEntry) load(ctx context.Context, getter driver.Quota) {
	ctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	var q model.StorageQuota
	var err error
	defer func() {
		if recover() != nil {
			q, err = model.StorageQuota{}, errs.NotSupport
		}
		ttl := time.Minute
		if err != nil {
			ttl = 10 * time.Second
		}
		quotaCache.Lock()
		e.value, e.err, e.until = q, err, time.Now().Add(ttl)
		close(e.ready)
		e.ready = nil
		quotaCache.Unlock()
	}()
	q, err = getter.GetQuota(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = q.Validate()
	}
}
