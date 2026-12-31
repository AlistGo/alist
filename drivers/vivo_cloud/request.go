package vivo_cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// cookieJar keeps the vivo account cookies by name. All vivo Cloud hosts are
// under vivo.com.cn and share them, so names are enough.
type cookieJar struct {
	names  []string
	values map[string]string
}

func parseCookies(header string) *cookieJar {
	j := &cookieJar{values: map[string]string{}}
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || name == "" {
			continue
		}
		j.set(name, value)
	}
	return j
}

func (j *cookieJar) set(name, value string) bool {
	if old, ok := j.values[name]; ok {
		j.values[name] = value
		return old != value
	}
	j.names = append(j.names, name)
	j.values[name] = value
	return true
}

func (j *cookieJar) remove(name string) bool {
	if _, ok := j.values[name]; !ok {
		return false
	}
	delete(j.values, name)
	for i, n := range j.names {
		if n == name {
			j.names = append(j.names[:i], j.names[i+1:]...)
			break
		}
	}
	return true
}

func (j *cookieJar) header() string {
	parts := make([]string, 0, len(j.names))
	for _, n := range j.names {
		parts = append(parts, n+"="+j.values[n])
	}
	return strings.Join(parts, "; ")
}

// update applies Set-Cookie answers and reports whether anything changed.
func (j *cookieJar) update(cookies []*http.Cookie) bool {
	changed := false
	now := time.Now()
	for _, c := range cookies {
		if c.Name == "" {
			continue
		}
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
			changed = j.remove(c.Name) || changed
			continue
		}
		changed = j.set(c.Name, c.Value) || changed
	}
	return changed
}

// prepare adds the session to a request for a trusted vivo host.
func (d *VivoCloud) prepare(req *http.Request) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", "https://yun.vivo.com.cn/")
	req.Header.Set("Origin", "https://yun.vivo.com.cn")
	if !trustedURL(req.URL) {
		return
	}
	d.mu.Lock()
	cookie, csrf := d.jar.header(), d.jar.values["vivo_yun_csrftoken"]
	d.mu.Unlock()
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("x-yun-csrftoken", csrf)
}

// keep stores cookies a vivo host set, and saves the storage when they
// changed, so the session vivo extends is not lost on restart.
func (d *VivoCloud) keep(resp *http.Response) {
	if !trustedURL(resp.Request.URL) {
		return
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		return
	}
	d.mu.Lock()
	changed := d.jar.update(cookies)
	if changed {
		d.Cookie = d.jar.header()
	}
	d.mu.Unlock()
	if changed && d.save != nil {
		d.save()
	}
}

// do sends req with the session and decodes the vivo Cloud envelope; the
// data goes into out when it is not nil.
func (d *VivoCloud) do(req *http.Request, out any) error {
	d.prepare(req)
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	d.keep(resp)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return errExpired
		}
		return errBadResponse
	}
	switch e.Code {
	case 0:
	case codeNotSignedIn, codeNotSignedIn2:
		return errExpired
	default:
		return &apiError{code: e.Code, msg: e.Msg}
	}
	if out == nil || len(e.Data) == 0 || string(e.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(e.Data, out); err != nil {
		return errBadResponse
	}
	return nil
}

// get calls a vivo Cloud API with query parameters, as the web app does.
func (d *VivoCloud) get(ctx context.Context, path string, query url.Values, out any) error {
	if query == nil {
		query = url.Values{}
	}
	query.Set("_t", strconv.FormatInt(time.Now().UnixMilli(), 10))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, diskBase+path+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	return d.do(req, out)
}

// post calls a vivo Cloud API with a JSON body, as the web app does.
func (d *VivoCloud) post(ctx context.Context, path string, body any, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, diskBase+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	return d.do(req, out)
}
