package exclusive_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/baidu_netdisk"
	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/onedrive"
	"github.com/alist-org/alist/v3/drivers/onedrive_app"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
)

type transport func(*http.Request) (int, string)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	code, body := f(req)
	return &http.Response{Request: req, StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}
func intercept(t *testing.T, handler transport) {
	old, client := base.NoRedirectClient, base.HttpClient
	t.Cleanup(func() { base.NoRedirectClient, base.HttpClient = old, client })
	base.NoRedirectClient = resty.New().SetTransport(handler)
	base.HttpClient = &http.Client{Transport: handler}
}

func TestOneDriveExclusiveSession(t *testing.T) {
	personal := &onedrive.Onedrive{AccessToken: "demo"}
	personal.Region = "global"
	app := &onedrive_app.OnedriveAPP{AccessToken: "demo"}
	app.Region = "global"
	app.Email = "test@example.org"
	for prefix, d := range map[string]driver.ExclusiveCreator{"/me": personal, "/users/test@example.org": app} {
		for _, status := range []int{201, 409, 202, 307} {
			t.Run(fmt.Sprintf("%s-%d", prefix, status), func(t *testing.T) {
				calls := 0
				intercept(t, func(r *http.Request) (int, string) {
					calls++
					body, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					if calls == 1 {
						require.Equal(t, "POST", r.Method)
						require.Equal(t, "/v1.0"+prefix+"/drive/root:/out/a #1.md:/createUploadSession", r.URL.Path)
						require.Equal(t, "Bearer demo", r.Header.Get("Authorization"))
						require.JSONEq(t, `{"item":{"name":"a #1.md","@microsoft.graph.conflictBehavior":"fail"}}`, string(body))
						return 200, `{"uploadUrl":"https://upload.invalid/x"}`
					}
					require.Equal(t, 2, calls)
					require.Equal(t, "PUT", r.Method)
					require.Empty(t, r.Header.Get("Authorization"))
					require.Equal(t, "bytes 0-2/3", r.Header.Get("Content-Range"))
					require.Equal(t, "doc", string(body))
					return status, `{"id":"id","name":"a #1.md","size":3}`
				})
				dir := &model.Object{IsFolder: true, Path: "/out"}
				require.Error(t, d.CreateExclusive(t.Context(), dir, "empty.md", nil))
				require.Zero(t, calls)
				err := d.CreateExclusive(t.Context(), dir, "a #1.md", []byte("doc"))
				if status == 201 {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				if status == 409 {
					require.ErrorIs(t, err, os.ErrExist)
				}
				require.Equal(t, 2, calls)
			})
		}
	}
}

func TestBaiduExclusiveStages(t *testing.T) {
	for _, stop := range []string{"precreate", "create", "success", "wrong_name", "bad_part"} {
		t.Run(stop, func(t *testing.T) {
			d := new(baidu_netdisk.BaiduNetdisk)
			d.AccessToken = "demo"
			d.UploadAPI = "https://upload.invalid"
			dir := &model.Object{IsFolder: true, Path: "/out"}
			data := bytes.Repeat([]byte("a"), (4<<20)+1)
			parts := []string{utils.HashData(utils.MD5, data[:4<<20]), utils.HashData(utils.MD5, data[4<<20:])}
			var calls []string
			intercept(t, func(r *http.Request) (int, string) {
				method := r.URL.Query().Get("method")
				calls = append(calls, method)
				require.Equal(t, "POST", r.Method)
				if method == "upload" {
					mr, err := r.MultipartReader()
					require.NoError(t, err)
					part, err := mr.NextPart()
					require.NoError(t, err)
					raw, err := io.ReadAll(part)
					require.NoError(t, err)
					_, err = mr.NextPart()
					require.ErrorIs(t, err, io.EOF)
					hash := utils.HashData(utils.MD5, raw)
					if stop == "bad_part" {
						hash = "wrong"
					}
					return 200, fmt.Sprintf(`{"md5":"%s"}`, hash)
				}
				require.NoError(t, r.ParseForm())
				require.Equal(t, "0", r.PostForm.Get("rtype"))
				require.Equal(t, "/out/doc.md", r.PostForm.Get("path"))
				var list []string
				require.NoError(t, json.Unmarshal([]byte(r.PostForm.Get("block_list")), &list))
				require.Equal(t, parts, list)
				if stop == method {
					return 200, `{"errno":-8}`
				}
				if method == "precreate" {
					return 200, `{"errno":0,"return_type":1,"uploadid":"fresh","block_list":[0,1]}`
				}
				require.Equal(t, "create", method)
				require.Equal(t, "fresh", r.PostForm.Get("uploadid"))
				if stop == "wrong_name" {
					return 200, `{"errno":0,"fs_id":1,"path":"/out/doc(1).md","size":4194305}`
				}
				return 200, `{"errno":0,"fs_id":1,"path":"/out/doc.md","size":4194305}`
			})
			err := d.CreateExclusive(t.Context(), dir, "doc.md", data)
			if stop == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if stop == "precreate" || stop == "create" {
				require.ErrorIs(t, err, os.ErrExist)
			}
			if stop == "precreate" {
				require.Equal(t, []string{"precreate"}, calls)
			} else if stop == "bad_part" {
				require.Equal(t, []string{"precreate", "upload"}, calls)
			} else {
				require.Equal(t, []string{"precreate", "upload", "upload", "create"}, calls)
			}
		})
	}
}
