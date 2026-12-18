package _189_tv

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-resty/resty/v2"
)

var (
	errNotSignedIn  = errors.New("not signed in to 189 TV: edit the storage and sign in with the QR code on the storage page")
	errLoginExpired = errors.New("189 TV sign-in expired: edit the storage and sign in again on the storage page")
)

type sessionInfo struct {
	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

// login exchanges the saved access token for a session. It never starts an
// interactive sign-in: that runs on the storage page (login.go).
func (d *Cloud189TV) login(ctx context.Context) error {
	if d.AccessToken == "" {
		return errNotSignedIn
	}
	d.sessionMu.Lock()
	previous := d.session
	d.sessionMu.Unlock()
	_, err := d.refreshSession(ctx, previous)
	return err
}

// tokenRejected reports whether the provider rejected the access token.
func tokenRejected(err error) bool {
	var apiErr *RespErr
	return errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.errorCode()), "token")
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
		if tokenRejected(err) {
			return nil, fmt.Errorf("%w (%w)", errLoginExpired, err)
		}
		return nil, fmt.Errorf("refresh 189 TV session: %w", err)
	}
	if next.SessionKey == "" || next.SessionSecret == "" || (d.isFamily() && (next.FamilySessionKey == "" || next.FamilySessionSecret == "")) {
		return nil, fmt.Errorf("189 TV returned an incomplete session")
	}
	d.session = &next
	return d.session, nil
}
