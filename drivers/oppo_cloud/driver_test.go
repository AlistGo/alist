package oppo_cloud

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/http_range"
)

func signedIn(t *testing.T) (*fakeOPPO, *OPPOCloud) {
	t.Helper()
	f := newFakeOPPO(t)
	d := &OPPOCloud{Addition: Addition{Cookie: tokenKey + "=" + fakeTokenKey + "; OCLOUD_V2=v2"}}
	if err := d.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.RootFolderID != "-1" {
		t.Fatalf("root %q", d.RootFolderID)
	}
	return f, d
}

func root(d *OPPOCloud) model.Obj {
	return &model.Object{ID: d.RootFolderID, IsFolder: true}
}

func TestInitNeedsSignIn(t *testing.T) {
	newFakeOPPO(t)
	for _, cookie := range []string{"", "OCLOUD_V2=v2", "%%%"} {
		d := &OPPOCloud{Addition: Addition{Cookie: cookie}}
		if err := d.Init(context.Background()); err != errNotSignedIn {
			t.Errorf("cookie %q: %v", cookie, err)
		}
	}
}

func TestInitUntrustedDevice(t *testing.T) {
	f := newFakeOPPO(t)
	f.untrustedDevice = true
	d := &OPPOCloud{Addition: Addition{Cookie: tokenKey + "=" + fakeTokenKey}}
	if err := d.Init(context.Background()); err != errUntrustedDevice {
		t.Fatalf("want the untrusted-device error, got %v", err)
	}
}

func TestInitExpired(t *testing.T) {
	f := newFakeOPPO(t)
	f.expired = true
	d := &OPPOCloud{Addition: Addition{Cookie: tokenKey + "=" + fakeTokenKey}}
	if err := d.Init(context.Background()); err != errLoginExpired {
		t.Fatalf("want the expired error, got %v", err)
	}
	if _, err := d.List(context.Background(), root(d), model.ListArgs{}); err != errNotSignedIn {
		t.Fatalf("list without a session: %v", err)
	}
}

func TestList(t *testing.T) {
	f, d := signedIn(t)
	objs, err := d.List(context.Background(), root(d), model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 {
		t.Fatalf("got %d objects", len(objs))
	}
	dir, file := objs[0], objs[1]
	if dir.GetID() != "101" || !dir.IsDir() || dir.GetName() != "Docs" {
		t.Errorf("folder %+v", dir)
	}
	if file.GetID() != "202" || file.IsDir() || file.GetName() != "a.txt" || file.GetSize() != 20 ||
		file.ModTime().UnixMilli() != 1700000001000 {
		t.Errorf("file %+v", file)
	}
	if o := file.(*object); o.parentID != "-1" {
		t.Errorf("parent %q", o.parentID)
	}
	if f.listCalls != 3 { // Init and two pages
		t.Errorf("list calls %d", f.listCalls)
	}
	sub, err := d.List(context.Background(), dir, model.ListArgs{})
	if err != nil || len(sub) != 0 {
		t.Fatalf("empty folder: %v, %v", sub, err)
	}
	if _, err := d.List(context.Background(), &model.Object{ID: "999", IsFolder: true}, model.ListArgs{}); err == nil ||
		!strings.Contains(err.Error(), "no such folder") {
		t.Fatalf("missing folder: %v", err)
	}
}

func TestListRejectsBrokenCursors(t *testing.T) {
	const first = `{"final":false,"page":{"lastId":1,"updatedTime":10},"itemList":[{"globalId":1,"name":"first"}]}`
	const second = `{"final":false,"page":{"lastId":1,"updatedTime":20}}`
	for _, tc := range []struct {
		name  string
		pages []string
	}{
		{"missing", []string{`{"final":false,"itemList":[]}`}},
		{"repeated", []string{first, first}},
		{"cycle", []string{first, second, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := signedIn(t)
			f.mu.Lock()
			f.listPages = tc.pages
			f.mu.Unlock()
			got, err := d.List(context.Background(), root(d), model.ListArgs{})
			if err == nil || got != nil {
				t.Fatalf("expected an error without partial results, got %v, %v", got, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if calls := f.listCalls - 1; calls != len(tc.pages) {
				t.Fatalf("requested %d pages, want %d", calls, len(tc.pages))
			}
		})
	}
}

func TestCookieRenewal(t *testing.T) {
	f, d := signedIn(t)
	f.renewToken = "tk-2"
	if _, err := d.List(context.Background(), root(d), model.ListArgs{}); err != nil {
		t.Fatal(err)
	}
	add := d.GetAddition().(*Addition)
	if !strings.Contains(add.Cookie, tokenKey+"=tk-2") {
		t.Fatalf("renewed cookie not kept: %q", add.Cookie)
	}
}

func TestEditStorageReplacesSession(t *testing.T) {
	_, d := signedIn(t)
	if err := d.Drop(context.Background()); err != nil {
		t.Fatal(err)
	}
	// AList writes the edited settings through GetAddition, then calls Init
	add := d.GetAddition().(*Addition)
	add.Cookie = ""
	if d.Cookie != "" {
		t.Fatal("GetAddition must return the live settings before Init")
	}
	if err := d.Init(context.Background()); err != errNotSignedIn {
		t.Fatalf("Init after edit: %v", err)
	}
}

func readRange(t *testing.T, link *model.Link, r http_range.Range) (string, error) {
	t.Helper()
	rc, err := link.RangeReadCloser.RangeRead(context.Background(), r)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return string(b), err
}

func TestLink(t *testing.T) {
	f, d := signedIn(t)
	objs, err := d.List(context.Background(), root(d), model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	// AList may hand the object back wrapped
	link, err := d.Link(context.Background(), &model.ObjWrapName{Name: "renamed.txt", Obj: objs[1]}, model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		r    http_range.Range
		want string
	}{
		{http_range.Range{Start: 0, Length: -1}, fakeFileBytes},
		{http_range.Range{Start: 5, Length: 4}, fakeFileBytes[5:9]},
		{http_range.Range{Start: 18, Length: -1}, fakeFileBytes[18:]},
	} {
		got, err := readRange(t, link, tc.r)
		if err != nil || got != tc.want {
			t.Errorf("range %+v: %q, %v", tc.r, got, err)
		}
	}
	if f.downloadForm.Get("file") != "202" || f.downloadForm.Get("parentId") != "-1" || f.downloadForm.Get("sign") != fakeSign {
		t.Errorf("download form %v", f.downloadForm)
	}
	if f.downloadRange != "bytes=18-" {
		t.Errorf("range header %q", f.downloadRange)
	}
	if _, err := d.Link(context.Background(), objs[0], model.LinkArgs{}); err == nil {
		t.Error("a folder has no link")
	}
}

func TestLinkRejected(t *testing.T) {
	f, d := signedIn(t)
	// a stale download token: the server answers with JSON instead of the file
	f.staleSign = true
	link, err := d.Link(context.Background(), &object{Object: model.Object{ID: "202", Size: 20}, parentID: "-1"}, model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readRange(t, link, http_range.Range{Length: -1}); !errors.Is(err, errLoginExpired) {
		t.Fatalf("want the expired error, got %v", err)
	}
}

func TestRemove(t *testing.T) {
	f, d := signedIn(t)
	if err := d.Remove(context.Background(), &model.Object{ID: "101", IsFolder: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != `[{"globalId":"101","itemIsDir":true}]` {
		t.Fatalf("delete list %v", f.deleted)
	}
}

func fakeResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {contentType}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func TestRangeBodyErrors(t *testing.T) {
	// JSON error answers of the download host end the read with that error
	for body, want := range map[string]string{
		`{"code":403,"errmsg":"sign invalid"}`: errLoginExpired.Error(),
		`{"code":500,"errmsg":"busy"}`:         "busy",
	} {
		resp := fakeResponse(200, "application/json", body)
		_, err := rangeBody(resp, http_range.Range{Length: -1}, 10)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
	if _, err := rangeBody(fakeResponse(403, "text/plain", ""), http_range.Range{Length: -1}, 10); err != errLoginExpired {
		t.Errorf("403: %v", err)
	}
	// a server that honours Range
	resp := fakeResponse(206, "application/octet-stream", "cdef")
	rc, err := rangeBody(resp, http_range.Range{Start: 2, Length: 2}, 10)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "cd" {
		t.Errorf("partial answer read %q", b)
	}
}
