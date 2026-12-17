package _189_tv_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
)

func TestQuotaTVAccount(t *testing.T) {
	for _, tc := range []struct {
		mode, body  string
		total, used int64
	}{
		{"personal", `{"res_code":0,"cloudCapacityInfo":{"totalSize":"100","usedSize":0},"familyCapacityInfo":{"totalSize":500,"usedSize":20}}`, 100, 0},
		{"family", `{"res_code":0,"cloudCapacityInfo":{"totalSize":"100","usedSize":0},"familyCapacityInfo":{"totalSize":500,"usedSize":20}}`, 500, 20},
		{"family", `<response><familyCapacityInfo><totalSize>400</totalSize><usedSize>71</usedSize></familyCapacityInfo></response>`, 400, 71},
		{"family", `{"cloudCapacityInfo":{"totalSize":100,"usedSize":1}}`, 0, 0},
		{"personal", `{"res_code":"accessDenied"}`, 0, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			setup(t)
			_, d, err := create(t, fmt.Sprintf(`{"access_token":"tv-token","type":%q}`, tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			base.RestyClient.SetTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != "/portal/getUserSizeInfo.action" || !strings.HasPrefix(r.Header.Get("SessionKey"), "session-") {
					t.Errorf("invalid account capacity request")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Request: r, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}))
			q, err := d.(driver.Quota).GetQuota(context.Background())
			if (err == nil) != (tc.total > 0) || q.Total != tc.total || q.Used != tc.used {
				t.Errorf("got %+v, %v", q, err)
			}
		})
	}
}
