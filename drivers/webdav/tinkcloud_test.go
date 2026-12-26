package webdav

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/webdav"
)

type davTransport struct {
	handler http.Handler
}

func (tr davTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	tr.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestTinkCloud(t *testing.T) {
	ctx := t.Context()
	handler := &webdav.Handler{Prefix: "/dav", FileSystem: webdav.NewMemFS(), LockSystem: webdav.NewMemLS()}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = davTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "https", r.URL.Scheme)
		require.Equal(t, "tinkcloud.com", r.Host)
		user, pass, ok := r.BasicAuth()
		if !ok || user != "demo@example.invalid" || pass != "test-token" {
			w.Header().Set("WWW-Authenticate", `Basic realm="TinkCloud WebDAV"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	newDriver, err := op.GetDriver("TinkCloud (TinkMail)")
	require.NoError(t, err)
	d := newDriver().(*TinkCloud)
	require.True(t, d.Config().OnlyProxy)
	require.Error(t, d.Init(ctx))
	d.account.Username, d.account.Password = "demo", "test-token"
	require.ErrorContains(t, d.Init(ctx), "full account email")
	require.NoError(t, json.Unmarshal([]byte(`{"username":"demo@example.invalid","password":"wrong"}`), d.GetAddition()))
	require.ErrorContains(t, d.Init(ctx), "401")
	d.account.Password = "test-token"
	d.account.RootFolderPath = "missing"
	require.Error(t, d.Init(ctx))
	d.account.RootFolderPath = ""
	require.NoError(t, d.Init(ctx))
	require.Equal(t, "/", d.account.GetRootPath())
	root := &model.Object{Path: "/", IsFolder: true}
	require.NoError(t, d.MakeDir(ctx, root, "folder"))
	d.account.RootFolderPath = "folder"
	require.NoError(t, d.Init(ctx))
	require.Equal(t, "/folder", d.WebDav.GetRootPath())
	d.account.RootFolderPath = "/"
	require.NoError(t, d.Init(ctx))
	dir := &model.Object{Path: "/folder", IsFolder: true}
	file := &model.Object{Name: "文档 #1.txt", Size: 3, Path: "/文档 #1.txt"}
	s := &stream.FileStream{Obj: file, Reader: strings.NewReader("abc"), Mimetype: "text/plain"}
	require.NoError(t, d.Put(ctx, root, s, func(float64) {}))
	files, err := d.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 2)
	link, err := d.Link(ctx, file, model.LinkArgs{})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	require.NoError(t, err)
	req.Header = link.Header
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "abc", string(body))
	require.NoError(t, d.Copy(ctx, file, dir))
	require.NoError(t, d.Rename(ctx, file, "renamed.txt"))
	renamed := &model.Object{Name: "renamed.txt", Path: "/renamed.txt"}
	require.NoError(t, d.Move(ctx, renamed, dir))
	require.NoError(t, d.Remove(ctx, dir))
	files, err = d.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Empty(t, files)
	require.NoError(t, d.Drop(ctx))
}
