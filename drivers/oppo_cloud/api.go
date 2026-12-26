package oppo_cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"golang.org/x/net/publicsuffix"
)

// Hosts of the mainland China service; variables so tests can use fakes.
var (
	restBase     = "https://ck-rest-cn.oppo.com" // drive API and the web sign-in
	cloudWebBase = "https://cloud.oppo.com"      // sign-in state
	heytapBase   = "https://id-cn.heytap.com"    // HeyTap account (QR code sign-in)

	downloadScheme = "https:" // for download addresses given without one
)

const (
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	brand     = "oppo"
	tokenKey  = "TOKENKEY" // the session cookie the web page also posts as a field
)

var (
	errNotSignedIn  = errors.New("OPPO Cloud is not signed in: edit the storage and sign in with the QR code or SMS on the storage page")
	errLoginExpired = errors.New("OPPO Cloud sign-in expired: edit the storage and sign in again on the storage page")
)

func newClient(jar http.CookieJar, timeout time.Duration) *http.Client {
	insecure := conf.Conf != nil && conf.Conf.TlsInsecureSkipVerify
	return &http.Client{
		Jar:     jar,
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure},
		},
	}
}

func newJar() *cookiejar.Jar {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return jar
}

func restURL() *url.URL {
	u, _ := url.Parse(restBase + "/")
	return u
}

// encodeCookies stores the cookies the jar sends to the drive API as a
// Cookie header value, sorted so equal sessions compare equal.
func encodeCookies(jar http.CookieJar) string {
	cookies := jar.Cookies(restURL())
	sort.Slice(cookies, func(i, j int) bool { return cookies[i].Name < cookies[j].Name })
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func decodeCookies(header string) (*cookiejar.Jar, error) {
	cookies, err := http.ParseCookie(strings.TrimSpace(header))
	if err != nil {
		return nil, err
	}
	jar := newJar()
	jar.SetCookies(restURL(), cookies)
	return jar, nil
}

func cookieValue(jar http.CookieJar, name string) string {
	for _, c := range jar.Cookies(restURL()) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// apiError is an answer with an error code.
type apiError struct {
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return "OPPO Cloud error " + e.Code
	}
	return fmt.Sprintf("OPPO Cloud error %s: %s", e.Code, e.Message)
}

// flexString accepts a JSON string, number or boolean.
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*s = ""
		return nil
	}
	if bytes.Equal(b, []byte("true")) || bytes.Equal(b, []byte("false")) {
		*s = flexString(b)
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = flexString(v)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*s = flexString(n.String())
	return nil
}

func (s flexString) int64() int64 {
	n, _ := strconv.ParseInt(string(s), 10, 64)
	return n
}

// restPost posts a form to the drive API the way the web page does: with
// the session cookies and TOKENKEY and ctoken fields.
func (d *OPPOCloud) restPost(ctx context.Context, s *session, path string, form url.Values, out any) error {
	if form == nil {
		form = url.Values{}
	}
	key := cookieValue(s.jar, tokenKey)
	form.Set(tokenKey, key)
	form.Set("ctoken", ctoken(key))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, restBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	setWebHeaders(req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	d.saveCookies(s)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return errLoginExpired
	default:
		return fmt.Errorf("OPPO Cloud answered HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("OPPO Cloud sent an unexpected answer: %w", err)
	}
	return nil
}

func setWebHeaders(h http.Header) {
	h.Set("User-Agent", userAgent)
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("Accept-Language", "zh-CN")
	h.Set("Origin", cloudWebBase)
	h.Set("Referer", cloudWebBase+"/")
}

// driveResult is the answer shape of the /drive/pc API.
type driveResult struct {
	Code   flexString      `json:"code"`
	ErrMsg string          `json:"errmsg"`
	Data   json.RawMessage `json:"data"`
}

func (r *driveResult) err() error {
	if r.Code == "200" {
		return nil
	}
	if r.Code == "403" || r.Code == "401" {
		return errLoginExpired
	}
	return &apiError{Code: string(r.Code), Message: r.ErrMsg}
}

// albumResult is the answer shape of the /albumpc API.
type albumResult struct {
	ErrorCode flexString `json:"errorCode"`
	ErrorMsg  string     `json:"errorMsg"`
	Token     string     `json:"token"`
	Route     struct {
		Address []string `json:"address"`
		Bucket  string   `json:"bucket"`
	} `json:"route"`
}

func (r *albumResult) err() error {
	if r.ErrorCode == "0" {
		return nil
	}
	return &apiError{Code: string(r.ErrorCode), Message: r.ErrorMsg}
}
