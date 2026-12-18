package quark

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	streamPkg "github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
)

const (
	mkdirConflictMessage          = "file is doloading[同名冲突]"
	mkdirVisibilityAttempts       = 6
	mkdirVisibilityInitialBackoff = 200 * time.Millisecond
	mkdirVisibilityMaxBackoff     = 800 * time.Millisecond
	mkdirVisibilityMaxPages       = 1000
)

type QuarkOrUC struct {
	model.Storage
	Addition
	config driver.Config
	conf   Conf

	// client 为当前存储独立使用的客户端，关闭自动 Cookie jar
	client *resty.Client

	// cookieMu 保护 Cookie 的快照、被动更新和客户端初始化
	cookieMu sync.Mutex

	// qrClientFactory and qrPollInterval are test seams for the QR sign-in
	// flow (see login_flow.go).
	qrClientFactory func() *QRClient
	qrPollInterval  time.Duration
}

func (d *QuarkOrUC) Config() driver.Config {
	return d.config
}

func (d *QuarkOrUC) GetAddition() driver.Additional {
	return &d.Addition
}

func (d *QuarkOrUC) Init(ctx context.Context) error {
	// Init never signs in interactively: the QR sign-in runs on the storage
	// page (driver.Login, see login_flow.go) and saves the Cookie.
	if strings.TrimSpace(d.Cookie) == "" {
		return d.signInError("")
	}
	err := d.completeAuthenticatedInit(ctx)
	if isAuthError(err) {
		return d.signInError(err.Error())
	}
	return err
}

// signInError tells the admin how to give the storage working credentials.
func (d *QuarkOrUC) signInError(reason string) error {
	var msg string
	switch {
	case d.config.Name == "Quark" && reason == "":
		msg = "Quark is not signed in: edit the storage and sign in with the QR code on the storage page, or enter a Cookie"
	case d.config.Name == "Quark":
		msg = "the Quark Cookie is invalid or expired: edit the storage and sign in again with the QR code on the storage page, or enter a new Cookie"
	case reason == "":
		msg = "UC needs a Cookie: edit the storage and enter the Cookie of a signed-in drive.uc.cn browser session"
	default:
		msg = "the UC Cookie is invalid or expired: edit the storage and enter a new Cookie of a signed-in drive.uc.cn browser session"
	}
	if reason != "" {
		msg += " (" + reason + ")"
	}
	return errors.New(msg)
}

// isAuthError reports whether the provider rejected the Cookie.
func isAuthError(err error) bool {
	var pe *providerError
	if !errors.As(err, &pe) {
		return false
	}
	return pe.HTTPStatus == http.StatusUnauthorized || pe.Status == http.StatusUnauthorized || pe.Code == 31001
}

func (d *QuarkOrUC) completeAuthenticatedInit(ctx context.Context) error {
	if d.config.Name == "UC" {
		if d.UTDID == "" {
			d.UTDID = newUCDeviceID()
			op.MustSaveDriverStorage(d)
		}
		if _, err := ucDownloadToken(d.UTDID); err != nil {
			return err
		}
	}
	_, err := d.request("/config", http.MethodGet, nil, nil)
	if err == nil && d.AdditionVersion != 3 {
		if d.AdditionVersion < 2 {
			if !d.UseTransCodingAddress && len(d.DownProxyUrl) == 0 {
				d.WebProxy = true
				d.WebdavPolicy = "native_proxy"
			}
		}
		// 老存储没有这两个字段，补成原来的固定值，保持行为不变
		if d.DownConcurrency <= 0 {
			d.DownConcurrency = 3
		}
		if d.DownPartSize <= 0 {
			d.DownPartSize = 10
		}
		d.AdditionVersion = 3
		op.MustSaveDriverStorage(d)
	}
	return err
}

func (d *QuarkOrUC) Drop(ctx context.Context) error {
	return nil
}

func (d *QuarkOrUC) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	return d.GetFiles(dir.GetID())
}

func (d *QuarkOrUC) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	f := file.(*File)
	if d.UseTransCodingAddress && d.config.Name == "Quark" && f.Category == 1 && f.Size > 0 {
		link, err := d.getTranscodingLink(file)
		if err == nil {
			return link, nil
		}
		if strings.Contains(err.Error(), "plf_invalid") {
			log.Warnf("quark transcoding link invalid for %s, fallback to download link: %v", file.GetName(), err)
			return d.getDownloadLink(file)
		}
		return nil, err
	}
	return d.getDownloadLink(file)
}

func (d *QuarkOrUC) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	data := base.Json{
		"dir_init_lock": false,
		"dir_path":      "",
		"file_name":     dirName,
		"pdir_fid":      parentDir.GetID(),
	}
	_, err := d.request("/file", http.MethodPost, func(req *resty.Request) {
		req.SetContext(ctx).SetBody(data)
	}, nil)
	if err != nil && err.Error() != mkdirConflictMessage {
		return nil, err
	}

	// Quark may acknowledge a mkdir before /file/sort reflects the new
	// directory. Confirm visibility and return the verified object so op.MakeDir
	// can update an existing parent cache directly instead of immediately
	// re-listing the eventually-consistent backend.
	obj, _, visibilityErr := d.waitForDirVisible(ctx, parentDir.GetID(), dirName)
	if visibilityErr == nil {
		return obj, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		// Preserve the existing Quark conflict error when the directory cannot
		// be confirmed. A same-name conflict is only treated as success after
		// the matching directory is visible in the parent listing.
		return nil, err
	}

	// The create request itself succeeded. A bounded visibility miss (whether
	// caused by clean-but-stale listings or listing errors) must not turn that
	// successful create into a false failure. Returning nil,nil makes
	// op.MakeDir clear the parent cache, so later reads cannot remain pinned to
	// a stale listing.
	return nil, nil
}

func (d *QuarkOrUC) waitForDirVisible(ctx context.Context, parentID, dirName string) (model.Obj, bool, error) {
	backoff := mkdirVisibilityInitialBackoff
	var lastErr error
	listed := false
	for attempt := 0; attempt < mkdirVisibilityAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, listed, err
		}

		obj, err := d.findDir(ctx, parentID, dirName)
		if err == nil {
			lastErr = nil
			listed = true
			if obj != nil {
				return obj, true, nil
			}
		} else {
			lastErr = err
		}
		if attempt == mkdirVisibilityAttempts-1 {
			break
		}

		select {
		case <-ctx.Done():
			return nil, listed, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < mkdirVisibilityMaxBackoff {
			backoff *= 2
			if backoff > mkdirVisibilityMaxBackoff {
				backoff = mkdirVisibilityMaxBackoff
			}
		}
	}

	if lastErr != nil {
		return nil, listed, fmt.Errorf("failed to confirm created directory %q: %w", dirName, lastErr)
	}
	return nil, listed, fmt.Errorf("created directory %q did not become visible after %d attempts", dirName, mkdirVisibilityAttempts)
}

func (d *QuarkOrUC) findDir(ctx context.Context, parentID, dirName string) (model.Obj, error) {
	const size = 100
	query := map[string]string{
		"pdir_fid":             parentID,
		"_size":                strconv.Itoa(size),
		"_fetch_total":         "1",
		"fetch_all_file":       "1",
		"fetch_risk_file_name": "1",
	}
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if page > mkdirVisibilityMaxPages {
			return nil, fmt.Errorf("quark mkdir visibility listing exceeded %d pages for parent %s", mkdirVisibilityMaxPages, parentID)
		}

		query["_page"] = strconv.Itoa(page)
		var resp SortResp
		_, err := d.request("/file/sort", http.MethodGet, func(req *resty.Request) {
			req.SetContext(ctx).SetQueryParams(query)
		}, &resp)
		if err != nil {
			return nil, err
		}
		for i := range resp.Data.List {
			file := &resp.Data.List[i]
			file.FileName = html.UnescapeString(file.FileName)
			if !file.File && file.FileName == dirName {
				return file, nil
			}
		}

		if resp.Metadata.Total > 0 {
			if page*size >= resp.Metadata.Total {
				return nil, nil
			}
		} else if len(resp.Data.List) < size {
			return nil, nil
		}
	}
}

func (d *QuarkOrUC) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	data := base.Json{
		"action_type":  1,
		"exclude_fids": []string{},
		"filelist":     []string{srcObj.GetID()},
		"to_pdir_fid":  dstDir.GetID(),
	}
	_, err := d.request("/file/move", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, nil)
	return err
}

func (d *QuarkOrUC) Rename(ctx context.Context, srcObj model.Obj, newName string) error {
	data := base.Json{
		"fid":       srcObj.GetID(),
		"file_name": newName,
	}
	_, err := d.request("/file/rename", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, nil)
	return err
}

func (d *QuarkOrUC) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	return errs.NotSupport
}

func (d *QuarkOrUC) Remove(ctx context.Context, obj model.Obj) error {
	return d.removeReliable(ctx, obj)
}

// uploadedFileFromPre returns the exact FID allocated by upload/pre so op.Put
// can seed the parent cache after a successful upload. Quark directory listings
// can lag behind a completed upload; keeping this identity bridges that window
// for immediate follow-up operations such as WebDAV DELETE. If PRE did not
// provide a FID, preserve the old cache-clear behavior instead of inventing one.
func uploadedFileFromPre(pre UpPreResp, stream model.FileStreamer) model.Obj {
	if pre.Data.Fid == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	return &File{
		Fid:        pre.Data.Fid,
		FileName:   stream.GetName(),
		Size:       stream.GetSize(),
		File:       true,
		LCreatedAt: now,
		LUpdatedAt: now,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func (d *QuarkOrUC) Put(ctx context.Context, dstDir model.Obj, stream model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	md5Str, sha1Str := stream.GetHash().GetHash(utils.MD5), stream.GetHash().GetHash(utils.SHA1)
	var (
		md5  hash.Hash
		sha1 hash.Hash
	)
	writers := []io.Writer{}
	if len(md5Str) != utils.MD5.Width {
		md5 = utils.MD5.NewFunc()
		writers = append(writers, md5)
	}
	if len(sha1Str) != utils.SHA1.Width {
		sha1 = utils.SHA1.NewFunc()
		writers = append(writers, sha1)
	}

	if len(writers) > 0 {
		_, err := streamPkg.CacheFullInTempFileAndWriter(stream, io.MultiWriter(writers...))
		if err != nil {
			return nil, err
		}
		if md5 != nil {
			md5Str = hex.EncodeToString(md5.Sum(nil))
		}
		if sha1 != nil {
			sha1Str = hex.EncodeToString(sha1.Sum(nil))
		}
	}
	// pre
	pre, err := d.upPreReliable(ctx, stream, dstDir.GetID())
	if err != nil {
		return nil, err
	}
	uploadedObj := uploadedFileFromPre(pre, stream)
	log.Debugln("hash: ", md5Str, sha1Str)
	// hash
	finish, err := d.upHashReliable(ctx, md5Str, sha1Str, pre.Data.TaskId)
	if err != nil {
		return nil, err
	}
	if finish {
		return uploadedObj, nil
	}
	// part up
	total := stream.GetSize()
	left := total
	partSize := int64(pre.Metadata.PartSize)
	part := make([]byte, partSize)
	count := int(total / partSize)
	if total%partSize > 0 {
		count++
	}
	md5s := make([]string, 0, count)
	partNumber := 1
	for left > 0 {
		if utils.IsCanceled(ctx) {
			return nil, ctx.Err()
		}
		if left < partSize {
			part = part[:left]
		}
		n, err := io.ReadFull(stream, part)
		if err != nil {
			return nil, err
		}
		left -= int64(n)
		log.Debugf("left: %d", left)
		m, err := d.upPartReliable(ctx, pre, stream.GetMimetype(), partNumber, part)
		if err != nil {
			return nil, err
		}
		if m == "finish" {
			return uploadedObj, nil
		}
		md5s = append(md5s, m)
		partNumber++
		up(100 * float64(total-left) / float64(total))
	}
	if err := d.upCommitReliable(ctx, pre, md5s); err != nil {
		return nil, err
	}
	if err := d.upFinishReliable(ctx, pre, dstDir.GetID(), stream.GetName(), stream.GetSize()); err != nil {
		return nil, err
	}
	return uploadedObj, nil
}

var _ driver.Driver = (*QuarkOrUC)(nil)
