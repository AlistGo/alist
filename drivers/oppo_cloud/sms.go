package oppo_cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
)

// SMS sign-in of the HeyTap account page:
//
//  1. Check the mobile number. 101001 means a DingXiang captcha is needed.
//  2. Send the SMS. 101001 can appear here too.
//  3. Validate the code. HeyTap may then ask for identify-engine.
//     Password checks run on the same backend session as the SMS.
//  4. The same tail as the QR sign-in.

const (
	smsCaptchaMode  = "heytap"
	smsIdentifyMode = "identify"
	smsIdentifyHost = "https://id.heytap.com"
	smsIdentifyPath = "/identify-engine-web"
	smsCodeLength   = 6
	smsMaxAttempts  = 5
	smsMinInterval  = 60 * time.Second
)

var (
	mainlandNumber  = regexp.MustCompile(`^1\d{10}$`)
	errPhone        = errors.New("enter an 11-digit mainland China mobile number")
	errNeedCaptcha  = errors.New("complete the verification check")
	errBadCaptcha   = errors.New("the verification check failed: try again")
	errCodeRetries  = errors.New("too many wrong codes: request a new code")
	errSMSExpired   = errors.New("the HeyTap sign-in expired: enter the mobile number again")
	errNeedIdentify = errors.New("complete the extra HeyTap verification")
	errNeedPassword = errors.New("enter the HeyTap account password")
)

type smsFlow struct {
	s            *signIn
	lifetime     context.Context
	stop         context.CancelFunc
	phone        string
	processToken string
	ticket       string
	identifyURL  string
	captchaFor   string // "check", "send" or "identify"
	captchaSeq   int
	sent         bool
	held         bool
	needIdentify bool
	needPassword bool
	attempts     int
	trust        *trustFlow
}

func newSMSFlow(s *signIn) *smsFlow {
	ctx, stop := context.WithCancel(context.Background())
	return &smsFlow{s: s, lifetime: ctx, stop: stop}
}

func (f *smsFlow) Close() { f.stop() }

func (f *smsFlow) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if err := f.lifetime.Err(); err != nil {
		return driver.LoginStep{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(f.lifetime, cancel)()

	if f.captchaFor != "" {
		if in == nil {
			return f.captchaStep(), nil
		}
		code := strings.TrimSpace(in["captcha"])
		if code == "" {
			return f.captchaStep(), errNeedCaptcha
		}
		return f.continueAfterCaptcha(ctx, code)
	}
	if f.trust != nil {
		step, err := f.trust.Step(ctx, in)
		if step.State == driver.LoginStateDone {
			f.trust = nil
		}
		return step, err
	}
	if f.needIdentify {
		if in == nil {
			return f.extraStep(), nil
		}
		return f.finishIdentify(ctx, in)
	}
	if !f.sent {
		if in == nil {
			return phoneStep(), nil
		}
		phone := normalizePhone(in["phone"])
		if !mainlandNumber.MatchString(phone) {
			return phoneStep(), errPhone
		}
		f.phone = phone
		return f.checkAndSend(ctx, "")
	}
	if in == nil {
		return f.codeStep(), nil
	}
	switch in["action"] {
	case "":
	case "resend":
		f.held = false
		return f.checkAndSend(ctx, "")
	default:
		return f.codeStep(), errors.New("unknown action")
	}
	return f.validate(ctx, in["code"])
}

func (f *smsFlow) continueAfterCaptcha(ctx context.Context, captchaCode string) (driver.LoginStep, error) {
	switch f.captchaFor {
	case "check":
		return f.checkAndSend(ctx, captchaCode)
	case "send":
		return f.sendCode(ctx, captchaCode)
	case "identify":
		return f.startIdentify(ctx, captchaCode)
	default:
		return driver.LoginStep{}, errors.New("unknown captcha step")
	}
}

func (f *smsFlow) checkAndSend(ctx context.Context, captchaCode string) (driver.LoginStep, error) {
	token, err := f.s.checkPhoneNumber(ctx, f.phone, captchaCode)
	if err != nil {
		return f.failCheck(err)
	}
	f.processToken = token
	f.captchaFor = ""
	return f.sendCode(ctx, captchaCode)
}

func (f *smsFlow) failCheck(err error) (driver.LoginStep, error) {
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Code == heytapCaptcha {
		f.captchaFor = "check"
		return f.captchaStep(), nil
	}
	if errors.As(err, &apiErr) && apiErr.Code == heytapBadCaptcha {
		f.captchaFor = "check"
		return f.captchaStep(), errBadCaptcha
	}
	if errors.As(err, &apiErr) && apiErr.Code == heytapBadPhone {
		f.phone = ""
		return phoneStep(), errPhone
	}
	if f.sent {
		return f.codeStep(), err
	}
	return phoneStep(), err
}

func (f *smsFlow) sendCode(ctx context.Context, captchaCode string) (driver.LoginStep, error) {
	if !f.held {
		if wait := reserveSMS(f.phone, time.Now()); wait > 0 {
			step := phoneStep()
			if f.sent {
				step = f.codeStep()
			}
			return step, fmt.Errorf("wait %d seconds before requesting another code", int(wait.Seconds()+0.999))
		}
		f.held = true
	}
	err := f.s.sendSMS(ctx, f.processToken, captchaCode)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Code == heytapCaptcha {
			f.captchaFor = "send"
			return f.captchaStep(), nil
		}
		if errors.As(err, &apiErr) && apiErr.Code == heytapBadCaptcha {
			f.captchaFor = "send"
			return f.captchaStep(), errBadCaptcha
		}
		if f.sent {
			return f.codeStep(), err
		}
		return phoneStep(), err
	}
	holdSMS(f.phone, time.Now())
	f.sent = true
	f.captchaFor = ""
	f.attempts = 0
	return f.codeStep(), nil
}

func (f *smsFlow) validate(ctx context.Context, raw string) (driver.LoginStep, error) {
	code := strings.ReplaceAll(strings.TrimSpace(raw), " ", "")
	if len(code) != smsCodeLength {
		return f.codeStep(), fmt.Errorf("enter the %d-digit code from the SMS", smsCodeLength)
	}
	if f.attempts >= smsMaxAttempts {
		return f.codeStep(), errCodeRetries
	}
	f.attempts++
	ticket, processToken, verificationURL, err := f.s.validateSMS(ctx, f.processToken, code)
	if err != nil {
		return f.failExpired(err)
	}
	if processToken != "" {
		f.processToken = processToken
	}
	f.ticket = ticket
	if verificationURL != "" {
		return f.startIdentify(ctx, "")
	}
	return f.finish(ctx)
}

func identifyNeedsCaptcha(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case heytapPageExpired, heytapIdentifyCaptcha, heytapCaptcha:
		return true
	default:
		return false
	}
}

func (f *smsFlow) startIdentify(ctx context.Context, captchaCode string) (driver.LoginStep, error) {
	f.needIdentify = true
	f.needPassword = false
	f.identifyURL = identifyEngineURL(smsSceneID, f.processToken, f.ticket)
	token, err := f.s.checkIdentify(ctx, smsSceneID, f.processToken, f.ticket, captchaCode)
	if err != nil {
		if identifyNeedsCaptcha(err) {
			f.captchaFor = "identify"
			if captchaCode != "" {
				return f.captchaStep(), errBadCaptcha
			}
			return f.captchaStep(), nil
		}
		if heytapExpired(err) {
			return f.failExpired(err)
		}
		return f.identifyStep(), nil
	}
	if token != "" {
		f.processToken = token
		f.identifyURL = identifyEngineURL(smsSceneID, f.processToken, f.ticket)
	}
	f.captchaFor = ""
	list, err := f.s.listIdentify(ctx, f.processToken)
	if err != nil {
		if heytapExpired(err) {
			return f.failExpired(err)
		}
		return f.identifyStep(), nil
	}
	if list.ProcessToken != "" {
		f.processToken = list.ProcessToken
		f.identifyURL = identifyEngineURL(smsSceneID, f.processToken, f.ticket)
	}
	if list.Pass || list.hasMethod("PASS") && !list.hasMethod("PASSWORD") {
		return f.completeIdentify(ctx, "PASS", "")
	}
	if list.hasMethod("PASSWORD") {
		f.needPassword = true
		return f.passwordStep(), nil
	}
	if list.TokenExpired {
		f.captchaFor = "identify"
		return f.captchaStep(), nil
	}
	return f.identifyStep(), nil
}

func (f *smsFlow) finishIdentify(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if f.needPassword {
		password := in["password"]
		if strings.TrimSpace(password) == "" {
			return f.passwordStep(), errNeedPassword
		}
		return f.completeIdentify(ctx, "PASSWORD", password)
	}
	ticket := strings.TrimSpace(in["ticket"])
	if ticket == "" {
		return f.identifyStep(), errNeedIdentify
	}
	if processToken := strings.TrimSpace(in["process_token"]); processToken != "" {
		f.processToken = processToken
	}
	f.ticket = ticket
	f.needIdentify = false
	f.needPassword = false
	step, err := f.finish(ctx)
	if err != nil && f.identifyURL != "" && !heytapExpired(err) {
		f.needIdentify = true
		return f.identifyStep(), err
	}
	return step, err
}

func (f *smsFlow) completeIdentify(ctx context.Context, method, data string) (driver.LoginStep, error) {
	ticket, processToken, err := f.s.validateIdentify(ctx, f.processToken, method, data)
	if err != nil {
		if heytapExpired(err) {
			return f.failExpired(err)
		}
		return f.extraStep(), err
	}
	if processToken != "" {
		f.processToken = processToken
	}
	if ticket == "" {
		return f.extraStep(), errors.New("HeyTap accepted the extra verification but sent no ticket")
	}
	f.ticket = ticket
	f.needIdentify = false
	f.needPassword = false
	step, err := f.finish(ctx)
	if err != nil && !heytapExpired(err) {
		f.needIdentify = true
		if f.needPassword || method == "PASSWORD" {
			f.needPassword = true
		}
		return f.extraStep(), err
	}
	return step, err
}

func (f *smsFlow) finish(ctx context.Context) (driver.LoginStep, error) {
	cookies, err := f.s.finishWithToken(ctx, f.processToken, f.ticket)
	if errors.Is(err, errNeedCloudTrust) {
		trust, step, trustErr := f.s.startTrust(ctx, cookies)
		f.trust = trust
		return step, trustErr
	}
	if err != nil {
		return f.failExpired(err)
	}
	return doneLogin(cookies, f.s.deviceID), nil
}

func phoneStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_phone",
		Message: "Enter the mobile number of the HeyTap account. A verification code will be sent to it by SMS.",
		Inputs:  []driver.LoginInput{{Name: "phone", Length: 11}},
	}
}

func (f *smsFlow) codeStep() driver.LoginStep {
	masked := maskPhone(f.phone)
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_sms_code",
		Message: "Enter the code sent by SMS to " + masked + ".",
		Params:  map[string]string{"phone": masked},
		Inputs:  []driver.LoginInput{{Name: "code", Length: smsCodeLength}},
		Actions: []string{"resend"},
	}
}

func heytapExpired(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case heytapPageExpired, heytapPageExpired2, heytapPageExpired3:
		return true
	default:
		return false
	}
}

func (f *smsFlow) failExpired(err error) (driver.LoginStep, error) {
	if heytapExpired(err) {
		f.phone = ""
		f.processToken = ""
		f.ticket = ""
		f.identifyURL = ""
		f.captchaFor = ""
		f.sent = false
		f.held = false
		f.needIdentify = false
		f.needPassword = false
		f.attempts = 0
		return phoneStep(), fmt.Errorf("%w (%v)", errSMSExpired, err)
	}
	return f.codeStep(), err
}

func (f *smsFlow) captchaStep() driver.LoginStep {
	f.captchaSeq++
	widget := heytapCaptchaWidget()
	widget.Params["nonce"] = f.captchaSeq
	msg := "Complete the verification check to send the SMS code."
	if f.captchaFor == "identify" {
		msg = "Complete the verification check to continue the extra HeyTap verification."
	}
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "solve_widget_captcha",
		Message: msg,
		Captcha: widget,
	}
}

func (f *smsFlow) extraStep() driver.LoginStep {
	if f.needPassword {
		return f.passwordStep()
	}
	return f.identifyStep()
}

func (f *smsFlow) passwordStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_account_password",
		Message: "HeyTap wants the account password after the SMS code.",
		Inputs:  []driver.LoginInput{{Name: "password", Secret: true}},
	}
}

func (f *smsFlow) identifyStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "verify_identify",
		Message: "HeyTap wants another verification after the SMS code. Complete it in the page.",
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

func identifyEngineURL(sceneID, processToken, ticket string) string {
	q := url.Values{}
	q.Set("sceneId", sceneID)
	q.Set("bizAppKey", cloudBizAppKey)
	q.Set("region", "CN")
	if processToken != "" {
		q.Set("processToken", processToken)
	}
	if ticket != "" {
		q.Set("ticket", ticket)
	}
	return smsIdentifyHost + smsIdentifyPath + "?" + q.Encode()
}

func heytapCaptchaWidget() *driver.LoginCaptcha {
	host := heytapCaptchaHost
	return &driver.LoginCaptcha{
		Provider: "dingxiang",
		Mode:     smsCaptchaMode,
		Script:   host + "/dx-captcha/index.js",
		Params: map[string]any{
			"appId":         heytapCaptchaAppID,
			"apiServer":     host,
			"constIDServer": host + "/udid/c1",
			"constID_js":    host + "/dx-captcha/libs/const-id.js",
			"ua_js":         host + "/dx-captcha/libs/greenseer.js",
			"publicPath":    host + "/dx-captcha/",
			"style":         "embed",
			"isSaaS":        false,
		},
	}
}

func (s *signIn) checkPhoneNumber(ctx context.Context, phone, captchaCode string) (string, error) {
	body := map[string]any{
		"accountId":          phone,
		"countryCallingCode": "+86",
		"sceneId":            smsSceneID,
		"fromRegisterPage":   false,
		"deviceToken":        "{}",
		"captchaAppId":       heytapCaptchaAppID,
	}
	if captchaCode != "" {
		body["captchaCode"] = captchaCode
	}
	var check struct {
		ProcessToken string `json:"processToken"`
	}
	err := s.heytapPost(ctx, "/identity/v1/authn/check", body, map[string]string{
		"X-Validation-Method": "phone",
		"X-Validation-Type":   "verificationCode",
	}, &check)
	if err != nil {
		return "", err
	}
	if check.ProcessToken == "" {
		return "", errors.New("HeyTap account sent no sign-in token")
	}
	return check.ProcessToken, nil
}

func (s *signIn) sendSMS(ctx context.Context, processToken, captchaCode string) error {
	body := map[string]any{
		"captchaType":  "SMS",
		"captchaAppId": heytapCaptchaAppID,
		"processToken": processToken,
	}
	if captchaCode != "" {
		body["captchaCode"] = captchaCode
	}
	return s.heytapPost(ctx, "/identity/web/v1/authn/send-verification-code", body, nil, nil)
}

func (s *signIn) validateSMS(ctx context.Context, processToken, code string) (string, string, string, error) {
	var out struct {
		Ticket          string `json:"ticket"`
		ProcessToken    string `json:"processToken"`
		VerificationURL string `json:"verificationUrl"`
	}
	err := s.heytapPost(ctx, "/identity/v1/authn/validate", map[string]any{
		"processToken":  processToken,
		"validateParam": map[string]any{"verificationCode": code},
	}, map[string]string{
		"X-Validation-Method": "phone",
		"X-Validation-Type":   "verificationCode",
	}, &out)
	if err != nil {
		return "", "", "", fmt.Errorf("validate SMS: %w", err)
	}
	if out.VerificationURL != "" {
		return out.Ticket, out.ProcessToken, out.VerificationURL, nil
	}
	if out.Ticket == "" {
		return "", "", "", errors.New("HeyTap accepted the SMS code but sent no ticket")
	}
	return out.Ticket, out.ProcessToken, "", nil
}

type identifyMethod struct {
	VerMethod string `json:"verMethod"`
	Type      string `json:"type"`
}

type identifyList struct {
	ProcessToken  string           `json:"processToken"`
	Pass          bool             `json:"pass"`
	TokenExpired  bool             `json:"tokenExpired"`
	VerMethodList []identifyMethod `json:"verMethodList"`
}

func (l identifyList) hasMethod(name string) bool {
	for _, m := range l.VerMethodList {
		if m.VerMethod == name || m.Type == name {
			return true
		}
	}
	return false
}

func (s *signIn) checkIdentify(ctx context.Context, sceneID, processToken, ticket, captchaCode string) (string, error) {
	envInfo, _ := json.Marshal(map[string]any{
		"sceneId":           sceneID,
		"thirdPartyAppInfo": "",
		"enableFinger":      false,
		"enablePin":         false,
	})
	body := map[string]any{
		"envInfo":      string(envInfo),
		"processToken": processToken,
		"captchaCode":  captchaCode,
		"deviceToken":  map[string]any{},
	}
	if ticket != "" {
		body["ticket"] = ticket
	}
	var check struct {
		ProcessToken string `json:"processToken"`
	}
	err := s.heytapPost(ctx, "/api/verification/check", body, nil, &check)
	return check.ProcessToken, err
}

func (s *signIn) listIdentify(ctx context.Context, processToken string) (identifyList, error) {
	var list identifyList
	err := s.heytapPost(ctx, "/api/verification/list", map[string]any{"processToken": processToken}, nil, &list)
	return list, err
}

func (s *signIn) validateIdentify(ctx context.Context, processToken, method, data string) (string, string, error) {
	var out struct {
		Ticket       string `json:"ticket"`
		ProcessToken string `json:"processToken"`
	}
	err := s.heytapPost(ctx, "/api/verification/validate-data", map[string]any{
		"verMethod":    method,
		"validateData": data,
		"processToken": processToken,
	}, nil, &out)
	if err != nil {
		return "", "", fmt.Errorf("identify-engine: %w", err)
	}
	return out.Ticket, out.ProcessToken, nil
}

func normalizePhone(s string) string {
	s = strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
	if len(s) == 14 && strings.HasPrefix(s, "+86") {
		s = s[3:]
	}
	return s
}

func maskPhone(phone string) string {
	if len(phone) != 11 {
		return phone
	}
	return phone[:3] + "****" + phone[7:]
}

var smsSends = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func reserveSMS(phone string, now time.Time) time.Duration {
	smsSends.Lock()
	defer smsSends.Unlock()
	for k, until := range smsSends.until {
		if !until.After(now) {
			delete(smsSends.until, k)
		}
	}
	if until, ok := smsSends.until[phone]; ok {
		return until.Sub(now)
	}
	smsSends.until[phone] = now.Add(smsMinInterval)
	return 0
}

func holdSMS(phone string, now time.Time) {
	smsSends.Lock()
	smsSends.until[phone] = now.Add(smsMinInterval)
	smsSends.Unlock()
}

var _ driver.LoginFlow = (*smsFlow)(nil)
