package driver

import (
	"context"
	"encoding/json"
)

// Login is implemented by drivers that sign in interactively (QR code, SMS,
// two-factor code, verification page). The storage page starts a flow, shows
// each step and saves the storage when the flow is done, so users never have
// to save, edit and save again. Credentials stay on the server: the result of
// a flow is merged into the Addition when the storage is saved.
type Login interface {
	LoginMethods() []LoginMethod
	// StartLogin begins method with the storage form values. When an
	// existing storage is edited, form is the saved Addition overlaid with
	// the non-empty values from the browser, so hidden secrets are present.
	StartLogin(ctx context.Context, method string, form json.RawMessage) (LoginFlow, error)
}

// LoginMethod is one way to sign in. The label is translated from
// storages.login.methods.<name>.
type LoginMethod struct {
	Name string `json:"name"`
	// Fields lists the Addition fields this method reads from the form;
	// the page asks for them before starting.
	Fields []string `json:"fields,omitempty"`
}

// LoginFlow is one sign-in attempt. The framework serializes calls and
// closes the flow when it ends, expires or is canceled.
type LoginFlow interface {
	// Step reports the current step. A nil input is a poll: return quickly
	// with the current state, do not wait for the user. A non-nil input
	// submits the values the user entered for the current input step.
	//
	// An error together with a step that has a State keeps the flow at that
	// step and shows the error (a wrong code, say). An error with an empty
	// step ends the flow.
	Step(ctx context.Context, input map[string]string) (LoginStep, error)
	// Close stops background work. It may be called more than once and
	// while Step runs.
	Close()
}

const (
	LoginStatePending = "pending" // waiting on the provider or a device: poll again
	LoginStateInput   = "input"   // waiting on the user: see Inputs (none = a Continue button)
	LoginStateDone    = "done"    // signed in: Result holds the Addition fields to save
)

// LoginStep is what the storage page shows. Prompt is a key under
// storages.login.prompts in alist-web's English source; Message is the
// English text used until the key is translated. Params fill {{name}}
// placeholders and must not need translation (numbers, phone numbers).
//
// Prompts the page knows:
//
//	scan_qr            Scan the QR code with the {{app}} app. (app: product name)
//	scanned            Scanned. Confirm the sign-in on your phone.
//	enter_device_code  Enter the verification code shown on your device.
//	enter_sms_code     Enter the code sent by SMS to {{phone}}.
//	enter_phone        Enter the mobile number of the account (input: phone).
//	approve_on_device  Approve the sign-in request on your device.
//	open_url           Open the link, finish the verification there, then continue.
//	solve_captcha      Thunder: solve the captcha and paste the captcha_token.
//	verify_sign_in     Open the link and finish the verification (no inputs).
//	xunlei_review_console  Thunder: run the Copy command in the console of URL,
//	                   pass the SMS check there, paste the creditkey it prints.
//	enter_captcha      Enter the characters shown in the image (input: captcha).
//	solve_widget_captcha  Complete the verification check in the page.
//	verify_identify    Complete the extra HeyTap verification in the page.
//	waiting            Waiting for the provider…
//
// A driver may add a prompt; it then needs an entry in alist-web.
type LoginStep struct {
	State   string            `json:"state"`
	Prompt  string            `json:"prompt,omitempty"`
	Message string            `json:"message,omitempty"`
	Params  map[string]string `json:"params,omitempty"`
	// QRCode is the content to show as a QR code; QRImage is a ready PNG.
	QRCode  string `json:"-"`
	QRImage []byte `json:"qr_image,omitempty"`
	// URL is a page the user opens: a sign-in link or a verification page.
	URL string `json:"url,omitempty"`
	// Copy is text the user copies elsewhere (a command to run on the
	// page at URL, say); the page shows it with a copy button.
	Copy   string       `json:"copy,omitempty"`
	Inputs []LoginInput `json:"inputs,omitempty"`
	// Captcha asks the page to render a third-party widget in a sandbox.
	// The user solves it; the page then submits the token as input.
	Captcha *LoginCaptcha `json:"captcha,omitempty"`
	// Actions are extra buttons (resend a code, switch to SMS). Pressing one
	// submits input {"action": name}; the label is translated from
	// storages.login.actions.<name>.
	Actions   []string `json:"actions,omitempty"`
	ExpiresIn int      `json:"expires_in,omitempty"` // seconds, for QR codes and codes
	// Result is merged into the Addition on save. Never sent to the browser.
	Result map[string]any `json:"-"`
}

// LoginInput is a value the user types. The label is translated from
// storages.login.inputs.<name>.
type LoginInput struct {
	Name   string `json:"name"`
	Length int    `json:"length,omitempty"`
	// Secret hides the typed value.
	Secret bool `json:"secret,omitempty"`
}

// LoginCaptcha is a widget the storage page loads in a sandboxed iframe.
// Provider is "dingxiang" or "heytap". Mode is "heytap", "vivo" or
// "identify": the page uses it to pick the widget API and the input names
// it submits.
type LoginCaptcha struct {
	Provider string         `json:"provider"`
	Mode     string         `json:"mode"`
	Script   string         `json:"script"`
	Params   map[string]any `json:"params,omitempty"`
}
