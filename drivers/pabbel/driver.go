package pabbel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
)

type Addition struct {
	driver.RootID
	Cookie    string `json:"cookie" required:"true" help:"Paste the Cookie request header value from drive.pabbel.com/api/drive while signed in."`
	AccountID string `json:"account_id" help:"Optional X-Pabbel-Account header for a specific signed-in account"`
}

// Read mounts created before the Cookie field was renamed. Only emit "cookie".
func (a *Addition) UnmarshalJSON(data []byte) error {
	type fields Addition
	var saved struct {
		fields
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	*a = Addition(saved.fields)
	if a.Cookie == "" {
		a.Cookie = saved.Password
	}
	return nil
}

type Drive struct {
	model.Storage
	Addition
	client     *http.Client
	refreshMu  sync.Mutex
	generation uint64
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &Drive{} })
}

func (d *Drive) Config() driver.Config {
	return driver.Config{
		Name: "Pabbel Drive", DefaultRoot: "0", OnlyProxy: true, LocalSort: true,
		CheckStatus: true, Alert: "info|Sign in at https://drive.pabbel.com/ to get your Cookie. Root folder ID 0 opens My Drive.",
	}
}

func (d *Drive) GetAddition() driver.Additional { return &d.Addition }

func (d *Drive) Init(ctx context.Context) error {
	d.RootFolderID = strings.TrimSpace(d.RootFolderID)
	if d.RootFolderID == "" {
		d.RootFolderID = "0"
	}
	if _, err := folderID(d.RootFolderID); err != nil {
		return err
	}
	if err := d.initClient(); err != nil {
		return err
	}
	_, err := d.list(ctx, d.RootFolderID)
	return err
}

func (d *Drive) Drop(context.Context) error { return nil }

func positiveID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != s {
		return 0, errors.New("invalid Pabbel Drive item ID")
	}
	return id, nil
}

// The API uses the string "null" in the query and JSON null in writes.
func folderID(s string) (any, error) {
	if s == "0" {
		return nil, nil
	}
	return positiveID(s)
}

type item struct {
	ID      json.Number `json:"id"`
	Name    string      `json:"name"`
	Type    string      `json:"type"`
	Key     string      `json:"storage_key"`
	Size    json.Number `json:"size"`
	Created string      `json:"created_at"`
	Updated string      `json:"updated_at"`
}

func (d *Drive) list(ctx context.Context, id string) ([]item, error) {
	parent, err := folderID(id)
	if err != nil {
		return nil, err
	}
	if parent == nil {
		id = "null"
	}
	var files []item
	if err := d.api(ctx, http.MethodGet, "/api/drive?parentId="+id, nil, &files); err != nil {
		return nil, err
	}
	if files == nil {
		return nil, errors.New("expected a Pabbel Drive folder listing")
	}
	return files, nil
}

type object struct {
	model.Object
	kind string
}

func (d *Drive) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	files, err := d.list(ctx, dir.GetID())
	if err != nil {
		return nil, err
	}
	objects := make([]model.Obj, 0, len(files))
	for _, f := range files {
		if _, err := positiveID(f.ID.String()); err != nil {
			return nil, err
		}
		if f.Name == "" || f.Name == "." || f.Name == ".." || strings.ContainsAny(f.Name, "/\\\x00") {
			return nil, errors.New("invalid Pabbel Drive file name")
		}
		var size int64
		if f.Size != "" {
			size, err = f.Size.Int64()
			if err != nil || size < 0 {
				return nil, errors.New("invalid Pabbel Drive file size")
			}
		}
		created, _ := time.Parse(time.RFC3339Nano, f.Created)
		updated, err := time.Parse(time.RFC3339Nano, f.Updated)
		if err != nil {
			updated = created
		}
		objects = append(objects, &object{Object: model.Object{
			ID: f.ID.String(), Name: f.Name, Path: f.Key, IsFolder: f.Type == "folder",
			Size: size, Modified: updated, Ctime: created,
		}, kind: f.Type})
	}
	return objects, nil
}

var exportFormat = map[string]string{"doc": "docx", "sheet": "xlsx", "slides": "pptx", "form": "xlsx"}

func (d *Drive) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errors.New("cannot download a folder")
	}
	target := &url.URL{Scheme: "https", Host: host}
	if obj, ok := file.(*object); ok && exportFormat[obj.kind] != "" {
		if _, err := positiveID(file.GetID()); err != nil {
			return nil, err
		}
		target.Path = "/api/drive/" + file.GetID() + "/export"
		target.RawQuery = "format=" + exportFormat[obj.kind]
	} else {
		key := file.GetPath()
		for _, part := range strings.Split(key, "/") {
			if part == "" || part == "." || part == ".." || strings.Contains(part, "\\") {
				return nil, errors.New("invalid Pabbel Drive storage key")
			}
		}
		target.Path = "/f/" + key
		target.RawQuery = "download=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	d.headers(req)
	for _, cookie := range d.client.Jar.Cookies(target) {
		req.AddCookie(cookie)
	}
	return &model.Link{URL: target.String(), Header: req.Header}, nil
}

func (d *Drive) MakeDir(ctx context.Context, dir model.Obj, name string) error {
	if err := utils.ValidateNameComponent(name); err != nil {
		return err
	}
	parent, err := folderID(dir.GetID())
	if err != nil {
		return err
	}
	return d.api(ctx, http.MethodPost, "/api/drive", params{"parentId": parent, "name": name}, nil)
}

func (d *Drive) Rename(ctx context.Context, src model.Obj, name string) error {
	if err := utils.ValidateNameComponent(name); err != nil {
		return err
	}
	id, err := positiveID(src.GetID())
	if err != nil {
		return err
	}
	return d.api(ctx, http.MethodPatch, "/api/drive/rename", params{"id": id, "newName": name}, nil)
}

func (d *Drive) transfer(ctx context.Context, src, dst model.Obj, action string) error {
	id, err := positiveID(src.GetID())
	if err != nil {
		return err
	}
	parent, err := folderID(dst.GetID())
	if err != nil {
		return err
	}
	body := params{"itemIds": []int64{id}, "targetParentId": parent}
	if action == "copy" {
		var result struct{ Copied, Skipped int }
		if err := d.api(ctx, http.MethodPost, "/api/drive/copy", body, &result); err != nil {
			return err
		}
		if result.Copied == 0 || result.Skipped > 0 {
			return errors.New("Pabbel Drive skipped the copy")
		}
		return nil
	}
	return d.api(ctx, http.MethodPost, "/api/drive/move", body, nil)
}

func (d *Drive) Move(ctx context.Context, src, dst model.Obj) error {
	return d.transfer(ctx, src, dst, "move")
}

func (d *Drive) Copy(ctx context.Context, src, dst model.Obj) error {
	return d.transfer(ctx, src, dst, "copy")
}

func (d *Drive) Remove(ctx context.Context, src model.Obj) error {
	id, err := positiveID(src.GetID())
	if err != nil {
		return err
	}
	// DELETE /api/drive/{id} moves an item to trash. Never empty the trash.
	return d.api(ctx, http.MethodDelete, fmt.Sprintf("/api/drive/%d", id), nil, nil)
}
