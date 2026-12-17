package micloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// IDs may be either JSON numbers or strings. Avoid loss of precision for
// values above JavaScript's safe integer range.
type record struct {
	ID                           json.Number
	Name, Type, SHA1             string
	Size, CreateTime, ModifyTime int64
	Storage                      struct {
		DownloadURL string
		ExpireAt    int64
	}
}

type object struct {
	model.Object
	kind string
}

func (r record) obj() (*object, error) {
	if r.ID == "" || r.Name == "" || r.Type == "" {
		return nil, errInvalidResponse
	}
	o := &object{kind: r.Type, Object: model.Object{
		ID: r.ID.String(), Name: r.Name, Size: r.Size, IsFolder: r.Type == "folder",
		Ctime: time.UnixMilli(r.CreateTime), Modified: time.UnixMilli(r.ModifyTime),
	}}
	if r.SHA1 != "" {
		o.HashInfo = utils.NewHashInfo(utils.SHA1, r.SHA1)
	}
	return o, nil
}

func checkName(name string) error {
	if name == "" || name == "." || name == ".." || name == "..." ||
		strings.Trim(name, " ") != name || strings.ContainsAny(name, "/\\:*?<>|\"\t\n\r\x00") ||
		len(name) > 381 || utf8.RuneCountInString(name) > 200 {
		return apiError(10002)
	}
	return nil
}

func (d *MiCloud) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	return d.session().list(ctx, dir)
}

func (s *driveSession) list(ctx context.Context, dir model.Obj) ([]model.Obj, error) {
	if !dir.IsDir() {
		return nil, errs.NotFolder
	}
	query := url.Values{"parentId": {dir.GetID()}, "limit": {"500"}, "type": {""}, "order": {"NAME"}, "reverse": {"true"}}
	var objects []model.Obj
	var last json.Number
	for n := 1; ; n++ {
		var page struct {
			Records []record
			HasMore bool
		}
		query.Set("pageNo", strconv.Itoa(n))
		if err := s.request(ctx, driveAPI+"folders/children?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Records {
			obj, err := item.obj()
			if err != nil {
				return nil, err
			}
			objects = append(objects, obj)
		}
		if !page.HasMore {
			return objects, nil
		}
		if len(page.Records) == 0 || page.Records[len(page.Records)-1].ID == last {
			return nil, errInvalidResponse
		}
		last = page.Records[len(page.Records)-1].ID
	}
}

func (s *driveSession) file(ctx context.Context, id string) (record, error) {
	var data record
	err := s.request(ctx, driveAPI+"files/"+url.PathEscape(id), nil, &data)
	return data, err
}

func (d *MiCloud) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	s := d.session()
	if file.IsDir() {
		return nil, errs.NotFile
	}
	data, err := s.file(ctx, file.GetID())
	if err != nil {
		return nil, err
	}
	target, err := url.Parse(data.Storage.DownloadURL)
	if err != nil || target.Scheme != "https" || target.User != nil || target.Host == "" {
		return nil, errInvalidResponse
	}
	link := &model.Link{URL: data.Storage.DownloadURL}
	if data.Storage.ExpireAt > 0 {
		lifetime := max(time.Minute, time.Until(time.UnixMilli(data.Storage.ExpireAt))-10*time.Minute)
		link.Expiration = &lifetime
	}
	return link, nil
}

func (d *MiCloud) MakeDir(ctx context.Context, parent model.Obj, name string) (model.Obj, error) {
	s := d.session()
	if err := checkName(name); err != nil {
		return nil, err
	}
	var folder record
	if err := s.request(ctx, driveAPI+"folders/create", url.Values{"name": {name}, "parentId": {parent.GetID()}}, &folder); err != nil {
		return nil, err
	}
	return folder.obj()
}

func objectOf(src model.Obj) object {
	for {
		switch v := src.(type) {
		case *object:
			return *v
		case model.ObjUnwrap:
			src = v.Unwrap()
		default:
			kind := "other"
			if src.IsDir() {
				kind = "folder"
			}
			return object{kind: kind, Object: model.Object{
				ID: src.GetID(), Name: src.GetName(), Size: src.GetSize(), IsFolder: src.IsDir(),
				Modified: src.ModTime(), Ctime: src.CreateTime(), HashInfo: src.GetHash(),
			}}
		}
	}
}

func (d *MiCloud) Rename(ctx context.Context, src model.Obj, name string) (model.Obj, error) {
	s := d.session()
	if err := checkName(name); err != nil {
		return nil, err
	}
	form := url.Values{"id": {src.GetID()}, "newName": {name}, "channel": {"WEB"}}
	if err := s.request(ctx, driveAPI+"records/rename", form, nil); err != nil {
		return nil, err
	}
	out := objectOf(src)
	out.Name, out.Path = name, ""
	return &out, nil
}

func (d *MiCloud) Move(ctx context.Context, src, dst model.Obj) (model.Obj, error) {
	s := d.session()
	// MiCloud silently picks a suffix on conflicts. Refuse that behavior so
	// the path AList caches is the one the user actually requested.
	items, err := s.list(ctx, dst)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if strings.EqualFold(item.GetName(), src.GetName()) {
			return nil, errConflict
		}
	}
	if err := s.manage(ctx, "MOVE", src, dst); err != nil {
		return nil, err
	}
	out := objectOf(src)
	out.Path = ""
	return &out, nil
}

func (d *MiCloud) Copy(ctx context.Context, src, dst model.Obj) (model.Obj, error) {
	// The task result does not include the new object's ID.
	return nil, d.session().manage(ctx, "COPY", src, dst)
}

func (d *MiCloud) Remove(ctx context.Context, src model.Obj) error {
	return d.session().manage(ctx, "DELETE", src, nil)
}

func (s *driveSession) manage(ctx context.Context, action string, src, dst model.Obj) error {
	obj := objectOf(src)
	op := map[string]string{"id": obj.ID, "type": obj.kind}
	if dst != nil {
		if !dst.IsDir() {
			return errs.NotFolder
		}
		if obj.ID == dst.GetID() {
			return apiError(11010)
		}
		op["parentId"] = dst.GetID()
	}
	encoded, err := json.Marshal([]map[string]string{op})
	if err != nil {
		return err
	}
	form := url.Values{"operateType": {action}, "operateRecords": {string(encoded)}}
	var task struct {
		TaskID   string
		Interval int64
	}
	if err := s.request(ctx, driveAPI+"records/filemanager", form, &task); err != nil {
		return err
	}
	if task.TaskID == "" {
		return errInvalidResponse
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	delay := time.Duration(max(100, min(task.Interval, 10000))) * time.Millisecond
	for {
		select {
		case <-s.lifetime.Done():
			return s.lifetime.Err()
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		var result struct {
			Status        string
			ErrCode       int
			FailedRecords []struct{ ErrCode int }
		}
		if err := s.request(ctx, driveAPI+"records/taskquery?taskId="+url.QueryEscape(task.TaskID), nil, &result); err != nil {
			return err
		}
		if result.Status == "RUNNING" {
			continue
		}
		// A SUCCESS task can still include failed items.
		if len(result.FailedRecords) != 0 {
			return apiError(result.FailedRecords[0].ErrCode)
		}
		if result.ErrCode != 0 {
			return apiError(result.ErrCode)
		}
		if result.Status != "SUCCESS" {
			return errors.New("MiCloud file operation failed")
		}
		return nil
	}
}
