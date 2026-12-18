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

var (
	errInvalidAccess   = errors.New("189pc: invalid access token")
	errNotSignedIn     = errors.New("not signed in to 189 Cloud: edit the storage and sign in on the storage page, or enter the username and password")
	errLoginExpired    = errors.New("189 Cloud sign-in expired: edit the storage and sign in again on the storage page")
	errCaptchaRequired = errors.New("189 Cloud asks for a captcha: edit the storage and sign in on the storage page")
)

func sessionExpired(body []byte) bool {
	return bytes.Contains(body, []byte("userSessionBO is null")) ||
		bytes.Contains(body, []byte("InvalidSessionKey")) ||
		bytes.Contains(body, []byte("session expired"))
}

func tokenPair(access, refresh string) string { return access + "\x00" + refresh }

// initAuth restores the saved session or signs in with the password. It never
// starts an interactive sign-in: that runs on the storage page (login.go).
func (y *Cloud189PC) initAuth(ctx context.Context) error {
	y.authMu.Lock()
	defer y.authMu.Unlock()
	// Tokens of the previous account must not be used after the username or
	// password changed, unless new tokens (from a sign-in on the storage
	// page) came with the change.
	identity := utils.GetMD5EncodeStr(y.Username + "\x00" + y.Password)
	if y.identity != "" && y.identity != identity && tokenPair(y.AccessToken, y.RefreshToken) == y.tokens {
		y.AccessToken, y.RefreshToken = "", ""
	}
	y.identity = identity
	y.tokens = tokenPair(y.AccessToken, y.RefreshToken)
	y.tokenInfo.Store(nil)
	if y.AccessToken != "" || y.RefreshToken != "" {
		return y.restoreSession(ctx)
	}
	if y.Username == "" || y.Password == "" {
		return errNotSignedIn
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
		// keep the URL with the token out of the storage status and logs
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
	y.tokens = tokenPair(access, refresh)
	if y.ID != 0 {
		return op.SaveDriverStorage(y)
	}
	return nil
}

// refreshSession renews the session once for concurrent requests. A token
// pair is renewed at most once, so a provider that keeps rejecting it does
// not cause a retry loop.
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
			// the refresh token may have rotated: save it before the session request
			if err := y.saveTokens(result.AccessToken, result.RefreshToken); err != nil {
				return err
			}
			return y.sessionRequest(ctx, http.MethodGet, "accessToken", y.AccessToken)
		}
	}
	// The provider rejected the tokens (a network failure returned above and
	// keeps them): clear them and sign in with the password if there is one.
	passwordLogin := y.Username != "" && y.Password != ""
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
					if errors.Is(err, errLoginExpired) || errors.Is(err, errCaptchaRequired) {
						return
					}
				}
			}
		}
	}()
}
