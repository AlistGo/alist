package _189pc

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http/cookiejar"
	"regexp"
	"time"
)

const (
	qrPollInterval = 2 * time.Second
	qrPollFailures = 3 // consecutive failed polls that end a QR sign-in
)

func (y *Cloud189PC) loginHeaders(p baseLoginParam) map[string]string {
	return map[string]string{
		"REQID":       p.ReqId,
		"lt":          p.Lt,
		"Referer":     p.Referer,
		"user-finger": y.UserFinger,
	}
}

func (y *Cloud189PC) postLogin(ctx context.Context, p baseLoginParam, action string, form map[string]string, result any) error {
	res, err := y.client.R().SetContext(ctx).SetHeaders(y.loginHeaders(p)).
		SetFormData(form).ForceContentType("application/json").SetResult(result).
		Post(AUTH_URL + "/api/logbox/oauth2/" + action)
	if err != nil {
		return err
	}
	if !res.IsSuccess() {
		return fmt.Errorf("189pc: %s HTTP %d", action, res.StatusCode())
	}
	return nil
}

// initBaseParams opens the login page. The new page passes lt and reqId in the
// redirect URL; the old page has every parameter in its HTML.
func (y *Cloud189PC) initBaseParams(ctx context.Context) (baseLoginParam, error) {
	var p baseLoginParam
	if y.UserFinger == "" {
		y.UserFinger = fmt.Sprint(rand.Int63n(9e9) + 1e9)
	}
	// A password sign-in while running reuses the account cookies, so the jar
	// is not replaced under concurrent requests.
	if y.tokenInfo.Load() == nil {
		jar, _ := cookiejar.New(nil)
		y.client.SetCookieJar(jar)
	}
	res, err := y.client.R().SetContext(ctx).SetQueryParams(map[string]string{
		"appId": APP_ID, "clientType": CLIENT_TYPE, "returnURL": RETURN_URL,
		"timeStamp": fmt.Sprint(timestamp()),
	}).Get(WEB_URL + "/api/portal/unifyLoginForPC.action")
	if err != nil {
		return p, err
	}
	if !res.IsSuccess() {
		return p, fmt.Errorf("189pc: login page HTTP %d", res.StatusCode())
	}
	page := res.RawResponse.Request.URL
	p.Referer = page.String()
	p.Lt, p.ReqId = page.Query().Get("lt"), page.Query().Get("reqId")
	if p.Lt == "" || p.ReqId == "" {
		match := func(pattern string) string {
			if parts := regexp.MustCompile(pattern).FindStringSubmatch(res.String()); len(parts) == 2 {
				return parts[1]
			}
			return ""
		}
		p.Lt = match(`lt\s*=\s*"([^"]+)"`)
		p.ReqId = match(`reqId\s*=\s*"([^"]+)"`)
		p.ParamId = match(`paramId\s*=\s*"([^"]+)"`)
		p.CaptchaToken = match(`'captchaToken' value='([^']+)'`)
		if p.Lt == "" || p.ReqId == "" || p.ParamId == "" {
			return p, errors.New("189pc: missing login page parameters")
		}
		return p, nil
	}

	var conf struct {
		Result String
		Data   struct{ ParamId string }
	}
	err = y.postLogin(ctx, p, "appConf.do", map[string]string{"version": "2.0", "appKey": APP_ID}, &conf)
	if err != nil {
		return p, err
	}
	if (conf.Result != "" && conf.Result != "0") || conf.Data.ParamId == "" {
		return p, errors.New("189pc: missing login paramId")
	}
	p.ParamId = conf.Data.ParamId
	return p, nil
}

// QR sign-in states reported by qrcodeLoginState.do.
const (
	qrStateDone    = 0
	qrStateWaiting = -106
	qrStateScanned = -11002
	qrStateExpired = -11001
)

// getQRCode starts a QR sign-in. The UUID is the QR code content.
func (y *Cloud189PC) getQRCode(ctx context.Context) (*qrLoginParam, error) {
	base, err := y.initBaseParams(ctx)
	if err != nil {
		return nil, err
	}
	var p qrLoginParam
	if err := y.postLogin(ctx, base, "getUUID.do", map[string]string{"appId": APP_ID}, &p); err != nil {
		return nil, err
	}
	if p.UUID == "" || p.EncryUUID == "" {
		return nil, errors.New("189pc: missing QR login parameters")
	}
	p.baseLoginParam = base
	return &p, nil
}

// qrState asks once whether the QR code was scanned and confirmed.
func (y *Cloud189PC) qrState(ctx context.Context, p *qrLoginParam) (int, string, error) {
	now := time.Now()
	var state struct {
		Status      *int
		RedirectURL string
	}
	err := y.postLogin(ctx, p.baseLoginParam, "qrcodeLoginState.do", map[string]string{
		"appId": APP_ID, "clientType": "1", "returnUrl": RETURN_URL,
		"paramId": p.ParamId, "uuid": p.UUID, "encryuuid": p.EncryUUID,
		"cb_SaveName": "3", "isOauth2": "false", "state": "",
		"date": now.Format("2006-01-0215:04:05.000"), "timeStamp": fmt.Sprint(now.UnixMilli()),
	}, &state)
	if err != nil {
		return 0, "", err
	}
	if state.Status == nil {
		return 0, "", errors.New("189pc: missing QR login status")
	}
	return *state.Status, state.RedirectURL, nil
}
