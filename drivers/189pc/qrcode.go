package _189pc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand"
	"net/http/cookiejar"
	"regexp"
	"time"

	"github.com/skip2/go-qrcode"
)

const (
	qrPollInterval = 2 * time.Second
	qrPollTimeout  = 20 * time.Second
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

// 新版登录页在跳转 URL 中提供 lt 和 reqId，旧版直接在页面中提供全部参数。
func (y *Cloud189PC) initBaseParams(ctx context.Context) (baseLoginParam, error) {
	var p baseLoginParam
	if y.UserFinger == "" {
		y.UserFinger = fmt.Sprint(rand.Int63n(9e9) + 1e9)
	}
	// 运行期间密码续登复用当前账号的 Cookie，避免并发请求期间更换 Jar。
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

func (p *qrLoginParam) prompt(message string) error {
	png, err := qrcode.Encode(p.UUID, qrcode.Medium, 256)
	if err != nil {
		return err
	}
	return fmt.Errorf(`need verify: %s<br><img src="data:image/png;base64,%s"/>`, message, base64.StdEncoding.EncodeToString(png))
}

func (y *Cloud189PC) loginByQRCode(ctx context.Context) error {
	// 第一次保存只展示二维码。更新存储会复用驱动实例及其 Cookie。
	if y.qrParam == nil {
		base, err := y.initBaseParams(ctx)
		if err != nil {
			return err
		}
		var p qrLoginParam
		if err := y.postLogin(ctx, base, "getUUID.do", map[string]string{"appId": APP_ID}, &p); err != nil {
			return err
		}
		if p.UUID == "" || p.EncryUUID == "" {
			return errors.New("189pc: missing QR login parameters")
		}
		p.baseLoginParam = base
		y.qrParam = &p
		return p.prompt("Scan the QR code with the 189 Cloud app, confirm the sign-in, then save the storage again")
	}

	p := y.qrParam
	poll, cancel := context.WithTimeout(ctx, qrPollTimeout)
	defer cancel()
	message := "Waiting for the scan: scan the QR code, confirm, then save the storage again"
	for {
		now := time.Now()
		var state struct {
			Status      *int
			RedirectURL string
		}
		err := y.postLogin(poll, p.baseLoginParam, "qrcodeLoginState.do", map[string]string{
			"appId": APP_ID, "clientType": "1", "returnUrl": RETURN_URL,
			"paramId": p.ParamId, "uuid": p.UUID, "encryuuid": p.EncryUUID,
			"cb_SaveName": "3", "isOauth2": "false", "state": "",
			"date": now.Format("2006-01-0215:04:05.000"), "timeStamp": fmt.Sprint(now.UnixMilli()),
		}, &state)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if poll.Err() != nil {
			return p.prompt(message)
		}
		if err != nil {
			return err
		}
		if state.Status == nil {
			return errors.New("189pc: missing QR login status")
		}
		switch *state.Status {
		case 0:
			y.qrParam = nil
			return y.exchangeSession(ctx, state.RedirectURL)
		case -106:
			message = "Waiting for the scan: scan the QR code, confirm, then save the storage again"
		case -11002:
			message = "Scanned: confirm the sign-in on your phone, then save the storage again"
		case -11001:
			y.qrParam = nil
			return errors.New("QR code expired: save the storage again to get a new one")
		default:
			y.qrParam = nil
			return fmt.Errorf("189pc: QR login failed (status %d)", *state.Status)
		}
		select {
		case <-poll.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return p.prompt(message)
		case <-time.After(qrPollInterval):
		}
	}
}
