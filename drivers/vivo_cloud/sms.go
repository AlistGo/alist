package vivo_cloud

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

// SMS sign-in of passport.vivo.com.cn:
//
//  1. POST /v5/smsLogin/p1. Code 0 sends the SMS. 10110 asks for a DingXiang
//     slider; the page then repeats p1 with the ticket.
//  2. POST /v5/smsLogin/p2 with the SMS code, then the same tail as QR.

const (
	smsCaptchaCode  = 10110
	smsNoAccount    = 10115
	smsPopup        = 10114
	smsWrongCode    = 10112
	smsWrongCode2   = 10124
	smsUnknownDev   = 10152
	smsDualVerify   = 15044
	smsSubVerify    = 10153
	smsCoolingOff   = 15211
	smsNeedSupport  = 10120
	smsCodeLength   = 6
	smsMaxAttempts  = 5
	smsMinInterval  = 60 * time.Second
	vivoCaptchaHost = "captcha.vivo.com.cn"
)

var (
	mainlandNumber = regexp.MustCompile(`^1\d{10}$`)
	errPhone       = errors.New("enter an 11-digit mainland China mobile number")
	errNeedCaptcha = errors.New("complete the verification check")
	errCodeRetries = errors.New("too many wrong codes: request a new code")
	errNeedQR      = errors.New("vivo wants an extra check for this sign-in: use the QR code instead")
	errNoAccount   = errors.New("this mobile number has no vivo account: register it first, then sign in here")
)

type smsFlow struct {
	s         *passportSession
	lifetime  context.Context
	stop      context.CancelFunc
	phone     string
	randomNum string
	captcha   *driver.LoginCaptcha
	sent      bool
	held      bool
	attempts  int
}

func newSMSFlow() *smsFlow {
	ctx, stop := context.WithCancel(context.Background())
	return &smsFlow{s: newPassportSession(), lifetime: ctx, stop: stop}
}

func (f *smsFlow) Close() { f.stop() }

func (f *smsFlow) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if err := f.lifetime.Err(); err != nil {
		return driver.LoginStep{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(f.lifetime, cancel)()

	if f.captcha != nil {
		if in == nil {
			return f.captchaStep(), nil
		}
		ticket := strings.TrimSpace(in["ticket"])
		if ticket == "" {
			return f.captchaStep(), errNeedCaptcha
		}
		return f.sendCode(ctx, ticket, strings.TrimSpace(in["const_id"]))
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
		return f.sendCode(ctx, "", "")
	}
	if in == nil {
		return f.codeStep(), nil
	}
	switch in["action"] {
	case "":
	case "resend":
		f.held = false
		f.captcha = nil
		return f.sendCode(ctx, "", "")
	default:
		return f.codeStep(), errors.New("unknown action")
	}
	return f.login(ctx, in["code"])
}

func (f *smsFlow) sendCode(ctx context.Context, ticket, constID string) (driver.LoginStep, error) {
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
	params := []param{
		{"phone", f.phone},
		{"areaCode", "86"},
		{"ticket", ticket},
		{"randomNum", f.randomNum},
		{"client_id", passportClientID},
		{"smDeviceId", ""},
		{"sliderVersionType", "2"},
		{"clientType", "2"},
	}
	if ticket != "" {
		params = append(params,
			param{"constID", constID},
			param{"imei", ""},
		)
	}
	e, err := f.s.call(ctx, "/v5/smsLogin/p1", params)
	if err != nil {
		return f.sendFail(err)
	}
	switch e.Code {
	case 0:
		holdSMS(f.phone, time.Now())
		f.sent = true
		f.captcha = nil
		f.attempts = 0
		return f.codeStep(), nil
	case smsCaptchaCode:
		captcha, randomNum, err := parseVivoCaptcha(e.Data)
		if err != nil {
			return f.sendFail(err)
		}
		if randomNum != "" {
			f.randomNum = randomNum
		}
		f.captcha = captcha
		return f.captchaStep(), nil
	case smsNoAccount:
		f.phone = ""
		f.held = false
		return phoneStep(), errNoAccount
	case smsPopup:
		return f.sendFail(passportError(e))
	default:
		return f.sendFail(passportError(e))
	}
}

func (f *smsFlow) sendFail(err error) (driver.LoginStep, error) {
	if f.captcha != nil {
		return f.captchaStep(), err
	}
	if f.sent {
		return f.codeStep(), err
	}
	return phoneStep(), err
}

func (f *smsFlow) login(ctx context.Context, raw string) (driver.LoginStep, error) {
	code := strings.ReplaceAll(strings.TrimSpace(raw), " ", "")
	if len(code) != smsCodeLength {
		return f.codeStep(), fmt.Errorf("enter the %d-digit code from the SMS", smsCodeLength)
	}
	if f.attempts >= smsMaxAttempts {
		return f.codeStep(), errCodeRetries
	}
	f.attempts++
	e, err := f.s.call(ctx, "/v5/smsLogin/p2", []param{
		{"phone", f.phone},
		{"areaCode", "86"},
		{"code", code},
		{"remember", "0"},
		{"client_id", passportClientID},
		{"redirect_uri", passportRedirect},
		{"alreadySendCode", "1"},
		{"bizCode", "BC0063"},
		{"supportReplay", "1"},
		{"smDeviceId", ""},
	})
	if err != nil {
		return f.codeStep(), err
	}
	switch e.Code {
	case 0:
		cookie, err := f.s.finish(ctx, e.Data)
		if err != nil {
			return f.codeStep(), err
		}
		return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{"cookie": cookie}}, nil
	case smsWrongCode, smsWrongCode2:
		return f.codeStep(), errors.New("wrong verification code")
	case smsUnknownDev, smsDualVerify, smsSubVerify, smsCoolingOff, smsNeedSupport:
		return driver.LoginStep{}, errNeedQR
	default:
		return f.codeStep(), passportError(e)
	}
}

func phoneStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_phone",
		Message: "Enter the mobile number of the vivo account. A verification code will be sent to it by SMS.",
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

func (f *smsFlow) captchaStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "solve_widget_captcha",
		Message: "Complete the verification check to send the SMS code.",
		Captcha: f.captcha,
	}
}

func parseVivoCaptcha(data json.RawMessage) (*driver.LoginCaptcha, string, error) {
	var raw struct {
		URL       string `json:"url"`
		PicURL    string `json:"picUrl"`
		SliderURL string `json:"sliderUrl"`
		RandomNum string `json:"randomNum"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return nil, "", errBadResponse
	}
	payload := raw.URL
	if payload == "" {
		payload = raw.PicURL
	}
	if payload == "" {
		payload = raw.SliderURL
	}
	var cfg struct {
		SDKURL    string         `json:"sdkUrl"`
		SDKParams map[string]any `json:"sdkParams"`
	}
	if payload == "" || json.Unmarshal([]byte(payload), &cfg) != nil || cfg.SDKURL == "" {
		return nil, "", errors.New("vivo account asked for a captcha but sent no widget")
	}
	u, err := url.Parse(cfg.SDKURL)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), vivoCaptchaHost) {
		return nil, "", errors.New("vivo account asked for a captcha from an unexpected host")
	}
	return &driver.LoginCaptcha{
		Provider: "dingxiang",
		Mode:     "vivo",
		Script:   cfg.SDKURL,
		Params:   cfg.SDKParams,
	}, raw.RandomNum, nil
}

func normalizePhone(s string) string {
	s = strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
	if len(s) == 14 && strings.HasPrefix(s, "+86") {
		s = s[3:]
	}
	if len(s) == 13 && strings.HasPrefix(s, "86") {
		s = s[2:]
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
