package aliyundrive_open

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/go-resty/resty/v2"
)

type quotaTransport func(*http.Request) (*http.Response, error)

func (f quotaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAliQuotaRequestAndMissingFields(t *testing.T) {
	original := base.RestyClient
	t.Cleanup(func() { base.RestyClient = original })
	d := &AliyundriveOpen{limiter: getLimiterForUser("quota-test")}
	d.AccessToken = "test-token"
	defer d.Drop(context.Background())
	for _, body := range []string{`{"personal_space_info":{"total_size":2199023255552,"used_size":549755813888}}`, `{"personal_space_info":{"total_size":2199023255552}}`, `{}`} {
		base.RestyClient = resty.New().SetTransport(quotaTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "POST" || r.URL.Path != "/adrive/v1.0/user/getSpaceInfo" || r.Header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("unexpected quota request")
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}))
		q, err := d.GetQuota(context.Background())
		if strings.Contains(body, "used_size") {
			if err != nil || q.Total != 2199023255552 || q.Available() != 1649267441664 {
				t.Fatal(q, err)
			}
		} else if err == nil {
			t.Fatal("missing quota accepted")
		}
	}
}
