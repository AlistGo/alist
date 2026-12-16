package quark

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alist-org/alist/v3/internal/op"
)

func TestQuotaMember(t *testing.T) {
	const member = `{"status":200,"code":0,"data":{"total_capacity":100,"use_capacity":"25"}}`
	for _, tc := range []struct {
		name, pr, body string
		valid          bool
	}{
		{"Quark", "ucpro", member, true},
		{"UC", "UCBrowser", member, true},
		{"Quark", "ucpro", `{"data":{"total_capacity":100}}`, false},
		{"UC", "UCBrowser", `{"code":404,"data":{"total_capacity":100,"use_capacity":5}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/1/clouddrive/member" || r.URL.Query().Get("pr") != tc.pr || r.Header.Get("Cookie") != "quota=test" {
					t.Error("wrong member request")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			factory, err := op.GetDriver(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			d := factory().(*QuarkOrUC)
			d.conf.api = srv.URL + "/1/clouddrive"
			d.Cookie = "quota=test"
			q, err := d.GetQuota(context.Background())
			if (err == nil) != tc.valid || (tc.valid && (q.Total != 100 || q.Used != 25)) {
				t.Fatal(q, err)
			}
		})
	}
}
