package meilisearch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/meilisearch/meilisearch-go"
)

func TestDelRemovesTheEntryItself(t *testing.T) {
	docs := []map[string]any{
		{"id": "top", "parent": "/", "name": "local", "is_dir": true, "size": 0},
		{"id": "nested", "parent": "/local", "name": "docs", "is_dir": true, "size": 0},
		{"id": "file", "parent": "/local/docs", "name": "a.txt", "is_dir": false, "size": 1},
	}
	cases := []struct {
		path string
		want string // id of the document deleted on its own
	}{
		{"/local", "top"},
		{"/local/docs", "nested"},
		{"/local/docs/a.txt", "file"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			var deleted []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/documents/fetch"):
					var q struct {
						Filter string `json:"filter"`
					}
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
						t.Error(err)
					}
					found := []map[string]any{}
					for _, d := range docs {
						if q.Filter == fmt.Sprintf("parent = '%s'", d["parent"]) {
							found = append(found, d)
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"results": found})
				case strings.HasPrefix(r.URL.Path, "/tasks/"):
					fmt.Fprint(w, `{"status":"succeeded"}`)
				default:
					if r.Method == http.MethodDelete {
						deleted = append(deleted, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
					}
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"taskUid":1}`)
				}
			}))
			defer srv.Close()

			m := &Meilisearch{
				Client:   meilisearch.NewClient(meilisearch.ClientConfig{Host: srv.URL}),
				IndexUid: "alist",
			}
			if err := m.Del(context.Background(), c.path); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(deleted, []string{c.want}) {
				t.Fatalf("deleted documents %v, want [%s]", deleted, c.want)
			}
		})
	}
}
