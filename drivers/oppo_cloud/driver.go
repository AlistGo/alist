package oppo_cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/http_range"
)

// OPPOCloud is the "云盘" (cloud drive) of OPPO Cloud / HeyTap Cloud as the
// web version at cloud.oppo.com shows it. The web version can list,
// download and delete; it has no upload, folder creation, rename or move.
type OPPOCloud struct {
	model.Storage
	Addition

	mu   sync.Mutex // guards Addition.Cookie and sess
	sess *session
}

// session is one signed-in web session. AList reuses the driver when the
// storage is edited (Drop, then new settings, then Init), so operations take
// the session they started with.
type session struct {
	jar      http.CookieJar
	client   *http.Client // API requests
	download *http.Client // file downloads, no overall timeout
}

func (d *OPPOCloud) session() (*session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sess == nil {
		return nil, errNotSignedIn
	}
	return d.sess, nil
}

// String keeps the session cookie out of logs: the storage lifecycle logs
// drivers with %+v in debug mode.
func (d *OPPOCloud) String() string { return "OPPOCloud(" + d.MountPath + ")" }

func (d *OPPOCloud) Config() driver.Config {
	return config
}

func (d *OPPOCloud) GetAddition() driver.Additional {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sess == nil {
		// AList fills the settings in through this pointer before Init
		return &d.Addition
	}
	snapshot := d.Addition
	return &snapshot
}

func (d *OPPOCloud) Init(ctx context.Context) error {
	if d.RootFolderID == "" {
		d.RootFolderID = config.DefaultRoot
	}
	if strings.TrimSpace(d.Cookie) == "" {
		return errNotSignedIn
	}
	jar, err := decodeCookies(d.Cookie)
	if err != nil || cookieValue(jar, tokenKey) == "" {
		return errNotSignedIn
	}
	s := &session{jar: jar, client: newClient(jar, 30*time.Second), download: newClient(nil, 0)}
	// one page of the root folder tells whether the session still works
	if _, _, err = d.listPage(ctx, s, d.RootFolderID, listCursor{lastID: "0", inquiryIsDir: "true", updatedTime: "0"}); err != nil {
		if strings.Contains(err.Error(), "HTTP 401") {
			if st, stErr := cloudDeviceStatus(ctx, s.client, s.jar); stErr == nil && st.Valid && !st.TrustedDevice {
				return errUntrustedDevice
			}
		}
		return err
	}
	d.mu.Lock()
	d.sess = s
	d.mu.Unlock()
	d.saveCookies(s) // keep a cookie renewed by the check above
	return nil
}

func (d *OPPOCloud) Drop(ctx context.Context) error {
	d.mu.Lock()
	d.sess = nil
	d.mu.Unlock()
	return nil
}

// saveCookies stores the session again when the drive API renewed a cookie.
func (d *OPPOCloud) saveCookies(s *session) {
	cookies := encodeCookies(s.jar)
	if cookieValue(s.jar, tokenKey) == "" {
		return
	}
	d.mu.Lock()
	// only the mounted session may write the settings
	changed := d.sess == s && cookies != d.Cookie
	if changed {
		d.Cookie = cookies
	}
	d.mu.Unlock()
	if changed && d.ID != 0 {
		op.MustSaveDriverStorage(d)
	}
}

type item struct {
	GlobalID   flexString `json:"globalId"`
	ParentID   flexString `json:"parentId"`
	Name       string     `json:"name"`
	Size       flexString `json:"size"`
	ItemIsDir  bool       `json:"itemIsDir"`
	UpdateTime flexString `json:"updateTime"`
}

// object remembers the parent folder: the download needs it.
type object struct {
	model.Object
	parentID string
}

func (it item) obj(parentID string) *object {
	if it.ParentID != "" {
		parentID = string(it.ParentID)
	}
	o := &object{parentID: parentID, Object: model.Object{
		ID:       string(it.GlobalID),
		Name:     it.Name,
		IsFolder: it.ItemIsDir,
	}}
	if !it.ItemIsDir {
		o.Size = it.Size.int64()
	}
	if ms := it.UpdateTime.int64(); ms > 0 {
		o.Modified = time.UnixMilli(ms)
		o.Ctime = o.Modified
	}
	return o
}

type listCursor struct {
	lastID, inquiryIsDir, updatedTime string
}

type listPage struct {
	Final bool `json:"final"`
	Page  struct {
		LastID           flexString `json:"lastId"`
		NextInquiryIsDir flexString `json:"nextInquiryIsDir"`
		UpdatedTime      flexString `json:"updatedTime"`
	} `json:"page"`
	ItemList []item `json:"itemList"`
}

func (d *OPPOCloud) listPage(ctx context.Context, s *session, parentID string, cur listCursor) ([]item, *listCursor, error) {
	var res driveResult
	err := d.restPost(ctx, s, "/drive/pc/listByUpdate", url.Values{
		"parentId":     {parentID},
		"lastId":       {cur.lastID},
		"inquiryIsDir": {cur.inquiryIsDir},
		"updatedTime":  {cur.updatedTime},
	}, &res)
	if err != nil {
		return nil, nil, err
	}
	if err := res.err(); err != nil {
		return nil, nil, err
	}
	var page listPage
	if err := json.Unmarshal(res.Data, &page); err != nil {
		return nil, nil, fmt.Errorf("OPPO Cloud sent an unexpected folder listing: %w", err)
	}
	if page.Final {
		return page.ItemList, nil, nil
	}
	next := &listCursor{
		lastID:       string(page.Page.LastID),
		inquiryIsDir: string(page.Page.NextInquiryIsDir),
		updatedTime:  string(page.Page.UpdatedTime),
	}
	if *next == (listCursor{}) {
		return nil, nil, errors.New("OPPO Cloud sent no cursor for the next folder page")
	}
	if next.inquiryIsDir == "" {
		next.inquiryIsDir = "false"
	}
	return page.ItemList, next, nil
}

const maxListPages = 10000

func (d *OPPOCloud) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	if !dir.IsDir() {
		return nil, errs.NotFolder
	}
	s, err := d.session()
	if err != nil {
		return nil, err
	}
	cur := &listCursor{lastID: "0", inquiryIsDir: "true", updatedTime: "0"}
	cursors := make(map[listCursor]bool)
	seen := map[string]bool{}
	var objs []model.Obj
	for n := 0; cur != nil; n++ {
		if n >= maxListPages {
			return nil, errors.New("OPPO Cloud folder listing does not end")
		}
		if cursors[*cur] {
			return nil, errors.New("OPPO Cloud folder listing does not advance")
		}
		cursors[*cur] = true
		items, next, err := d.listPage(ctx, s, dir.GetID(), *cur)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.GlobalID == "" || it.Name == "" || seen[string(it.GlobalID)] {
				continue
			}
			seen[string(it.GlobalID)] = true
			objs = append(objs, it.obj(dir.GetID()))
		}
		cur = next
	}
	return objs, nil
}

// downloadAddress gets the download host and its signed token, like the
// web page does before a download.
func (d *OPPOCloud) downloadAddress(ctx context.Context, s *session) (endpoint, sign string, err error) {
	var signRes albumResult
	if err := d.restPost(ctx, s, "/albumpc/v1/sign", nil, &signRes); err != nil {
		return "", "", err
	}
	if err := signRes.err(); err != nil {
		return "", "", err
	}
	if signRes.Token == "" {
		return "", "", errors.New("OPPO Cloud sent no download token")
	}
	var route albumResult
	if err := d.restPost(ctx, s, "/albumpc/v1/getRoute", nil, &route); err != nil {
		return "", "", err
	}
	if err := route.err(); err != nil {
		return "", "", err
	}
	if len(route.Route.Address) == 0 {
		return "", "", errors.New("OPPO Cloud sent no download address")
	}
	addr := strings.TrimSpace(route.Route.Address[0])
	// the page drops "http:" and lets the browser use the page's https
	addr = strings.TrimPrefix(addr, "http:")
	if strings.HasPrefix(addr, "//") {
		addr = downloadScheme + addr
	}
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", "", errors.New("OPPO Cloud sent an invalid download address")
	}
	return strings.TrimSuffix(addr, "/") + "/media/v1/drive/single/download", signRes.Token, nil
}

func (d *OPPOCloud) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errs.NotFile
	}
	parentID := ""
	raw := file
	for {
		u, ok := raw.(model.ObjUnwrap)
		if !ok {
			break
		}
		raw = u.Unwrap()
	}
	if o, ok := raw.(*object); ok {
		parentID = o.parentID
	}
	s, err := d.session()
	if err != nil {
		return nil, err
	}
	endpoint, sign, err := d.downloadAddress(ctx, s)
	if err != nil {
		return nil, err
	}
	form := url.Values{"sign": {sign}, "parentId": {parentID}, "file": {file.GetID()}}.Encode()
	size := file.GetSize()
	open := func(ctx context.Context, r http_range.Range) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		setWebHeaders(req.Header)
		req.Header.Set("Accept", "*/*")
		http_range.ApplyRangeToHttpHeader(r, req.Header)
		resp, err := s.download.Do(req)
		if err != nil {
			return nil, err
		}
		return rangeBody(resp, r, size)
	}
	return &model.Link{
		RangeReadCloser: &model.RangeReadCloser{RangeReader: open},
	}, nil
}

// rangeBody returns the requested range of a download answer. The download
// is a POST request; when the server ignores the Range header the start is
// skipped here.
func rangeBody(resp *http.Response, r http_range.Range, size int64) (io.ReadCloser, error) {
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		return nil, errLoginExpired
	}
	if (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) ||
		ct == "application/json" || ct == "text/html" {
		// an error page or JSON answer instead of the file
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		var res driveResult
		if json.Unmarshal(b, &res) == nil && res.Code != "" && res.err() != nil {
			return nil, res.err()
		}
		return nil, fmt.Errorf("OPPO Cloud download failed: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusOK && r.Start > 0 {
		if r.Start >= size && size > 0 {
			resp.Body.Close()
			return io.NopCloser(strings.NewReader("")), nil
		}
		if _, err := io.CopyN(io.Discard, resp.Body, r.Start); err != nil {
			resp.Body.Close()
			return nil, err
		}
	}
	if r.Length >= 0 && (resp.StatusCode == http.StatusOK || resp.ContentLength < 0 || resp.ContentLength > r.Length) {
		return readCloser{io.LimitReader(resp.Body, r.Length), resp.Body}, nil
	}
	return resp.Body, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// Remove moves the file or folder to OPPO Cloud's recycle bin.
func (d *OPPOCloud) Remove(ctx context.Context, obj model.Obj) error {
	list, err := json.Marshal([]map[string]any{{"globalId": obj.GetID(), "itemIsDir": obj.IsDir()}})
	if err != nil {
		return err
	}
	s, err := d.session()
	if err != nil {
		return err
	}
	var res driveResult
	if err := d.restPost(ctx, s, "/drive/pc/delete", url.Values{"delList": {string(list)}}, &res); err != nil {
		return err
	}
	return res.err()
}

var (
	_ driver.Driver = (*OPPOCloud)(nil)
	_ driver.Remove = (*OPPOCloud)(nil)
)
