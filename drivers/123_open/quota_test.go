package _123Open

import (
	"context"
	"net/http"
	"testing"
)

func TestQuotaOnlyReportsUnambiguousAccountTotals(t *testing.T) {
	for _, tc := range []struct {
		permanent, temp, used int64
		valid                 bool
	}{{2048, 0, 512, true}, {2048, 1024, 512, true}, {0, 0, 0, false}, {-1, 0, 0, false}, {2048, 0, -1, false}} {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/user/info", func(w http.ResponseWriter, r *http.Request) {
			writeData(w, map[string]any{"spacePermanent": tc.permanent, "spaceTemp": tc.temp, "spaceUsed": tc.used})
		})
		d, _ := newTestDriver(t, mux)
		q, err := d.GetQuota(context.Background())
		if tc.valid {
			if err != nil || q.Total != tc.permanent+tc.temp || q.Available() != tc.permanent+tc.temp-tc.used {
				t.Fatal(q, err)
			}
		} else if err == nil {
			t.Fatal("invalid capacity accepted")
		}
	}
}
