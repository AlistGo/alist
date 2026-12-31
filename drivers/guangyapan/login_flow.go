package guangyapan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/go-resty/resty/v2"
)

// In-page sign-in (driver.Login): the code is sent by SMS to phone_number,
// the user types it, and the result is the token pair. When the account
// service asks for a security check before sending the code, the user opens
// its verification page and continues.

const (
	loginMethodSMS    = "sms"
	smsCodeLength     = 6
	smsResendInterval = 60 * time.Second
)

// errCaptchaURL means the captcha token is only accepted after the user
// completes the verification page at url.
type errCaptchaURL struct{ url string }

func (e *errCaptchaURL) Error() string {
	return "GuangYa Pan asks for a security verification at " + e.url
}

func (d *GuangYaPan) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodSMS, Fields: []string{"phone_number"}}}
}

func (d *GuangYaPan) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	if method != loginMethodSMS {
		return nil, errors.New("this storage does not support that sign-in method")
	}
	nd := &GuangYaPan{}
	if err := json.Unmarshal(form, &nd.Addition); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	nd.PhoneNumber = strings.TrimSpace(nd.PhoneNumber)
	if len(normalizeCaptchaUsername(nd.PhoneNumber)) < 5 {
		return nil, errors.New("enter the phone number first")
	}
	nd.normalizeSettings()
	nd.accountClient = nd.newAccountClient()
	return &smsLogin{d: nd, now: time.Now}, nil
}

type smsStage int

const (
	smsStageSend smsStage = iota
	smsStageCaptcha
	smsStageCode
)

type smsLogin struct {
	d              *GuangYaPan
	stage          smsStage
	captchaURL     string
	verificationID string
	sentAt         time.Time
	now            func() time.Time
}

func (f *smsLogin) Close() {}

func (f *smsLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	switch f.stage {
	case smsStageSend:
		return f.send(ctx)
	case smsStageCaptcha:
		if in == nil {
			return f.captchaStep(), nil
		}
		// Continue: the user has completed the verification page
		return f.send(ctx)
	}
	if in == nil {
		return f.codeStep(), nil
	}
	switch in["action"] {
	case "":
	case "resend":
		if wait := smsResendInterval - f.now().Sub(f.sentAt); wait > 0 {
			return f.codeStep(), fmt.Errorf("wait %d seconds before requesting a new code", int(math.Ceil(wait.Seconds())))
		}
		return f.send(ctx)
	default:
		return f.codeStep(), errors.New("unknown action")
	}
	code := strings.Join(strings.Fields(in["code"]), "")
	if code == "" {
		return f.codeStep(), errors.New("enter the verification code")
	}
	tok, err := f.d.signInWithCode(ctx, f.verificationID, code)
	if err != nil {
		return f.codeStep(), err
	}
	return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{
		"access_token":  strings.TrimSpace(tok.AccessToken),
		"refresh_token": strings.TrimSpace(tok.RefreshToken),
		// tokens belong to the device that signed in
		"device_id": f.d.DeviceID,
	}}, nil
}

// send asks for an SMS code. A failure keeps the current step, except for
// the first send, which ends the flow.
func (f *smsLogin) send(ctx context.Context) (driver.LoginStep, error) {
	id, err := f.d.requestSMSCode(ctx)
	var ce *errCaptchaURL
	if errors.As(err, &ce) {
		again := f.stage == smsStageCaptcha
		f.stage, f.captchaURL = smsStageCaptcha, ce.url
		if again {
			return f.captchaStep(), errors.New("the verification is not complete: finish it on the opened page, then continue")
		}
		return f.captchaStep(), nil
	}
	if err != nil {
		switch f.stage {
		case smsStageCaptcha:
			return f.captchaStep(), err
		case smsStageCode:
			return f.codeStep(), err
		}
		return driver.LoginStep{}, err
	}
	f.stage, f.verificationID, f.sentAt = smsStageCode, id, f.now()
	return f.codeStep(), nil
}

func (f *smsLogin) codeStep() driver.LoginStep {
	phone := maskPhone(normalizePhoneE164(f.d.PhoneNumber))
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_sms_code",
		Message: "Enter the code sent by SMS to " + phone + ".",
		Params:  map[string]string{"phone": phone},
		Inputs:  []driver.LoginInput{{Name: "code", Length: smsCodeLength}},
		Actions: []string{"resend"},
	}
}

func (f *smsLogin) captchaStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "open_url",
		Message: "Open the link, finish the verification there, then continue.",
		URL:     f.captchaURL,
	}
}

// maskPhone hides the middle digits: "+86 13800001234" -> "+86 138****1234".
func maskPhone(phone string) string {
	prefix, number := "", phone
	if i := strings.LastIndex(phone, " "); i >= 0 {
		prefix, number = phone[:i+1], phone[i+1:]
	}
	if len(number) < 8 {
		return phone
	}
	return prefix + number[:3] + strings.Repeat("*", len(number)-7) + number[len(number)-4:]
}

// accountReq is a request to the account service carrying the captcha token.
func (d *GuangYaPan) accountReq(ctx context.Context) *resty.Request {
	r := d.accountClient.R().SetContext(ctx)
	if d.captchaToken != "" {
		r.SetHeader("X-Captcha-Token", d.captchaToken)
	}
	return r
}

// requestSMSCode sends the code and returns the verification ID. A rejected
// captcha token is renewed once.
func (d *GuangYaPan) requestSMSCode(ctx context.Context) (string, error) {
	if d.captchaToken == "" {
		if err := d.initCaptcha(ctx); err != nil {
			return "", err
		}
	}
	id, captchaRejected, err := d.postVerification(ctx)
	if captchaRejected {
		if err := d.initCaptcha(ctx); err != nil {
			return "", err
		}
		id, _, err = d.postVerification(ctx)
	}
	return id, err
}

func (d *GuangYaPan) postVerification(ctx context.Context) (id string, captchaRejected bool, err error) {
	var out verificationResp
	resp, err := d.accountReq(ctx).
		SetBody(map[string]any{
			"phone_number": normalizePhoneE164(d.PhoneNumber),
			"target":       "ANY",
			"client_id":    d.ClientID,
		}).
		SetResult(&out).
		SetError(&out).
		Post("/v1/auth/verification")
	if err != nil {
		return "", false, err
	}
	if resp.IsError() || out.Error != "" || strings.TrimSpace(out.VerificationID) == "" {
		rejected := strings.Contains(out.Error, "captcha") || strings.Contains(out.ErrorDesc, "captcha")
		return "", rejected, fmt.Errorf("sending the SMS code failed: %s", d.accountErr(out.ErrorDesc, out.Error, resp))
	}
	return strings.TrimSpace(out.VerificationID), false, nil
}

func (d *GuangYaPan) initCaptcha(ctx context.Context) error {
	phone := normalizePhoneE164(d.PhoneNumber)
	var out captchaInitResp
	resp, err := d.accountClient.R().
		SetContext(ctx).
		SetBody(map[string]any{
			"client_id": d.ClientID,
			"action":    "POST:/v1/auth/verification",
			"device_id": d.DeviceID,
			"meta": map[string]any{
				"username":           phone,
				"phone_number":       phone,
				"VERIFICATION_PHONE": phone,
			},
		}).
		SetResult(&out).
		SetError(&out).
		Post("/v1/shield/captcha/init")
	if err != nil {
		return err
	}
	if resp.IsError() || out.Error != "" || strings.TrimSpace(out.CaptchaToken) == "" {
		return fmt.Errorf("the security check failed: %s", d.accountErr(out.ErrorDesc, out.Error, resp))
	}
	d.captchaToken = strings.TrimSpace(out.CaptchaToken)
	if u := strings.TrimSpace(out.URL); u != "" {
		return &errCaptchaURL{url: u}
	}
	return nil
}

// signInWithCode checks the SMS code and signs in.
func (d *GuangYaPan) signInWithCode(ctx context.Context, verificationID, code string) (*tokenResp, error) {
	if verificationID == "" {
		return nil, errors.New("request a new code")
	}
	var check verifyResp
	resp, err := d.accountReq(ctx).
		SetBody(map[string]any{
			"verification_id":   verificationID,
			"verification_code": code,
			"client_id":         d.ClientID,
		}).
		SetResult(&check).
		SetError(&check).
		Post("/v1/auth/verification/verify")
	if err != nil {
		return nil, err
	}
	if resp.IsError() || check.Error != "" || strings.TrimSpace(check.VerificationToken) == "" {
		return nil, fmt.Errorf("the code was not accepted: %s", d.accountErr(check.ErrorDesc, check.Error, resp))
	}

	var out tokenResp
	resp, err = d.accountReq(ctx).
		SetBody(map[string]any{
			"verification_code":  code,
			"verification_token": check.VerificationToken,
			"username":           normalizePhoneE164(d.PhoneNumber),
			"client_id":          d.ClientID,
		}).
		SetResult(&out).
		SetError(&out).
		Post("/v1/auth/signin")
	if err != nil {
		return nil, err
	}
	if resp.IsError() || out.Error != "" || strings.TrimSpace(out.AccessToken) == "" {
		return nil, fmt.Errorf("signing in failed: %s", d.accountErr(out.ErrorDesc, out.Error, resp))
	}
	return &out, nil
}

var _ driver.Login = (*GuangYaPan)(nil)
