package guangyapan

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestLinkDownloadEndpoints(t *testing.T) {
	const (
		current = "/userres/v1/get_res_download_url"
		legacy  = "/nd.bizuserres.s/v1/get_res_download_url"
	)
	for _, tt := range []struct {
		name        string
		status      int
		currentBody string
		legacyBody  string
		wantURL     string
		wantErrors  []string
	}{
		{
			name:        "prefer signed URL without fallback",
			currentBody: `{"data":{"signedURL":" https://example.com/signed ","downloadUrl":"https://example.com/other"}}`,
			wantURL:     "https://example.com/signed",
		},
		{
			name:        "use downloadUrl before trying legacy",
			currentBody: `{"data":{"signedURL":" ","downloadUrl":" https://example.com/new "}}`,
			wantURL:     "https://example.com/new",
		},
		{
			name:       "HTTP failure",
			status:     http.StatusNotFound,
			legacyBody: `{"data":{"signedURL":"https://example.com/legacy"}}`,
			wantURL:    "https://example.com/legacy",
		},
		{
			name:        "empty URLs",
			currentBody: `{"data":{"signedURL":" ","downloadUrl":" "}}`,
			legacyBody:  `{"data":{"downloadUrl":" https://example.com/legacy "}}`,
			wantURL:     "https://example.com/legacy",
		},
		{
			name:        "discard partially decoded response",
			currentBody: `{"data":{"signedURL":"https://example.com/bad"},"code":"invalid"}`,
			legacyBody:  `{"data":{"downloadUrl":"https://example.com/legacy"}}`,
			wantURL:     "https://example.com/legacy",
		},
		{
			name:        "report both failures",
			currentBody: `{"code":101,"msg":" unavailable "}`,
			legacyBody:  `{"code":102,"msg":" missing "}`,
			wantErrors:  []string{current, "code=101 msg=unavailable", legacy, "code=102 msg=missing"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					FileID string `json:"fileId"`
				}
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test" {
					t.Error("expected authenticated POST")
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.FileID != "file-1" {
					t.Errorf("fileId = %q, err = %v", body.FileID, err)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case current:
					if tt.status != 0 {
						w.WriteHeader(tt.status)
					}
					io.WriteString(w, tt.currentBody)
				case legacy:
					io.WriteString(w, tt.legacyBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			var paths []string
			d := &GuangYaPan{
				Addition:  Addition{AccessToken: "test"},
				apiClient: resty.New().SetBaseURL(server.URL),
			}
			d.apiClient.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
				paths = append(paths, r.URL)
				return nil
			})
			link, err := d.Link(t.Context(), &model.Object{ID: "file-1"}, model.LinkArgs{})

			wantPaths := []string{current}
			if tt.legacyBody != "" {
				wantPaths = append(wantPaths, legacy)
			}
			if !slices.Equal(paths, wantPaths) {
				t.Errorf("paths = %v, want %v", paths, wantPaths)
			}
			if len(tt.wantErrors) > 0 {
				if err == nil || link != nil {
					t.Fatalf("expected error only, got link=%v err=%v", link, err)
				}
				for _, part := range tt.wantErrors {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("error %q missing %q", err, part)
					}
				}
			} else if err != nil || link == nil || link.URL != tt.wantURL {
				t.Fatalf("got link=%v err=%v, want %q", link, err, tt.wantURL)
			}
		})
	}
}

func TestLinkCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := &GuangYaPan{Addition: Addition{AccessToken: "test"}, apiClient: resty.New()}
	d.apiClient.OnBeforeRequest(func(_ *resty.Client, _ *resty.Request) error {
		cancel()
		return ctx.Err()
	})
	_, err := d.Link(ctx, &model.Object{ID: "file-1"}, model.LinkArgs{})
	if err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
