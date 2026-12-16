package cloud189

import (
	"encoding/json"
	"testing"
)

func TestQuotaPersonalAndFamilyAreSeparate(t *testing.T) {
	var r CapacityResponse
	if err := json.Unmarshal([]byte(`{"cloudCapacityInfo":{"totalSize":200,"usedSize":50},"familyCapacityInfo":{"totalSize":"300","usedSize":"75"}}`), &r); err != nil {
		t.Fatal(err)
	}
	for family, want := range map[bool]int64{true: 300, false: 200} {
		q, err := r.Quota(family)
		if err != nil || q.Total != want || q.Used != want/4 {
			t.Fatal(family, q, err)
		}
	}
	r.Family.Total = ""
	if _, err := r.Quota(true); err == nil {
		t.Fatal("family must not fall back to personal capacity")
	}
}
