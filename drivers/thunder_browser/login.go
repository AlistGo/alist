package thunder_browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// In-page sign-in (driver.Login): username and password. Xunlei may ask for a
// captcha first (shield/captcha/init answers with a url). The admin solves it
// and the page redirects to xlaccsdk01://...?captcha_token=..., a token the
// driver cannot see, so the admin pastes it back. The result is the captcha
// token (and, for the expert driver, the refresh token and device ID).

const loginMethodPassword = "password"

// captchaRequiredError is returned when Xunlei wants a captcha solved.
type captchaRequiredError struct {
	URL          string // the captcha page
	CaptchaToken string // the token issued with the page
}

func (e *captchaRequiredError) Error() string {
	return "Xunlei asks for a captcha to sign in: edit the storage and sign in on the storage page"
}

// refreshTokenExpired explains a failed refresh token sign-in.
func refreshTokenExpired(err error) error {
	return fmt.Errorf("the refresh token is invalid or expired (%v): edit the storage and sign in on the storage page", err)
}

// newCommon builds the client of the ThunderBrowser driver.
func (i *Addition) newCommon() *Common {
	deviceID := utils.GetMD5EncodeStr(i.Username + i.Password)
	c := &Common{
		client:            base.NewRestyClient(),
		Algorithms:        Algorithms,
		DeviceID:          deviceID,
		ClientID:          ClientID,
		ClientSecret:      ClientSecret,
		ClientVersion:     ClientVersion,
		PackageName:       PackageName,
		UserAgent:         BuildCustomUserAgent(deviceID, PackageName, SdkVersion, ClientVersion, PackageName),
		DownloadUserAgent: DownloadUserAgent,
		UseVideoUrl:       i.UseVideoUrl,
		RemoveWay:         i.RemoveWay,
	}
	if t := strings.TrimSpace(i.CaptchaToken); t != "" {
		c.SetCaptchaToken(t)
	}
	return c
}

// newCommon builds the client of the ThunderBrowserExpert driver.
func (i *ExpertAddition) newCommon() *Common {
	seed := i.RefreshToken
	if i.LoginType == "user" {
		seed = i.Username + i.Password
	}
	deviceID := i.DeviceID
	if len(deviceID) != 32 {
		deviceID = utils.GetMD5EncodeStr(seed)
	}
	userAgent := i.UserAgent
	if userAgent == "" {
		userAgent = BuildCustomUserAgent(utils.GetMD5EncodeStr(seed), i.PackageName, SdkVersion, i.ClientVersion, i.PackageName)
	}
	downloadUserAgent := i.DownloadUserAgent
	if downloadUserAgent == "" {
		downloadUserAgent = DownloadUserAgent
	}
	c := &Common{
		client:            base.NewRestyClient(),
		DeviceID:          deviceID,
		ClientID:          i.ClientID,
		ClientSecret:      i.ClientSecret,
		ClientVersion:     i.ClientVersion,
		PackageName:       i.PackageName,
		UserAgent:         userAgent,
		DownloadUserAgent: downloadUserAgent,
		UseVideoUrl:       i.UseVideoUrl,
		RemoveWay:         i.RemoveWay,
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

func (x *ThunderBrowser) LoginMethods() []driver.LoginMethod { return passwordLoginMethods() }

func (x *ThunderBrowser) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var add Addition
	if err := json.Unmarshal(form, &add); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	return newPasswordLogin(method, add.newCommon(), add.Username, add.Password, false)
}

func (x *ThunderBrowserExpert) LoginMethods() []driver.LoginMethod { return passwordLoginMethods() }

func (x *ThunderBrowserExpert) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var add ExpertAddition
	if err := json.Unmarshal(form, &add); err != nil {
		return nil, errors.New("invalid storage settings")
	}
	return newPasswordLogin(method, add.newCommon(), add.Username, add.Password, true)
}

func newPasswordLogin(method string, c *Common, username, password string, expert bool) (driver.LoginFlow, error) {
	if method != loginMethodPassword {
		return nil, errors.New("unsupported sign-in method")
	}
	if strings.TrimSpace(username) == "" || password == "" {
		return nil, errors.New("enter the username and password first")
	}
	return &passwordLogin{c: &XunLeiBrowserCommon{Common: c}, username: username, password: password, expert: expert}, nil
}

type passwordLogin struct {
	c                  *XunLeiBrowserCommon
	username, password string
	expert             bool   // save the refresh token and device ID too
	url                string // the captcha page, once Xunlei asked for one
	issuedCaptcha      string // the captcha token issued with the page
}

func (f *passwordLogin) Close() {}

func (f *passwordLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	retry := f.url != ""
	if retry {
		if in == nil {
			return f.captchaStep(), nil
		}
		token := parseCaptchaToken(in["captcha_token"])
		if token == "" {
			// the page may have marked the issued token as solved
			token = f.issuedCaptcha
		}
		f.c.SetCaptchaToken(token)
	}
	token, err := f.c.Login(f.username, f.password)
	var captcha *captchaRequiredError
	if errors.As(err, &captcha) {
		f.url, f.issuedCaptcha = captcha.URL, captcha.CaptchaToken
		if retry {
			return f.captchaStep(), errors.New("Xunlei did not accept the captcha token: open the link again, solve the captcha and paste the new token")
		}
		return f.captchaStep(), nil
	}
	if err != nil {
		if retry {
			return f.captchaStep(), err
		}
		return driver.LoginStep{}, err
	}
	if token == nil || token.AccessToken == "" {
		return driver.LoginStep{}, errors.New("Xunlei returned no access token")
	}
	result := map[string]any{"captcha_token": f.c.GetCaptchaToken()}
	if f.expert {
		result["device_id"] = f.c.DeviceID
		if token.RefreshToken != "" {
			result["refresh_token"] = token.RefreshToken
		}
	}
	return driver.LoginStep{State: driver.LoginStateDone, Result: result}, nil
}

func (f *passwordLogin) captchaStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "solve_captcha",
		Message: "Xunlei asks for a captcha. Open the link and solve it; the page then redirects to an xlaccsdk01:// address that contains captcha_token=... (see the browser's developer tools if nothing seems to happen). Paste that address or the token here.",
		URL:     f.url,
		Inputs:  []driver.LoginInput{{Name: "captcha_token"}},
	}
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
	_ driver.Login = (*ThunderBrowser)(nil)
	_ driver.Login = (*ThunderBrowserExpert)(nil)
)
