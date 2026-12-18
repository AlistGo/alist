package thunder

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// xunleiFake answers the sign-in endpoints: the core login asks for a review
// until reviewed is set, and the captcha asks to be solved until the solved
// token is sent.
type xunleiFake struct {
	mu          sync.Mutex
	needReview  bool
	reviewed    bool
	needCaptcha bool
	creditKeys  []string // credit keys the core login received
	captchas    []string // captcha tokens shield/captcha/init received
}

const (
	reviewURL    = "https://i.xunlei.com/review?token=abc"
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
		if f.needReview && !(f.reviewed && req.Creditkey == "credit-1") {
			writeJSON(w, map[string]any{"error": "review_panel", "creditkey": "credit-1", "reviewurl": reviewURL})
			return
		}
		writeJSON(w, CoreLoginResp{SessionID: "sid-1", UserID: "u1"})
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

func startFake(t *testing.T, f *xunleiFake) {
	ms := newMockServer()
	ms.handler = f.handle
	t.Cleanup(ms.Close)
}

func formOf(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestThunderLoginReviewThenCaptcha(t *testing.T) {
	fake := &xunleiFake{needReview: true, needCaptcha: true}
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

	// the review page comes first, with a Continue button
	id, step, err := m.Start(ctx, tgt, &Thunder{}, "password", formOf(t, add))
	if err != nil || step.State != driver.LoginStateInput || step.Prompt != "verify_sign_in" || len(step.Inputs) != 0 ||
		!strings.HasPrefix(step.URL, reviewURL+"&deviceid=div101.") {
		t.Fatalf("review step: %+v %v", step, err)
	}
	// polling keeps the step without calling Xunlei
	calls := len(fake.creditKeys)
	if step, err = m.Step(ctx, id, tgt, nil); err != nil || step.URL == "" || len(fake.creditKeys) != calls {
		t.Fatalf("poll: %+v %v", step, err)
	}
	// continue before the review is done: same step and an error
	if step, err = m.Step(ctx, id, tgt, map[string]string{}); err == nil || step.Prompt != "verify_sign_in" || len(step.Inputs) != 0 {
		t.Fatalf("early continue: %+v %v", step, err)
	}
	if fake.creditKeys[len(fake.creditKeys)-1] != "credit-1" {
		t.Fatalf("the retry did not send the credit key: %v", fake.creditKeys)
	}

	// reviewed: the captcha follows and asks for the token
	fake.reviewed = true
	step, err = m.Step(ctx, id, tgt, map[string]string{})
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
	for _, fake := range []*xunleiFake{{needReview: true}, {needCaptcha: true}} {
		startFake(t, fake)
		x := newTestThunder("thunder-init-verify")
		err := x.Init(context.Background())
		if err == nil || strings.ContainsAny(err.Error(), "<>") || !strings.Contains(err.Error(), "sign in on the storage page") {
			t.Fatalf("Init error: %v", err)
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
