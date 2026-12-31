package pabbel_share

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/stretchr/testify/require"
)

type mockDrive func(http.ResponseWriter, *http.Request)

func (m mockDrive) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	m(w, req)
	return w.Result(), nil
}

func TestShare(t *testing.T) {
	ctx := t.Context()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	const file = `{"id":33,"name":"a.txt","type":"file","storage_key":"folder/a #1.txt","size":42,"updated_at":"2026-01-02T03:04:05Z"}`
	unlocks := 0
	http.DefaultTransport = mockDrive(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, origin, r.URL.Scheme+"://"+r.Host)
		switch r.URL.Path {
		case "/api/drive/s/one":
			fmt.Fprint(w, `{"item":`+file+`}`)
		case "/api/drive/s/locked/passcode":
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, origin, r.Header.Get("Origin"))
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			if string(body) != `{"passcode":"demo"}` {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			unlocks++
			http.SetCookie(w, &http.Cookie{Name: "access", Value: "test", Path: "/", Secure: true})
			w.WriteHeader(http.StatusNoContent)
		case "/api/drive/s/locked":
			require.Equal(t, http.MethodGet, r.Method)
			if _, err := r.Cookie("access"); err != nil {
				http.Error(w, `{"code":"share_passcode_required"}`, http.StatusForbidden)
				return
			}
			switch r.URL.Query().Get("itemId") {
			case "":
				fmt.Fprint(w, `{"item":{"id":1,"type":"folder"},"children":[{"id":2,"name":"docs","type":"folder"}]}`)
			case "2":
				fmt.Fprint(w, `{"item":{"id":2,"type":"folder"},"children":[`+file+`]}`)
			default:
				t.Fatal("unexpected folder")
			}
		case "/api/drive/s/expired":
			http.Error(w, `{"code":"share_expired"}`, http.StatusGone)
		default:
			t.Fatal("unexpected request")
		}
	})
	create, err := op.GetDriver("Pabbel Drive Share")
	require.NoError(t, err)
	d := create().(*PabbelShare)
	require.True(t, d.Config().OnlyProxy && d.Config().NoUpload)
	d.ShareID = origin + "/s/locked/"
	d.Password = "wrong"
	require.ErrorContains(t, d.Init(ctx), "invalid")
	d.Password = "demo"
	require.NoError(t, d.Init(ctx))
	root, err := d.GetRoot(ctx)
	require.NoError(t, err)
	dirs, err := d.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	require.True(t, dirs[0].IsDir())
	files, err := d.List(ctx, dirs[0], model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, int64(42), files[0].GetSize())
	require.Equal(t, 2026, files[0].ModTime().Year())
	link, err := d.Link(ctx, files[0], model.LinkArgs{})
	require.NoError(t, err)
	require.Equal(t, origin+"/f/folder/a%20%231.txt?download=1", link.URL)
	require.Equal(t, "access=test", link.Header.Get("Cookie"))
	require.Equal(t, 1, unlocks)
	sub := create().(*PabbelShare)
	sub.ShareID = origin + "/s/locked?item=2"
	sub.Password = "demo"
	require.NoError(t, sub.Init(ctx))
	subRoot, err := sub.GetRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, "2", subRoot.GetID())
	files, err = sub.List(ctx, subRoot, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "a.txt", files[0].GetName())
	other := create().(*PabbelShare)
	other.ShareID = "locked"
	require.ErrorIs(t, other.Init(ctx), errLocked)
	other.ShareID = "expired"
	require.ErrorContains(t, other.Init(ctx), "expired")
	other.ShareID = "one"
	require.NoError(t, other.Init(ctx))
	files, err = other.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "a.txt", files[0].GetName())
	link, err = other.Link(ctx, files[0], model.LinkArgs{})
	require.NoError(t, err)
	require.Empty(t, link.Header.Get("Cookie"))
}

func TestParseShare(t *testing.T) {
	id, itemID, err := parseShare(origin + "/s/abc-_123?item=12")
	require.NoError(t, err)
	require.Equal(t, "abc-_123", id)
	require.Equal(t, "12", itemID)
	for _, input := range []string{"", "..", "https://example.org/s/test", origin + "/s/../x", origin + "/s/a?item=-2", origin + "/s/a?item=", origin + "/s/a?item=2&item=3"} {
		_, _, err := parseShare(input)
		require.Error(t, err)
	}
}
