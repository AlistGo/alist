package pabbel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

const host = "drive.pabbel.com"
const origin = "https://" + host

type params map[string]any

var errSession = errors.New("Pabbel Drive session expired or invalid. Sign in again and update the Cookie")

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// The pasted request header has no Domain metadata. Keep refreshed
// .pabbel.com cookies on the same host as the originals so they replace
// stale values instead of sending two session cookies with the same name.
type driveJar struct{ *cookiejar.Jar }

func (jar driveJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	for _, c := range cookies {
		if strings.EqualFold(strings.TrimPrefix(c.Domain, "."), "pabbel.com") {
			c.Domain = ""
		}
	}
	jar.Jar.SetCookies(u, cookies)
}

func (d *Drive) initClient() error {
	raw := strings.TrimSpace(d.Cookie)
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "cookie:") {
		raw = strings.TrimSpace(raw[7:])
	}
	cookies, err := http.ParseCookie(raw)
	if err != nil || len(cookies) == 0 {
		return errors.New("paste the Pabbel Drive Cookie request header value")
	}
	d.AccountID = strings.TrimSpace(d.AccountID)
	if d.AccountID != "" {
		if _, err := positiveID(d.AccountID); err != nil {
			return errors.New("invalid Pabbel account ID")
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	jar.SetCookies(&url.URL{Scheme: "https", Host: host, Path: "/"}, cookies)
	d.client = &http.Client{Jar: driveJar{jar}, Timeout: 45 * time.Second, CheckRedirect: noRedirect}
	return nil
}

func (d *Drive) headers(req *http.Request) {
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	if d.AccountID != "" {
		req.Header.Set("X-Pabbel-Account", d.AccountID)
	}
}

// Only repeat requests explicitly rejected with HTTP 401. A transport
// failure on a write doesn't establish whether the operation completed.
func (d *Drive) api(ctx context.Context, method, path string, body params, out any) error {
	d.refreshMu.Lock()
	generation := d.generation
	d.refreshMu.Unlock()
	err := d.request(ctx, method, path, body, out)
	if !errors.Is(err, errSession) {
		return err
	}
	if err = d.refresh(ctx, generation); err != nil {
		return err
	}
	return d.request(ctx, method, path, body, out)
}

func (d *Drive) refresh(ctx context.Context, generation uint64) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	if d.generation != generation {
		return nil
	}
	if err := d.request(ctx, http.MethodPost, "/api/auth/refresh", nil, nil); err != nil {
		return err
	}
	d.generation++
	return nil
}

func (d *Drive) request(ctx context.Context, method, path string, body params, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, reader)
	if err != nil {
		return err
	}
	d.headers(req)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if path == "/api/auth/refresh" {
		req.Header.Set("X-Pabbel-Token-Delivery", "cookie")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("Pabbel Drive request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || (path == "/api/auth/refresh" && resp.StatusCode == http.StatusForbidden) {
		return errSession
	}
	if resp.StatusCode/100 != 2 {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return errors.New("Pabbel Drive denied access (403)")
		case http.StatusNotFound:
			return errors.New("Pabbel Drive item or folder does not exist (404)")
		case http.StatusConflict:
			return errors.New("Pabbel Drive name conflict (409)")
		case http.StatusTooManyRequests:
			return errors.New("Pabbel Drive rate limit reached (429)")
		}
		return fmt.Errorf("Pabbel Drive returned HTTP %d", resp.StatusCode)
	}
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err = json.NewDecoder(resp.Body).Decode(out); err != nil {
		return errors.New("unexpected Pabbel Drive response")
	}
	return nil
}
