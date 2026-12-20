package oppo_cloud

import (
	"context"
	"errors"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
)

// After the web session is created, OPPO Cloud still treats a new browser as
// untrusted. Drive listing then answers HTTP 401 until CLOUD_CHECK finishes:
// grant a ticket, complete identify-engine, then validate the ticket.

type trustFlow struct {
	s            *signIn
	cookies      string
	grantTicket  string
	processToken string
	identifyURL  string
	captchaFor   string
	captchaSeq   int
	needPassword bool
	needIdentify bool
}

func resumeUntrustedLogin(ctx context.Context, add Addition) (driver.LoginFlow, error) {
	if strings.TrimSpace(add.Cookie) == "" {
		return nil, nil
	}
	jar, err := decodeCookies(add.Cookie)
	if err != nil || cookieValue(jar, tokenKey) == "" {
		return nil, nil
	}
	s, err := newSignIn(add.DeviceID)
	if err != nil {
		return nil, err
	}
	s.jar.SetCookies(restURL(), jar.Cookies(restURL()))
	s.client = newClient(s.jar, s.client.Timeout)
	need, err := s.needsCloudTrust(ctx)
	if err != nil || !need {
		return nil, nil
	}
	flow := &trustFlow{s: s, cookies: encodeCookies(s.jar)}
	if _, err := flow.begin(ctx, ""); err != nil && flow.captchaFor == "" && !flow.needPassword && !flow.needIdentify {
		return nil, err
	}
	return flow, nil
}

func (s *signIn) startTrust(ctx context.Context, cookies string) (*trustFlow, driver.LoginStep, error) {
	flow := &trustFlow{s: s, cookies: cookies}
	step, err := flow.begin(ctx, "")
	return flow, step, err
}

func (f *trustFlow) Close() {}

func (f *trustFlow) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if f.captchaFor != "" {
		if in == nil {
			return f.captchaStep(), nil
		}
		code := strings.TrimSpace(in["captcha"])
		if code == "" {
			return f.captchaStep(), errNeedCaptcha
		}
		return f.begin(ctx, code)
	}
	if f.needPassword {
		if in == nil {
			return f.passwordStep(), nil
		}
		password := in["password"]
		if strings.TrimSpace(password) == "" {
			return f.passwordStep(), errNeedPassword
		}
		return f.complete(ctx, "PASSWORD", password)
	}
	if f.needIdentify {
		if in == nil {
			return f.identifyStep(), nil
		}
		ticket := strings.TrimSpace(in["ticket"])
		if ticket == "" {
			return f.identifyStep(), errNeedIdentify
		}
		if processToken := strings.TrimSpace(in["process_token"]); processToken != "" {
			f.processToken = processToken
		}
		return f.finishTicket(ctx, ticket)
	}
	return f.begin(ctx, "")
}

func (f *trustFlow) begin(ctx context.Context, captchaCode string) (driver.LoginStep, error) {
	if f.grantTicket == "" {
		ticket, err := f.s.grantCloudTicket(ctx)
		if err != nil {
			return driver.LoginStep{}, err
		}
		f.grantTicket = ticket
	}
	f.identifyURL = identifyEngineURL(cloudCheckScene, f.processToken, f.grantTicket)
	token, err := f.s.checkIdentify(ctx, cloudCheckScene, f.processToken, f.grantTicket, captchaCode)
	if err != nil {
		if identifyNeedsCaptcha(err) {
			f.captchaFor = "identify"
			if captchaCode != "" {
				return f.captchaStep(), errBadCaptcha
			}
			return f.captchaStep(), nil
		}
		f.needIdentify = true
		return f.identifyStep(), nil
	}
	if token != "" {
		f.processToken = token
		f.identifyURL = identifyEngineURL(cloudCheckScene, f.processToken, f.grantTicket)
	}
	f.captchaFor = ""
	list, err := f.s.listIdentify(ctx, f.processToken)
	if err != nil {
		f.needIdentify = true
		return f.identifyStep(), nil
	}
	if list.ProcessToken != "" {
		f.processToken = list.ProcessToken
		f.identifyURL = identifyEngineURL(cloudCheckScene, f.processToken, f.grantTicket)
	}
	if list.Pass || list.hasMethod("PASS") && !list.hasMethod("PASSWORD") {
		return f.complete(ctx, "PASS", "")
	}
	if list.hasMethod("PASSWORD") {
		f.needPassword = true
		return f.passwordStep(), nil
	}
	if list.TokenExpired {
		f.captchaFor = "identify"
		return f.captchaStep(), nil
	}
	f.needIdentify = true
	return f.identifyStep(), nil
}

func (f *trustFlow) complete(ctx context.Context, method, data string) (driver.LoginStep, error) {
	ticket, processToken, err := f.s.validateIdentify(ctx, f.processToken, method, data)
	if err != nil {
		if f.needPassword || method == "PASSWORD" {
			f.needPassword = true
			return f.passwordStep(), err
		}
		f.needIdentify = true
		return f.identifyStep(), err
	}
	if processToken != "" {
		f.processToken = processToken
	}
	if ticket == "" {
		return f.passwordStep(), errors.New("HeyTap accepted the extra verification but sent no ticket")
	}
	return f.finishTicket(ctx, ticket)
}

func (f *trustFlow) finishTicket(ctx context.Context, ticket string) (driver.LoginStep, error) {
	if err := f.s.validateCloudTicket(ctx, ticket); err != nil {
		if f.needPassword {
			return f.passwordStep(), err
		}
		f.needIdentify = true
		return f.identifyStep(), err
	}
	f.needPassword = false
	f.needIdentify = false
	f.cookies = encodeCookies(f.s.jar)
	return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{
		"cookie":    f.cookies,
		"device_id": f.s.deviceID,
	}}, nil
}

func (f *trustFlow) passwordStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "trust_device_password",
		Message: "OPPO Cloud wants the account password to trust this browser before the drive can be listed.",
		Inputs:  []driver.LoginInput{{Name: "password", Secret: true}},
	}
}

func (f *trustFlow) identifyStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "verify_identify",
		Message: "OPPO Cloud wants another verification before it trusts this browser.",
		Captcha: &driver.LoginCaptcha{
			Provider: "heytap",
			Mode:     smsIdentifyMode,
			Script:   f.identifyURL,
			Params: map[string]any{
				"origin": smsIdentifyHost,
			},
		},
	}
}

func (f *trustFlow) captchaStep() driver.LoginStep {
	f.captchaSeq++
	widget := heytapCaptchaWidget()
	widget.Params["nonce"] = f.captchaSeq
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "solve_widget_captcha",
		Message: "Complete the verification check to trust this browser.",
		Captcha: widget,
	}
}

func doneLogin(cookies, deviceID string) driver.LoginStep {
	return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{
		"cookie":    cookies,
		"device_id": deviceID,
	}}
}
