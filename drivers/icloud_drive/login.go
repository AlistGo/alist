package icloud_drive

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
)

// In-page sign-in (driver.Login): Apple ID + password, then the code pushed to
// a trusted device or sent by SMS, then, with Advanced Data Protection, the
// approval on a device. The result is the trust token and the web cookies.

const loginMethodAppleID = "apple_id"

// pcsPollInterval limits requestPCS calls while the page polls for approval.
const pcsPollInterval = 5 * time.Second

func (d *ICloudDrive) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodAppleID, Fields: []string{"apple_id", "password"}}}
}

func (d *ICloudDrive) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	nd := &ICloudDrive{}
	if err := json.Unmarshal(form, &nd.Addition); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	if strings.TrimSpace(nd.AppleID) == "" || nd.Password == "" {
		return nil, errors.New("enter the Apple ID and password first")
	}
	if nd.ClientID == "" {
		nd.ClientID = defaultClientID
	}
	nd.sess = newSession(nd.ClientID)
	if nd.Region == regionChina {
		_ = nd.sess.setDomain("iCloud.com.cn")
	}
	return &appleLogin{d: nd}, nil
}

type loginStage int

const (
	stageSignIn loginStage = iota
	stageCode
	stagePCS
)

type appleLogin struct {
	d       *ICloudDrive
	stage   loginStage
	phones  []trustedPhone
	phone   *trustedPhone // set when the code was sent by SMS
	nextSMS int
	lastPCS time.Time
}

func (f *appleLogin) Close() {}

func (f *appleLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	switch f.stage {
	case stageSignIn:
		err := f.d.passwordLogin(ctx)
		if errors.Is(err, errNeed2FA) {
			return f.askCode(ctx)
		}
		if err != nil {
			return driver.LoginStep{}, err
		}
		return f.finish(ctx)
	case stageCode:
		if in == nil {
			return f.codeStep(), nil
		}
		if a := in["action"]; a == "sms" || a == "resend" {
			if err := f.sendSMS(ctx); err != nil {
				return f.codeStep(), err
			}
			return f.codeStep(), nil
		}
		code := strings.ReplaceAll(strings.TrimSpace(in["code"]), " ", "")
		if code == "" {
			return f.codeStep(), errors.New("enter the verification code")
		}
		if err := f.validate(ctx, code); err != nil {
			return f.codeStep(), err
		}
		return f.finish(ctx)
	default:
		if time.Since(f.lastPCS) < pcsPollInterval {
			return pcsStep(), nil
		}
		return f.finish(ctx)
	}
}

// askCode asks Apple for a code: a push to trusted devices, or an SMS when
// the account has no trusted device.
func (f *appleLogin) askCode(ctx context.Context) (driver.LoginStep, error) {
	f.stage = stageCode
	s := f.d.sess
	st, err := s.getAuthState(ctx)
	if err == nil {
		f.phones = st.TrustedPhoneNumbers
		if st.NoTrustedDevices && len(f.phones) > 0 {
			if err := f.sendSMS(ctx); err != nil {
				return driver.LoginStep{}, err
			}
			return f.codeStep(), nil
		}
	}
	// devices before iOS 26.4 get the code from the sign-in itself, so a
	// failed push request is not fatal
	_ = s.requestPush(ctx)
	return f.codeStep(), nil
}

// sendSMS sends the code to the next trusted phone number.
func (f *appleLogin) sendSMS(ctx context.Context) error {
	if len(f.phones) == 0 {
		st, err := f.d.sess.getAuthState(ctx)
		if err != nil {
			return err
		}
		f.phones = st.TrustedPhoneNumbers
	}
	if len(f.phones) == 0 {
		return errors.New("this Apple ID has no trusted phone number")
	}
	p := f.phones[f.nextSMS%len(f.phones)]
	f.nextSMS++
	mode := p.PushMode
	if mode == "" {
		mode = "sms"
	}
	if err := f.d.sess.requestSMS(ctx, p.ID, mode); err != nil {
		return err
	}
	p.PushMode = mode
	f.phone = &p
	return nil
}

func (f *appleLogin) codeStep() driver.LoginStep {
	step := driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_code",
		Params:  map[string]string{"target": "your Apple device"},
		Message: "Enter the verification code shown on your iPhone, iPad or Mac.",
		Inputs:  []driver.LoginInput{{Name: "code", Length: 6}},
		Actions: []string{"sms"},
	}
	if f.phone != nil {
		step.Params["target"] = f.phone.NumberWithDialCode
		step.Message = "Enter the verification code sent by SMS to " + f.phone.NumberWithDialCode + "."
		if len(f.phones) < 2 {
			step.Actions = []string{"resend"}
		}
	}
	return step
}

func (f *appleLogin) validate(ctx context.Context, code string) error {
	d, s := f.d, f.d.sess
	var err error
	if f.phone != nil {
		err = s.validateSMS(ctx, code, f.phone.ID, f.phone.PushMode)
	} else {
		err = s.validate2FACode(ctx, code)
	}
	if errors.Is(err, errDomainChanged) {
		// the fresh trust token lets the new domain skip 2FA
		d.TrustToken = s.TrustToken
		s.clearCookies()
		err = d.passwordLogin(ctx)
	}
	return err
}

// finish fetches the PCS cookie on Advanced Data Protection accounts and
// returns the credentials to save.
func (f *appleLogin) finish(ctx context.Context) (driver.LoginStep, error) {
	d, s := f.d, f.d.sess
	f.lastPCS = time.Now()
	if err := s.ensurePCS(ctx, 0); errors.Is(err, errPCSPending) {
		f.stage = stagePCS
		return pcsStep(), nil
	} else if err != nil {
		return driver.LoginStep{}, err
	}
	drive, docs := s.AccountInfo.Webservices[wsDrive], s.AccountInfo.Webservices[wsDocs]
	if drive == nil || drive.URL == "" || docs == nil || docs.URL == "" {
		return driver.LoginStep{}, errors.New("iCloud Drive is not available for this account (is iCloud Drive enabled?)")
	}
	region := d.Region
	if s.DomainToUse != "" {
		region = regionChina
	}
	return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{
		"trust_token": s.TrustToken,
		"cookies":     s.cookieString(),
		"region":      region,
	}}, nil
}

func pcsStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "approve_on_device",
		Params:  map[string]string{"device": "your iPhone, iPad or Mac"},
		Message: "Advanced Data Protection is on: approve the \"Access iCloud Data\" request on your iPhone, iPad or Mac. Access iCloud Data on the Web must be on.",
	}
}

var _ driver.Login = (*ICloudDrive)(nil)
