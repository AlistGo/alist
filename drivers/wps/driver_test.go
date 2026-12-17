package wps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/stretchr/testify/require"
)

type driveTransport func(*http.Request) *http.Response

func (fn driveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	return fn(r), nil
}

func driveResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func testDrive(handler driveTransport) *Wps {
	client := newClient()
	client.Transport = handler
	d := &Wps{client: client, Addition: Addition{Cookie: "wps_sid=test", CustomUA: "WPS-Test"}}
	d.activate(&driveSession{client: client, Addition: d.Addition})
	return d
}

func TestWPSDebugLogOmitsCookie(t *testing.T) {
	d := &Wps{Addition: Addition{Cookie: "wps_sid=test"}}
	d.Storage.Addition = `{"cookie":"wps_sid=test"}`
	d.MountPath = "/drive"
	require.Equal(t, "WPS(/drive)", fmt.Sprintf("%+v", d))
}

func TestWPSDropDuringPagination(t *testing.T) {
	var d *Wps
	var cookies []string
	d = testDrive(func(r *http.Request) *http.Response {
		if r.URL.String() == loginURL {
			require.Equal(t, "wps_sid=new", r.Header.Get("Cookie"))
			return driveResponse(200, `{"userid":2}`)
		}
		cookies = append(cookies, r.Header.Get("Cookie"))
		if len(cookies) == 1 {
			// Reinitialize the same driver before the old request returns.
			require.NoError(t, d.Drop(t.Context()))
			require.Empty(t, d.Cookie)
			_, err := d.GetRoot(t.Context())
			require.ErrorIs(t, err, errNotInitialized)
			d.Cookie = "wps_sid=new"
			require.NoError(t, d.Init(t.Context()))
			return driveResponse(200, `{"files":[],"next_offset":1}`)
		}
		return driveResponse(200, `{"files":[],"next_offset":-1}`)
	})
	defer d.Drop(t.Context())
	dir := &Obj{Object: model.Object{IsFolder: true}, GroupID: 10}
	_, err := d.List(t.Context(), dir, model.ListArgs{})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"wps_sid=test"}, cookies)
	_, err = d.List(t.Context(), dir, model.ListArgs{})
	require.NoError(t, err)
	require.Equal(t, []string{"wps_sid=test", "wps_sid=new"}, cookies)
}

func TestWPSLoginErrors(t *testing.T) {
	require.Error(t, CheckLogin(t.Context(), "", ""))
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{403, `{"result":"userNotLogin","msg":"wps_sid=test"}`, "userNotLogin"},
		{200, `{"result":"notAllowed","msg":"wps_sid=test"}`, "notAllowed"},
		{403, `{"result":"wps_sid=test"}`, "HTTP 403"},
		{200, `{"result":"ok"}`, "active account"},
		{200, `{"userid":1,"is_company_account":true}`, "company ID"},
		{500, "oops: wps_sid=test", "HTTP 500"},
	} {
		d := testDrive(func(r *http.Request) *http.Response {
			require.Equal(t, loginURL, r.URL.String())
			return driveResponse(tc.status, tc.body)
		})
		err := d.Init(t.Context())
		require.ErrorContains(t, err, tc.want)
		require.NotContains(t, err.Error(), d.Cookie)
	}
}

func TestWPSPersonalRootPaginationAndLink(t *testing.T) {
	d := testDrive(func(r *http.Request) *http.Response {
		require.Equal(t, "wps_sid=test", r.Header.Get("Cookie"))
		require.Equal(t, "WPS-Test", r.UserAgent())
		require.Equal(t, "application/json", r.Header.Get("Accept"))
		switch r.URL.String() {
		case loginURL:
			return driveResponse(200, `{"userid":1,"is_company_account":false}`)
		case personalHost + "/api/v3/groups":
			return driveResponse(200, `{"groups":[{"id":12,"name":"我的云文档"}]}`)
		case personalHost + "/api/v5/groups/12/files?parentid=0&offset=0":
			return driveResponse(200, `{"files":[],"next_offset":8}`)
		case personalHost + "/api/v5/groups/12/files?parentid=0&offset=8":
			return driveResponse(200, `{"files":[{"id":88,"fname":"工作","ftype":"folder"}],"next_offset":-1}`)
		case personalHost + "/api/v5/groups/12/files?parentid=88&offset=0":
			return driveResponse(200, `{"files":[{"id":1,"deleted":true},{"id":89,"fname":"A.doc","mtime":99,"fsize":51}],"next_offset":-1}`)
		case personalHost + "/api/v5/groups/12/files/89/download?support_checksums=sha1":
			return driveResponse(200, `{"url":"https://store.example/file"}`)
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	d.Mode = "Business" // server-reported account type wins
	d.RootFolderPath = "/我的云文档/工作/"
	ctx := t.Context()
	require.NoError(t, d.Init(ctx))
	root, err := d.GetRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, "/", root.GetPath())
	require.Equal(t, "88", root.GetID())
	files, err := d.List(ctx, model.WrapObjStorageClass(model.WrapObjName(root), "test"), model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "/A.doc", files[0].GetPath())
	require.EqualValues(t, 99, files[0].ModTime().Unix())
	require.EqualValues(t, 51, files[0].GetSize())
	link, err := d.Link(ctx, model.WrapObjName(files[0]), model.LinkArgs{})
	require.NoError(t, err)
	require.Equal(t, "https://store.example/file", link.URL)
	require.Equal(t, "WPS-Test", link.Header.Get("User-Agent"))
	require.Equal(t, personalHost, link.Header.Get("Referer"))
	require.Empty(t, link.Header.Get("Cookie"))
	d.RootFolderPath = "/我的云文档/不存在"
	require.NoError(t, d.Init(ctx))
	_, err = d.GetRoot(ctx)
	require.ErrorContains(t, err, "not found")
}

func TestWPSBusinessPathsAndPermissions(t *testing.T) {
	d := testDrive(func(r *http.Request) *http.Response {
		switch r.URL.String() {
		case loginURL:
			return driveResponse(200, `{"account_num":1,"is_company_account":true,"current_companyid":33}`)
		case businessHost + "/3rd/plus/groups/v1/companies/33/users/self/groups/private":
			return driveResponse(200, `{"groups":[{"group_id":9,"name":"Team"}]}`)
		case businessHost + "/3rd/drive/api/v5/groups/9/files?parentid=0&offset=0":
			return driveResponse(200, `{"files":[{"id":1,"fname":"Private"},{"id":2,"fname":"Public","file_perms_acl":{"download":1}}],"next_offset":-1}`)
		case businessHost + "/3rd/drive/api/v5/groups/9/files/2/download?support_checksums=sha1":
			return driveResponse(200, `{"result":"ok","url":""}`)
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	d.Mode = "Personal"
	ctx := t.Context()
	require.NoError(t, d.Init(ctx))
	root, err := d.GetRoot(ctx)
	require.NoError(t, err)
	groups, err := d.List(ctx, root, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	files, err := d.List(ctx, groups[0], model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, "/Team/Private", files[0].GetPath())
	_, err = d.Link(ctx, files[0], model.LinkArgs{})
	require.ErrorContains(t, err, "permission denied")
	_, err = d.Link(ctx, files[1], model.LinkArgs{})
	require.ErrorContains(t, err, "empty download")
	require.ErrorIs(t, d.Remove(ctx, groups[0]), errs.NotSupport)
	require.ErrorIs(t, d.MakeDir(ctx, root, "test"), errs.NotSupport)
}

func TestWPSWrites(t *testing.T) {
	ctx := t.Context()
	src := model.WrapObjName(&Obj{FileID: 100, GroupID: 10})
	dst := &Obj{Object: model.Object{IsFolder: true}, GroupID: 11, FileID: 101}
	for _, tc := range []struct {
		method, path, payload string
		run                   func(*Wps) error
	}{
		{"POST", "/api/v5/files/folder", `{"groupid":11,"parentid":101,"name":"sub"}`,
			func(d *Wps) error { return d.MakeDir(ctx, dst, "sub") }},
		{"PUT", "/api/v3/groups/10/files/100", `{"fname":"new.txt"}`,
			func(d *Wps) error { return d.Rename(ctx, src, "new.txt") }},
		{"POST", "/api/v3/groups/10/files/batch/move", `{"fileids":[100],"target_groupid":11,"target_parentid":101}`,
			func(d *Wps) error { return d.Move(ctx, src, dst) }},
		{"POST", "/api/v3/groups/10/files/batch/copy", `{"fileids":[100],"groupid":10,"target_groupid":11,"target_parentid":101,"duplicated_name_model":1}`,
			func(d *Wps) error { return d.Copy(ctx, src, dst) }},
		{"POST", "/api/v3/groups/10/files/batch/delete", `{"fileids":[100]}`,
			func(d *Wps) error { return d.Remove(ctx, src) }},
	} {
		t.Run(tc.path, func(t *testing.T) {
			calls := 0
			d := testDrive(func(r *http.Request) *http.Response {
				calls++
				require.Equal(t, personalHost+tc.path, r.URL.String())
				require.Equal(t, tc.method, r.Method)
				require.Equal(t, personalHost, r.Header.Get("Origin"))
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var payload json.RawMessage
				require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
				require.JSONEq(t, tc.payload, string(payload))
				if calls == 1 && strings.HasSuffix(tc.path, "/move") {
					return driveResponse(403, `{"result":"fileTaskDuplicated"}`)
				}
				return driveResponse(200, `{"result":"ok"}`)
			})
			require.NoError(t, tc.run(d))
			require.Positive(t, calls)
		})
	}
}

func TestWPSBatchCancellationAndBadPagination(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := testDrive(func(r *http.Request) *http.Response {
		if r.Method == "GET" {
			return driveResponse(200, `{"files":[],"next_offset":0}`)
		}
		cancel()
		return driveResponse(403, `{"result":"fileTaskDuplicated"}`)
	})
	err := d.Remove(ctx, &Obj{FileID: 1, GroupID: 2})
	require.ErrorIs(t, err, context.Canceled)
	_, err = d.List(t.Context(), &Obj{Object: model.Object{IsFolder: true}, GroupID: 2}, model.ListArgs{})
	require.ErrorContains(t, err, "stalled")
}
