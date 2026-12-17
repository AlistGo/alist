package gowebdav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQuotaDAVProperties(t *testing.T) {
	for _, tc := range []struct {
		used, free, status string
		valid              bool
	}{
		{"0", "4096", "200", true}, {"1024", "0", "200", true}, {"8", "0", "404", false}, {"8", "", "200", false}, {"-1", "7", "200", false}, {"1", "9223372036854775808", "200", false},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, ok := r.BasicAuth(); !ok {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(401)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if r.Method != "PROPFIND" || r.Header.Get("Depth") != "0" || strings.TrimSuffix(r.URL.Path, "/") != "/dav/test space" || !strings.Contains(string(b), "quota-used-bytes") || !strings.Contains(string(b), "quota-available-bytes") {
				t.Errorf("unexpected request %s %s %s", r.Method, r.URL, b)
			}
			w.WriteHeader(207)
			fmt.Fprintf(w, `<D:multistatus xmlns:D="DAV:"><D:response><D:propstat><D:prop><D:quota-used-bytes>%s</D:quota-used-bytes></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat><D:propstat><D:prop><D:quota-available-bytes>%s</D:quota-available-bytes></D:prop><D:status>HTTP/1.1 %s Status</D:status></D:propstat></D:response></D:multistatus>`, tc.used, tc.free, tc.status)
		}))
		c := NewClient(s.URL+"/dav", "test", "test")
		used, free, err := c.Quota(context.Background(), "/test space/")
		s.Close()
		if (err == nil) != tc.valid || (tc.valid && (fmt.Sprint(used) != tc.used || fmt.Sprint(free) != tc.free)) {
			t.Errorf("%v: %d %d %v", tc, used, free, err)
		}
	}
}
