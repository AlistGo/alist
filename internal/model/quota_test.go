package model

import "testing"

func TestStorageQuota(t *testing.T) {
	for _, tc := range []struct{ total, used, free int64 }{{2048, 512, 1536}, {0, 0, 0}, {100, 120, 0}} {
		q := StorageQuota{Total: tc.total, Used: tc.used}
		if q.Validate() != nil || q.Available() != tc.free {
			t.Fatalf("quota %#v free=%d", q, q.Available())
		}
	}
	if (StorageQuota{Total: -1}).Validate() == nil || (StorageQuota{Used: -1}).Validate() == nil {
		t.Fatal("negative quota accepted")
	}
}
