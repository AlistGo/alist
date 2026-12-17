package wps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
)

type Wps struct {
	model.Storage
	Addition

	client *http.Client
	active atomic.Pointer[driveSession]
}

// AList reuses the driver when editing a mount. Keep every page, retry and
// upload step on the same account, even while a new login is being installed.
type driveSession struct {
	Addition
	client   *http.Client
	login    loginState
	Modified time.Time
	lifetime context.Context
	stop     context.CancelFunc
}

func (d *Wps) activate(s *driveSession) {
	s.lifetime, s.stop = context.WithCancel(context.Background())
	if old := d.active.Swap(s); old != nil {
		old.stop()
	}
}

func (d *Wps) begin(ctx context.Context) (*driveSession, context.Context, context.CancelFunc) {
	s := d.active.Load()
	if s == nil {
		return nil, ctx, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	detach := context.AfterFunc(s.lifetime, cancel)
	return s, ctx, func() {
		detach()
		cancel()
	}
}

// The storage lifecycle formats the entire driver with %+v in debug logs.
func (d *Wps) String() string { return "WPS(" + d.MountPath + ")" }

func (d *Wps) Config() driver.Config          { return config }
func (d *Wps) GetAddition() driver.Additional { return &d.Addition }
func (d *Wps) Drop(context.Context) error {
	if old := d.active.Swap(nil); old != nil {
		old.stop()
	}
	d.Addition = Addition{}
	return nil
}

func (w *Wps) GetRoot(ctx context.Context) (model.Obj, error) {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return nil, errNotInitialized
	}
	defer done()
	root := &Obj{Object: model.Object{
		Name: "root", Path: "/", IsFolder: true, Modified: d.Modified, Ctime: d.Modified,
	}}
	// A configured root starts with a group name, followed by folders.
	for _, part := range strings.Split(strings.Trim(d.RootFolderPath, "/"), "/") {
		if part == "" {
			continue
		}
		children, err := d.list(ctx, root)
		if err != nil {
			return nil, err
		}
		var next *Obj
		for _, child := range children {
			if child.IsDir() && child.GetName() == part {
				next = child.(*Obj)
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf("WPS root directory %q not found", d.RootFolderPath)
		}
		root = next
	}
	root.Path = "/"
	return root, nil
}

func (d *driveSession) groups(ctx context.Context) ([]model.Obj, error) {
	endpoint := personalHost + "/api/v3/groups"
	if !d.isPersonal() {
		endpoint = fmt.Sprintf("%s/3rd/plus/groups/v1/companies/%d/users/self/groups/private", businessHost, d.login.CompanyID)
	}
	var result struct {
		Groups []groupInfo `json:"groups"`
	}
	if err := d.request(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
		return nil, err
	}
	objs := make([]model.Obj, 0, len(result.Groups))
	for _, g := range result.Groups {
		id := g.GroupID
		if d.isPersonal() {
			id = g.ID
		}
		if id == 0 {
			return nil, fmt.Errorf("WPS: missing group ID for %q", g.Name)
		}
		objs = append(objs, &Obj{
			Object: model.Object{
				ID: strconv.FormatInt(id, 10), Name: g.Name, Path: path.Join("/", g.Name), IsFolder: true,
				Modified: d.Modified, Ctime: d.Modified,
			},
			GroupID: id,
		})
	}
	return objs, nil
}

func (w *Wps) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return nil, errNotInitialized
	}
	defer done()
	return d.list(ctx, dir)
}

func (d *driveSession) list(ctx context.Context, dir model.Obj) ([]model.Obj, error) {
	parent, err := unwrap(dir)
	if err != nil {
		return nil, err
	}
	if !parent.IsDir() {
		return nil, errs.NotSupport
	}
	if parent.GroupID == 0 {
		return d.groups(ctx)
	}

	endpoint := d.driveURL(fmt.Sprintf("/api/v5/groups/%d/files?parentid=%d", parent.GroupID, parent.FileID))
	offset := 0
	var objects []model.Obj
	for {
		var page struct {
			Files      []fileInfo `json:"files"`
			NextOffset *int       `json:"next_offset"`
		}
		url := endpoint + "&offset=" + strconv.Itoa(offset)
		if err := d.request(ctx, http.MethodGet, url, nil, &page); err != nil {
			return nil, err
		}
		for _, f := range page.Files {
			if !f.Deleted && f.ID != 0 {
				objects = append(objects, f.object(parent, d.isPersonal()))
			}
		}
		if page.NextOffset == nil || *page.NextOffset == -1 {
			return objects, nil
		}
		if *page.NextOffset <= offset {
			return nil, fmt.Errorf("WPS pagination stalled at offset %d", offset)
		}
		offset = *page.NextOffset
	}
}

func (w *Wps) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return nil, errNotInitialized
	}
	defer done()
	node, err := unwrap(file)
	if err != nil || node.IsDir() || node.FileID == 0 {
		return nil, errs.NotSupport
	}
	if !node.CanDownload {
		return nil, errors.New("WPS: download permission denied")
	}
	endpoint := d.driveURL(fmt.Sprintf("/api/v5/groups/%d/files/%d/download?support_checksums=sha1", node.GroupID, node.FileID))
	var result struct {
		URL      string `json:"url"`
		FileInfo struct {
			URL string `json:"url"`
		} `json:"fileinfo"`
	}
	if err := d.request(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
		return nil, err
	}
	if result.URL == "" {
		result.URL = result.FileInfo.URL
	}
	if result.URL == "" {
		return nil, errors.New("WPS: empty download URL")
	}
	return &model.Link{
		URL:    result.URL,
		Header: http.Header{"User-Agent": {d.userAgent()}, "Referer": {d.driveHost()}},
	}, nil
}

func (w *Wps) MakeDir(ctx context.Context, dir model.Obj, name string) error {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return errNotInitialized
	}
	defer done()
	parent, err := destination(dir)
	if err != nil {
		return err
	}
	return d.request(ctx, http.MethodPost, d.driveURL("/api/v5/files/folder"), map[string]any{
		"groupid": parent.GroupID, "parentid": parent.FileID, "name": name,
	}, nil)
}

func (w *Wps) Rename(ctx context.Context, src model.Obj, name string) error {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return errNotInitialized
	}
	defer done()
	node, err := unwrap(src)
	if err != nil || node.FileID == 0 {
		return errs.NotSupport
	}
	endpoint := d.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/%d", node.GroupID, node.FileID))
	return d.request(ctx, http.MethodPut, endpoint, map[string]string{"fname": name}, nil)
}

func (d *Wps) Move(ctx context.Context, src, dst model.Obj) error {
	return d.batch(ctx, "move", src, dst)
}

func (d *Wps) Copy(ctx context.Context, src, dst model.Obj) error {
	return d.batch(ctx, "copy", src, dst)
}

func (d *Wps) Remove(ctx context.Context, obj model.Obj) error {
	return d.batch(ctx, "delete", obj, nil)
}

func (w *Wps) batch(ctx context.Context, op string, src, dst model.Obj) error {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return errNotInitialized
	}
	defer done()
	node, err := unwrap(src)
	if err != nil || node.FileID == 0 {
		return errs.NotSupport
	}
	body := map[string]any{"fileids": []int64{node.FileID}}
	if op != "delete" {
		parent, err := destination(dst)
		if err != nil {
			return err
		}
		body["target_groupid"] = parent.GroupID
		body["target_parentid"] = parent.FileID
	}
	if op == "copy" {
		body["groupid"] = node.GroupID
		body["duplicated_name_model"] = 1
	}

	endpoint := d.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/batch/%s", node.GroupID, op))
	// WPS serializes batch tasks. Only retry an explicit task-in-progress response.
	for attempt := 0; ; attempt++ {
		err := d.request(ctx, http.MethodPost, endpoint, body, nil)
		if !errors.Is(err, errTaskDuplicated) || attempt >= 30 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
