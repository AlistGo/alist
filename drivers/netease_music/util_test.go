package netease_music

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSongLink(t *testing.T) {
	previous := base.RestyClient
	t.Cleanup(func() { base.RestyClient = previous })
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"playable", 200, `{"code":200,"data":[{"url":"https://example.com/song.flac"}]}`, ""},
		{"gateway error", 502, "<html>Bad Gateway</html>", "HTTP 502"},
		{"html", 200, " <html>Forbidden</html>", "HTML"},
		{"api error", 200, `{"code":301,"data":[]}`, "301"},
		{"missing song", 200, `{"code":200,"data":[]}`, "object not found"},
		{"unavailable", 200, `{"code":200,"data":[{"url":null}]}`, "object not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base.RestyClient = resty.New().SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.String() != "https://music.163.com/weapi/song/enhance/player/url/v1" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL)
				}
				if req.FormValue("params") == "" || req.FormValue("encSecKey") == "" {
					t.Error("missing weapi form fields")
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    req,
				}, nil
			}))
			d := &NeteaseMusic{}
			link, err := d.Link(context.Background(), &model.Object{ID: "123"}, model.LinkArgs{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || link != nil {
					t.Fatalf("expected error containing %q, got link %v, error %v", tc.wantErr, link, err)
				}
				return
			}
			if err != nil || link == nil || link.URL != "https://example.com/song.flac" {
				t.Fatalf("got link %v, error %v", link, err)
			}
		})
	}
}
