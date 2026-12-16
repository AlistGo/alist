package fs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
)

type quotaDriver struct {
	driver.Driver
	storage model.Storage
	fetch   func(context.Context) (model.StorageQuota, error)
}

func (d *quotaDriver) GetStorage() *model.Storage                               { return &d.storage }
func (d *quotaDriver) GetQuota(ctx context.Context) (model.StorageQuota, error) { return d.fetch(ctx) }

type noQuotaDriver struct{ driver.Driver }

func TestQuotaConcurrentCacheAndAccountChange(t *testing.T) {
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	d := &quotaDriver{storage: model.Storage{ID: 1}, fetch: func(context.Context) (model.StorageQuota, error) {
		if calls.Add(1) == 1 {
			close(start)
			<-release
		}
		return model.StorageQuota{Total: 2048, Used: 512}, nil
	}}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q, err := storageQuota(context.Background(), d)
			if err != nil || q.Total != 2048 {
				t.Errorf("quota=%v err=%v", q, err)
			}
		}()
	}
	<-start
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := storageQuota(ctx, d); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled waiter=%v", err)
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("provider requests=%d", calls.Load())
	}
	quotaCache.Lock()
	quotaCache.entries[d.GetStorage()].until = time.Time{}
	quotaCache.Unlock()
	if _, err := storageQuota(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("expired quota was reused")
	}
	d.storage.Modified = time.Now()
	d.fetch = func(context.Context) (model.StorageQuota, error) { return model.StorageQuota{Total: 8192}, nil }
	if q, err := storageQuota(context.Background(), d); err != nil || q.Total != 8192 {
		t.Fatal("edited account reused old capacity", q, err)
	}
	other := &quotaDriver{storage: model.Storage{ID: 1}, fetch: func(context.Context) (model.StorageQuota, error) { return model.StorageQuota{Total: 4096}, nil }}
	q, err := storageQuota(context.Background(), other)
	if err != nil || q.Total != 4096 {
		t.Fatal("new account reused old capacity", q, err)
	}
}

func TestQuotaUnavailableAndInvalidNeverFabricateCapacity(t *testing.T) {
	if _, err := storageQuota(context.Background(), &noQuotaDriver{}); !errors.Is(err, errs.NotSupport) {
		t.Fatalf("unsupported=%v", err)
	}
	for _, tc := range []struct {
		q   model.StorageQuota
		err error
	}{{model.StorageQuota{}, errors.New("offline")}, {model.StorageQuota{Total: -1}, nil}} {
		d := &quotaDriver{fetch: func(context.Context) (model.StorageQuota, error) { return tc.q, tc.err }}
		if _, err := storageQuota(context.Background(), d); err == nil {
			t.Fatal("invalid or unavailable capacity accepted")
		}
	}
}

type quotaProxy struct {
	driver.Driver
	storage model.Storage
	source  string
}

func (d *quotaProxy) GetStorage() *model.Storage { return &d.storage }
func (d *quotaProxy) QuotaSource() string        { return d.source }
func TestQuotaSourceResolution(t *testing.T) {
	var calls int
	disk := &quotaDriver{fetch: func(context.Context) (model.StorageQuota, error) {
		calls++
		return model.StorageQuota{Total: 100, Used: 5}, nil
	}}
	paths := map[string]driver.Driver{"/disk": disk, "/alias": &quotaProxy{source: "/disk"}, "/crypt": &quotaProxy{source: "/alias"}, "/multi": &quotaProxy{}, "/a": &quotaProxy{source: "/b"}, "/b": &quotaProxy{source: "/a"}}
	lookup := func(path string) driver.Driver { return paths[path] }
	for _, p := range []string{"/crypt", "/disk", "/alias"} {
		q, err := resolveQuota(context.Background(), p, lookup)
		if err != nil || q.Available() != 95 {
			t.Fatal(p, q, err)
		}
	}
	disk.storage.Disabled = true
	for _, p := range []string{"/", "/a", "/multi", "/crypt"} {
		if _, err := resolveQuota(context.Background(), p, lookup); !errors.Is(err, errs.NotSupport) {
			t.Fatal(p, err)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
func TestQuotaCallerCancellationDoesNotCancelOtherWaiters(t *testing.T) {
	start, release := make(chan struct{}), make(chan struct{})
	d := &quotaDriver{fetch: func(ctx context.Context) (model.StorageQuota, error) {
		close(start)
		<-release
		return model.StorageQuota{Total: 99}, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := storageQuota(ctx, d); done <- err }()
	<-start
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("SDK blocked canceled caller")
	}
	close(release)
	q, err := storageQuota(context.Background(), d)
	if err != nil || q.Total != 99 {
		t.Fatal(q, err)
	}
}
