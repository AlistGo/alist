package icloud_drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdpath "path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/sign"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
)

type ICloudDrive struct {
	model.Storage
	Addition

	sess     *session
	authMu   sync.Mutex
	driveURL string
	docsURL  string
}

func (d *ICloudDrive) Config() driver.Config {
	return config
}

func (d *ICloudDrive) GetAddition() driver.Additional {
	return &d.Addition
}

// Init logs in. Because Apple requires 2FA, the first save usually ends with an
// error status asking for the code; the pending session is kept in AuthState and
// the second save (with two_fa_code filled in) completes the login.
// AList persists the Addition after Init, whether it succeeds or not.
func (d *ICloudDrive) Init(ctx context.Context) error {
	if strings.TrimSpace(d.AppleID) == "" || d.Password == "" {
		return errors.New("apple_id and password are required")
	}
	if d.ClientID == "" {
		d.ClientID = defaultClientID
	}
	if d.RootFolderID == "" {
		d.RootFolderID = rootDriveID
	}
	d.sess = newSession(d.ClientID)
	if d.Region == regionChina {
		_ = d.sess.setDomain("iCloud.com.cn")
	}

	code := strings.TrimSpace(d.TwoFACode)
	d.TwoFACode = ""

	// second step of the 2FA dance
	if code != "" && d.AuthState != "" {
		if err := d.finish2FA(ctx, code); err != nil {
			return err
		}
		return d.afterLogin(ctx)
	}
	d.AuthState = ""

	// reuse saved cookies
	if d.Cookies != "" {
		d.sess.Cookies = parseCookies(d.Cookies)
		d.sess.TrustToken = d.TrustToken
		if err := d.sess.validateSession(ctx); err == nil {
			return d.afterLogin(ctx)
		}
		d.sess.clearCookies()
	}

	// password (+ trust token) login
	err := d.passwordLogin(ctx)
	if errors.Is(err, errNeed2FA) {
		smsIndex := 0
		if l := strings.ToLower(code); strings.HasPrefix(l, "sms") {
			smsIndex = 1
			if n, e := strconv.Atoi(strings.TrimLeft(l[3:], ": ")); e == nil && n > 0 {
				smsIndex = n
			}
		}
		return d.start2FA(ctx, smsIndex)
	}
	if err != nil {
		return err
	}
	return d.afterLogin(ctx)
}

func (d *ICloudDrive) Drop(ctx context.Context) error {
	return nil
}

func (d *ICloudDrive) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	items, err := d.listFolder(ctx, dir.GetID())
	if err != nil {
		return nil, err
	}
	objs := make([]model.Obj, 0, len(items))
	dirPath := d.dirPath(dir)
	for _, it := range items {
		obj := toObj(it)
		obj.Path = childPath(dirPath, obj.Name)
		objs = append(objs, obj)
	}
	return objs, nil
}

func (d *ICloudDrive) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	// iCloud stores no content for empty files: it still hands out a signed
	// URL, but that answers 400 "File not found". The empty body is served by
	// AList itself; a redirect goes to the signed local proxy, as alias does.
	if file.GetSize() == 0 {
		if args.Redirect && args.HttpReq != nil && file.GetPath() != "" {
			p := stdpath.Join(d.GetStorage().MountPath, file.GetPath())
			return &model.Link{URL: fmt.Sprintf("%s/p%s?sign=%s",
				common.GetApiUrl(args.HttpReq), utils.EncodePath(p, true), sign.Sign(p))}, nil
		}
		return &model.Link{MFile: emptyFile{bytes.NewReader(nil)}}, nil
	}
	u, err := d.downloadURL(ctx, file.GetID())
	if err != nil {
		return nil, err
	}
	// signed URL on *.icloud-content.com, needs no cookies
	exp := 10 * time.Minute
	return &model.Link{URL: u, Expiration: &exp}, nil
}

func (d *ICloudDrive) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	it, err := d.createFolder(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, err
	}
	obj := toObj(it)
	obj.IsFolder = true
	if obj.Name == "" {
		obj.Name = dirName
	}
	obj.Path = childPath(d.dirPath(parentDir), obj.Name)
	return obj, nil
}

func (d *ICloudDrive) Move(ctx context.Context, srcObj, dstDir model.Obj) (model.Obj, error) {
	id := srcObj.GetID()
	it, err := d.itemOp(ctx, "/moveItems", etagOf(srcObj), func(etag string) any {
		return map[string]any{
			"destinationDrivewsId": dstDir.GetID(),
			"items":                []map[string]any{{"drivewsid": id, "etag": etag, "clientId": id}},
		}
	})
	if err != nil {
		return nil, err
	}
	obj := d.resultObj(it, srcObj, srcObj.GetName())
	obj.Path = childPath(d.dirPath(dstDir), obj.Name)
	return obj, nil
}

func (d *ICloudDrive) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	id := srcObj.GetID()
	it, err := d.itemOp(ctx, "/renameItems", etagOf(srcObj), func(etag string) any {
		return map[string]any{
			"items": []map[string]any{{"drivewsid": id, "name": newName, "etag": etag}},
		}
	})
	if err != nil {
		return nil, err
	}
	obj := d.resultObj(it, srcObj, newName)
	if p := srcObj.GetPath(); p != "" {
		obj.Path = childPath(stdpath.Dir(p), obj.Name)
	}
	return obj, nil
}

func (d *ICloudDrive) Copy(ctx context.Context, srcObj, dstDir model.Obj) (model.Obj, error) {
	// iCloud's copy endpoint does not work; AList falls back to download + upload
	return nil, errs.NotImplement
}

func (d *ICloudDrive) Remove(ctx context.Context, obj model.Obj) error {
	id := obj.GetID()
	_, err := d.itemOp(ctx, "/moveItemsToTrash", etagOf(obj), func(etag string) any {
		return map[string]any{
			"items": []map[string]any{{"drivewsid": id, "etag": etag, "clientId": id}},
		}
	})
	return err
}

func (d *ICloudDrive) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	reader := driver.NewLimitedUploadStream(ctx, &driver.ReaderUpdatingProgress{
		Reader:         file,
		UpdateProgress: up,
	})
	modTime := file.ModTime()
	if modTime.IsZero() {
		modTime = time.Now()
	}
	obj, err := d.upload(ctx, dstDir.GetID(), file.GetName(), file.GetSize(), modTime, reader)
	if err != nil {
		return nil, err
	}
	obj.Path = childPath(d.dirPath(dstDir), obj.Name)
	return obj, nil
}

// dirPath is the storage-relative path of a folder. AList leaves paths empty
// for drivers with a root ID, so the root is mapped to "/" and children get
// their paths from List. "" means unknown.
func (d *ICloudDrive) dirPath(dir model.Obj) string {
	if p := dir.GetPath(); p != "" {
		return p
	}
	if dir.GetID() == d.RootFolderID {
		return "/"
	}
	return ""
}

func childPath(dirPath, name string) string {
	if dirPath == "" {
		return ""
	}
	return stdpath.Join(dirPath, name)
}

// resultObj builds the object returned by move/rename from the API answer,
// falling back to the source object's metadata for fields the answer lacks.
func (d *ICloudDrive) resultObj(it *driveItem, src model.Obj, name string) *Object {
	obj := toObj(it)
	if obj.ID == "" {
		obj.ID = src.GetID()
	}
	if it.Name == "" {
		obj.Name = name
	}
	if obj.Size == 0 {
		obj.Size = src.GetSize()
	}
	if obj.Modified.IsZero() {
		obj.Modified = src.ModTime()
	}
	obj.IsFolder = src.IsDir()
	return obj
}

type emptyFile struct{ *bytes.Reader }

func (emptyFile) Close() error { return nil }

var _ driver.Driver = (*ICloudDrive)(nil)
var _ driver.MkdirResult = (*ICloudDrive)(nil)
var _ driver.MoveResult = (*ICloudDrive)(nil)
var _ driver.RenameResult = (*ICloudDrive)(nil)
var _ driver.Remove = (*ICloudDrive)(nil)
var _ driver.PutResult = (*ICloudDrive)(nil)
