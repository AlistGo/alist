package yunpan360

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

func mockYunpan(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	target, _ := url.Parse(srv.URL)
	old := base.RestyClient
	base.RestyClient = resty.New().SetTransport(authTransport{target})
	t.Cleanup(func() {
		base.RestyClient = old
		srv.Close()
	})
}

func TestOpenNodeNameAndPath(t *testing.T) {
	for _, tc := range []struct {
		parent string
		node   OpenNode
		name   string
		path   string
	}{
		{"/", OpenNode{Name: "/test/"}, "test", "/test"},
		{"/test", OpenNode{Name: "/test/jiufng2024/"}, "jiufng2024", "/test/jiufng2024"},
		{"/test/子目录", OpenNode{Name: "/test/子目录/文件.txt"}, "文件.txt", "/test/子目录/文件.txt"},
		{"/test", OpenNode{Name: "|test|child|"}, "child", "/test/child"},
		{"/", OpenNode{FName: "|test|"}, "test", "/test"},
		{"/test", OpenNode{FName: "|test|jiufng2024|", FPath: "|test|jiufng2024|"}, "jiufng2024", "/test/jiufng2024"},
		{"/test/子目录", OpenNode{FName: "|test|子目录|文件.txt"}, "文件.txt", "/test/子目录/文件.txt"},
		{"/test", OpenNode{FName: "/test/child/"}, "child", "/test/child"},
		{"/test", OpenNode{FName: "/test/test/", Path: "/test/"}, "test", "/test/test"},
		{"/test", OpenNode{FName: "a|b.txt"}, "a|b.txt", "/test/a|b.txt"},
		{"/test", OpenNode{Name: "real.txt", FName: "|test|other.txt"}, "real.txt", "/test/real.txt"},
	} {
		obj := tc.node.toObj(tc.parent)
		if obj.GetName() != tc.name || obj.GetPath() != tc.path {
			t.Errorf("%+v under %q: got (%q, %q), want (%q, %q)", tc.node, tc.parent, obj.GetName(), obj.GetPath(), tc.name, tc.path)
		}
	}
}

func TestOpenNestedDirectoryOperations(t *testing.T) {
	const childPath = "/test/jiufng2024/"
	mockYunpan(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("method") {
		case "File.mkdir":
			if r.Method != http.MethodPost || r.PostForm.Get("fname") != childPath ||
				r.PostForm.Get("sign") != openSign("access", "123", "File.mkdir", map[string]string{"fname": childPath}) {
				t.Errorf("unexpected mkdir request: %s %v", r.Method, r.PostForm)
			}
			fmt.Fprint(w, `{"errno":0,"data":{"nid":"2"}}`)
		case "File.getList":
			switch r.FormValue("path") {
			case "/":
				fmt.Fprint(w, `{"errno":0,"data":{"node_list":[{"name":"/test/","type":1}]}}`)
			case "/test/":
				fmt.Fprint(w, `{"errno":0,"data":{"node_list":[{"nid":"2","name":"/test/jiufng2024/","type":1}]}}`)
			case childPath:
				fmt.Fprint(w, `{"errno":0,"data":{"node_list":[{"fname":"|test|jiufng2024|a.txt"}]}}`)
			default:
				t.Errorf("unexpected list path: %q", r.FormValue("path"))
			}
		case "File.rename":
			if r.PostForm.Get("src_name") != childPath || r.PostForm.Get("new_name") != "renamed/" {
				t.Errorf("unexpected rename: %v", r.PostForm)
			}
			fmt.Fprint(w, `{"errno":0}`)
		case "File.move":
			if r.PostForm.Get("src_name") != "/test/renamed/" || r.PostForm.Get("new_name") != "/archive/" {
				t.Errorf("unexpected move: %v", r.PostForm)
			}
			fmt.Fprint(w, `{"errno":0}`)
		case "File.delete":
			if r.PostForm.Get("fname") != "/archive/renamed/" {
				t.Errorf("unexpected delete: %v", r.PostForm)
			}
			fmt.Fprint(w, `{"errno":0}`)
		default:
			t.Errorf("unexpected request: %v", r.Form)
		}
	})
	d := &Yunpan360{
		Addition:       Addition{AuthType: authTypeAPIKey, PageSize: 100},
		cachedOpenAuth: &OpenAuthInfo{AccessToken: "access", Qid: "123"},
		openAuthExpire: time.Now().Add(time.Hour),
	}
	ctx := context.Background()
	listOne := func(dir model.Obj) model.Obj {
		t.Helper()
		items, err := d.List(ctx, dir, model.ListArgs{})
		if err != nil || len(items) != 1 {
			t.Fatalf("list %q: got %d items, err=%v", dir.GetPath(), len(items), err)
		}
		return items[0]
	}
	parent := listOne(&model.Object{Path: "/", IsFolder: true})
	created, err := d.MakeDir(ctx, parent, "jiufng2024")
	if err != nil {
		t.Fatal(err)
	}
	child := listOne(parent)
	for _, obj := range []model.Obj{created, child} {
		if obj.GetID() != "2" || obj.GetName() != "jiufng2024" || apiPathForObj(obj) != childPath {
			t.Fatalf("unexpected directory: %+v", obj)
		}
	}
	if file := listOne(child); file.GetName() != "a.txt" || apiPathForObj(file) != childPath+"a.txt" {
		t.Fatalf("unexpected file: %+v", file)
	}
	renamed, err := d.Rename(ctx, child, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := d.Move(ctx, renamed, &model.Object{Path: "/archive", IsFolder: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, moved); err != nil {
		t.Fatal(err)
	}
}

func TestCookieRename(t *testing.T) {
	for _, tc := range []struct {
		path, newName, owner, wantPath, wantNewPath, wantOwner, result string
		dir                                                            bool
	}{
		{"/test/old", "test3", "123", "/test/old/", "test3/", "123", "/test/test3", true},
		{"/old/", "test3/", "", "/old/", "test3/", "0", "/test3", true},
		{"/test/old.txt", "新 文件.txt", "123", "/test/old.txt", "新 文件.txt", "123", "/test/新 文件.txt", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			mockYunpan(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/file/rename" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				for k, want := range map[string]string{"path": tc.wantPath, "newpath": tc.wantNewPath, "owner_qid": tc.wantOwner, "nid": "42"} {
					if got := r.PostFormValue(k); got != want {
						t.Errorf("%s=%q, want %q", k, got, want)
					}
				}
				fmt.Fprint(w, `{"errno":0}`)
			})
			d := &Yunpan360{Addition: Addition{AuthType: authTypeCookie}}
			src := &YunpanObject{Object: model.Object{Path: tc.path, ID: "42", IsFolder: tc.dir}, OwnerQID: tc.owner}
			obj, err := d.Rename(context.Background(), src, tc.newName)
			if err != nil {
				t.Fatal(err)
			}
			if obj.GetPath() != tc.result || obj.GetName() != stdPathBase(tc.result) || obj.IsDir() != tc.dir {
				t.Fatalf("unexpected renamed object: %+v", obj)
			}
		})
	}
}
