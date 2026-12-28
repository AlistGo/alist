package dropbox

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/stretchr/testify/require"
)

func TestDropboxConditionalUpload(t *testing.T) {
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &args) != nil || args["mode"] != "add" || args["strict_conflict"] != true || args["autorename"] != false || args["path"] != "/文档/工作📄.md" || r.Header.Get("Dropbox-API-Path-Root") == "" || r.URL.Path != "/2/files/upload" {
			t.Error("invalid upload")
		}
		switch n.Add(1) {
		case 1:
			json.NewEncoder(w).Encode(File{ID: "id:1", Rev: "1", PathDisplay: "/文档/工作📄.md", Name: "工作📄.md", Size: 4})
		case 2:
			w.WriteHeader(409)
		default:
			w.Write([]byte("{}"))
		}
	}))
	defer s.Close()
	d := Dropbox{contentBase: s.URL, Addition: Addition{AccessToken: "test", RootNamespaceId: "123"}}
	dir := &model.Object{IsFolder: true, Path: "/文档"}
	send := func() error { return d.CreateExclusive(t.Context(), dir, "工作📄.md", []byte("note")) }
	require.NoError(t, send())
	require.Error(t, send())
	require.Error(t, send())
	require.Error(t, d.CreateExclusive(t.Context(), dir, "../other", nil))
	require.Equal(t, int32(3), n.Load())
}
