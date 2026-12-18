package vivo_cloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
)

// vivo Cloud answers {"code": 0, "msg": "...", "data": ...}.
type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// Codes the web app treats as "not signed in".
const (
	codeNotSignedIn  = 21005
	codeNotSignedIn2 = 20005
)

var (
	errNotSignedIn = errors.New("vivo Cloud is not signed in: edit the storage and sign in on the storage page")
	errExpired     = errors.New("the vivo Cloud sign-in expired: edit the storage and sign in again on the storage page")
	errEmptyFile   = errors.New("vivo Cloud does not accept empty files")
	errBadResponse = errors.New("vivo Cloud returned an unexpected response")
)

// apiError is a vivo Cloud error code. msg is the provider's own text.
type apiError struct {
	code int
	msg  string
}

var knownCodes = map[int]string{
	21013:  "the file or folder does not exist",
	21015:  "a file or folder with this name already exists",
	21017:  "the path is too long",
	210121: "the name contains characters vivo Cloud does not allow",
	23000:  "not enough storage space in vivo Cloud",
}

func (e *apiError) Error() string {
	if text, ok := knownCodes[e.code]; ok {
		return fmt.Sprintf("vivo Cloud: %s (code %d)", text, e.code)
	}
	if e.msg != "" {
		return fmt.Sprintf("vivo Cloud error %d: %s", e.code, e.msg)
	}
	return fmt.Sprintf("vivo Cloud error %d", e.code)
}

func (e *apiError) Unwrap() error {
	if e.code == 21013 {
		return errs.ObjectNotFound
	}
	return nil
}

// text accepts a JSON string, number, boolean or null; vivo Cloud is not
// consistent about which it sends for IDs, versions and cursors.
type text string

func (t *text) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) == 0 || string(b) == "null":
		*t = ""
	case b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = text(s)
	default:
		*t = text(b)
	}
	return nil
}

func (t text) int64() int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(string(t)), 10, 64)
	return n
}

func (t text) bool() bool {
	switch strings.ToLower(strings.TrimSpace(string(t))) {
	case "true", "1":
		return true
	}
	return false
}

// unescape undoes the HTML escaping vivo Cloud applies to every string it
// returns (the web app does the same).
var unescape = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&amp;", "&")

// meta is a file or folder in a listing.
type meta struct {
	MetaID       text   `json:"metaId"`
	FileName     string `json:"fileName"`
	Dir          text   `json:"dir"`
	TotalSize    text   `json:"totalSize"`
	ModifiedTime text   `json:"modifiedTime"`
	CreateTime   text   `json:"createTime"`
	Version      text   `json:"version"`
	MetaType     text   `json:"metaType"`
	Domain       string `json:"domain"`
	AbsolutePath string `json:"absolutePath"`
}

// object is a listed file or folder with what rename, move and remove need.
type object struct {
	model.Object
	version  string
	metaType string
	domain   string
}

func (m meta) object() (*object, error) {
	id, name := string(m.MetaID), unescape.Replace(m.FileName)
	if id == "" || name == "" {
		return nil, errBadResponse
	}
	o := &object{
		Object: model.Object{
			ID:       id,
			Name:     name,
			Size:     m.TotalSize.int64(),
			IsFolder: m.Dir.bool(),
		},
		version:  string(m.Version),
		metaType: string(m.MetaType),
		domain:   m.Domain,
	}
	if ms := m.ModifiedTime.int64(); ms > 0 {
		o.Modified = time.UnixMilli(ms)
	}
	if ms := m.CreateTime.int64(); ms > 0 {
		o.Ctime = time.UnixMilli(ms)
	} else {
		o.Ctime = o.Modified
	}
	return o, nil
}

type listPage struct {
	MetaList        []meta `json:"metaList"`
	HasMore         bool   `json:"hasMore"`
	PreName         text   `json:"preName"`
	PreIsDir        text   `json:"preIsDir"`
	PreModifiedTime text   `json:"preModifiedTime"`
}

type userInfo struct {
	Domain string `json:"domain"`
}

type stsTokenData struct {
	StsToken     string `json:"stsToken"`
	StsRemaining int64  `json:"stsRemaining"` // milliseconds
}

type taskProgress struct {
	Finish          bool            `json:"finish"`
	Error           json.RawMessage `json:"error"`
	FailCnt         int             `json:"failCnt"`
	SuggestWaitMill int64           `json:"suggestWaitMill"`
	Data            *meta           `json:"data"`
}

// failed reports a finished task that did not succeed. "error" is a flag
// or a message, depending on the task.
func (p taskProgress) failed() bool {
	if p.FailCnt > 0 {
		return true
	}
	switch strings.TrimSpace(string(p.Error)) {
	case "", "null", "false", "0", `""`:
		return false
	}
	return true
}

type preUploadData struct {
	UploadURL   string `json:"uploadUrl"`
	MetaID      text   `json:"metaId"`
	Name        string `json:"name"`
	NeedUpload  bool   `json:"needUpload"`
	NeedAsPart  bool   `json:"needAsPart"`
	RemainSpace text   `json:"remainSpace"`
}

type configData struct {
	PartSize int64 `json:"partSize"`
}
