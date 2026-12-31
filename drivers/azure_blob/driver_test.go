package azure_blob

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
)

const (
	testContainer = "files"
	testTime      = "Wed, 09 Sep 2026 09:20:02 GMT"
)

// fakeBlobService keeps the blobs of one container in memory. Only folders of
// accounts with a hierarchical namespace are listed with properties.
type fakeBlobService struct {
	mu           sync.Mutex
	blobs        map[string]string
	hierarchical bool
}

func (f *fakeBlobService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+testContainer), "/")
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodPut && query.Get("restype") == "container":
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && query.Get("comp") == "list":
		f.list(w, query.Get("prefix"), query.Get("delimiter"))
	case r.Method == http.MethodPost && query.Get("comp") == "batch":
		f.batchDelete(w, r)
	case r.Method == http.MethodPut && r.Header.Get("x-ms-copy-source") != "":
		source, err := url.Parse(r.Header.Get("x-ms-copy-source"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content, ok := f.blobs[strings.TrimPrefix(source.Path, "/"+testContainer+"/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.blobs[name] = content
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut:
		content, _ := io.ReadAll(r.Body)
		f.blobs[name] = string(content)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodDelete:
		w.WriteHeader(f.delete(name))
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeBlobService) delete(name string) int {
	if _, ok := f.blobs[name]; !ok {
		return http.StatusNotFound
	}
	delete(f.blobs, name)
	return http.StatusAccepted
}

func (f *fakeBlobService) list(w http.ResponseWriter, prefix, delimiter string) {
	const properties = "<Properties><Creation-Time>" + testTime + "</Creation-Time><Last-Modified>" + testTime + "</Last-Modified><Content-Length>%d</Content-Length></Properties>"
	var body strings.Builder
	var folders []string
	for _, name := range f.names() {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		if folder, _, ok := strings.Cut(rest, "/"); ok && delimiter == "/" {
			folder = prefix + folder + "/"
			if slices.Contains(folders, folder) {
				continue
			}
			folders = append(folders, folder)
			body.WriteString("<BlobPrefix><Name>" + folder + "</Name>")
			if f.hierarchical {
				fmt.Fprintf(&body, properties, 0)
			}
			body.WriteString("</BlobPrefix>")
			continue
		}
		body.WriteString("<Blob><Name>" + name + "</Name>")
		fmt.Fprintf(&body, properties, len(f.blobs[name]))
		body.WriteString("</Blob>")
	}
	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults><Blobs>%s</Blobs><NextMarker /></EnumerationResults>`, body.String())
}

func (f *fakeBlobService) batchDelete(w http.ResponseWriter, r *http.Request) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var body strings.Builder
	out := multipart.NewWriter(&body)
	in := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := in.NextPart()
		if err != nil {
			break
		}
		req, err := http.ReadRequest(bufio.NewReader(part))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		status := f.delete(strings.TrimPrefix(req.URL.Path, "/"+testContainer+"/"))
		res, _ := out.CreatePart(map[string][]string{
			"Content-Type": {"application/http"},
			"Content-ID":   {part.Header.Get("Content-ID")},
		})
		fmt.Fprintf(res, "HTTP/1.1 %d %s\r\n\r\n", status, http.StatusText(status))
	}
	out.Close()
	w.Header().Set("Content-Type", "multipart/mixed; boundary="+out.Boundary())
	w.WriteHeader(http.StatusAccepted)
	io.WriteString(w, body.String())
}

func (f *fakeBlobService) names() []string {
	return slices.Sorted(maps.Keys(f.blobs))
}

func newTestDriver(t *testing.T, service *fakeBlobService) *AzureBlob {
	t.Helper()
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)
	d := &AzureBlob{Addition: Addition{
		Endpoint:      server.URL,
		AccessKey:     base64.StdEncoding.EncodeToString([]byte("key")),
		ContainerName: testContainer,
		SignURLExpire: 1,
	}}
	d.Modified = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := d.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

// listed returns the object with the given name from the folder listing.
func listed(t *testing.T, d *AzureBlob, dir, name string) model.Obj {
	t.Helper()
	objs, err := d.List(context.Background(), &model.Object{Path: dir, IsFolder: true}, model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objs {
		if obj.GetName() == name {
			return obj
		}
	}
	t.Fatalf("%q is not listed in %q", name, dir)
	return nil
}

func TestListFolders(t *testing.T) {
	blobTime, err := time.Parse(time.RFC1123, testTime)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name         string
		hierarchical bool
		want         func(d *AzureBlob) time.Time
	}{
		{"flat namespace", false, func(d *AzureBlob) time.Time { return d.Modified }},
		{"hierarchical namespace", true, func(d *AzureBlob) time.Time { return blobTime }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDriver(t, &fakeBlobService{
				blobs:        map[string]string{"docs/sub/b.txt": "b", "top.txt": "top"},
				hierarchical: tt.hierarchical,
			})
			for _, dir := range []struct{ parent, name string }{{"", "docs"}, {"docs", "sub"}} {
				obj := listed(t, d, dir.parent, dir.name)
				if !obj.IsDir() {
					t.Errorf("%s is not a folder", dir.name)
				}
				if want := tt.want(d); !obj.ModTime().Equal(want) || !obj.CreateTime().Equal(want) {
					t.Errorf("%s: modified %v, created %v, want %v", dir.name, obj.ModTime(), obj.CreateTime(), want)
				}
			}
			if file := listed(t, d, "", "top.txt"); file.IsDir() || file.GetSize() != 3 {
				t.Errorf("top.txt: folder %v, size %d", file.IsDir(), file.GetSize())
			}
			listed(t, d, "docs/sub", "b.txt")
		})
	}
}

func TestRenameListedFolder(t *testing.T) {
	for _, tt := range []struct{ name, parent, folder, want string }{
		{"in the root", "", "docs", "new"},
		{"in a folder", "docs", "sub", "docs/new"},
		{"with an empty name", "docs2", "docs2", "docs2/new"},
		{"in a folder with an empty name", "docs2//", "e", "docs2//new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service := &fakeBlobService{blobs: map[string]string{
				"docs/":           "",
				"docs/sub/":       "content",
				"docs/sub/b.txt":  "b",
				"docs/sub//b.txt": "b2",
				"docs2/c.txt":     "c",
				"docs2//e/f.txt":  "f",
				"docs2//d.txt":    "d",
			}}
			d := newTestDriver(t, service)
			folder := listed(t, d, tt.parent, tt.folder)
			want := map[string]string{}
			for name, content := range service.blobs {
				if rest, ok := strings.CutPrefix(name, folder.GetPath()); ok {
					name = tt.want + "/" + rest
				}
				want[name] = content
			}

			obj, err := d.Rename(context.Background(), folder, "new")
			if err != nil {
				t.Fatal(err)
			}
			if obj.GetPath() != tt.want {
				t.Errorf("path = %q, want %q", obj.GetPath(), tt.want)
			}
			if !maps.Equal(service.blobs, want) {
				t.Errorf("blobs = %q, want %q", service.blobs, want)
			}
		})
	}
}

func TestRenameToSameName(t *testing.T) {
	blobs := map[string]string{"docs/a.txt": "a", "top.txt": "top"}
	service := &fakeBlobService{blobs: maps.Clone(blobs)}
	d := newTestDriver(t, service)
	for _, name := range []string{"docs", "top.txt"} {
		if _, err := d.Rename(context.Background(), listed(t, d, "", name), name); err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(service.blobs, blobs) {
		t.Errorf("blobs = %q, want %q", service.blobs, blobs)
	}
}

func TestRemoveFolderWithEmptySubfolders(t *testing.T) {
	service := &fakeBlobService{blobs: map[string]string{"docs/file.txt": "f", "docs2/c.txt": "c"}}
	d := newTestDriver(t, service)
	ctx := context.Background()
	var parent model.Obj = &model.Object{IsFolder: true}
	for _, name := range []string{"docs", "sub", "deep"} {
		obj, err := d.MakeDir(ctx, parent, name)
		if err != nil {
			t.Fatal(err)
		}
		parent = obj
	}

	if err := d.Remove(ctx, listed(t, d, "", "docs")); err != nil {
		t.Fatal(err)
	}
	if got := service.names(); !slices.Equal(got, []string{"docs2/c.txt"}) {
		t.Errorf("blobs left = %q", got)
	}
}
