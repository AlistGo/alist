package vivo_cloud

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
)

const (
	listPageSize    = 50
	listMaxPages    = 10000
	defaultPartSize = 4 << 20
	taskTimeout     = 2 * time.Minute
	// tokenMargin is how long before it expires an STS token is replaced.
	tokenMargin = time.Minute
)

// STS token types: 1 for listing and uploading, 2 for downloading.
const (
	tokenList     = 1
	tokenDownload = 2
)

type stsToken struct {
	value   string
	expires time.Time
}

type VivoCloud struct {
	model.Storage
	Addition

	client *http.Client
	// save stores the Addition; tests replace it.
	save func()

	mu       sync.Mutex
	ready    bool
	jar      *cookieJar
	tokens   map[int]stsToken
	domain   string
	partSize int64
}

func (d *VivoCloud) Config() driver.Config {
	return config
}

func (d *VivoCloud) GetAddition() driver.Additional {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.ready {
		// AList deserializes the settings into the driver before Init.
		return &d.Addition
	}
	snapshot := d.Addition
	return &snapshot
}

func (d *VivoCloud) Init(ctx context.Context) error {
	cookie := strings.TrimSpace(d.Cookie)
	if cookie == "" {
		return errNotSignedIn
	}
	if d.RootFolderID == "" {
		d.RootFolderID = rootID
	}
	if d.client == nil {
		d.client = &http.Client{
			Timeout:       10 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if d.save == nil {
		d.save = func() { op.MustSaveDriverStorage(d) }
	}
	d.mu.Lock()
	d.jar = parseCookies(cookie)
	d.tokens = map[int]stsToken{}
	d.partSize = defaultPartSize
	d.mu.Unlock()

	info, err := d.userInfo(ctx)
	if err != nil {
		return err
	}
	if info.Domain == "" {
		// a new vivo Cloud user: the web app sets the drive up first
		if err := d.get(ctx, "/api/webdisk/user/initUser.do", nil, nil); err != nil {
			return err
		}
		if info, err = d.userInfo(ctx); err != nil {
			return err
		}
	}
	// The web app only reads userInfo.domain to tell a new user (empty) from
	// one whose drive is set up; vivo may answer a placeholder such as
	// "DUMMY". Files carry their own download host and uploads get theirs
	// from pre.do, so a host here is only a fallback for links.
	var fallback string
	if u, err := url.Parse(strings.TrimRight(info.Domain, "/")); err == nil && trustedURL(u) {
		fallback = u.String()
	}
	var cfg configData
	if d.get(ctx, "/api/webdisk/meta/getCfg.do", nil, &cfg) == nil && cfg.PartSize > 0 {
		d.mu.Lock()
		d.partSize = cfg.PartSize
		d.mu.Unlock()
	}
	d.mu.Lock()
	d.domain = fallback
	d.ready = true
	d.mu.Unlock()
	return nil
}

func (d *VivoCloud) Drop(context.Context) error {
	d.mu.Lock()
	d.ready = false
	d.tokens = nil
	d.mu.Unlock()
	return nil
}

func (d *VivoCloud) userInfo(ctx context.Context) (userInfo, error) {
	var info userInfo
	err := d.get(ctx, "/api/webdisk/user/userInfo.do", nil, &info)
	return info, err
}

// token returns an STS token of kind that is valid for a while.
func (d *VivoCloud) token(ctx context.Context, kind int) (stsToken, error) {
	d.mu.Lock()
	t, ok := d.tokens[kind]
	d.mu.Unlock()
	if ok && time.Until(t.expires) > tokenMargin {
		return t, nil
	}
	var data stsTokenData
	query := url.Values{"tokenType": {strconv.Itoa(kind)}}
	if err := d.get(ctx, "/api/webdisk/user/getStsToken.do", query, &data); err != nil {
		return stsToken{}, err
	}
	if data.StsToken == "" {
		return stsToken{}, errBadResponse
	}
	life := time.Duration(data.StsRemaining) * time.Millisecond
	if life <= tokenMargin {
		life = 2 * tokenMargin
	}
	t = stsToken{value: data.StsToken, expires: time.Now().Add(life)}
	d.mu.Lock()
	if d.tokens != nil {
		d.tokens[kind] = t
	}
	d.mu.Unlock()
	return t, nil
}

func (d *VivoCloud) fileDomain(o model.Obj) string {
	if obj, ok := o.(*object); ok && obj.domain != "" {
		if u, err := url.Parse(strings.TrimRight(obj.domain, "/")); err == nil && trustedURL(u) {
			return u.String()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.domain
}

func (d *VivoCloud) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	if !dir.IsDir() {
		return nil, errs.NotFolder
	}
	token, err := d.token(ctx, tokenList)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"stsToken": {token.value},
		"pageSize": {strconv.Itoa(listPageSize)},
		"sortType": {"6"},
		"preName":  {""},
		"preIsDir": {""},
	}
	if id := dir.GetID(); id == rootID || id == "" {
		query.Set("dirId", "")
		query.Set("category", "all")
	} else {
		query.Set("dirId", id)
	}
	var objs []model.Obj
	seen := map[string]bool{}
	// Adjacent pages can overlap completely. Only a repeated cursor means
	// the same page would be requested again.
	type cursor struct{ name, isDir, modified, metaType, size, id text }
	cursors := make(map[cursor]bool)
	for range listMaxPages {
		var page listPage
		if err := d.get(ctx, "/api/webdisk/meta/metaListByDir.do", query, &page); err != nil {
			return nil, err
		}
		for _, m := range page.MetaList {
			o, err := m.object()
			if err != nil {
				return nil, err
			}
			if seen[o.ID] {
				continue
			}
			seen[o.ID] = true
			objs = append(objs, o)
		}
		if !page.HasMore {
			return objs, nil
		}
		if len(page.MetaList) == 0 {
			return nil, errors.New("vivo Cloud sent an empty folder page with more results pending")
		}
		// The next page starts after the last item of this one. The web
		// app URL-encodes the name itself before the query is encoded.
		last := page.MetaList[len(page.MetaList)-1]
		next := cursor{page.PreName, page.PreIsDir, page.PreModifiedTime, last.MetaType, last.TotalSize, last.MetaID}
		if next.modified == "" {
			next.modified = last.ModifiedTime
		}
		if cursors[next] {
			return nil, errors.New("vivo Cloud folder listing does not advance")
		}
		cursors[next] = true
		query.Set("preName", encodeURIComponent(string(next.name)))
		query.Set("preIsDir", string(next.isDir))
		setOrDelete(query, "preModifiedTime", string(next.modified))
		setOrDelete(query, "preMetaType", string(next.metaType))
		setOrDelete(query, "preSize", string(next.size))
		setOrDelete(query, "preMetaId", string(next.id))
	}
	return nil, errors.New("vivo Cloud folder listing does not end")
}

func setOrDelete(q url.Values, key, value string) {
	if value == "" {
		q.Del(key)
		return
	}
	q.Set(key, value)
}

func (d *VivoCloud) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errs.NotFile
	}
	token, err := d.token(ctx, tokenDownload)
	if err != nil {
		return nil, err
	}
	domain := d.fileDomain(file)
	if domain == "" {
		return nil, errBadResponse
	}
	query := url.Values{"stsToken": {token.value}, "metaId": {file.GetID()}}
	exp := time.Until(token.expires) - tokenMargin
	return &model.Link{
		URL:        domain + "/api/file/webdisk/download.do?" + query.Encode(),
		Header:     http.Header{"User-Agent": {userAgent}, "Referer": {"https://yun.vivo.com.cn/"}},
		Expiration: &exp,
	}, nil
}

func (d *VivoCloud) MakeDir(ctx context.Context, parent model.Obj, name string) (model.Obj, error) {
	var m meta
	err := d.post(ctx, "/api/webdisk/meta/createFolder.do", map[string]any{
		"parentPathMetaId": folderID(parent),
		"name":             name,
		"forbidDuplicate":  true,
	}, &m)
	if err != nil {
		return nil, err
	}
	if m.FileName == "" {
		m.FileName = name
	}
	m.Dir = "true"
	if m.ModifiedTime == "" {
		m.ModifiedTime = text(strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	return m.object()
}

func folderID(o model.Obj) string {
	if id := o.GetID(); id != "" {
		return id
	}
	return rootID
}

func (d *VivoCloud) Rename(ctx context.Context, src model.Obj, name string) (model.Obj, error) {
	version := ""
	if o, ok := src.(*object); ok {
		version = o.version
	}
	var task text
	err := d.post(ctx, "/api/webdisk/meta/metaRename.do", map[string]any{
		"metaId":          src.GetID(),
		"fileName":        name,
		"version":         version,
		"dir":             src.IsDir(),
		"forbidDuplicate": true,
	}, &task)
	if err != nil {
		return nil, err
	}
	p, err := d.waitTask(ctx, task)
	if err != nil {
		return nil, err
	}
	o := &object{Object: model.Object{
		ID: src.GetID(), Name: name, Size: src.GetSize(), IsFolder: src.IsDir(),
		Modified: src.ModTime(), Ctime: src.CreateTime(),
	}}
	if old, ok := src.(*object); ok {
		o.metaType, o.domain, o.version = old.metaType, old.domain, old.version
	}
	if p.Data != nil {
		if p.Data.FileName != "" {
			o.Name = unescape.Replace(p.Data.FileName)
		}
		if p.Data.Version != "" {
			o.version = string(p.Data.Version)
		}
		if ms := p.Data.ModifiedTime.int64(); ms > 0 {
			o.Modified = time.UnixMilli(ms)
		}
	}
	return o, nil
}

// item is how move and remove name a file: its ID and version.
func item(o model.Obj, extra string, value int) map[string]any {
	m := map[string]any{"metaId": o.GetID(), extra: value}
	if obj, ok := o.(*object); ok {
		m["version"] = obj.version
	} else {
		m["version"] = ""
	}
	return m
}

func (d *VivoCloud) Move(ctx context.Context, src, dst model.Obj) error {
	var task text
	err := d.post(ctx, "/api/webdisk/meta/metaMove.do", map[string]any{
		"destDirectoryMetaId": folderID(dst),
		"sourceMetaIdList":    []map[string]any{item(src, "operate", 1)},
	}, &task)
	if err != nil {
		return err
	}
	_, err = d.waitTask(ctx, task)
	return err
}

// Remove moves to the vivo Cloud recycle bin, like the web app's delete.
func (d *VivoCloud) Remove(ctx context.Context, obj model.Obj) error {
	var task text
	err := d.post(ctx, "/api/webdisk/meta/moveToTrash.do", map[string]any{
		"data": []map[string]any{item(obj, "removeStatus", 4)},
	}, &task)
	if err != nil {
		return err
	}
	_, err = d.waitTask(ctx, task)
	return err
}

// waitTask polls a rename, move or delete task until it finishes.
func (d *VivoCloud) waitTask(ctx context.Context, task text) (taskProgress, error) {
	if task == "" {
		return taskProgress{}, errBadResponse
	}
	ctx, cancel := context.WithTimeout(ctx, taskTimeout)
	defer cancel()
	for {
		var p taskProgress
		if err := d.get(ctx, "/api/webdisk/meta/progress.do", url.Values{"taskId": {string(task)}}, &p); err != nil {
			return p, err
		}
		if p.Finish {
			if p.failed() {
				return p, errors.New("vivo Cloud could not finish the operation")
			}
			return p, nil
		}
		wait := min(max(time.Duration(p.SuggestWaitMill)*time.Millisecond, 200*time.Millisecond), 3*time.Second)
		select {
		case <-ctx.Done():
			return p, ctx.Err()
		case <-time.After(wait):
		}
	}
}

var (
	_ driver.Driver       = (*VivoCloud)(nil)
	_ driver.MkdirResult  = (*VivoCloud)(nil)
	_ driver.RenameResult = (*VivoCloud)(nil)
	_ driver.Move         = (*VivoCloud)(nil)
	_ driver.Remove       = (*VivoCloud)(nil)
	_ driver.PutResult    = (*VivoCloud)(nil)
)
