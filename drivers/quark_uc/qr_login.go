package quark

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/net/publicsuffix"
)

const (
	quarkQRHomeURL     = "https://pan.quark.cn/"
	quarkQRTokenURL    = "https://uop.quark.cn/cas/ajax/getTokenForQrcodeLogin"
	quarkQRTicketURL   = "https://uop.quark.cn/cas/ajax/getServiceTicketByQrcodeToken"
	quarkQRExchangeURL = "https://pan.quark.cn/account/info"
	quarkQRScanURL     = "https://su.quark.cn/4_eMHBJ"
	quarkQRConfigURL   = "https://drive.quark.cn/1/clouddrive/config"
	quarkQRPCListURL   = "https://drive-pc.quark.cn/1/clouddrive/file/sort"
	quarkQRListURL     = "https://drive.quark.cn/1/clouddrive/file/sort"
	quarkQRClientID    = "532"
	quarkQRUserAgent   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	quarkListUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/87.0.4280.88 Safari/537.36"

	// QRDuration is the validity window for a Quark QR login session.
	QRDuration = 180 * time.Second
	// QRPollDelay is the minimum interval between consecutive upstream status polls.
	QRPollDelay = 2 * time.Second
	// QRSaveWindow is how long an authorized session stays ready before being saved.
	QRSaveWindow = 5 * time.Minute
	// QRMaxSessions bounds concurrent in-memory Quark QR login sessions.
	QRMaxSessions = 16
)

var (
	// ErrQRInvalidCookie indicates Quark rejected the issued cookie for the target mount.
	ErrQRInvalidCookie = errors.New("the scanned sign-in does not work for this Quark storage: scan again or enter the Cookie manually")
	// ErrQRTooManySessions indicates the in-memory QR session table is full.
	ErrQRTooManySessions = errors.New("too many Quark sign-in requests, try again later")
	// ErrQRNotAuthorized indicates the session does not exist, expired, or has not been confirmed yet.
	ErrQRNotAuthorized = errors.New("Quark QR sign-in is not finished or has expired, scan again")
)

var quarkQRAuthCookieNames = []string{"__pus", "__puus", "__kp", "__kps", "__ktd", "__uid"}

// QRClient handles one Quark web CAS QR login flow. Callers must serialize Start and Poll.
type QRClient struct {
	HTTPClient        *http.Client
	token             string
	retriedPollStatus bool
}

type quarkCASResponse struct {
	Status int `json:"status"`
	Data   struct {
		Members struct {
			Token  string `json:"token"`
			Ticket string `json:"service_ticket"`
		} `json:"members"`
	} `json:"data"`
}

// NewQRClient creates an isolated Quark QR client with its own cookie jar and no redirect following.
func NewQRClient() *QRClient {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return &QRClient{HTTPClient: &http.Client{
		Jar:       jar,
		Timeout:   8 * time.Second,
		Transport: http.DefaultTransport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// EncodeQRPNG encodes a Quark QR login URL into a 320px PNG image.
func EncodeQRPNG(qrURL string) ([]byte, error) {
	return qrcode.Encode(qrURL, qrcode.Medium, 320)
}

// Start opens pan.quark.cn for the CSRF token and requests a fresh CAS QR token.
func (c *QRClient) Start(ctx context.Context) (string, error) {
	if _, _, err := quarkQRLoginRequest(ctx, c.HTTPClient, quarkQRHomeURL, nil, "", false); err != nil {
		return "", fmt.Errorf("open the Quark home page: %w", err)
	}
	_, body, err := quarkQRLoginRequest(ctx, c.HTTPClient, quarkQRTokenURL, quarkCASQuery(), "", true)
	if err != nil {
		return "", fmt.Errorf("get the Quark QR code: %w", err)
	}
	var result quarkCASResponse
	if json.Unmarshal(body, &result) != nil {
		return "", errors.New("unrecognized response from the Quark QR code API")
	}
	if result.Status != 2000000 || result.Data.Members.Token == "" {
		return "", fmt.Errorf("Quark QR code request failed (status %d)", result.Status)
	}
	c.token = result.Data.Members.Token
	c.retriedPollStatus = false
	query := url.Values{
		"token":        {c.token},
		"client_id":    {quarkQRClientID},
		"ssb":          {"weblogin"},
		"uc_param_str": {""},
		"uc_biz_str":   {"S:custom|OPT:SAREA@0|OPT:IMMERSIVE@1|OPT:BACK_BTN_STYLE@0"},
	}
	return quarkQRScanURL + "?" + query.Encode(), nil
}

// Poll checks the QR scan status and, once confirmed, exchanges the single-use ticket for Quark cookies.
func (c *QRClient) Poll(ctx context.Context) (status, cookieStr string, err error) {
	if c.token == "" {
		return "", "", errors.New("the Quark QR session has ended, refresh the QR code")
	}
	query := quarkCASQuery()
	query.Set("token", c.token)
	resp, body, err := quarkQRLoginRequest(ctx, c.HTTPClient, quarkQRTicketURL, query, "", true)
	if err != nil {
		err = fmt.Errorf("check the Quark sign-in status: %w", err)
		if resp == nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return "waiting", "", err
		}
		return "", "", err
	}
	var result quarkCASResponse
	if json.Unmarshal(body, &result) != nil {
		return "", "", errors.New("unrecognized response from the Quark sign-in status API")
	}
	switch result.Status {
	case 50004001:
		c.retriedPollStatus = false
		return "waiting", "", nil
	case 50004002:
		c.token = ""
		return "expired", "", nil
	case 50001:
		if !c.retriedPollStatus {
			c.retriedPollStatus = true
			return "waiting", "", errors.New("the Quark sign-in service is temporarily unavailable")
		}
	case 2000000:
		// A service ticket can be exchanged once. Stop polling before using it.
		c.token = ""
		if result.Data.Members.Ticket == "" {
			return "", "", errors.New("the Quark sign-in status has no ticket, refresh the QR code")
		}
		cookieStr, err := c.exchange(ctx, result.Data.Members.Ticket)
		if err != nil {
			return "", "", err
		}
		return "authorized", cookieStr, nil
	}
	return "", "", fmt.Errorf("Quark sign-in status check failed (status %d)", result.Status)
}

func (c *QRClient) exchange(ctx context.Context, ticket string) (string, error) {
	accountURL, _ := url.Parse(quarkQRExchangeURL)
	var ctoken string
	for _, ck := range c.HTTPClient.Jar.Cookies(accountURL) {
		if ck.Name == "ctoken" {
			ctoken = ck.Value
			break
		}
	}
	// Use a fresh connection so net/http cannot replay the GET on a stale pooled connection.
	client := *c.HTTPClient
	if transport, ok := client.Transport.(*http.Transport); ok {
		exchangeTransport := transport.Clone()
		exchangeTransport.DisableKeepAlives = true
		defer exchangeTransport.CloseIdleConnections()
		client.Transport = exchangeTransport
	}
	_, body, err := quarkQRLoginRequest(ctx, &client, quarkQRExchangeURL, url.Values{
		"st": {ticket},
		"lw": {"scan"},
	}, ctoken, true)
	if err != nil {
		return "", fmt.Errorf("get the Quark sign-in credentials, refresh the QR code: %w", err)
	}
	var result struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
	}
	if json.Unmarshal(body, &result) != nil {
		return "", errors.New("invalid Quark credentials response, refresh the QR code")
	}
	if !result.Success {
		if result.Code == "AUTH_ERROR:50051" {
			return "", errors.New("the Quark sign-in ticket expired, refresh the QR code")
		}
		return "", errors.New("Quark refused to issue credentials, refresh the QR code")
	}
	auth := make(map[string]string, len(quarkQRAuthCookieNames))
	collectQuarkQRAuthCookies(auth, c.HTTPClient.Jar.Cookies(accountURL))
	if auth["__puus"] == "" {
		if auth["__pus"] == "" {
			return "", errors.New("the scan was confirmed, but the Quark account API returned no sign-in Cookie")
		}
		if err := c.completeQuarkQRCookies(ctx, auth); err != nil {
			return "", err
		}
	}
	return quarkQRAuthHeader(auth), nil
}

func collectQuarkQRAuthCookies(auth map[string]string, cookies []*http.Cookie) {
	for _, ck := range cookies {
		if slices.Contains(quarkQRAuthCookieNames, ck.Name) && ck.Value != "" && ck.Valid() == nil {
			auth[ck.Name] = ck.String()
		}
	}
}

func quarkQRAuthHeader(auth map[string]string) string {
	cookies := make([]string, 0, len(auth))
	for _, name := range quarkQRAuthCookieNames {
		if ck := auth[name]; ck != "" {
			cookies = append(cookies, ck)
		}
	}
	return strings.Join(cookies, "; ")
}

func (c *QRClient) completeQuarkQRCookies(ctx context.Context, auth map[string]string) error {
	// A Web ticket can issue only __pus. AList refreshes __puus by calling
	// /config with __pus and omitting __puus. Web directory reads can also issue it.
	configQuery := url.Values{"pr": {"ucpro"}, "fr": {"pc"}}
	webQuery := url.Values{
		"pr": {"ucpro"}, "fr": {"pc"}, "uc_param_str": {""},
		"pdir_fid": {"0"}, "_page": {"1"}, "_size": {"50"}, "_fetch_total": {"1"},
	}
	client := *c.HTTPClient
	jar := client.Jar
	// Send only account Cookie fields to these fixed Quark hosts. CAS cookies
	// stay in the login jar, and cookie forwarding never follows redirects.
	client.Jar = nil
	for _, step := range []struct {
		endpoint string
		query    url.Values
		ua       string
		referer  string
	}{
		{quarkQRConfigURL, configQuery, quarkListUserAgent, "https://pan.quark.cn"},
		{quarkQRPCListURL, webQuery, quarkQRUserAgent, quarkQRHomeURL},
	} {
		resp, _, err := getQuarkQRResponse(ctx, &client, step.endpoint, step.query, map[string]string{
			"Cookie":     quarkQRAuthHeader(auth),
			"User-Agent": step.ua,
			"Referer":    step.referer,
		}, false)
		if err != nil {
			continue
		}
		endpoint, _ := url.Parse(step.endpoint)
		jar.SetCookies(endpoint, resp.Cookies())
		collectQuarkQRAuthCookies(auth, jar.Cookies(endpoint))
		if auth["__puus"] != "" {
			return nil
		}
	}
	return errors.New("the scan was confirmed, but the Quark drive API issued no credentials, scan again")
}

// CheckMount validates that the issued Quark cookie can list the requested root folder.
func (c *QRClient) CheckMount(ctx context.Context, cookieStr, rootID string) error {
	if rootID == "" {
		rootID = "0"
	}
	client := *c.HTTPClient
	client.Jar = nil
	query := url.Values{
		"pr":                   {"ucpro"},
		"fr":                   {"pc"},
		"pdir_fid":             {rootID},
		"_page":                {"1"},
		"_size":                {"100"},
		"_fetch_total":         {"1"},
		"fetch_all_file":       {"1"},
		"fetch_risk_file_name": {"1"},
	}
	resp, body, err := getQuarkQRResponse(ctx, &client, quarkQRListURL, query, map[string]string{
		"User-Agent": quarkListUserAgent,
		"Referer":    "https://pan.quark.cn",
		"Cookie":     cookieStr,
	}, true)
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return ErrQRInvalidCookie
	}
	var result struct {
		Status int  `json:"status"`
		Code   *int `json:"code"`
		Data   struct {
			List []struct {
				ID string `json:"fid"`
			} `json:"list"`
		} `json:"data"`
	}
	decodeErr := json.Unmarshal(body, &result)
	if decodeErr == nil && result.Code != nil && *result.Code == 31001 {
		return ErrQRInvalidCookie
	}
	if err != nil {
		return fmt.Errorf("check the Quark folder: %w", err)
	}
	if decodeErr != nil {
		return errors.New("unrecognized response from the Quark folder API")
	}
	if result.Status != http.StatusOK || result.Code == nil || *result.Code != 0 || result.Data.List == nil {
		return errors.New("Quark returned no valid folder list, check the root folder ID and access rights")
	}
	for _, file := range result.Data.List {
		if file.ID == "" {
			return errors.New("the Quark folder API returned an entry without a file ID")
		}
	}
	return nil
}

func quarkCASQuery() url.Values {
	return url.Values{
		"client_id":  {quarkQRClientID},
		"v":          {"1.2"},
		"request_id": {uuid.NewString()},
	}
}

func quarkQRLoginRequest(ctx context.Context, client *http.Client, endpoint string, query url.Values, ctoken string, readBody bool) (*http.Response, []byte, error) {
	headers := map[string]string{
		"User-Agent":      quarkQRUserAgent,
		"Origin":          "https://pan.quark.cn",
		"Referer":         quarkQRHomeURL,
		"Accept-Language": "zh-CN,zh;q=0.9",
	}
	if ctoken != "" {
		headers["X-CSRF-Token"] = ctoken
	}
	return getQuarkQRResponse(ctx, client, endpoint, query, headers, readBody)
}

func getQuarkQRResponse(ctx context.Context, client *http.Client, endpoint string, query url.Values, headers map[string]string, readBody bool) (*http.Response, []byte, error) {
	if len(query) != 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, errors.New("cannot build the Quark request")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		// Transport errors can include the request URL with the token or ticket.
		return nil, nil, errors.New("cannot reach the Quark service")
	}
	defer resp.Body.Close()
	var statusErr error
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		statusErr = fmt.Errorf("Quark returned HTTP %d", resp.StatusCode)
	}
	if !readBody || resp.StatusCode == http.StatusUnauthorized {
		return resp, nil, statusErr
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return resp, nil, ctx.Err()
		}
		return resp, nil, errors.New("read the Quark response")
	}
	return resp, body, statusErr
}

// QRStartResult is returned when a new Quark QR login session is created.
type QRStartResult struct {
	SessionID string `json:"session_id"`
	QRURL     string `json:"qr_url"`
	QRCode    string `json:"qr_code"`
	ExpiresIn int    `json:"expires_in"`
}

type qrLoginSession struct {
	client    *QRClient
	expiresAt time.Time
	nextPoll  time.Time
	inFlight  bool
	cookie    string
}

// QRSessionManager tracks active admin QR login sessions in memory without leaking cookies to callers.
type QRSessionManager struct {
	mu            sync.Mutex
	sessions      map[string]*qrLoginSession
	clientFactory func() *QRClient
	nowFn         func() time.Time
}

// DefaultQRManager is the process-wide Quark QR login session manager used by admin endpoints.
var DefaultQRManager = NewQRSessionManager()

// NewQRSessionManager initializes a new Quark QR session manager.
func NewQRSessionManager() *QRSessionManager {
	return &QRSessionManager{
		sessions: make(map[string]*qrLoginSession),
	}
}

func (m *QRSessionManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *QRSessionManager) newClient() *QRClient {
	if m.clientFactory != nil {
		return m.clientFactory()
	}
	return NewQRClient()
}

// findLocked must be called with m.mu held.
func (m *QRSessionManager) findLocked(id string, now time.Time) *qrLoginSession {
	login := m.sessions[id]
	if login != nil && !now.Before(login.expiresAt) {
		delete(m.sessions, id)
		return nil
	}
	return login
}

// Remove deletes a session by ID.
func (m *QRSessionManager) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
}

// Start creates a fresh QR login session and returns its opaque session ID and QR image.
func (m *QRSessionManager) Start(ctx context.Context) (*QRStartResult, error) {
	id := rand.Text()
	now := m.now()

	m.mu.Lock()
	if m.sessions == nil {
		m.sessions = make(map[string]*qrLoginSession)
	}
	for sid := range m.sessions {
		m.findLocked(sid, now)
	}
	if len(m.sessions) >= QRMaxSessions {
		m.mu.Unlock()
		return nil, ErrQRTooManySessions
	}
	login := &qrLoginSession{
		client:    m.newClient(),
		expiresAt: now.Add(QRDuration),
		inFlight:  true,
	}
	m.sessions[id] = login
	m.mu.Unlock()

	qrURL, err := login.client.Start(ctx)
	if err != nil {
		m.Remove(id)
		return nil, err
	}
	qrPNG, err := EncodeQRPNG(qrURL)
	if err != nil {
		m.Remove(id)
		return nil, errors.New("cannot generate the Quark sign-in QR code")
	}

	m.mu.Lock()
	now = m.now()
	login.expiresAt = now.Add(QRDuration)
	login.nextPoll = now.Add(QRPollDelay)
	login.inFlight = false
	m.mu.Unlock()

	return &QRStartResult{
		SessionID: id,
		QRURL:     qrURL,
		QRCode:    base64.StdEncoding.EncodeToString(qrPNG),
		ExpiresIn: int(QRDuration / time.Second),
	}, nil
}

// Poll checks the status of an existing session while respecting the upstream poll delay.
func (m *QRSessionManager) Poll(ctx context.Context, sessionID string) (status string, retryable bool, err error) {
	m.mu.Lock()
	now := m.now()
	login := m.findLocked(sessionID, now)
	switch {
	case login == nil:
		m.mu.Unlock()
		return "expired", false, nil
	case login.cookie != "":
		m.mu.Unlock()
		return "authorized", false, nil
	case login.inFlight || now.Before(login.nextPoll):
		m.mu.Unlock()
		return "waiting", false, nil
	}
	login.inFlight = true
	deadline := login.expiresAt
	m.mu.Unlock()

	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	st, cookieStr, pollErr := login.client.Poll(pollCtx)

	m.mu.Lock()
	now = m.now()
	switch {
	case !now.Before(deadline):
		delete(m.sessions, sessionID)
		st, pollErr = "expired", nil
	case st == "waiting":
		login.inFlight = false
		login.nextPoll = now.Add(QRPollDelay)
	case st == "authorized" && cookieStr != "" && pollErr == nil:
		login.cookie = cookieStr
		login.expiresAt = now.Add(QRSaveWindow)
		login.inFlight = false
	default:
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()

	if pollErr != nil {
		return st, st == "waiting", pollErr
	}
	return st, false, nil
}

// ResolveAndCheckCookie verifies an authorized session against Quark's directory API and returns its cookie.
// The caller should call Remove(sessionID) once the storage has been persisted.
func (m *QRSessionManager) ResolveAndCheckCookie(ctx context.Context, sessionID, rootFolderID string) (string, error) {
	m.mu.Lock()
	login := m.findLocked(sessionID, m.now())
	var cookieStr string
	var client *QRClient
	if login != nil {
		cookieStr = login.cookie
		client = login.client
	}
	m.mu.Unlock()
	if cookieStr == "" || client == nil {
		return "", ErrQRNotAuthorized
	}
	if err := client.CheckMount(ctx, cookieStr, strings.TrimSpace(rootFolderID)); err != nil {
		if errors.Is(err, ErrQRInvalidCookie) {
			m.Remove(sessionID)
		}
		return "", err
	}
	return cookieStr, nil
}
