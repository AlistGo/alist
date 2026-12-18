package micloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/google/uuid"
	"github.com/skip2/go-qrcode"
)

const (
	cloudURL   = "https://i.mi.com"
	accountURL = "https://account.xiaomi.com"
	// The generic cloud portal and Drive use different signed callbacks.
	// Request just one record to determine whether this grant covers Drive.
	probePath = driveAPI + "folders/children?parentId=0&pageNo=1&limit=1&order=NAME&reverse=true&type="
)

var (
	ErrQRExpired       = errors.New("the Xiaomi QR code expired, start the sign-in again")
	ErrQRCanceled      = errors.New("the sign-in was canceled on the phone, start the sign-in again")
	errInvalidSession  = errors.New("the Xiaomi Cloud sign-in is no longer valid: edit the storage and sign in again")
	errVerification    = errors.New("the Xiaomi account needs extra verification: complete it on Xiaomi's website, then sign in again")
	errDriveDenied     = errors.New("signed in to the Xiaomi account, but Xiaomi Cloud denied file access: open the cloud drive on i.mi.com, complete the security check, then sign in again")
	errLoginRejected   = errors.New("the Xiaomi account rejected the saved credentials (70016): edit the storage and sign in again with a QR code or SMS")
	errInvalidResponse = errors.New("unexpected response from Xiaomi Cloud")
	errTransport       = errors.New("cannot reach Xiaomi Cloud, try again later")
)

type Credentials struct {
	UserID            string `json:"user_id" help:"Filled in when you sign in with a QR code or SMS on this page. You can also enter the Xiaomi account ID and pass token yourself."`
	PassToken         string `json:"pass_token" type:"text" help:"Private long-lived Xiaomi sign-in token, filled in by the QR code or SMS sign-in. Leave it blank when you sign in on this page."`
	ServiceToken      string `json:"service_token" ignore:"true"`
	ServiceSLH        string `json:"service_slh,omitempty" ignore:"true"`
	ServicePH         string `json:"service_ph,omitempty" ignore:"true"`
	TrustedDevice     string `json:"trusted_device,omitempty" ignore:"true"`
	ValidatedService  string `json:"validated_service,omitempty" ignore:"true"`
	DeviceID          string `json:"device_id" ignore:"true"`
	DeviceFingerprint string `json:"device_fingerprint" ignore:"true"`
}

func (c *Credentials) initDevice() {
	if c.DeviceID == "" {
		c.DeviceID = "wb_" + uuid.NewString()
	}
	if c.DeviceFingerprint == "" {
		c.DeviceFingerprint = strings.ReplaceAll(uuid.NewString(), "-", "")
	}
}

func newClient() *http.Client {
	c := &http.Client{
		Timeout:       315 * time.Second, // A Xiaomi QR poll can take up to five minutes.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if base.HttpClient != nil {
		c.Transport = base.HttpClient.Transport
	}
	return c
}

// Do not include URLs, signed query strings, or upstream error bodies in logs.
func send(client *http.Client, req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", base.UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, errTransport
	}
	return resp, nil
}

func readJSON(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errInvalidSession
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("MiCloud HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return errTransport
	}
	b = bytes.TrimPrefix(bytes.TrimSpace(b), []byte("&&&START&&&"))
	if json.Unmarshal(b, out) != nil {
		return errInvalidResponse
	}
	return nil
}

func trustedURL(raw, domain, path string, subdomains bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Path != path {
		return false
	}
	return u.Host == domain || (subdomains && strings.HasSuffix(u.Host, "."+domain))
}

type accountFlow struct {
	client      *http.Client
	credentials Credentials
}

type authResult struct {
	Code                            *int
	SecurityStatus                  *int
	LoginURL                        string
	LP                              string
	Location                        string
	UserID                          json.Number
	PassToken                       string
	CaptchaURL                      string
	NotificationURL                 string
	Sign                            string `json:"_sign"`
	Desc                            string `json:"desc"`
	QS, Callback, ServiceParam, SID string
	Data                            struct {
		Status, VCodeLen, WT int
	}
}

// All account endpoints are selected by this package. Only serviceLogin
// receives a saved passToken, and no redirect receives an account cookie.
func (a *accountFlow) request(ctx context.Context, endpoint string, form url.Values, eui string) (authResult, error) {
	var result authResult
	var body io.Reader
	method := http.MethodGet
	if form != nil {
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return result, errInvalidResponse
	}
	if req.URL.Host != "i.mi.com" {
		a.deviceCookies(req)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", accountURL)
		req.Header.Set("Referer", accountURL+"/")
	}
	if req.URL.Host == "account.xiaomi.com" && req.URL.Path == "/pass/serviceLogin" && a.credentials.PassToken != "" {
		req.AddCookie(&http.Cookie{Name: "userId", Value: a.credentials.UserID})
		req.AddCookie(&http.Cookie{Name: "passToken", Value: a.credentials.PassToken})
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}
	if eui != "" {
		req.Header.Set("eui", eui)
	}
	resp, err := send(a.client, req)
	if err != nil {
		return result, err
	}
	if err = readJSON(resp, &result); err != nil {
		return result, err
	}
	if result.Code == nil {
		return result, errInvalidResponse
	}
	if result.CaptchaURL != "" || result.NotificationURL != "" || result.SecurityStatus != nil && *result.SecurityStatus != 0 {
		return result, errVerification
	}
	for _, cookie := range resp.Cookies() {
		switch cookie.Name {
		case "passToken":
			if cookie.Value != "" && cookie.MaxAge >= 0 {
				result.PassToken = cookie.Value
			}
		case "userId":
			if result.UserID == "" {
				result.UserID = json.Number(cookie.Value)
			}
		}
	}
	return result, nil
}

// deviceCookies sends the device cookies. With a cookie jar (the SMS
// sign-in keeps Xiaomi's cookies like a browser), they go in the jar once,
// so a value Xiaomi sets later replaces them instead of being sent twice.
func (a *accountFlow) deviceCookies(req *http.Request) {
	cookies := []*http.Cookie{{Name: "deviceId", Value: a.credentials.DeviceID}, {Name: "pass_ua", Value: "web"}}
	if a.client.Jar == nil {
		for _, c := range cookies {
			req.AddCookie(c)
		}
		return
	}
	have := map[string]bool{}
	for _, c := range a.client.Jar.Cookies(req.URL) {
		have[c.Name] = true
	}
	var add []*http.Cookie
	for _, c := range cookies {
		if !have[c.Name] {
			add = append(add, c)
		}
	}
	if len(add) > 0 {
		a.client.Jar.SetCookies(req.URL, add)
	}
}

// Challenge URLs can contain signed callbacks. Never include one in a
// returned error string, and never send a pass token to an arbitrary URL.
type driveChallenge struct{ url string }

func (e *driveChallenge) Error() string { return errInvalidSession.Error() }
func (e *driveChallenge) Unwrap() error { return errInvalidSession }

func parseChallenge(resp *http.Response) error {
	defer resp.Body.Close()
	var reply struct {
		R int
		D string
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply) != nil || reply.R != 401 || reply.D == "" {
		return errInvalidSession
	}
	if !trustedURL(reply.D, "account.xiaomi.com", "/pass/serviceLogin", false) {
		return errInvalidResponse
	}
	u, _ := url.Parse(reply.D)
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["sid"]) != 1 || q.Get("sid") != "i.mi.com" || len(q["callback"]) != 1 || q.Has("_json") ||
		!trustedURL(q.Get("callback"), "i.mi.com", "/sts", false) {
		return errInvalidResponse
	}
	return &driveChallenge{url: reply.D}
}

// The Drive API's 401 includes its own signed callback and security policy
// (e.g. checkSafePhone). Forward them verbatim, including during first sign-in.
func (a *accountFlow) start(ctx context.Context, reason error) (authResult, error) {
	a.credentials.initDevice()
	var challenge *driveChallenge
	if !errors.As(reason, &challenge) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudURL+probePath, nil)
		if err != nil {
			return authResult{}, err
		}
		resp, err := send(a.client, req)
		if err != nil {
			return authResult{}, err
		}
		if resp.StatusCode != http.StatusUnauthorized {
			resp.Body.Close()
			return authResult{}, errInvalidResponse
		}
		err = parseChallenge(resp)
		if !errors.As(err, &challenge) {
			return authResult{}, errInvalidResponse
		}
	}
	return a.request(ctx, challenge.url+"&_json=true", nil, "")
}

func (a *accountFlow) beginLogin(ctx context.Context) (url.Values, error) {
	flow, err := a.start(ctx, nil)
	if err != nil {
		return nil, err
	}
	if (*flow.Code != 70016 && *flow.Code != 0) || flow.SID != "i.mi.com" || flow.Sign == "" || flow.Callback == "" {
		return nil, errInvalidResponse
	}
	return url.Values{
		"_locale": {"zh_CN"}, "sid": {flow.SID}, "qs": {flow.QS}, "_sign": {flow.Sign},
		"callback": {flow.Callback}, "serviceParam": {flow.ServiceParam},
		"deviceFingerprint": {a.credentials.DeviceFingerprint},
	}, nil
}

func (a *accountFlow) complete(ctx context.Context, auth authResult) (Credentials, error) {
	c := a.credentials
	if auth.Code == nil || *auth.Code != 0 || auth.SecurityStatus == nil || *auth.SecurityStatus != 0 ||
		!trustedURL(auth.Location, "i.mi.com", "/sts", false) {
		return Credentials{}, errInvalidSession
	}
	if auth.UserID != "" {
		if c.UserID != "" && c.UserID != auth.UserID.String() {
			return Credentials{}, errInvalidSession
		}
		c.UserID = auth.UserID.String()
	}
	if auth.PassToken != "" {
		c.PassToken = auth.PassToken
	}
	if c.PassToken == "" || c.UserID == "" {
		return Credentials{}, errInvalidSession
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, auth.Location, nil)
	if err != nil {
		return Credentials{}, errInvalidResponse
	}
	resp, err := send(a.client, req)
	if err != nil {
		return Credentials{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return Credentials{}, errInvalidSession
	}
	// An STS response starts a new service session. Never combine it with
	// auxiliary cookies from a previous sign-in.
	c.ServiceToken, c.ServiceSLH, c.ServicePH, c.ValidatedService, c.TrustedDevice = "", "", "", "", ""
	if err := c.updateCookies(resp.Cookies()); err != nil || c.ServiceToken == "" {
		return Credentials{}, errInvalidSession
	}
	return c, nil
}

// Only accept and send these Xiaomi Cloud cookies. Account-site credentials
// such as passToken must never be forwarded to i.mi.com or KSS.
func (c *Credentials) updateCookies(cookies []*http.Cookie) error {
	for _, cookie := range cookies {
		switch cookie.Name {
		case "userId":
			if cookie.Value != c.UserID {
				return errInvalidSession
			}
		case "serviceToken":
			c.ServiceToken = cookie.Value
		case "i.mi.com_slh":
			c.ServiceSLH = cookie.Value
		case "i.mi.com_ph":
			c.ServicePH = cookie.Value
		case "i.mi.com_isvalid_servicetoken":
			c.ValidatedService = cookie.Value
		case "i.mi.com_istrudev":
			c.TrustedDevice = cookie.Value
		}
	}
	return nil
}

func (c Credentials) applyCookies(req *http.Request) {
	for _, pair := range [][2]string{
		{"userId", c.UserID}, {"serviceToken", c.ServiceToken},
		{"i.mi.com_slh", c.ServiceSLH}, {"i.mi.com_ph", c.ServicePH},
		{"i.mi.com_isvalid_servicetoken", c.ValidatedService}, {"i.mi.com_istrudev", c.TrustedDevice},
	} {
		if pair[1] != "" {
			req.AddCookie(&http.Cookie{Name: pair[0], Value: pair[1]})
		}
	}
}

type QRLogin struct {
	accountFlow
	pollURL string
}

func StartQRLogin(ctx context.Context) (*QRLogin, []byte, error) {
	q := &QRLogin{accountFlow: accountFlow{client: newClient()}}
	params, err := q.beginLogin(ctx)
	if err != nil {
		return nil, nil, err
	}
	for key, value := range map[string]string{
		"_group": "DEFAULT", "showActiveX": "false", "theme": "", "needTheme": "false",
		"bizDeviceType": "", "_hasLogo": "false", "_qrsize": "240", "_dc": strconv.FormatInt(time.Now().UnixMilli(), 10),
	} {
		params.Set(key, value)
	}
	res, err := q.request(ctx, accountURL+"/longPolling/loginUrl?"+params.Encode(), nil, "")
	if err != nil {
		return nil, nil, err
	}
	if *res.Code != 0 || !trustedURL(res.LoginURL, "account.xiaomi.com", "/longPolling/login", true) ||
		!trustedURL(res.LP, "lp.account.xiaomi.com", "/lp/s", true) {
		return nil, nil, errInvalidResponse
	}
	q.pollURL = res.LP
	png, err := qrcode.Encode(res.LoginURL, qrcode.Medium, 320)
	if err != nil {
		return nil, nil, errInvalidResponse
	}
	return q, png, nil
}

func (q *QRLogin) Wait(ctx context.Context) (Credentials, error) {
	auth, err := q.request(ctx, q.pollURL, nil, "")
	if err != nil {
		return Credentials{}, err
	}
	switch *auth.Code {
	case 70031:
		return Credentials{}, ErrQRExpired
	case 70032:
		return Credentials{}, ErrQRCanceled
	}
	return q.complete(ctx, auth)
}
