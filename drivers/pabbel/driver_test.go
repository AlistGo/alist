package pabbel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/stretchr/testify/require"
)

type testTransport func(http.ResponseWriter, *http.Request)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, r)
	return w.Result(), nil
}

func testDrive(t *testing.T, handler testTransport) *Drive {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = handler
	create, err := op.GetDriver("Pabbel Drive")
	require.NoError(t, err)
	d := create().(*Drive)
	d.Cookie = "Cookie: session=test"
	require.True(t, d.Config().OnlyProxy)
	require.False(t, d.Config().NoUpload)
	return d
}

func TestCookieField(t *testing.T) {
	info := op.GetDriverInfoMap()["Pabbel Drive"]
	var names []string
	for _, field := range info.Additional {
		names = append(names, field.Name)
	}
	require.Contains(t, names, "cookie")
	require.NotContains(t, names, "password")
	var d Drive
	for _, data := range []string{
		`{"root_folder_id":"2","password":"session=demo","account_id":"7"}`,
		`{"root_folder_id":"2","cookie":"session=demo","password":"old","account_id":"7"}`,
	} {
		require.NoError(t, utils.Json.UnmarshalFromString(data, d.GetAddition()))
		saved, err := utils.Json.MarshalToString(d.GetAddition())
		require.NoError(t, err)
		require.JSONEq(t, `{"cookie":"session=demo","root_folder_id":"2","account_id":"7"}`, saved)
	}
}

func TestPersonalDrive(t *testing.T) {
	ctx := t.Context()
	refreshes := 0
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, host, r.URL.Host)
		require.Equal(t, "7", r.Header.Get("X-Pabbel-Account"))
		if r.URL.Path == "/api/auth/refresh" {
			require.Equal(t, "POST", r.Method)
			require.Equal(t, "cookie", r.Header.Get("X-Pabbel-Token-Delivery"))
			refreshes++
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "renewed", Domain: ".pabbel.com", Path: "/", Secure: true})
			return
		}
		if r.Header.Get("Cookie") == "session=test" {
			w.WriteHeader(401)
			return
		}
		require.Equal(t, "session=renewed", r.Header.Get("Cookie"))
		switch r.URL.RequestURI() {
		case "/api/drive?parentId=null":
			fmt.Fprint(w, `[{"id":5,"name":"folder","type":"folder","size":null}]`)
		case "/api/drive?parentId=5":
			fmt.Fprint(w, `[{"id":"6","type":"file","storage_key":"user/a #.txt","size":"3","name":"a #.txt","updated_at":"2026-02-01T01:02:03Z"},{"id":9,"type":"sheet","name":"data"}]`)
		default:
			t.Fatal("unexpected request")
		}
	})
	d.AccountID = "7"
	require.NoError(t, d.Init(ctx))
	require.Equal(t, "0", d.RootFolderID)
	root := &model.Object{ID: "0", IsFolder: true}
	dirs, err := d.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	require.True(t, dirs[0].IsDir())
	files, err := d.List(ctx, dirs[0], model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, int64(3), files[0].GetSize())
	require.Equal(t, 2026, files[0].ModTime().Year())
	link, err := d.Link(ctx, files[0], model.LinkArgs{})
	require.NoError(t, err)
	require.Equal(t, origin+"/f/user/a%20%23.txt?download=1", link.URL)
	require.Equal(t, "session=renewed", link.Header.Get("Cookie"))
	link, err = d.Link(ctx, files[1], model.LinkArgs{})
	require.NoError(t, err)
	require.Equal(t, origin+"/api/drive/9/export?format=xlsx", link.URL)
	require.Equal(t, 1, refreshes)
}

func TestInvalidSession(t *testing.T) {
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	d.RootFolderID = "../"
	require.ErrorContains(t, d.Init(t.Context()), "ID")
	d.RootFolderID = "0"
	require.ErrorIs(t, d.Init(t.Context()), errSession)
	d.Cookie = "bad\r\nCookie: x=1"
	require.ErrorContains(t, d.Init(t.Context()), "Cookie")
}

func TestWriteOperations(t *testing.T) {
	ctx := t.Context()
	seen := map[string]string{}
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		body := ""
		if r.Body != nil {
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			body = string(b)
		}
		seen[r.Method+" "+r.URL.Path] = body
		if r.URL.Path == "/api/drive/copy" {
			fmt.Fprint(w, `{"copied":1,"skipped":0}`)
		}
	})
	require.NoError(t, d.initClient())
	root := &model.Object{ID: "0", IsFolder: true}
	file := &model.Object{ID: "16"}
	dir := &model.Object{ID: "45", IsFolder: true}
	require.NoError(t, d.MakeDir(ctx, root, "test"))
	require.NoError(t, d.Rename(ctx, file, "new"))
	require.NoError(t, d.Move(ctx, file, root))
	require.NoError(t, d.Copy(ctx, file, dir))
	require.NoError(t, d.Remove(ctx, file))
	require.JSONEq(t, `{"parentId":null,"name":"test"}`, seen["POST /api/drive"])
	require.JSONEq(t, `{"id":16,"newName":"new"}`, seen["PATCH /api/drive/rename"])
	require.JSONEq(t, `{"itemIds":[16],"targetParentId":null}`, seen["POST /api/drive/move"])
	require.JSONEq(t, `{"itemIds":[16],"targetParentId":45}`, seen["POST /api/drive/copy"])
	require.Contains(t, seen, "DELETE /api/drive/16")
	require.Len(t, seen, 5)
}

func TestMultipart(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			var lengths []int64
			var completed, aborted bool
			d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "upload.example.invalid" {
					require.Empty(t, r.Header.Get("Cookie"))
					require.Empty(t, r.Header.Get("X-Pabbel-Account"))
					require.Equal(t, "PUT", r.Method)
					n, err := io.Copy(io.Discard, r.Body)
					require.NoError(t, err)
					require.Equal(t, r.ContentLength, n)
					lengths = append(lengths, n)
					if !fail {
						w.Header().Set("ETag", fmt.Sprintf("\"tag%d\"", len(lengths)))
					}
					return
				}
				require.Equal(t, "session=test", r.Header.Get("Cookie"))
				switch r.Method + " " + r.URL.Path {
				case "POST /api/upload/init":
					fmt.Fprint(w, `{"uploadId":"u","key":"k","presignedUrls":["https://upload.example.invalid/a","https://upload.example.invalid/b"]}`)
				case "POST /api/upload/complete":
					var result struct {
						Parts    []part
						ParentID *int
					}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&result))
					require.Nil(t, result.ParentID)
					require.Equal(t, []part{{1, "tag1"}, {2, "tag2"}}, result.Parts)
					completed = true
				case "DELETE /api/upload/init":
					aborted = true
				default:
					t.Fatal("unexpected request")
				}
			})
			require.NoError(t, d.initClient())
			file := &stream.FileStream{Obj: &model.Object{Name: "a.bin", Size: partSize + 3}, Reader: strings.NewReader(strings.Repeat("x", int(partSize)+3))}
			progress := float64(0)
			err := d.Put(t.Context(), &model.Object{ID: "0"}, file, func(p float64) { progress = p })
			require.Equal(t, fail, aborted)
			require.Equal(t, !fail, completed)
			if fail {
				require.ErrorContains(t, err, "ETag")
				return
			}
			require.NoError(t, err)
			require.Equal(t, []int64{partSize, 3}, lengths)
			require.Equal(t, float64(100), progress)
		})
	}
}
