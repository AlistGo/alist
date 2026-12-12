package guangyapan_open

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	gy "github.com/okatu-loli/go-guangyapan-open"
)

func setup(t *testing.T, root string) (*GuangYaPanOpen, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("x-client-id") != "app" {
			t.Error("missing API credentials")
		}
		var data string
		switch r.URL.Path {
		case "/openapi/v1/user/get_user_info":
			data = `{"userId":"u","vipStatus":2}`
		case "/openapi/v1/file/get_file_list":
			switch r.URL.Query().Get("parentId") {
			case "":
				data = `{"total":1,"list":[{"fileId":"d","fileName":"视频","resType":2}]}`
			case "d":
				data = `{"total":1,"list":[{"fileId":"9007199254740993","fileName":"a.mp4","fileSize":5000000000,"ctime":1700000000,"thumbnail":"https://example.org/image","resType":1}]}`
			default:
				t.Error(r.URL)
			}
		case "/openapi/v1/file/get_res_download_url":
			if r.URL.Query().Get("fileId") != "9007199254740993" {
				t.Error(r.URL)
			}
			data = `{"signedURL":"https://example.org/file","urlDuration":60}`
		case "/openapi/v1/file/create_dir":
			data = `{"fileId":"new","resType":2,"fileName":"new"}`
		case "/openapi/v1/file/rename":
			data = "null"
		case "/openapi/v1/file/move_file":
			data = `{"taskId":"task"}`
		case "/openapi/v1/file/get_task_status":
			data = `{"status":2}`
		case "/openapi/v2/file/get_res_center_token":
			fmt.Fprint(w, `{"code":156,"data":{"taskId":"flash"}}`)
			return
		case "/openapi/v1/file/get_info_by_task_id":
			data = `{"fileId":"uploaded","fileName":"new.bin","fileSize":5,"resType":1}`
		default:
			t.Error(r.URL)
		}
		fmt.Fprintf(w, `{"code":0,"msg":"success[0]","data":%s}`, data)
	}))
	t.Cleanup(srv.Close)
	d := &GuangYaPanOpen{Addition: Addition{ClientID: "app", AccessToken: "token", RootPath: root}}
	err := d.initClient(t.Context(), gy.WithEndpoints(srv.URL, srv.URL, ""), gy.WithoutRateLimit())
	return d, err
}

func TestRead(t *testing.T) {
	ctx := t.Context()
	ctor, err := op.GetDriver("GuangYaPan Open")
	if err != nil || !ctor().Config().NoUpload {
		t.Fatal("registration or default permissions")
	}
	d, err := setup(t, "/视频")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := d.GetRoot(ctx)
	if root.GetID() != "d" {
		t.Fatal("wrong root")
	}
	files, err := d.List(ctx, root, model.ListArgs{})
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	f := files[0]
	if f.GetSize() != 5000000000 || f.ModTime().Unix() != 1700000000 || f.(*model.ObjThumb).Thumb() == "" {
		t.Fatal(f)
	}
	link, err := d.Link(ctx, f, model.LinkArgs{})
	if err != nil || link.URL != "https://example.org/file" || link.Header != nil || link.Expiration != nil {
		t.Fatal(link, err)
	}
	if _, err := d.Link(ctx, root, model.LinkArgs{}); !errors.Is(err, errs.NotFile) {
		t.Fatal(err)
	}
	if _, err := d.MakeDir(ctx, root, "new"); !errors.Is(err, errs.PermissionDenied) {
		t.Fatal(err)
	}
	if err := d.Rename(ctx, f, "new"); !errors.Is(err, errs.PermissionDenied) {
		t.Fatal(err)
	}
	if err := d.Move(ctx, f, root); !errors.Is(err, errs.PermissionDenied) {
		t.Fatal(err)
	}
	if _, err := d.Put(ctx, root, nil, nil); !errors.Is(err, errs.UploadNotSupported) {
		t.Fatal(err)
	}
	if err := d.Copy(ctx, f, root); err == nil || errors.Is(err, errs.NotImplement) || errors.Is(err, errs.NotSupport) {
		t.Fatal("copy could fall back to re-upload")
	}
}

func TestOverwriteThroughAList(t *testing.T) {
	d, err := setup(t, "/视频")
	if err != nil {
		t.Fatal(err)
	}
	d.EnableWrite, d.EnableUpload = true, true
	d.MountPath, d.Status, d.CacheExpiration = "/test-existing", op.WORK, 1
	defer op.ClearCache(d, "/")
	file := &stream.FileStream{Obj: &model.Object{Name: "a.mp4", Size: 5}, Reader: strings.NewReader("hello")}
	if err := op.Put(t.Context(), d, "/", file, nil); err == nil || !strings.Contains(err.Error(), "overwriting") {
		t.Fatalf("expected overwrite rejection, got %v", err)
	}
	if file.GetExist() == nil || file.GetExist().GetID() != "9007199254740993" {
		t.Fatal("AList did not preserve the existing object")
	}
}

func TestMissingRoot(t *testing.T) {
	if _, err := setup(t, "/missing"); !errors.Is(err, errs.ObjectNotFound) {
		t.Fatal(err)
	}
	if _, err := setup(t, "/../"); !errors.Is(err, errs.RelativePath) {
		t.Fatal(err)
	}
	if err := new(GuangYaPanOpen).Init(t.Context()); err == nil {
		t.Fatal("accepted missing credentials")
	}
	if !errors.Is(translate(&gy.APIError{Code: 149}), errs.ObjectNotFound) {
		t.Fatal("missing file mapping")
	}
}

func TestWrite(t *testing.T) {
	d, err := setup(t, "/视频")
	if err != nil {
		t.Fatal(err)
	}
	d.EnableWrite = true
	ctx := t.Context()
	root, _ := d.GetRoot(ctx)
	dir, err := d.MakeDir(ctx, root, "new")
	if err != nil || dir.GetID() != "new" {
		t.Fatal(err)
	}
	if err := d.Rename(ctx, dir, "test"); err != nil {
		t.Fatal(err)
	}
	if err := d.Move(ctx, dir, root); err != nil {
		t.Fatal(err)
	}
	d.EnableUpload = true
	file := &stream.FileStream{Obj: &model.Object{Name: "A.mp4", Size: 5}, Reader: strings.NewReader("hello")}
	if _, err := d.Put(ctx, root, file, nil); err == nil {
		t.Fatal("existing name accepted")
	}
	file.Obj = &model.Object{Name: "new.bin", Size: 5}
	var progress float64
	f, err := d.Put(ctx, root, file, func(p float64) { progress = p })
	if err != nil || f.GetID() != "uploaded" || progress != 100 {
		t.Fatal(f, err, progress)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (rt roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func TestMultipartCallback(t *testing.T) {
	ticket := &gy.UploadTicket{BucketName: "test-bucket", EndPoint: "test-bucket.oss-cn-hangzhou.aliyuncs.com", ObjectPath: "test", Callback: "YQ==", CallbackVar: "Yg=="}
	ticket.Creds.AccessKeyID = "id"
	ticket.Creds.SecretAccessKey = "secret"
	ticket.Creds.SessionToken = "temporary"
	var completed bool
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "test-bucket.oss-cn-hangzhou.aliyuncs.com" || r.URL.Scheme != "https" || r.Header.Get("X-Oss-Security-Token") != "temporary" {
			t.Error("incorrect destination or credentials")
		}
		body := ""
		header := http.Header{}
		switch {
		case r.Method == "POST" && r.URL.Query().Has("uploads"):
			body = "<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>test</Key><UploadId>part</UploadId></InitiateMultipartUploadResult>"
		case r.Method == "PUT":
			payload, err := io.ReadAll(r.Body)
			if err != nil || string(payload) != "hello" {
				t.Error("incorrect part", err)
			}
			header.Set("ETag", "test")
		case r.Method == "POST" && r.URL.Query().Get("uploadId") == "part":
			if r.Header.Get("X-Oss-Callback") != ticket.Callback || r.Header.Get("X-Oss-Callback-Var") != ticket.CallbackVar {
				t.Error("missing callback")
			}
			completed = true
			body = "{}"
		default:
			t.Error(r.Method, r.URL)
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	if err := transferOSS(context.Background(), ticket, strings.NewReader("hello"), 5, nil, oss.HTTPClient(hc)); err != nil || !completed {
		t.Fatal(completed, err)
	}
	ticket.EndPoint = "https://oss-cn-hangzhou.aliyuncs.com.example.org"
	if _, err := ossEndpoint(ticket); err == nil {
		t.Fatal("unsupported provider accepted")
	}
}
