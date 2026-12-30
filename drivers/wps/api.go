package wps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/alist-org/alist/v3/drivers/base"
)

const (
	loginURL     = "https://account.kdocs.cn/api/v3/islogin"
	personalHost = "https://drive.wps.cn"
	businessHost = "https://365.kdocs.cn"
)

func (d *driveSession) isPersonal() bool {
	if d.login.IsCompanyAccount != nil {
		return !*d.login.IsCompanyAccount
	}
	return !strings.EqualFold(d.Mode, "Business")
}

func (d *driveSession) driveHost() string {
	if d.isPersonal() {
		return personalHost
	}
	return businessHost
}

func (d *driveSession) driveURL(path string) string {
	if d.isPersonal() {
		return personalHost + path
	}
	return businessHost + "/3rd/drive" + path
}

func (d *driveSession) userAgent() string {
	if d.CustomUA != "" {
		return d.CustomUA
	}
	return base.UserAgent
}

// Share AList's transport, but never its cookies. A redirect must not receive
// either a WPS session or an upload signed for a different destination.
func newClient() *http.Client {
	client := &http.Client{
		Timeout: base.DefaultTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if base.HttpClient != nil {
		client.Transport = base.HttpClient.Transport
	}
	return client
}

var errNotInitialized = errors.New("WPS: storage not initialized")
var errTaskDuplicated = errors.New("WPS fileTaskDuplicated: another operation is in progress")

func (d *driveSession) request(ctx context.Context, method, endpoint string, body, out any) error {
	if d.lifetime != nil && d.lifetime.Err() != nil {
		return d.lifetime.Err()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", d.Cookie)
	req.Header.Set("User-Agent", d.userAgent())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", d.driveHost())
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent && out == nil {
		return nil
	}
	// WPS can return application errors with HTTP 200. Do not expose raw
	// response bodies or arbitrary upstream messages in storage status.
	var result struct {
		Code string `json:"result"`
	}
	decodeErr := json.Unmarshal(data, &result)
	switch {
	case resp.StatusCode == http.StatusForbidden && result.Code == "fileTaskDuplicated":
		return errTaskDuplicated
	case result.Code == "userNotLogin":
		return fmt.Errorf("WPS userNotLogin (HTTP %d): the sign-in expired, edit this storage and sign in again on the storage page, or update the Cookie", resp.StatusCode)
	case result.Code != "" && result.Code != "ok":
		if len(result.Code) > 64 || strings.ContainsAny(result.Code, " <>\r\n\t;=/") {
			return fmt.Errorf("WPS request failed (HTTP %d)", resp.StatusCode)
		}
		return fmt.Errorf("WPS %s (HTTP %d)", result.Code, resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("WPS HTTP %d", resp.StatusCode)
	case decodeErr != nil:
		return fmt.Errorf("invalid WPS response: %w", decodeErr)
	case out != nil:
		return json.Unmarshal(data, out)
	default:
		return nil
	}
}

// CheckLogin validates QR login credentials before accepting the session.
func CheckLogin(ctx context.Context, cookie, customUA string) error {
	d := &Wps{Addition: Addition{Cookie: cookie, CustomUA: customUA}}
	return d.Init(ctx)
}

func (w *Wps) Init(ctx context.Context) error {
	d := &driveSession{Addition: w.Addition, client: w.client, Modified: w.Modified}
	d.Cookie = strings.TrimSpace(d.Cookie)
	d.CustomUA = strings.TrimSpace(d.CustomUA)
	if d.Cookie == "" {
		return errors.New("WPS: not signed in, edit this storage and sign in with the WPS QR code on the storage page, or enter a Cookie")
	}
	if d.client == nil {
		d.client = newClient()
	}
	var login loginState
	if err := d.request(ctx, http.MethodGet, loginURL, nil, &login); err != nil {
		return err
	}
	if login.UserID <= 0 && login.AccountNum <= 0 {
		return errors.New("WPS: login response has no active account")
	}
	if login.CompanyID == 0 {
		login.CompanyID = login.CurrentCompanyID
	}
	d.login = login
	if !d.isPersonal() && login.CompanyID == 0 {
		return errors.New("WPS: missing company ID for business account")
	}
	w.Addition = d.Addition
	w.activate(d)
	return nil
}
