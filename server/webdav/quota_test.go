package webdav

import (
	"context"
	"encoding/xml"
	"errors"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
)

func TestQuotaPropertiesUseResolvedPathAndOnlyExplicitRequests(t *testing.T) {
	ctx := context.WithValue(context.Background(), quotaPathKey{}, "/tenant/cloud")
	ctx = context.WithValue(ctx, "user", &model.User{Role: model.Roles{model.ADMIN}})
	dir := &model.Object{IsFolder: true}
	calls := 0
	lookup := func(_ context.Context, path string) (model.StorageQuota, error) {
		calls++
		if path != "/tenant/cloud" {
			t.Errorf("path=%s", path)
		}
		return model.StorageQuota{Total: 2048, Used: 512}, nil
	}
	q := quotaProperties(ctx, dir, []xml.Name{quotaUsedName, quotaAvailableName}, lookup)
	if q[quotaUsedName] != "512" || q[quotaAvailableName] != "1536" || calls != 1 {
		t.Fatalf("properties=%v calls=%d", q, calls)
	}
	if len(quotaProperties(ctx, dir, []xml.Name{{Space: "DAV:", Local: "displayname"}}, lookup)) != 0 {
		t.Fatal("unexpected quota")
	}
	if len(quotaProperties(ctx, &model.Object{}, []xml.Name{quotaUsedName}, lookup)) != 0 {
		t.Fatal("file got account quota")
	}
	if len(quotaProperties(context.Background(), dir, []xml.Name{quotaUsedName}, lookup)) != 0 {
		t.Fatal("missing scope got quota")
	}
	traverseOnly := context.WithValue(ctx, "user", &model.User{})
	if len(quotaProperties(traverseOnly, dir, []xml.Name{quotaUsedName}, lookup)) != 0 {
		t.Fatal("traversal exposed a parent quota")
	}
	if calls != 1 {
		t.Fatal("unrequested quota queried the provider")
	}
	failed := func(context.Context, string) (model.StorageQuota, error) {
		return model.StorageQuota{}, errors.New("unavailable")
	}
	if len(quotaProperties(ctx, dir, []xml.Name{quotaUsedName}, failed)) != 0 {
		t.Fatal("unavailable quota became zero capacity")
	}
	names, err := propnames(ctx, NewMemLS(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name == quotaUsedName || name == quotaAvailableName {
			t.Fatal("allprop would query quota")
		}
	}
}
