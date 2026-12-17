package baidu_netdisk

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

func TestBaiduQuotaRequestAndMissingFields(t *testing.T) {
	original := base.RestyClient
	t.Cleanup(func() { base.RestyClient = original })
	for _, body := range []string{`{"errno":0,"total":2199023255552,"used":549755813888}`, `{"errno":0,"used":0}`, `{"errno":0,"total":null,"used":0}`} {
		base.RestyClient = resty.New().SetTransport(quotaTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Host != "pan.baidu.com" || r.URL.Path != "/api/quota" || r.URL.Query().Get("access_token") != "test-token" {
				t.Errorf("unexpected quota request")
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}))
		d := &BaiduNetdisk{}
		d.AccessToken = "test-token"
		q, err := d.GetQuota(context.Background())
		if strings.Contains(body, "2199023255552") {
			if err != nil || q.Total != 2199023255552 || q.Available() != 1649267441664 {
				t.Fatal(q, err)
			}
		} else if err == nil {
			t.Fatal("missing quota accepted")
		}
	}
}
