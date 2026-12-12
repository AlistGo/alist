package alist_v3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestAListV3LinkPreservesUserAgent(t *testing.T) {
	var upstreamUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamUA = r.UserAgent()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"message":"success","data":{"raw_url":"https://cdn.example/file.txt"}}`))
	}))
	defer srv.Close()

	oldClient := base.RestyClient
	base.RestyClient = resty.New()
	defer func() { base.RestyClient = oldClient }()

	d := &AListV3{Addition: Addition{Address: srv.URL, PassUAToUpsteam: true}}
	link, err := d.Link(context.Background(), &model.Object{Path: "/file.txt"}, model.LinkArgs{Header: http.Header{}})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if got := link.Header.Get("User-Agent"); got != base.UserAgent || got != upstreamUA {
		t.Fatalf("link User-Agent = %q, upstream = %q, want %q", got, upstreamUA, base.UserAgent)
	}
}
