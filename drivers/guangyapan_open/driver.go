package guangyapan_open

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	gy "github.com/okatu-loli/go-guangyapan-open"
)

type GuangYaPanOpen struct {
	model.Storage
	Addition
	client  *gy.Client
	rootID  string
	uploads sync.Map
}

func (d *GuangYaPanOpen) GetAddition() driver.Additional { return &d.Addition }
func (d *GuangYaPanOpen) Drop(context.Context) error     { return nil }

func (d *GuangYaPanOpen) Init(ctx context.Context) error {
	return d.initClient(ctx)
}

func (d *GuangYaPanOpen) initClient(ctx context.Context, options ...gy.Option) error {
	d.rootID = ""
	d.ClientID = strings.TrimSpace(d.ClientID)
	d.AccessToken = strings.TrimSpace(d.AccessToken)
	d.RefreshToken = strings.TrimSpace(d.RefreshToken)
	if d.ClientID == "" || d.AccessToken == "" && d.RefreshToken == "" {
		return errors.New("guangyapan open: client_id and an Open API access_token or refresh_token are required")
	}
	if d.PageSize == 0 {
		d.PageSize = 100
	}
	token := gy.Token{AccessToken: d.AccessToken, RefreshToken: d.RefreshToken}
	if d.ExpiresAt > 0 {
		token.ExpiresAt = time.Unix(d.ExpiresAt, 0)
	}
	opts := []gy.Option{gy.WithDeviceID(d.DeviceID), gy.WithTokenChange(func(t gy.Token) error {
		d.AccessToken = t.AccessToken
		d.RefreshToken = t.RefreshToken
		d.ExpiresAt = t.ExpiresAt.Unix()
		if err := op.SaveDriverStorage(d); err != nil {
			return errors.New("guangyapan open: could not persist refreshed credentials")
		}
		return nil
	})}
	d.client = gy.New(d.ClientID, token, append(opts, options...)...)
	info, err := d.client.User.Info(ctx)
	if err != nil {
		return translate(err)
	}
	if info.ID == "" {
		return errors.New("guangyapan open: missing user ID")
	}
	if info.VIPStatus != 2 {
		return errors.New("guangyapan open: active membership required")
	}
	root := ""
	for _, name := range strings.Split(strings.Trim(d.RootPath, "/"), "/") {
		if name == "" {
			continue
		}
		if name == "." || name == ".." {
			return errs.RelativePath
		}
		files, err := d.list(ctx, root)
		if err != nil {
			return err
		}
		found := ""
		for _, f := range files {
			if f.IsDir() && f.Name == name {
				if found != "" {
					return fmt.Errorf("guangyapan open: ambiguous folder %q", name)
				}
				found = f.ID
			}
		}
		if found == "" {
			return fmt.Errorf("guangyapan open: root folder %q: %w", name, errs.ObjectNotFound)
		}
		root = found
	}
	d.rootID = root
	return nil
}

func translate(err error) error {
	switch {
	case err == nil:
		return nil
	case gy.IsCode(err, 123):
		return errors.New("guangyapan open: app permission not enabled (123)")
	case gy.IsCode(err, 430):
		return errors.New("guangyapan open: active membership required (430)")
	case gy.IsCode(err, 146), gy.IsCode(err, 149):
		return errs.ObjectNotFound
	}
	return err
}

func (d *GuangYaPanOpen) GetRoot(context.Context) (model.Obj, error) {
	return &model.Object{ID: d.rootID, Path: "/", Name: "root", IsFolder: true, Modified: d.Modified}, nil
}

func (d *GuangYaPanOpen) list(ctx context.Context, id string) ([]gy.File, error) {
	files, err := d.client.File.ListAll(ctx, gy.ListOptions{ParentID: id, PageSize: d.PageSize, OrderBy: d.OrderBy, SortType: d.SortType})
	return files, translate(err)
}

func unix(seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func object(f gy.File) model.Obj {
	obj := model.Object{ID: f.ID, Name: f.Name, Size: f.Size, IsFolder: f.IsDir(), Modified: unix(f.UTime), Ctime: unix(f.CTime)}
	if obj.Modified.IsZero() {
		obj.Modified = obj.Ctime
	}
	if f.Thumbnail != "" {
		return &model.ObjThumb{Object: obj, Thumbnail: model.Thumbnail{Thumbnail: f.Thumbnail}}
	}
	return &obj
}

func (d *GuangYaPanOpen) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	files, err := d.list(ctx, dir.GetID())
	if err != nil {
		return nil, err
	}
	objs := make([]model.Obj, 0, len(files))
	for _, f := range files {
		objs = append(objs, object(f))
	}
	return objs, nil
}

func (d *GuangYaPanOpen) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errs.NotFile
	}
	link, err := d.client.File.DownloadURL(ctx, file.GetID())
	if err != nil {
		return nil, translate(err)
	}
	// Do not forward API authentication headers to signed CDN URLs or cache them across callers.
	return &model.Link{URL: link.SignedURL}, nil
}

func (d *GuangYaPanOpen) MakeDir(ctx context.Context, parent model.Obj, name string) (model.Obj, error) {
	if !d.EnableWrite {
		return nil, errs.PermissionDenied
	}
	f, err := d.client.File.Mkdir(ctx, parent.GetID(), name, true)
	if err != nil {
		return nil, translate(err)
	}
	return object(*f), nil
}

func (d *GuangYaPanOpen) Rename(ctx context.Context, src model.Obj, name string) error {
	if !d.EnableWrite {
		return errs.PermissionDenied
	}
	return translate(d.client.File.Rename(ctx, src.GetID(), name))
}

func (d *GuangYaPanOpen) Move(ctx context.Context, src, dst model.Obj) error {
	if !d.EnableWrite {
		return errs.PermissionDenied
	}
	taskID, err := d.client.File.Move(ctx, []string{src.GetID()}, dst.GetID())
	if err != nil {
		return translate(err)
	}
	return translate(d.client.File.WaitMove(ctx, taskID))
}

// A distinct error prevents the same-storage copy path from silently re-uploading files.
func (d *GuangYaPanOpen) Copy(context.Context, model.Obj, model.Obj) error {
	return errors.New("guangyapan open: server-side copy is unavailable")
}

var _ driver.Driver = (*GuangYaPanOpen)(nil)
var _ driver.GetRooter = (*GuangYaPanOpen)(nil)
var _ driver.MkdirResult = (*GuangYaPanOpen)(nil)
