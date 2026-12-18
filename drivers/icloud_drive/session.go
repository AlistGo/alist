package icloud_drive

// Apple ID / iCloud web session handling.
// The request flow is ported from rclone's iclouddrive backend
// (MIT License, https://github.com/rclone/rclone).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

const iCloudUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3.1 Safari/605.1.15"

type endpoints struct{ base, setup, auth string }

// testEndpoints redirects all Apple endpoints to a mock server in tests.
var testEndpoints *endpoints

func endpointsForDomain(domain string) endpoints {
	if testEndpoints != nil {
		return *testEndpoints
	}
	if strings.EqualFold(domain, "iCloud.com.cn") {
		return endpoints{"https://www.icloud.com.cn", "https://setup.icloud.com.cn/setup/ws/1", "https://idmsa.apple.com.cn/appleauth/auth"}
	}
	return endpoints{"https://www.icloud.com", "https://setup.icloud.com/setup/ws/1", "https://idmsa.apple.com/appleauth/auth"}
}

// Webservice keys in accountInfo.Webservices
const (
	wsDrive = "drivews"
	wsDocs  = "docws"
)

var errDomainChanged = errors.New("iCloud account domain changed")

// apiError is returned for any non-2xx response.
type apiError struct {
	Method string
	URL    string
	Status int
	Body   string
}

func (e *apiError) Error() string {
	body := e.Body
	if len(body) > 300 {
		body = body[:300] + "..."
	}
	return fmt.Sprintf("%s %s: HTTP %d %s", e.Method, e.URL, e.Status, body)
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

type accountInfo struct {
	DsInfo *struct {
		HsaVersion int `json:"hsaVersion"`
	} `json:"dsInfo"`
	Webservices          map[string]*webService `json:"webservices"`
	HsaChallengeRequired bool                   `json:"hsaChallengeRequired"`
}

type webService struct {
	PcsRequired bool   `json:"pcsRequired"`
	URL         string `json:"url"`
	Status      string `json:"status"`
}

type trustedPhone struct {
	ID                 int    `json:"id"`
	NumberWithDialCode string `json:"numberWithDialCode"`
	ObfuscatedNumber   string `json:"obfuscatedNumber"`
	PushMode           string `json:"pushMode"`
}

type authStateResponse struct {
	TrustedPhoneNumbers     []trustedPhone     `json:"trustedPhoneNumbers"`
	TrustedPhoneNumber      *trustedPhone      `json:"trustedPhoneNumber"`
	NoTrustedDevices        bool               `json:"noTrustedDevices"`
	AuthenticationType      string             `json:"authenticationType"`
	PhoneNumberVerification *authStateResponse `json:"phoneNumberVerification"`
}

type session struct {
	SessionToken   string
	Scnt           string
	SessionID      string
	AccountCountry string
	DomainToUse    string
	TrustToken     string
	ClientID       string
	AuthAttributes string
	FrameID        string
	Cookies        []*http.Cookie
	AccountInfo    accountInfo

	needs2FA bool
	mu       sync.Mutex
	client   *http.Client
}

func newSession(clientID string) *session {
	c := *base.HttpClient
	c.Timeout = 0 // uploads can take long; API calls are bounded by ctx
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if clientID == "" {
		clientID = defaultClientID
	}
	return &session{
		ClientID: clientID,
		FrameID:  strings.ToLower(uuid.NewString()),
		client:   &c,
	}
}

func (s *session) endpoints() endpoints { return endpointsForDomain(s.DomainToUse) }

func (s *session) setDomain(domain string) error {
	if !strings.EqualFold(domain, "iCloud.com.cn") {
		return fmt.Errorf("unsupported iCloud account domain %q", domain)
	}
	s.DomainToUse = "iCloud.com.cn"
	return nil
}

// ---------- low level HTTP ----------

type reqOpts struct {
	Method        string
	URL           string
	Query         url.Values
	Headers       map[string]string
	Body          io.Reader // raw body; takes precedence over JSON
	JSON          any       // marshalled as body when Body is nil
	ContentLength int64     // only used with Body; <=0 means unknown
	IgnoreStatus  bool
}

// do sends a request, reads the whole response and absorbs Apple session headers.
func (s *session) do(ctx context.Context, o reqOpts) (*http.Response, []byte, error) {
	u := o.URL
	if len(o.Query) > 0 {
		u += "?" + o.Query.Encode()
	}
	body := o.Body
	if body == nil {
		switch {
		case o.JSON != nil:
			b, err := json.Marshal(o.JSON)
			if err != nil {
				return nil, nil, err
			}
			body = bytes.NewReader(b)
		case o.Method != http.MethodGet:
			body = strings.NewReader("null")
		}
	}
	req, err := http.NewRequestWithContext(ctx, o.Method, u, body)
	if err != nil {
		return nil, nil, err
	}
	if o.Body != nil && o.ContentLength > 0 {
		req.ContentLength = o.ContentLength
	}
	for k, v := range o.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", iCloudUserAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return resp, nil, err
	}
	s.mu.Lock()
	s.extractHeaders(resp)
	s.mu.Unlock()
	if !o.IgnoreStatus && (resp.StatusCode < 200 || resp.StatusCode > 299) {
		return resp, data, &apiError{Method: o.Method, URL: o.URL, Status: resp.StatusCode, Body: string(data)}
	}
	return resp, data, nil
}

func (s *session) doJSON(ctx context.Context, o reqOpts, out any) (*http.Response, error) {
	resp, data, err := s.do(ctx, o)
	if err != nil {
		return resp, err
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp, fmt.Errorf("decode %s: %w", o.URL, err)
		}
	}
	return resp, nil
}

func (s *session) mergeCookies(cookies []*http.Cookie) {
	for _, c := range cookies {
		idx := -1
		for i, old := range s.Cookies {
			if old.Name == c.Name {
				idx = i
				break
			}
		}
		switch {
		case c.Value == "" && idx >= 0:
			s.Cookies = append(s.Cookies[:idx], s.Cookies[idx+1:]...)
		case c.Value == "":
		case idx >= 0:
			s.Cookies[idx] = c
		default:
			s.Cookies = append(s.Cookies, c)
		}
	}
}

// extractHeaders must be called with s.mu held.
func (s *session) extractHeaders(resp *http.Response) {
	if cookies := responseCookies(resp.Header); len(cookies) > 0 {
		// Names only: the values are credentials.
		log.Debugf("[iCloudDrive] %s set cookies %v (%d Set-Cookie lines)",
			resp.Request.URL.Host+resp.Request.URL.Path, cookieNames(cookies), len(resp.Header.Values("Set-Cookie")))
		s.mergeCookies(cookies)
	}
	set := func(dst *string, key string) {
		if v := resp.Header.Get(key); v != "" {
			*dst = v
		}
	}
	set(&s.AccountCountry, "X-Apple-ID-Account-Country")
	set(&s.SessionID, "X-Apple-ID-Session-Id")
	set(&s.SessionToken, "X-Apple-Session-Token")
	set(&s.TrustToken, "X-Apple-TwoSV-Trust-Token")
	set(&s.Scnt, "scnt")
	set(&s.AuthAttributes, "X-Apple-Auth-Attributes")
}

func (s *session) cookieString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := make([]string, 0, len(s.Cookies))
	for _, c := range s.Cookies {
		if c.Value != "" {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

func parseCookies(raw string) []*http.Cookie {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	h := http.Header{}
	h.Add("Cookie", raw)
	return (&http.Request{Header: h}).Cookies()
}

func (s *session) hasCookie(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.Cookies {
		if c.Name == name && c.Value != "" {
			return true
		}
	}
	return false
}

// ---------- headers ----------

func (s *session) commonHeaders() map[string]string {
	ep := s.endpoints()
	return map[string]string{
		"Content-Type": "application/json",
		"Origin":       ep.base,
		"Referer":      ep.base + "/",
	}
}

// headers are used for setup/drivews/docws calls.
func (s *session) headers() map[string]string {
	h := s.commonHeaders()
	h["Cookie"] = s.cookieString()
	return h
}

// authHeaders are used for idmsa (sign-in / 2FA) calls.
func (s *session) authHeaders() map[string]string {
	frameTag := "auth-" + s.FrameID
	ep := s.endpoints()
	origin := strings.TrimSuffix(ep.auth, "/appleauth/auth")
	h := map[string]string{
		"Accept":                           "application/json",
		"Content-Type":                     "application/json",
		"Origin":                           origin,
		"Referer":                          origin + "/",
		"X-Apple-Widget-Key":               s.ClientID,
		"X-Apple-OAuth-Client-Id":          s.ClientID,
		"X-Apple-OAuth-Client-Type":        "firstPartyAuth",
		"X-Apple-OAuth-Redirect-URI":       ep.base,
		"X-Apple-OAuth-Require-Grant-Code": "true",
		"X-Apple-OAuth-Response-Mode":      "web_message",
		"X-Apple-OAuth-Response-Type":      "code",
		"X-Apple-OAuth-State":              frameTag,
		"X-Apple-Frame-Id":                 frameTag,
		"X-Requested-With":                 "XMLHttpRequest",
		"X-Apple-Mandate-Security-Upgrade": "0",
		"X-Apple-I-Require-UE":             "true",
		"X-Apple-I-FD-Client-Info":         `{"U":"` + iCloudUserAgent + `","L":"en-US","Z":"GMT-05:00","V":"1.1","F":""}`,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AuthAttributes != "" {
		h["X-Apple-Auth-Attributes"] = s.AuthAttributes
	}
	if s.Scnt != "" {
		h["scnt"] = s.Scnt
	}
	if s.SessionID != "" {
		h["X-Apple-ID-Session-Id"] = s.SessionID
	}
	return h
}

// ---------- sign in ----------

func (s *session) requires2FA() bool {
	if s.needs2FA {
		return true
	}
	return s.AccountInfo.DsInfo != nil && s.AccountInfo.DsInfo.HsaVersion == 2 && s.AccountInfo.HsaChallengeRequired
}

// signIn performs SRP authentication. On return, requires2FA() tells whether a code is needed.
func (s *session) signIn(ctx context.Context, appleID, password string) error {
	appleID = strings.ToLower(strings.TrimSpace(appleID)) // Apple's SRP proof uses the lowercase name
	s.needs2FA = false
	if err := s.authStart(ctx); err != nil {
		return fmt.Errorf("authStart: %w", err)
	}
	if _, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().auth + "/federate",
		Query:   url.Values{"isRememberMeEnabled": {"true"}},
		Headers: s.authHeaders(),
		JSON:    map[string]any{"accountName": appleID, "rememberMe": true},
	}); err != nil {
		return fmt.Errorf("federate: %w", err)
	}

	client, err := newSRPClient()
	if err != nil {
		return err
	}
	var initResp struct {
		Iteration int    `json:"iteration"`
		Salt      string `json:"salt"`
		Protocol  string `json:"protocol"`
		B         string `json:"b"`
		C         string `json:"c"`
	}
	if _, err := s.doJSON(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().auth + "/signin/init",
		Headers: s.authHeaders(),
		JSON: map[string]any{
			"a":           base64.StdEncoding.EncodeToString(client.aBytes()),
			"accountName": appleID,
			"protocols":   []string{"s2k", "s2k_fo"},
		},
	}, &initResp); err != nil {
		return fmt.Errorf("signin/init: %w", err)
	}
	serverB, err := base64.StdEncoding.DecodeString(initResp.B)
	if err != nil {
		return fmt.Errorf("decode B: %w", err)
	}
	salt, err := base64.StdEncoding.DecodeString(initResp.Salt)
	if err != nil {
		return fmt.Errorf("decode salt: %w", err)
	}
	key, err := derivePassword(password, salt, initResp.Iteration, initResp.Protocol)
	if err != nil {
		return err
	}
	if err := client.processChallenge([]byte(appleID), key, salt, serverB); err != nil {
		return err
	}

	trustTokens := []string{}
	if s.TrustToken != "" {
		trustTokens = []string{s.TrustToken}
	}
	resp, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().auth + "/signin/complete",
		Query:   url.Values{"isRememberMeEnabled": {"true"}},
		Headers: s.authHeaders(),
		JSON: map[string]any{
			"accountName": appleID,
			"m1":          base64.StdEncoding.EncodeToString(client.M1),
			"m2":          base64.StdEncoding.EncodeToString(client.M2),
			"c":           initResp.C,
			"rememberMe":  true,
			"trustTokens": trustTokens,
		},
		IgnoreStatus: true,
	})
	if err != nil {
		return fmt.Errorf("signin/complete: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusConflict: // 2FA required
		s.needs2FA = true
		return nil
	case http.StatusPreconditionFailed: // non-2FA account needs repair/complete
		_, _, err := s.do(ctx, reqOpts{
			Method:  http.MethodPost,
			URL:     s.endpoints().auth + "/repair/complete",
			Headers: s.authHeaders(),
			JSON:    map[string]any{},
		})
		return err
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("sign in failed: incorrect Apple ID or password (app-specific passwords are not accepted)")
	default:
		return fmt.Errorf("sign in failed: HTTP %d", resp.StatusCode)
	}
}

func (s *session) authStart(ctx context.Context) error {
	frameTag := "auth-" + s.FrameID
	q := url.Values{}
	q.Set("frame_id", frameTag)
	q.Set("language", "en_US")
	q.Set("skVersion", "7")
	q.Set("iframeId", frameTag)
	q.Set("client_id", s.ClientID)
	q.Set("redirect_uri", s.endpoints().base)
	q.Set("response_type", "code")
	q.Set("response_mode", "web_message")
	q.Set("state", frameTag)
	q.Set("authVersion", "latest")
	_, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodGet,
		URL:     s.endpoints().auth + "/authorize/signin",
		Query:   q,
		Headers: map[string]string{"Accept": "*/*"},
	})
	return err
}

// authWithToken exchanges the session token for iCloud web cookies.
func (s *session) authWithToken(ctx context.Context) error {
	var login struct {
		accountInfo
		DomainToUse string `json:"domainToUse"`
	}
	resp, err := s.doJSON(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().setup + "/accountLogin",
		Headers: s.commonHeaders(),
		JSON: map[string]any{
			"accountCountryCode": s.AccountCountry,
			"dsWebAuthToken":     s.SessionToken,
			"extended_login":     true,
			"trustToken":         s.TrustToken,
		},
		IgnoreStatus: true,
	}, &login)
	if err != nil {
		return fmt.Errorf("accountLogin: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		s.AccountInfo = login.accountInfo
		// An account with a pending action on iCloud.com (new terms, often after
		// moving to iCloud.com.cn) gets a REPAIR cookie instead of the web token;
		// every later call would fail with "Missing X-APPLE-WEBAUTH-TOKEN cookie".
		if !s.hasCookie("X-APPLE-WEBAUTH-TOKEN") && s.hasCookie("X-APPLE-WEBAUTH-REPAIR") {
			return fmt.Errorf("Apple wants this Apple ID to finish a step on %s first (usually accepting the iCloud terms): "+
				"sign in there once in a browser, accept what it asks, then save this storage again", s.endpoints().base)
		}
		return nil
	case http.StatusFound:
		if err := s.setDomain(login.DomainToUse); err != nil {
			return err
		}
		return errDomainChanged
	default:
		return fmt.Errorf("accountLogin returned HTTP %d", resp.StatusCode)
	}
}

// validateSession checks the saved cookies and refreshes AccountInfo.
func (s *session) validateSession(ctx context.Context) error {
	var info accountInfo
	if _, err := s.doJSON(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().setup + "/validate",
		Headers: s.headers(),
	}, &info); err != nil {
		return err
	}
	s.AccountInfo = info
	s.needs2FA = false
	return nil
}

// ---------- 2FA ----------

func (s *session) requestPush(ctx context.Context) error {
	_, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPut,
		URL:     s.endpoints().auth + "/verify/trusteddevice/securitycode",
		Headers: s.authHeaders(),
	})
	return err
}

// acceptedDespiteConflict: since mid-2026 idmsa may answer 409 to an accepted
// code, but it still issues a session token.
func acceptedDespiteConflict(resp *http.Response) bool {
	return resp != nil && resp.StatusCode == http.StatusConflict && resp.Header.Get("X-Apple-Session-Token") != ""
}

func (s *session) validate2FACode(ctx context.Context, code string) error {
	resp, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().auth + "/verify/trusteddevice/securitycode",
		Headers: s.authHeaders(),
		JSON:    map[string]any{"securityCode": map[string]string{"code": code}},
	})
	if err != nil && !acceptedDespiteConflict(resp) {
		return fmt.Errorf("verification code rejected: %w", err)
	}
	return s.trustSession(ctx)
}

func (s *session) getAuthState(ctx context.Context) (*authStateResponse, error) {
	var st authStateResponse
	if _, err := s.doJSON(ctx, reqOpts{
		Method:  http.MethodGet,
		URL:     s.endpoints().auth,
		Headers: s.authHeaders(),
	}, &st); err != nil {
		return nil, err
	}
	if n := st.PhoneNumberVerification; n != nil && st.AuthenticationType == "" {
		st.TrustedPhoneNumbers = n.TrustedPhoneNumbers
		st.TrustedPhoneNumber = n.TrustedPhoneNumber
		st.NoTrustedDevices = n.NoTrustedDevices
		st.AuthenticationType = n.AuthenticationType
	}
	if len(st.TrustedPhoneNumbers) == 0 && st.TrustedPhoneNumber != nil {
		st.TrustedPhoneNumbers = []trustedPhone{*st.TrustedPhoneNumber}
	}
	return &st, nil
}

func (s *session) requestSMS(ctx context.Context, phoneID int, mode string) error {
	_, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPut,
		URL:     s.endpoints().auth + "/verify/phone",
		Headers: s.authHeaders(),
		JSON:    map[string]any{"phoneNumber": map[string]any{"id": phoneID}, "mode": mode},
	})
	return err
}

func (s *session) validateSMS(ctx context.Context, code string, phoneID int, mode string) error {
	resp, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodPost,
		URL:     s.endpoints().auth + "/verify/phone/securitycode",
		Headers: s.authHeaders(),
		JSON: map[string]any{
			"securityCode": map[string]string{"code": code},
			"phoneNumber":  map[string]any{"id": phoneID},
			"mode":         mode,
		},
	})
	if err != nil && !acceptedDespiteConflict(resp) {
		return fmt.Errorf("SMS code rejected: %w", err)
	}
	return s.trustSession(ctx)
}

// trustSession obtains a trust token and then logs in to iCloud.
func (s *session) trustSession(ctx context.Context) error {
	if _, _, err := s.do(ctx, reqOpts{
		Method:  http.MethodGet,
		URL:     s.endpoints().auth + "/2sv/trust",
		Headers: s.authHeaders(),
	}); err != nil {
		return fmt.Errorf("2sv/trust: %w", err)
	}
	return s.authWithToken(ctx)
}

// ---------- Advanced Data Protection ----------

// ensurePCS requests the PCS cookie needed by iCloud Drive when ADP is on.
// Apple may ask for approval on a trusted device; it polls every 10s until wait elapses.
func (s *session) ensurePCS(ctx context.Context, wait time.Duration) error {
	const cookieName = "X-APPLE-WEBAUTH-PCS-Documents"
	ws := s.AccountInfo.Webservices[wsDrive]
	if ws == nil || !ws.PcsRequired || s.hasCookie(cookieName) {
		return nil
	}
	deadline := time.Now().Add(wait)
	for {
		var r struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if _, err := s.doJSON(ctx, reqOpts{
			Method:  http.MethodPost,
			URL:     s.endpoints().setup + "/requestPCS",
			Headers: s.headers(),
			JSON:    map[string]any{"appName": "iclouddrive", "derivedFromUserAction": true},
		}, &r); err != nil {
			return fmt.Errorf("requestPCS: %w", err)
		}
		if r.Status == "success" {
			if !s.hasCookie(cookieName) {
				return errors.New("requestPCS succeeded but the PCS cookie is missing")
			}
			return nil
		}
		log.Infof("[iCloudDrive] waiting for Advanced Data Protection approval on a trusted device: %s", r.Message)
		if time.Now().Add(10 * time.Second).After(deadline) {
			return errPCSPending
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

var errPCSPending = errors.New("Advanced Data Protection is on: approve the \"Access iCloud Data\" request on your iPhone/iPad/Mac " +
	"(Settings > Apple Account > iCloud > Access iCloud Data on the Web must be ON), then save this storage again")

// ---------- pending 2FA state ----------

// pendingAuth is what must survive between "save #1" (code pushed) and "save #2" (code entered).
type pendingAuth struct {
	Scnt           string `json:"s"`
	SessionID      string `json:"i"`
	AuthAttributes string `json:"a"`
	FrameID        string `json:"f"`
	SessionToken   string `json:"t"`
	AccountCountry string `json:"ac"`
	DomainToUse    string `json:"d,omitempty"`
	Cookies        string `json:"ck,omitempty"`
	PhoneID        int    `json:"pid,omitempty"`
	PhoneMode      string `json:"pm,omitempty"`
}

func (s *session) savePending(phoneID int, phoneMode string) string {
	p := pendingAuth{
		Scnt: s.Scnt, SessionID: s.SessionID, AuthAttributes: s.AuthAttributes, FrameID: s.FrameID,
		SessionToken: s.SessionToken, AccountCountry: s.AccountCountry, DomainToUse: s.DomainToUse,
		Cookies: s.cookieString(), PhoneID: phoneID, PhoneMode: phoneMode,
	}
	b, _ := json.Marshal(p)
	return base64.StdEncoding.EncodeToString(b)
}

func loadPending(raw string) (*pendingAuth, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("corrupt auth_state, clear it and save again: %w", err)
	}
	var p pendingAuth
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("corrupt auth_state, clear it and save again: %w", err)
	}
	return &p, nil
}

func (s *session) restorePending(p *pendingAuth) error {
	s.Scnt, s.SessionID, s.AuthAttributes = p.Scnt, p.SessionID, p.AuthAttributes
	s.FrameID, s.SessionToken, s.AccountCountry = p.FrameID, p.SessionToken, p.AccountCountry
	s.Cookies = parseCookies(p.Cookies)
	if p.DomainToUse != "" {
		return s.setDomain(p.DomainToUse)
	}
	return nil
}

func (s *session) clearCookies() {
	s.mu.Lock()
	s.Cookies = nil
	s.mu.Unlock()
}
