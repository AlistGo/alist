package wps

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/stretchr/testify/require"
)

func TestWPSUpload(t *testing.T) {
	old := conf.Conf
	conf.Conf = &conf.Config{TempDir: t.TempDir()}
	t.Cleanup(func() { conf.Conf = old })
	for _, tc := range []struct {
		method, content string
	}{
		{"PUT", "abc"}, {"PUT", ""}, {"POST", "abc"}, {"POST", ""},
	} {
		t.Run(tc.method+"/"+tc.content, func(t *testing.T) {
			uploadURL := "https://objects.example/upload"
			size := len(tc.content)
			sha := fmt.Sprintf("%x", sha1.Sum([]byte(tc.content)))
			sha256Hex := fmt.Sprintf("%x", sha256.Sum256([]byte(tc.content)))
			md5Hex := fmt.Sprintf("%x", md5.Sum([]byte(tc.content)))
			var steps []string
			d := testDrive(func(r *http.Request) *http.Response {
				steps = append(steps, r.URL.Path)
				if r.URL.String() == uploadURL {
					require.Empty(t, r.Header.Get("Cookie"))
					require.Equal(t, "signed", r.Header.Get("X-Test"))
					require.Equal(t, tc.method, r.Method)
					data, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					require.EqualValues(t, len(data), r.ContentLength)
					if tc.method == "POST" {
						r.Body = io.NopCloser(strings.NewReader(string(data)))
						require.NoError(t, r.ParseMultipartForm(1<<20))
						require.Equal(t, "xyz", r.FormValue("policy"))
						part, header, err := r.FormFile("file")
						require.NoError(t, err)
						defer part.Close()
						require.Equal(t, "_.test", header.Filename)
						data, err = io.ReadAll(part)
						require.NoError(t, err)
					}
					require.Equal(t, tc.content, string(data))
					return driveResponse(201, `{"secretkey":"abc123"}`)
				}
				require.Equal(t, "wps_sid=test", r.Header.Get("Cookie"))
				switch r.URL.String() {
				case personalHost + "/api/v5/files/upload/create_update":
					require.Equal(t, "PUT", r.Method)
					var create map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&create))
					require.Equal(t, map[string]string{
						"group_id": "11", "parent_id": "0", "name": "_.test",
						"size": strconv.Itoa(size), "sha1": sha, "sha256": sha256Hex,
					}, create)
					return driveResponse(200, fmt.Sprintf(`{
						"method":"%s","url":"%s",
						"request":{"headers":{"X-Test":"signed","cookie":"do_not_forward"},"formData":{"policy":"xyz"}},
						"response":{"expect_code":[201],"args_key":"body.secretkey"}
					}`, tc.method, uploadURL))
				case personalHost + "/api/v5/files/file":
					require.Equal(t, "POST", r.Method)
					commit, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					require.JSONEq(t, fmt.Sprintf(`{
						"groupid":11,"parentid":0,"name":"_.test","size":%d,"store":"ks3",
						"key":"abc123","storekey":"abc123","sha1":"%s","etag":"%s"
					}`, size, sha, md5Hex), string(commit))
					return driveResponse(200, `{"result":"ok"}`)
				default:
					t.Fatalf("unexpected upload endpoint %s", r.URL)
					return nil
				}
			})
			jar, err := cookiejar.New(nil)
			require.NoError(t, err)
			target, _ := url.Parse(uploadURL)
			jar.SetCookies(target, []*http.Cookie{{Name: "wps_sid", Value: "private"}})
			d.client.Jar = jar

			// Exercise both a cached file and a non-seekable unknown-size stream.
			var src io.Reader = io.LimitReader(strings.NewReader(tc.content), int64(size))
			if tc.method == "PUT" {
				src = model.NewNopMFile(strings.NewReader(tc.content))
			}
			file := &stream.FileStream{Obj: &model.Object{Name: ".test", Size: -1}, Reader: src}
			defer file.Close()
			dst := &Obj{Object: model.Object{IsFolder: true}, GroupID: 11}
			var progress float64
			err = d.Put(t.Context(), model.WrapObjName(dst), file, func(p float64) { progress = p })
			require.NoError(t, err)
			require.Equal(t, []string{"/api/v5/files/upload/create_update", "/upload", "/api/v5/files/file"}, steps)
			require.Equal(t, 100.0, progress)
		})
	}
}

func TestWPSReceipt(t *testing.T) {
	var ticket uploadTicket
	headers := make(http.Header)
	headers.Set("ETag", `W/"foo"`)
	headers.Set("X-Obj-Save-Key", "key")
	etag, key, sha := ticket.receipt(headers, nil, "sha", "md5")
	require.Equal(t, []string{"foo", "", "sha"}, []string{etag, key, sha})
	ticket.Response.ArgsKey = "header.x-obj-save-key"
	ticket.Response.ArgsETag = "body.md5"
	etag, key, sha = ticket.receipt(headers, []byte(`{"md5":"bar","newfilename":"remote-sha"}`), "sha", "md5")
	require.Equal(t, []string{"bar", "key", "remote-sha"}, []string{etag, key, sha})
	etag, key, sha = ticket.receipt(nil, []byte(`<Result><ETag>&quot;tag&quot;</ETag></Result>`), "sha", "md5")
	require.Equal(t, []string{"tag", "tag", "tag"}, []string{etag, key, sha})
}

func TestWPSUploadRejectsUnexpectedStatus(t *testing.T) {
	d := testDrive(func(r *http.Request) *http.Response {
		return driveResponse(202, "not yet committed")
	})
	ticket := &uploadTicket{URL: "https://objects.example/upload?signature=private"}
	ticket.Response.ExpectCode = []int{200}
	_, _, err := d.active.Load().upload(t.Context(), ticket, strings.NewReader("x"), "x", 1)
	require.ErrorContains(t, err, "HTTP 202")
	require.NotContains(t, err.Error(), "signature")
}
