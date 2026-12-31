package thunder

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// xunleiFake answers the sign-in endpoints: the core login asks for a review
// until reviewed is set, and the captcha asks to be solved until the solved
// token is sent.
type xunleiFake struct {
	mu          sync.Mutex
	needReview  bool
	reviewURL   string // the review page Xunlei names
	smsSent     int
	smsFail     bool // sendsms refuses (an image captcha first, say)
	needCaptcha bool
	creditKeys  []string // credit keys the core login received
	captchas    []string // captcha tokens shield/captcha/init received
}

const (
	smsReviewURL = "https://i.xunlei.com/xlcaptcha/vertifyPhone.html?appid=22011&appName=ANDROID-com.xunlei.downloadprovider&mobile=138****1111&userID=42&event=login3&smsEvent=34&platformVersion=10"
	picReviewURL = "https://i.xunlei.com/xlcaptcha/pic.html?event=login3&appid=40"
	passedKey    = "credit-passed"
	captchaURL   = "https://user.xunlei.com/captcha?captcha_token=issued"
	solvedToken  = "ck0.solved"
	freshCaptcha = "ck0.fresh"
)

func (f *xunleiFake) handle(path string, w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch path {
	case "/xluser.core.login/v3/login":
		var req CoreLoginRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.creditKeys = append(f.creditKeys, req.Creditkey)
		if req.PassWord != "secret" {
			writeJSON(w, map[string]any{"error": "password_error", "error_code": 6})
			return
		}
		if f.needReview && req.Creditkey != passedKey {
			writeJSON(w, map[string]any{"error": "review_panel", "creditkey": "credit-1", "reviewurl": f.reviewURL})
			return
		}
		writeJSON(w, CoreLoginResp{SessionID: "sid-1", UserID: "u1"})
	case "/xluser.core.login/v3/sendsms":
		q := r.URL.Query()
		sign := q.Get("devicesign")
		if !strings.HasPrefix(sign, "div101.") || q.Get("csrf_token") != utils.GetMD5EncodeStr(sign[:32]) ||
			q.Get("creditkey") != "credit-1" || q.Get("smsEvent") != "34" || q.Get("mobile") != "138****1111" || q.Get("userID") != "42" {
			xunleiAnswer(w, r, `{"errorCode":"2","error_description":"bad request"}`)
			return
		}
		if f.smsFail {
			xunleiAnswer(w, r, `{"errorCode":"11","error_description":"image captcha required"}`)
			return
		}
		f.smsSent++
		xunleiAnswer(w, r, `{"errorCode":"0","token":"sms-token"}`)
	case "/xluser.core.login/v3/checksms":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		result := "1"
		if r.FormValue("token") == "sms-token" && r.FormValue("smsCode") == "123456" && r.FormValue("creditkey") == "credit-1" {
			result = "0"
			http.SetCookie(w, &http.Cookie{Name: "securitytoken", Value: "sec-1"})
		}
		http.SetCookie(w, &http.Cookie{Name: "blogresult", Value: result})
	case "/credit/v1/report":
		q := r.URL.Query()
		if q.Get("data") == "sec-1" && q.Get("result") == "0" && q.Get("type") == "sms" && q.Get("userid") == "42" {
			xunleiAnswer(w, r, `{"code":200,"creditkey":"`+passedKey+`"}`)
			return
		}
		xunleiAnswer(w, r, `{"code":400,"error_description":"bad report"}`)
	case "/v1/shield/captcha/init":
		var req CaptchaTokenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.captchas = append(f.captchas, req.CaptchaToken)
		if f.needCaptcha && req.CaptchaToken != solvedToken {
			writeJSON(w, CaptchaTokenResponse{CaptchaToken: "issued", Url: captchaURL})
			return
		}
		writeJSON(w, CaptchaTokenResponse{CaptchaToken: freshCaptcha, ExpiresIn: 300})
	case "/v1/auth/signin/token":
		writeJSON(w, TokenResp{TokenType: "Bearer", AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 7200, UserID: "u1"})
	default:
		http.NotFound(w, r)
	}
}

// xunleiAnswer answers like Xunlei: callback(json) when the request names a
// callback, otherwise (for the web platform) the fields as cookies and an
// empty body.
func xunleiAnswer(w http.ResponseWriter, r *http.Request, body string) {
	if cb := r.URL.Query().Get("callback"); cb != "" {
		fmt.Fprintf(w, "%s(%s)", cb, body)
		return
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	for k, v := range m {
		if k == "errorCode" {
			k = "blogresult"
		}
		http.SetCookie(w, &http.Cookie{Name: k, Value: fmt.Sprint(v)})
	}
}

func startFake(t *testing.T, f *xunleiFake) {
	ms := newMockServer()
	ms.handler = f.handle
	prevHost := reviewHost
	reviewHost = ms.server.URL
	t.Cleanup(func() {
		reviewHost = prevHost
		ms.Close()
	})
}

func formOf(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestThunderLoginReviewThenCaptcha(t *testing.T) {
	fake := &xunleiFake{needReview: true, reviewURL: smsReviewURL, needCaptcha: true}
	startFake(t, fake)
	ctx := context.Background()
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "Thunder"}
	add := newTestThunder("thunder-login").Addition

	if ms := (&Thunder{}).LoginMethods(); len(ms) != 1 || ms[0].Name != "password" ||
		strings.Join(ms[0].Fields, ",") != "username,password" {
		t.Fatalf("login methods: %+v", ms)
	}

	// wrong password ends the flow with the provider's error
	bad := add
	bad.Password = "nope"
	if _, _, err := m.Start(ctx, tgt, &Thunder{}, "password", formOf(t, bad)); err == nil || !strings.Contains(err.Error(), "password_error") {
		t.Fatalf("wrong password: %v", err)
	}

	// the review: the driver texts the code and asks for it
	id, step, err := m.Start(ctx, tgt, &Thunder{}, "password", formOf(t, add))
	if err != nil || step.State != driver.LoginStateInput || step.Prompt != "enter_sms_code" ||
		step.Params["phone"] != "138****1111" || len(step.Inputs) != 1 || step.Inputs[0].Name != "code" || fake.smsSent != 1 {
		t.Fatalf("review step: %+v %v (sent %d)", step, err, fake.smsSent)
	}
	// polling neither texts nor signs in
	calls := len(fake.creditKeys)
	if step, err = m.Step(ctx, id, tgt, nil); err != nil || step.Prompt != "enter_sms_code" || len(fake.creditKeys) != calls || fake.smsSent != 1 {
		t.Fatalf("poll: %+v %v", step, err)
	}
	// an early resend is refused, a wrong code keeps the step
	if step, err = m.Step(ctx, id, tgt, map[string]string{"action": "resend"}); err == nil || !strings.Contains(err.Error(), "wait") || fake.smsSent != 1 {
		t.Fatalf("early resend: %+v %v", step, err)
	}
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": "000000"}); err == nil || step.Prompt != "enter_sms_code" || len(fake.creditKeys) != calls {
		t.Fatalf("wrong code: %+v %v", step, err)
	}
	// the right code: the passed credit key signs in, and the captcha follows
	step, err = m.Step(ctx, id, tgt, map[string]string{"code": " 123 456 "})
	if err != nil || step.State != driver.LoginStateInput || step.URL != captchaURL ||
		len(step.Inputs) != 1 || step.Inputs[0].Name != "captcha_token" {
		t.Fatalf("captcha step: %+v %v", step, err)
	}
	// a token that was not solved keeps the step
	if step, err = m.Step(ctx, id, tgt, map[string]string{"captcha_token": "bogus"}); err == nil || step.URL != captchaURL {
		t.Fatalf("bad token: %+v %v", step, err)
	}
	// the redirect address is accepted as well as the bare token
	step, err = m.Step(ctx, id, tgt, map[string]string{"captcha_token": " xlaccsdk01://xunlei.com/callback?state=harbor&captcha_token=" + solvedToken + " "})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("solved: %+v %v", step, err)
	}
	result, err := m.Claim(id, tgt)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"refresh_token": "rt-1", "captcha_token": freshCaptcha, "device_id": add.DeviceID}
	if len(result) != len(want) {
		t.Fatalf("result: %v", result)
	}
	for k, v := range want {
		if result[k] != v {
			t.Fatalf("result[%s] = %v, want %v (%v)", k, result[k], v, result)
		}
	}
}

func TestThunderLoginWithoutVerification(t *testing.T) {
	startFake(t, &xunleiFake{})
	ctx := context.Background()
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "ThunderExpert"}
	var add ExpertAddition
	add.Username, add.Password = "user@example.com", "secret"
	add.ClientID, add.ClientSecret, add.ClientVersion, add.PackageName = "cid", "cs", "1.0", "pkg"
	add.Algorithms = "a,b"

	id, step, err := m.Start(ctx, tgt, &ThunderExpert{}, "password", formOf(t, add))
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("sign-in: %+v %v", step, err)
	}
	result, _ := m.Claim(id, tgt)
	if result["refresh_token"] != "rt-1" || result["captcha_token"] != freshCaptcha || result["device_id"] == "" {
		t.Fatalf("result: %v", result)
	}
	// the result keys are Addition fields
	var back ExpertAddition
	if err := json.Unmarshal(formOf(t, result), &back); err != nil || back.RefreshToken != "rt-1" || back.DeviceID == "" {
		t.Fatalf("result does not map onto the Addition: %+v %v", back, err)
	}

	if _, _, err := m.Start(ctx, tgt, &ThunderExpert{}, "password", formOf(t, ExpertAddition{})); err == nil {
		t.Fatal("expected an error without username and password")
	}
}

func TestThunderInitVerificationErrorsArePlain(t *testing.T) {
	for _, fake := range []*xunleiFake{{needReview: true, reviewURL: picReviewURL}, {needCaptcha: true}} {
		startFake(t, fake)
		x := newTestThunder("thunder-init-verify")
		err := x.Init(context.Background())
		if err == nil || strings.ContainsAny(err.Error(), "<>") || !strings.Contains(err.Error(), "sign in on the storage page") {
			t.Fatalf("Init error: %v", err)
		}
	}
}

// When the driver cannot text the code, the page shows the documented
// console steps and takes the credit key back.
func TestThunderLoginManualReview(t *testing.T) {
	for _, fake := range []*xunleiFake{
		{needReview: true, reviewURL: picReviewURL},                // not an SMS review
		{needReview: true, reviewURL: smsReviewURL, smsFail: true}, // sendsms refuses
		{needReview: true, reviewURL: smsReviewURL},                // the admin picks it
	} {
		startFake(t, fake)
		ctx := context.Background()
		m := storagelogin.NewManager()
		tgt := storagelogin.Target{Owner: "dev", Driver: "Thunder"}
		add := newTestThunder("thunder-manual").Addition
		id, step, err := m.Start(ctx, tgt, &Thunder{}, "password", formOf(t, add))
		if step.Prompt == "enter_sms_code" {
			step, err = m.Step(ctx, id, tgt, map[string]string{"action": "manual_review"})
		}
		if fake.smsFail != (err != nil) {
			t.Fatalf("error: %v", err)
		}
		if step.Prompt != "xunlei_review_console" || step.URL != reviewConsolePage || len(step.Inputs) != 1 ||
			step.Inputs[0].Name != "credit_key" || !strings.HasPrefix(step.Copy, "reviewCb({") {
			t.Fatalf("manual step: %+v", step)
		}
		var data reviewData
		if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(step.Copy, "reviewCb("), ")")), &data); err != nil ||
			data.CreditKey != "credit-1" || !strings.HasPrefix(data.ReviewURL, fake.reviewURL+"&deviceid=div101.") ||
			data.DeviceSign != data.DeviceID || !strings.HasPrefix(data.DeviceSign, "div101.") {
			t.Fatalf("console command: %s %v", step.Copy, err)
		}
		// an empty key retries with the current one: still under review
		if step, err = m.Step(ctx, id, tgt, map[string]string{"credit_key": ""}); err == nil || step.State != driver.LoginStateInput {
			t.Fatalf("empty key: %+v %v", step, err)
		}
		if step.Prompt != "xunlei_review_console" {
			step, _ = m.Step(ctx, id, tgt, map[string]string{"action": "manual_review"})
		}
		// the console line the page prints is accepted
		line := "VERTIFY_SUCC_FUNC {code: 200, creditkey: '" + passedKey + "', type: 'sms'}"
		step, err = m.Step(ctx, id, tgt, map[string]string{"credit_key": line})
		if err != nil || step.State != driver.LoginStateDone {
			t.Fatalf("pasted key: %+v %v", step, err)
		}
	}
}

func TestReadXunleiAnswer(t *testing.T) {
	// the body, plain or JSONP
	for _, body := range []string{`{"errorCode":"0","token":"t1"}`, `jQuery123({"errorCode":"0","token":"t1"})`} {
		a, err := readAnswer(200, []byte(body), nil)
		if err != nil || a.ErrorCode != "0" || a.Token != "t1" {
			t.Fatalf("%s: %+v %v", body, a, err)
		}
	}
	// an empty body with the fields as cookies (the web platform without a callback)
	a, err := readAnswer(200, nil, []*http.Cookie{
		{Name: "blogresult", Value: "0"}, {Name: "token", Value: "t1"}, {Name: "securitytoken", Value: "s1"},
		{Name: "error_description", Value: "\"ok\""},
	})
	if err != nil || a.ErrorCode != "0" || a.Token != "t1" || a.SecurityToken != "s1" || a.ErrorDesc != "ok" {
		t.Fatalf("cookies: %+v %v", a, err)
	}
	// nothing at all is an error that says what came back
	if _, err := readAnswer(502, nil, nil); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("empty: %v", err)
	}
}

func TestParseCreditKey(t *testing.T) {
	for in, want := range map[string]string{
		"ck0.abc":     "ck0.abc",
		` "ck0.abc" `: "ck0.abc",
		`VERTIFY_SUCC_FUNC {code: 200, creditkey: 'ck0.abc'}`: "ck0.abc",
		`{"creditkey":"ck0.abc","code":200}`:                  "ck0.abc",
		"":                                                    "",
	} {
		if got := parseCreditKey(in); got != want {
			t.Errorf("parseCreditKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseCaptchaToken(t *testing.T) {
	for in, want := range map[string]string{
		" ck0.abc ": "ck0.abc",
		"xlaccsdk01://xunlei.com/callback?state=harbor&captcha_token=ck0.a%2Bb&x=1": "ck0.a+b",
		"": "",
	} {
		if got := parseCaptchaToken(in); got != want {
			t.Errorf("parseCaptchaToken(%q) = %q, want %q", in, got, want)
		}
	}
}
