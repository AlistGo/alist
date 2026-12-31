package pabbel_share

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
)

const origin = "https://drive.pabbel.com"

type Addition struct {
	ShareID  string `json:"share_id" required:"true" help:"Pabbel Drive share link or share ID (read-only)"`
	Password string `json:"password" help:"Passcode for a protected share"`
}

type PabbelShare struct {
	model.Storage
	Addition
	client *http.Client
	api    string
	rootID string
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &PabbelShare{} })
}

func (d *PabbelShare) Config() driver.Config {
	return driver.Config{
		Name: "Pabbel Drive Share", OnlyProxy: true, LocalSort: true,
		NoUpload: true, CheckStatus: true,
	}
}

func (d *PabbelShare) GetAddition() driver.Additional { return &d.Addition }

var sharePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var itemPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

func parseShare(input string) (string, string, error) {
	id := strings.TrimSpace(input)
	var item string
	if strings.HasPrefix(id, origin+"/s/") {
		u, err := url.Parse(id)
		if err != nil {
			return "", "", errors.New("invalid Pabbel Drive link")
		}
		id = strings.TrimSuffix(strings.TrimPrefix(u.Path, "/s/"), "/")
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || (query.Has("item") && (len(query["item"]) != 1 || !itemPattern.MatchString(query.Get("item")))) {
			return "", "", errors.New("invalid Pabbel Drive item ID")
		}
		item = query.Get("item")
	}
	if !sharePattern.MatchString(id) {
		return "", "", errors.New("expected a Pabbel Drive share ID or https://drive.pabbel.com/s/... link")
	}
	return id, item, nil
}

func (d *PabbelShare) Init(ctx context.Context) error {
	id, root, err := parseShare(d.ShareID)
	if err != nil {
		return err
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	d.client = &http.Client{
		Jar: jar, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	d.api = origin + "/api/drive/s/" + id
	d.rootID = root
	_, err = d.readShare(ctx, root)
	return err
}

func (d *PabbelShare) Drop(context.Context) error { return nil }

func (d *PabbelShare) GetRoot(context.Context) (model.Obj, error) {
	return &model.Object{ID: d.rootID, Name: op.RootName, IsFolder: true, Modified: d.Modified}, nil
}

func (d *PabbelShare) List(ctx context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	data, err := d.readShare(ctx, dir.GetID())
	if err != nil {
		return nil, err
	}
	children := data.Children
	if data.Item.Type != "folder" {
		children = []item{data.Item}
	}
	files := make([]model.Obj, 0, len(children))
	for _, child := range children {
		if !itemPattern.MatchString(child.ID.String()) || child.Name == "" || child.Name == "." ||
			child.Name == ".." || strings.ContainsAny(child.Name, "/\\\x00") {
			return nil, errors.New("invalid Pabbel Drive item")
		}
		modified, _ := time.Parse(time.RFC3339, child.UpdatedAt)
		files = append(files, &model.Object{
			ID: child.ID.String(), Name: child.Name, Path: child.StorageKey,
			Size: child.Size, IsFolder: child.Type == "folder", Modified: modified,
		})
	}
	return files, nil
}

func (d *PabbelShare) Link(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	key := file.GetPath()
	if file.IsDir() || key == "" {
		return nil, errors.New("no downloadable Pabbel Drive file")
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return nil, errors.New("invalid Pabbel Drive file key")
		}
	}
	target := &url.URL{Scheme: "https", Host: "drive.pabbel.com", Path: "/f/" + key, RawQuery: "download=1"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	for _, cookie := range d.client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	return &model.Link{URL: req.URL.String(), Header: req.Header}, nil
}
