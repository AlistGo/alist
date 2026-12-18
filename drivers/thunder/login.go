package thunder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// In-page sign-in (driver.Login): username and password. Xunlei may ask for
// two verifications on the way:
//
//   - a review of the sign-in (the core login answers "review_panel" with a
//     review page and a credit key): the driver sends the SMS code itself and
//     the admin types it here (review.go); if that fails, the page shows the
//     documented steps: run reviewCb(...) in the console of
//     xlcaptcha/android.html, pass the SMS check, paste the credit key back.
//   - a captcha (shield/captcha/init answers with a url): the admin solves it
//     and the page redirects to xlaccsdk01://...?captcha_token=..., a token the
//     driver cannot see; the admin pastes it back.
//
// The result is the refresh token, the captcha token and the device ID the
// sign-in used.

const loginMethodPassword = "password"

// captchaRequiredError is returned when Xunlei wants a captcha solved.
type captchaRequiredError struct {
	URL          string // the captcha page
	CaptchaToken string // the token issued with the page
}

func (e *captchaRequiredError) Error() string {
	return "Xunlei asks for a captcha to sign in: edit the storage and sign in on the storage page"
}

// reviewRequiredError is returned when Xunlei wants the sign-in verified.
type reviewRequiredError struct {
	Data reviewData
}

func (e *reviewRequiredError) Error() string {
	return "Xunlei asks to verify this sign-in: edit the storage and sign in on the storage page"
}

// refreshTokenExpired explains a failed refresh token sign-in.
func refreshTokenExpired(err error) error {
	return fmt.Errorf("the refresh token is invalid or expired (%v): edit the storage and sign in on the storage page", err)
}

var thunderAlgorithms = []string{
	"9uJNVj/wLmdwKrJaVj/omlQ",
	"Oz64Lp0GigmChHMf/6TNfxx7O9PyopcczMsnf",
	"Eb+L7Ce+Ej48u",
	"jKY0",
	"ASr0zCl6v8W4aidjPK5KHd1Lq3t+vBFf41dqv5+fnOd",
	"wQlozdg6r1qxh0eRmt3QgNXOvSZO6q/GXK",
	"gmirk+ciAvIgA/cxUUCema47jr/YToixTT+Q6O",
	"5IiCoM9B1/788ntB",
	"P07JH0h6qoM6TSUAK2aL9T5s2QBVeY9JWvalf",
	"+oK0AN",
}

// deviceIDOrDefault is the device ID Init uses: the saved one, or a default.
func deviceIDOrDefault(id string) string {
	if id != "" {
		return id
	}
	return utils.GetMD5EncodeStr(id)
}

// newThunderCommon builds the client of the Thunder driver.
func newThunderCommon(deviceID string) *Common {
	return &Common{
		client:            base.NewRestyClient(),
		Algorithms:        thunderAlgorithms,
		DeviceID:          deviceIDOrDefault(deviceID),
		ClientID:          "Xp6vsxz_7IYVw2BB",
		ClientSecret:      "Xp6vsy4tN9toTVdMSpomVdXpRmES",
		ClientVersion:     "8.31.0.9726",
		PackageName:       "com.xunlei.downloadprovider",
		UserAgent:         "ANDROID-com.xunlei.downloadprovider/8.31.0.9726 netWorkType/5G appid/40 deviceName/Xiaomi_M2004j7ac deviceModel/M2004J7AC OSVersion/12 protocolVersion/301 platformVersion/10 sdkVersion/512000 Oauth2Client/0.9 (Linux 4_14_186-perf-gddfs8vbb238b) (JAVA 0)",
		DownloadUserAgent: "Dalvik/2.1.0 (Linux; U; Android 12; M2004J7AC Build/SP1A.210812.016)",
	}
}

// newCommon builds the client of the ThunderExpert driver from its settings.
func (i *ExpertAddition) newCommon() *Common {
	c := &Common{
		client:            base.NewRestyClient(),
		DeviceID:          deviceIDOrDefault(i.DeviceID),
		ClientID:          i.ClientID,
		ClientSecret:      i.ClientSecret,
		ClientVersion:     i.ClientVersion,
		PackageName:       i.PackageName,
		UserAgent:         i.UserAgent,
		DownloadUserAgent: i.DownloadUserAgent,
		UseVideoUrl:       i.UseVideoUrl,
	}
	if i.SignType == "captcha_sign" {
		c.Timestamp = i.Timestamp
		c.CaptchaSign = i.CaptchaSign
	} else {
		c.Algorithms = strings.Split(i.Algorithms, ",")
	}
	if t := strings.TrimSpace(i.CaptchaToken); t != "" {
		c.SetCaptchaToken(t)
	}
	return c
}

func passwordLoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodPassword, Fields: []string{"username", "password"}}}
}

func (x *Thunder) LoginMethods() []driver.LoginMethod { return passwordLoginMethods() }

func (x *Thunder) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var add Addition
	if err := json.Unmarshal(form, &add); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	c := newThunderCommon(add.DeviceID)
	if t := strings.TrimSpace(add.CaptchaToken); t != "" {
		c.SetCaptchaToken(t)
	}
	return newPasswordLogin(method, c, add.Username, add.Password)
}

func (x *ThunderExpert) LoginMethods() []driver.LoginMethod { return passwordLoginMethods() }

func (x *ThunderExpert) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var add ExpertAddition
	if err := json.Unmarshal(form, &add); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	return newPasswordLogin(method, add.newCommon(), add.Username, add.Password)
}

func newPasswordLogin(method string, c *Common, username, password string) (driver.LoginFlow, error) {
	if method != loginMethodPassword {
		return nil, errors.New("unsupported sign-in method")
	}
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, errors.New("enter the username and password first")
	}
	return &passwordLogin{c: &XunLeiCommon{Common: c}, username: username, password: password}, nil
}

type loginStage int

const (
	stageSignIn loginStage = iota
	stageReview
	stageCaptcha
)

type passwordLogin struct {
	c                  *XunLeiCommon
	username, password string
	stage              loginStage
	url                string // the captcha page
	issuedCaptcha      string // the captcha token issued with the captcha page
	review             reviewData
	sms                *reviewSMS // nil: the manual review steps
}

// smsResendInterval keeps the review from texting too often.
const smsResendInterval = 60 * time.Second

func (f *passwordLogin) Close() {}

func (f *passwordLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	switch f.stage {
	case stageReview:
		if in == nil {
			return f.current(), nil
		}
		if step, err, done := f.reviewInput(in); !done {
			return step, err
		}
	case stageCaptcha:
		if in == nil {
			return f.current(), nil
		}
		token := parseCaptchaToken(in["captcha_token"])
		if token == "" {
			// the page may have marked the issued token as solved
			token = f.issuedCaptcha
		}
		f.c.SetCaptchaToken(token)
	}
	return f.signIn()
}

// signIn runs the whole password sign-in, as Init does, and turns a request
// for verification into a step.
func (f *passwordLogin) signIn() (driver.LoginStep, error) {
	prev := f.stage
	token, err := f.c.Login(f.username, f.password)
	var review *reviewRequiredError
	var captcha *captchaRequiredError
	switch {
	case errors.As(err, &review):
		f.stage, f.review = stageReview, review.Data
		// the credit key signs in once the review is passed
		f.c.SetCreditKey(review.Data.CreditKey)
		f.sms = newReviewSMS(review.Data, base.HttpClient)
		if prev == stageReview {
			// a code is sent only on request now, to avoid texting in a loop
			return f.current(), errors.New("Xunlei still asks to verify this sign-in: request a new code, or use the manual verification")
		}
		if f.sms != nil {
			if err := f.sms.send(); err != nil {
				f.sms = nil
				return f.current(), fmt.Errorf("%v. Verify by hand instead", err)
			}
		}
		return f.current(), nil
	case errors.As(err, &captcha):
		f.stage, f.url, f.issuedCaptcha = stageCaptcha, captcha.URL, captcha.CaptchaToken
		if prev == stageCaptcha {
			return f.current(), errors.New("Xunlei did not accept the captcha token: open the link again, solve the captcha and paste the new token")
		}
		return f.current(), nil
	case err != nil:
		if prev == stageSignIn {
			return driver.LoginStep{}, err
		}
		return f.current(), err
	}
	if token == nil || token.AccessToken == "" {
		return driver.LoginStep{}, errors.New("Xunlei returned no access token")
	}
	result := map[string]any{
		"captcha_token": f.c.GetCaptchaToken(),
		"device_id":     f.c.DeviceID,
	}
	if token.RefreshToken != "" {
		result["refresh_token"] = token.RefreshToken
	}
	return driver.LoginStep{State: driver.LoginStateDone, Result: result}, nil
}

func (f *passwordLogin) current() driver.LoginStep {
	if f.stage == stageCaptcha {
		return driver.LoginStep{
			State:   driver.LoginStateInput,
			Prompt:  "solve_captcha",
			Message: "Xunlei asks for a captcha. Open the link and solve it; the page then redirects to an xlaccsdk01:// address that contains captcha_token=... (see the browser's developer tools if nothing seems to happen). Paste that address or the token here.",
			URL:     f.url,
			Inputs:  []driver.LoginInput{{Name: "captcha_token"}},
		}
	}
	if f.sms != nil {
		return driver.LoginStep{
			State:   driver.LoginStateInput,
			Prompt:  "enter_sms_code",
			Params:  map[string]string{"phone": maskPhone(f.sms.phone())},
			Message: "Xunlei asks to verify this sign-in. Enter the code sent by SMS to " + maskPhone(f.sms.phone()) + ".",
			Inputs:  []driver.LoginInput{{Name: "code", Length: 6}},
			Actions: []string{"resend", "manual_review"},
		}
	}
	return driver.LoginStep{
		State:  driver.LoginStateInput,
		Prompt: "xunlei_review_console",
		Message: "Xunlei asks to verify this sign-in. Open the link on a computer, press F12, paste the command below into the console and press Enter. " +
			"Pass the SMS check on the page (it does not come back here), then copy the creditkey the console prints and paste it here. Leave it empty to retry with the current key.",
		URL:    reviewConsolePage,
		Copy:   f.review.consoleCommand(),
		Inputs: []driver.LoginInput{{Name: "credit_key"}},
	}
}

// reviewInput handles input during the review. done reports that the review
// is passed as far as the driver can tell, and the sign-in should be retried.
func (f *passwordLogin) reviewInput(in map[string]string) (step driver.LoginStep, err error, done bool) {
	switch in["action"] {
	case "manual_review":
		f.sms = nil
		return f.current(), nil, false
	case "resend":
		if f.sms == nil {
			f.sms = newReviewSMS(f.review, base.HttpClient)
		}
		if f.sms == nil {
			return f.current(), errors.New("this verification cannot be done by SMS here: use the manual verification"), false
		}
		if wait := smsResendInterval - time.Since(f.sms.sentAt); !f.sms.sentAt.IsZero() && wait > 0 {
			return f.current(), fmt.Errorf("wait %d seconds before requesting another code", int(wait.Seconds())+1), false
		}
		return f.current(), f.sms.send(), false
	}
	if f.sms != nil {
		code := strings.ReplaceAll(strings.TrimSpace(in["code"]), " ", "")
		if len(code) != 6 {
			return f.current(), errors.New("enter the 6-digit code"), false
		}
		key, err := f.sms.check(code)
		if err != nil {
			return f.current(), err, false
		}
		f.c.SetCreditKey(key)
		return driver.LoginStep{}, nil, true
	}
	if key := parseCreditKey(in["credit_key"]); key != "" {
		f.c.SetCreditKey(key)
	}
	return driver.LoginStep{}, nil, true
}

var creditKeyParam = regexp.MustCompile(`creditkey["']?\s*[:=]\s*["']?([^"'\s,}]+)`)

// parseCreditKey accepts the key or the console line that carries it.
func parseCreditKey(s string) string {
	s = strings.TrimSpace(s)
	if m := creditKeyParam.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return strings.Trim(s, "\"'")
}

var captchaTokenParam = regexp.MustCompile(`captcha_token=([^&#\s"']+)`)

// parseCaptchaToken accepts the token or the address that carries it.
func parseCaptchaToken(s string) string {
	s = strings.TrimSpace(s)
	if m := captchaTokenParam.FindStringSubmatch(s); m != nil {
		if v, err := url.QueryUnescape(m[1]); err == nil {
			return v
		}
		return m[1]
	}
	return s
}

var (
	_ driver.Login = (*Thunder)(nil)
	_ driver.Login = (*ThunderExpert)(nil)
)
