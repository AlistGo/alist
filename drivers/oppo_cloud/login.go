package oppo_cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
)

// In-page sign-in (driver.Login) with the QR code or SMS of the HeyTap
// account page, the one the web version of OPPO Cloud opens:
//
//  1. cloud.oppo.com hands out a sign-in state; AList makes a PKCE pair.
//  2. QR: id.heytap.com makes a QR code; the phone scans it and confirms.
//     SMS: the page checks the mobile number, may ask for a DingXiang
//     captcha, then sends a verification code.
//  3. The account page checks the confirmed QR code or the SMS code
//     (processToken), asks whether the account needs an extra step such
//     as the account password, and signs in, which returns an
//     authorization code for cloud.oppo.com.
//  4. ck-rest-cn.oppo.com trades the code for the web session cookies, which
//     are saved in the storage settings.

const (
	loginMethodQR  = "qr"
	loginMethodSMS = "sms"

	cloudBizAppKey        = "RDYndWw4gAXbAT3YTTLaCw"            // OPPO Cloud web at id.heytap.com
	heytapAcAppKey        = "CuGsbe6HdAe6vDBHFew2Di"            // the account web app itself
	scanSceneID           = "7ZnczV5V9PmYBpMCKTiL"              // sign-in scene of the account web app
	smsSceneID            = scanSceneID                         // mobile-code login uses the same web scene
	cloudCallback         = "https://cloud.oppo.com/login.html" // registered for cloudBizAppKey
	qrAppID               = "usercenter-web"
	qrPollFailures        = 3 // consecutive failed polls that end the sign-in
	heytapCaptcha         = "101001"
	heytapBadCaptcha      = "101003"
	heytapBadPhone        = "101004"
	heytapPageExpired     = "200047"
	heytapIdentifyCaptcha = "200048"
	heytapPageExpired2    = "200052"
	heytapPageExpired3    = "100006"
	maxQRImageBytes       = 1 << 20
	heytapCaptchaAppID    = "4060aaa7cc8011b8664cb83cf655c3c0"
	heytapCaptchaHost     = "https://cap-sec-gl.heytapmobi.com"
)

// qrPollInterval is a variable so tests can poll faster.
var qrPollInterval = 3 * time.Second

func (d *OPPOCloud) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodQR}, {Name: loginMethodSMS}}
}

func (d *OPPOCloud) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var add Addition
	if len(form) > 0 {
		_ = json.Unmarshal(form, &add)
	}
	if flow, err := resumeUntrustedLogin(ctx, add); flow != nil || err != nil {
		return flow, err
	}
	s, err := newSignIn(add.DeviceID)
	if err != nil {
		return nil, err
	}
	if err := s.prepare(ctx); err != nil {
		return nil, err
	}
	_ = s.heytapPost(ctx, "/identity/web/v1/config/login", map[string]any{}, nil, nil)
	if method == loginMethodSMS {
		return newSMSFlow(s), nil
	}
	if method != loginMethodQR {
		return nil, errors.New("unknown sign-in method")
	}
	qid, img, err := s.newQRCode(ctx)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithCancel(context.Background())
	f := &qrLogin{s: s, qid: qid, cancel: cancel, done: make(chan struct{})}
	f.step = driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the HeyTap account of your OPPO phone (Settings > Account, scan icon).",
		Params:  map[string]string{"app": "OPPO account"},
		QRImage: img,
	}
	go f.poll(pctx)
	return f, nil
}

// signIn is one sign-in attempt with its own cookies and envelope key.
type signIn struct {
	jar      http.CookieJar
	client   *http.Client
	env      *heytapEnvelope
	deviceID string
	state    string
	verifier string
	pkce     string // code challenge
}

func newSignIn(deviceID string) (*signIn, error) {
	if len(deviceID) != 32 {
		deviceID = randomHex(32)
	}
	env, err := newHeytapEnvelope()
	if err != nil {
		return nil, err
	}
	jar := newJar()
	s := &signIn{jar: jar, client: newClient(jar, 30*time.Second), env: env, deviceID: deviceID}
	s.verifier, s.pkce = newPKCE()
	return s, nil
}

func (s *signIn) callback() string {
	if s.state == "" {
		return cloudCallback
	}
	return cloudCallback + "?state=" + url.QueryEscape(s.state)
}

// prepare gets the sign-in state from cloud.oppo.com. The web page goes on
// without one when this fails, and so does AList.
func (s *signIn) prepare(ctx context.Context) error {
	env, err := newCloudEnvelope()
	if err != nil {
		return err
	}
	plain, _ := json.Marshal(map[string]any{
		"timestamp":         time.Now().UnixMilli(),
		"nonce":             rand.IntN(1000000),
		"deviceFingerprint": s.deviceID,
		"brand":             brand,
		"ctoken":            ctoken(""),
		tokenKey:            "",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudWebBase+"/ucweb/login/v1/state", strings.NewReader(env.seal(plain)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	setWebHeaders(req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	answer, err := env.open(body)
	if err != nil {
		return nil
	}
	var res struct {
		Code flexString `json:"code"`
		Data string     `json:"data"`
	}
	if json.Unmarshal(answer, &res) == nil && res.Code == "200" {
		s.state = res.Data
	}
	return nil
}

// heytapResult is the answer shape of id.heytap.com.
type heytapResult struct {
	Code  flexString      `json:"code"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// heytapPost sends a signed, encrypted request to the account pages.
func (s *signIn) heytapPost(ctx context.Context, path string, body any, extra map[string]string, out any) error {
	plain, err := json.Marshal(body)
	if err != nil {
		return err
	}
	envelope, _ := json.Marshal(s.env.seal(plain))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, heytapBase+path, bytes.NewReader(envelope))
	if err != nil {
		return err
	}
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	h := req.Header
	h.Set("User-Agent", userAgent)
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("Content-Type", "application/json;charset=UTF-8")
	h.Set("Accept-Language", "zh-CN")
	h.Set("Origin", "https://id.heytap.com")
	h.Set("Referer", "https://id.heytap.com/")
	h.Set("X-App-TraceId", "LG_"+randomString(32, keyAlphabet+"ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	h.Set("X-App-DeviceId", s.deviceID)
	h.Set("X-App-AcAppKey", heytapAcAppKey)
	h.Set("X-Biz-AppKey", cloudBizAppKey)
	h.Set("X-Device-Brand", "HEYTAP")
	h.Set("X-Device-ClientType", "WEB")
	h.Set("X-Web-Client-Type", "pc")
	h.Set("X-App-FromHT", "true")
	h.Set("X-App-OverseaClient", "false")
	h.Set("X-Timezone", "GMT+8")
	h.Set("X-Envelope-Version", "V1")
	h.Set("X-Sign-Key", heytapSignKey)
	h.Set("X-Sign", heytapSign(plain, now))
	h.Set("X-RequestTime", now)
	for k, v := range extra {
		h.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HeyTap account answered HTTP %d", resp.StatusCode)
	}
	answer := raw
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] != '{' {
		if answer, err = s.env.open(trimmed); err != nil {
			return errors.New("HeyTap account sent an unreadable answer")
		}
	}
	var res heytapResult
	if err := json.Unmarshal(answer, &res); err != nil {
		return errors.New("HeyTap account sent an unreadable answer")
	}
	if res.Code != "200" {
		e := &apiError{Code: string(res.Code)}
		if res.Error != nil {
			e.Message = res.Error.Message
		}
		return fmt.Errorf("%s: %w", path, e)
	}
	if out != nil && len(res.Data) > 0 {
		if err := json.Unmarshal(res.Data, out); err != nil {
			return errors.New("HeyTap account sent an unexpected answer")
		}
	}
	return nil
}

// newQRCode asks for a QR code and returns its ID and image as PNG.
func (s *signIn) newQRCode(ctx context.Context) (string, []byte, error) {
	var qr struct {
		Qid       string `json:"qid"`
		QrcodeURL string `json:"qrcodeUrl"`
	}
	if err := s.heytapPost(ctx, "/identity/v1/authn/scan-code/generate-qrcode", map[string]any{"appId": qrAppID}, nil, &qr); err != nil {
		return "", nil, err
	}
	u, err := url.Parse(qr.QrcodeURL)
	if qr.Qid == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", nil, errors.New("HeyTap account sent no QR code")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, qr.QrcodeURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("could not load the QR code: HTTP %d", resp.StatusCode)
	}
	img, _, err := image.Decode(io.LimitReader(resp.Body, maxQRImageBytes))
	if err != nil {
		return "", nil, errors.New("could not read the QR code image")
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", nil, err
	}
	return qr.Qid, buf.Bytes(), nil
}

const (
	qrInitial           = "INITIAL"
	qrScanned           = "SCANNED"
	qrConfirmed         = "CONFIRMED"
	qrCanceledLogin     = "CANCELED_LOGIN"
	qrCanceledAuthorize = "CANCELED_AUTHORIZE"
)

func (s *signIn) qrStatus(ctx context.Context, qid string) (string, error) {
	var st struct {
		QrCodeStatus string `json:"qrCodeStatus"`
	}
	err := s.heytapPost(ctx, "/identity/v1/authn/scan-code/check-qrcode", map[string]any{"qid": qid}, nil, &st)
	return st.QrCodeStatus, err
}

var errQRExpired = errors.New("the QR code expired or the sign-in was canceled on the phone: start the sign-in again")

// finish turns a confirmed QR code into OPPO Cloud session cookies.
func (s *signIn) finish(ctx context.Context, qid string) (string, error) {
	var check struct {
		ProcessToken string `json:"processToken"`
	}
	err := s.heytapPost(ctx, "/identity/v1/authn/check", map[string]any{
		"accountId":        qid,
		"sceneId":          scanSceneID,
		"fromRegisterPage": false,
		"deviceToken":      "{}",
	}, map[string]string{"X-Validation-Method": "scan"}, &check)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Code == heytapCaptcha {
		return "", errors.New("the HeyTap account asks for a captcha check, which AList cannot show: wait a while and sign in again")
	}
	if err != nil {
		return "", err
	}
	if check.ProcessToken == "" {
		return "", errors.New("HeyTap account sent no sign-in token")
	}
	return s.finishWithToken(ctx, check.ProcessToken, "")
}

// finishWithToken turns a checked process token into OPPO Cloud cookies.
func (s *signIn) finishWithToken(ctx context.Context, processToken, ticket string) (string, error) {
	var judge struct {
		CompletionURL string `json:"completionUrl"`
	}
	if err := s.heytapPost(ctx, "/completion/v1/redirect-judge", map[string]any{"processToken": processToken, "ticket": ticket, "reRegister": false}, nil, &judge); err != nil {
		return "", fmt.Errorf("redirect-judge: %w", err)
	}
	if judge.CompletionURL != "" {
		return "", errors.New("the HeyTap account must finish a step first (such as new terms): sign in once at https://cloud.oppo.com in a browser, then sign in here again")
	}
	var login struct {
		Code string `json:"code"`
	}
	if err := s.heytapPost(ctx, "/identity/web/v1/authn/login", map[string]any{
		"callback":      s.callback(),
		"codeChallenge": s.pkce,
		"processToken":  processToken,
		"ticket":        ticket,
	}, nil, &login); err != nil {
		return "", fmt.Errorf("HeyTap login: %w", err)
	}
	if login.Code == "" {
		return "", errors.New("HeyTap account sent no authorization code")
	}
	cookies, err := s.cloudLogin(ctx, login.Code)
	if err != nil {
		return "", fmt.Errorf("OPPO Cloud login: %w", err)
	}
	need, err := s.needsCloudTrust(ctx)
	if err != nil {
		return "", fmt.Errorf("OPPO Cloud device status: %w", err)
	}
	if need {
		return cookies, errNeedCloudTrust
	}
	return cookies, nil
}

var errNeedCloudTrust = errors.New("OPPO Cloud has not trusted this browser yet")

// cloudLogin trades the authorization code for the web session.
func (s *signIn) cloudLogin(ctx context.Context, code string) (string, error) {
	body := map[string]any{
		"timestamp":         time.Now().UnixMilli(),
		"nonce":             rand.IntN(1000000),
		"code":              code,
		"deviceFingerprint": s.deviceID,
		"userAgent":         userAgent,
		"brand":             brand,
		"codeVerifier":      s.verifier,
		"ctoken":            ctoken(""),
		tokenKey:            "",
	}
	if s.state != "" {
		body["state"] = s.state
	}
	plain, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, restBase+"/ucweb/token/v1/login", bytes.NewReader(plain))
	if err != nil {
		return "", err
	}
	setWebHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OPPO Cloud sign-in answered HTTP %d", resp.StatusCode)
	}
	var res driveResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", errors.New("OPPO Cloud sign-in sent an unexpected answer")
	}
	switch res.Code {
	case "200":
	case "451", "452":
		return "", errors.New("OPPO Cloud does not serve this account's region on cloud.oppo.com: only accounts of mainland China are supported")
	default:
		return "", &apiError{Code: string(res.Code), Message: res.ErrMsg}
	}
	if cookieValue(s.jar, tokenKey) == "" {
		return "", errors.New("OPPO Cloud sign-in returned no web session")
	}
	return encodeCookies(s.jar), nil
}

// qrLogin polls the QR code in the background, so Step returns at once.
type qrLogin struct {
	s      *signIn
	qid    string
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu    sync.Mutex
	step  driver.LoginStep
	err   error
	trust *trustFlow
}

func (f *qrLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	f.mu.Lock()
	trust := f.trust
	step, err := f.step, f.err
	f.mu.Unlock()
	if trust == nil {
		return step, err
	}
	st, e := trust.Step(ctx, in)
	if st.State == driver.LoginStateDone || e != nil && st.State == "" {
		f.mu.Lock()
		f.trust = nil
		f.step, f.err = st, e
		f.mu.Unlock()
	}
	return st, e
}

func (f *qrLogin) Close() {
	f.once.Do(f.cancel)
	<-f.done
}

func (f *qrLogin) set(step driver.LoginStep, err error) {
	f.mu.Lock()
	f.step, f.err = step, err
	f.mu.Unlock()
}

func (f *qrLogin) poll(ctx context.Context) {
	defer close(f.done)
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(qrPollInterval):
		}
		status, err := f.s.qrStatus(ctx, f.qid)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// ride out a short network problem; an expired QR code gets an
			// error answer
			if failures++; failures >= qrPollFailures {
				var apiErr *apiError
				if errors.As(err, &apiErr) {
					err = errQRExpired
				}
				f.set(driver.LoginStep{}, err)
				return
			}
			continue
		}
		failures = 0
		switch status {
		case qrInitial:
		case qrScanned:
			f.set(driver.LoginStep{
				State:   driver.LoginStatePending,
				Prompt:  "scanned",
				Message: "Scanned. Confirm the sign-in on your phone.",
			}, nil)
		case qrConfirmed:
			f.set(driver.LoginStep{State: driver.LoginStatePending, Prompt: "waiting", Message: "Waiting for the provider…"}, nil)
			cookies, err := f.s.finish(ctx, f.qid)
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errNeedCloudTrust) {
				trust, step, trustErr := f.s.startTrust(ctx, cookies)
				f.mu.Lock()
				f.trust = trust
				f.mu.Unlock()
				f.set(step, trustErr)
				return
			}
			if err != nil {
				f.set(driver.LoginStep{}, err)
				return
			}
			f.set(doneLogin(cookies, f.s.deviceID), nil)
			return
		case qrCanceledLogin, qrCanceledAuthorize:
			f.set(driver.LoginStep{}, errQRExpired)
			return
		default:
			f.set(driver.LoginStep{}, fmt.Errorf("unknown QR code state %q", status))
			return
		}
	}
}

var _ driver.Login = (*OPPOCloud)(nil)
