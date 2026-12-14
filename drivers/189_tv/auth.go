package _189_tv

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strings"

	"github.com/alist-org/alist/v3/internal/op"
	"github.com/go-resty/resty/v2"
	"github.com/skip2/go-qrcode"
)

type sessionInfo struct {
	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

func (d *Cloud189TV) login(ctx context.Context) error {
	if d.AccessToken == "" {
		if d.LoginUUID != "" {
			var result struct {
				AccessToken string `json:"accessToken"`
			}
			if err := d.appRequest(ctx, "/family/manage/qrcodeLoginResult.action", func(r *resty.Request) {
				r.SetQueryParam("uuid", d.LoginUUID)
			}, &result); err != nil {
				var apiErr *RespErr
				if errors.As(err, &apiErr) && apiErr.errorCode() == "QrCodeRollLoginFail" {
					return d.newLoginPrompt(ctx)
				}
				return err
			}
			if result.AccessToken == "" {
				return d.loginPrompt()
			}
			d.AccessToken = result.AccessToken
		} else {
			return d.newLoginPrompt(ctx)
		}
	}
	d.sessionMu.Lock()
	previous := d.session
	d.sessionMu.Unlock()
	if _, err := d.refreshSession(ctx, previous); err != nil {
		return err
	}
	d.LoginUUID = ""
	op.MustSaveDriverStorage(d)
	return nil
}

func (d *Cloud189TV) newLoginPrompt(ctx context.Context) error {
	var result struct {
		UUID string `json:"uuid"`
	}
	if err := d.appRequest(ctx, "/family/manage/getQrCodeUUID.action", nil, &result); err != nil {
		return err
	}
	d.LoginUUID = result.UUID
	op.MustSaveDriverStorage(d)
	return d.loginPrompt()
}

func (d *Cloud189TV) loginPrompt() error {
	u, err := url.Parse(d.LoginUUID)
	if err != nil || u.Scheme != "https" || !(u.Hostname() == "189.cn" || strings.HasSuffix(u.Hostname(), ".189.cn")) {
		return fmt.Errorf("189 TV returned an invalid login URL")
	}
	png, err := qrcode.Encode(d.LoginUUID, qrcode.Medium, 256)
	if err != nil {
		return fmt.Errorf("generate login QR code: %w", err)
	}
	return fmt.Errorf("need verify: <img src=\"data:image/png;base64,%s\"/><br>Login: <a href=\"%s\" target=\"_blank\" rel=\"noopener noreferrer\">%s</a><br>After signing in, disable and enable this storage.", base64.StdEncoding.EncodeToString(png), html.EscapeString(d.LoginUUID), html.EscapeString(d.LoginUUID))
}

// Only the request that observed the current session exchanges it. Concurrent
// callers reuse the newly published session instead of refreshing it again.
func (d *Cloud189TV) refreshSession(ctx context.Context, previous *sessionInfo) (*sessionInfo, error) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if d.session != previous {
		return d.session, nil
	}
	var next sessionInfo
	if err := d.appRequest(ctx, "/family/manage/loginFamilyMerge.action", func(r *resty.Request) {
		r.SetQueryParam("e189AccessToken", d.AccessToken)
	}, &next); err != nil {
		return nil, fmt.Errorf("refresh 189 TV session: %w", err)
	}
	if next.SessionKey == "" || next.SessionSecret == "" || (d.isFamily() && (next.FamilySessionKey == "" || next.FamilySessionSecret == "")) {
		return nil, fmt.Errorf("189 TV returned an incomplete session")
	}
	d.session = &next
	return d.session, nil
}
