package _189pc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/google/uuid"
)

var errInvalidAccess = errors.New("189pc: invalid access token")
var errLoginExpired = errors.New("189 Cloud sign-in expired: save the storage again to sign in")

func sessionExpired(body []byte) bool {
	return bytes.Contains(body, []byte("userSessionBO is null")) ||
		bytes.Contains(body, []byte("InvalidSessionKey")) ||
		bytes.Contains(body, []byte("session expired"))
}

func (y *Cloud189PC) initAuth(ctx context.Context) error {
	y.authMu.Lock()
	defer y.authMu.Unlock()
	if y.LoginType == "" {
		y.LoginType = "password"
	}
	// 编辑账号或切换登录方式时，不能继续使用旧账号的令牌或验证码。
	identity := y.LoginType
	if y.LoginType == "password" {
		identity += utils.GetMD5EncodeStr(y.Username + "\x00" + y.Password)
	}
	if y.identity != "" && y.identity != identity {
		y.loginParam, y.qrParam = nil, nil
		y.AccessToken, y.RefreshToken = "", ""
	}
	y.identity = identity
	y.tokenInfo.Store(nil)
	if y.AccessToken != "" || y.RefreshToken != "" {
		y.loginParam, y.qrParam = nil, nil
		return y.restoreSession(ctx)
	}
	if y.LoginType == "qrcode" {
		return y.loginByQRCode(ctx)
	}
	if y.Username == "" || y.Password == "" {
		return errors.New("enter the 189 Cloud username and password, or choose QR code login")
	}
	return y.loginByPassword(ctx)
}

func (y *Cloud189PC) sessionRequest(ctx context.Context, method, key, value string) error {
	var apiErr RespErr
	req := y.client.R().SetContext(ctx).SetQueryParams(clientSuffix()).
		SetQueryParam("returnType", "JSON").SetQueryParam(key, value).
		SetHeader("X-Request-ID", uuid.NewString()).SetError(&apiErr)
	if method == http.MethodGet {
		req.SetQueryParam("appId", APP_ID)
	}
	res, err := req.Execute(method, API_URL+"/getSessionForPC.action")
	if err != nil {
		// 不把带令牌的完整 URL 写入存储状态或日志。
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return fmt.Errorf("189pc: get session: %w", err)
	}
	if apiErr.ResCode == "UserInvalidOpenToken" || apiErr.Code == "UserInvalidOpenToken" || apiErr.ErrorCode == "UserInvalidOpenToken" {
		return errInvalidAccess
	}
	if !res.IsSuccess() {
		return fmt.Errorf("189pc: get session HTTP %d", res.StatusCode())
	}
	var s AppSessionResp
	if err := json.Unmarshal(res.Body(), &s); err != nil {
		return fmt.Errorf("189pc: invalid session response: %w", err)
	}
	if s.ResCode == "UserInvalidOpenToken" {
		return errInvalidAccess
	}
	if s.ResCode != "" && s.ResCode != "0" {
		return fmt.Errorf("189pc: get session failed (%s)", s.ResCode)
	}
	if s.SessionKey == "" || s.SessionSecret == "" {
		return errors.New("189pc: missing session key or secret")
	}
	if method == http.MethodGet {
		if s.AccessToken == "" {
			s.AccessToken = y.AccessToken
		}
		if s.RefreshToken == "" {
			s.RefreshToken = y.RefreshToken
		}
	}
	if s.AccessToken == "" {
		return errors.New("189pc: missing access token")
	}
	if err := y.saveTokens(s.AccessToken, s.RefreshToken); err != nil {
		return err
	}
	y.tokenInfo.Store(&s)
	return nil
}

func (y *Cloud189PC) exchangeSession(ctx context.Context, redirect string) error {
	if redirect == "" {
		return errors.New("189pc: missing login redirect URL")
	}
	return y.sessionRequest(ctx, http.MethodPost, "redirectURL", redirect)
}

func (y *Cloud189PC) saveTokens(access, refresh string) error {
	if y.AccessToken == access && y.RefreshToken == refresh {
		return nil
	}
	y.AccessToken, y.RefreshToken = access, refresh
	if y.ID != 0 {
		return op.SaveDriverStorage(y)
	}
	return nil
}

// 并发请求只刷新一次。同一组令牌最多尝试一次续期，避免服务端持续拒绝时递归重试。
func (y *Cloud189PC) refreshSession(ctx context.Context, previous *AppSessionResp) error {
	if y.ref != nil {
		return y.ref.refreshSession(ctx, previous)
	}
	y.authMu.Lock()
	defer y.authMu.Unlock()
	if y.tokenInfo.Load() != previous {
		return nil
	}
	return y.restoreSession(ctx)
}

func (y *Cloud189PC) restoreSession(ctx context.Context) error {
	if y.AccessToken != "" {
		err := y.sessionRequest(ctx, http.MethodGet, "accessToken", y.AccessToken)
		if !errors.Is(err, errInvalidAccess) {
			return err
		}
	}
	if y.RefreshToken != "" {
		var result struct {
			Result                    String
			AccessToken, RefreshToken string
		}
		res, err := y.client.R().SetContext(ctx).SetFormData(map[string]string{
			"clientId": APP_ID, "refreshToken": y.RefreshToken,
			"grantType": "refresh_token", "format": "json",
		}).ForceContentType("application/json").SetResult(&result).
			Post(AUTH_URL + "/api/oauth2/refreshToken.do")
		if err != nil {
			return err
		}
		if !res.IsSuccess() {
			return fmt.Errorf("189pc: refresh token HTTP %d", res.StatusCode())
		}
		if result.Result == "" || result.Result == "0" {
			if result.AccessToken == "" {
				return errors.New("189pc: missing refreshed access token")
			}
			if result.RefreshToken == "" {
				result.RefreshToken = y.RefreshToken
			}
			// 刷新令牌可能已轮换，先持久化，再请求会话。
			if err := y.saveTokens(result.AccessToken, result.RefreshToken); err != nil {
				return err
			}
			return y.sessionRequest(ctx, http.MethodGet, "accessToken", y.AccessToken)
		}
	}
	// 仅在服务端确认令牌失效时清理，网络故障保留原令牌。
	passwordLogin := y.LoginType == "password" && y.Username != "" && y.Password != ""
	if !passwordLogin {
		y.SetStatus(errLoginExpired.Error())
	}
	if err := y.saveTokens("", ""); err != nil {
		return err
	}
	if passwordLogin {
		return y.loginByPassword(ctx)
	}
	return errLoginExpired
}

func (y *Cloud189PC) keepAlive(ctx context.Context) error {
	session := y.tokenInfo.Load()
	if session == nil {
		return errors.New("189pc: login required")
	}
	const endpoint = API_URL + "/keepUserSession.action"
	res, err := y.client.R().SetContext(ctx).SetQueryParams(clientSuffix()).
		SetHeaders(session.signatureHeader(endpoint, http.MethodGet, "", false)).Get(endpoint)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || !res.IsSuccess() || sessionExpired(res.Body()) {
		return y.refreshSession(ctx, session)
	}
	return nil
}

func (y *Cloud189PC) startKeepAlive() {
	if y.stopKeepAlive != nil {
		y.stopKeepAlive()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	y.stopKeepAlive = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := y.keepAlive(ctx); err != nil && ctx.Err() == nil {
					utils.Log.Warnf("189pc: keep alive failed: %v", err)
					if errors.Is(err, errLoginExpired) {
						return
					}
				}
			}
		}
	}()
}
