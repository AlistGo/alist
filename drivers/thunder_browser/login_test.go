package thunder_browser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	// Init saves the storage: give op a database
	conf.Conf = conf.DefaultConfig()
	d, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		panic(err)
	}
	db.Init(d)
	os.Exit(m.Run())
}

const (
	captchaURL   = "https://user.xunlei.com/captcha?captcha_token=issued"
	solvedToken  = "ck0.solved"
	freshCaptcha = "ck0.fresh"
)

// xunleiFake answers the sign-in endpoints: the captcha asks to be solved
// until the solved token is sent.
type xunleiFake struct {
	mu          sync.Mutex
	needCaptcha bool
	captchas    []string // captcha tokens shield/captcha/init received
	signins     []SignInRequest
}

func newFake(t *testing.T, needCaptcha bool) *xunleiFake {
	f := &xunleiFake{needCaptcha: needCaptcha}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	orig := XLUSER_API_URL
	XLUSER_API_URL = srv.URL + "/v1"
	t.Cleanup(func() {
		XLUSER_API_URL = orig
		srv.Close()
	})
	return f
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *xunleiFake) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/shield/captcha/init":
		var req CaptchaTokenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.captchas = append(f.captchas, req.CaptchaToken)
		if f.needCaptcha && req.CaptchaToken != solvedToken {
			writeJSON(w, CaptchaTokenResponse{CaptchaToken: "issued", Url: captchaURL})
			return
		}
		writeJSON(w, CaptchaTokenResponse{CaptchaToken: freshCaptcha, ExpiresIn: 300})
	case "/v1/auth/signin":
		var req SignInRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.signins = append(f.signins, req)
		if req.Password != "secret" {
			writeJSON(w, map[string]any{"error": "invalid_account_or_password", "error_code": 4})
			return
		}
		writeJSON(w, TokenResp{TokenType: "Bearer", AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 7200, Sub: "u1"})
	case "/v1/auth/token":
		writeJSON(w, map[string]any{"error": "invalid_grant", "error_code": 4126})
	default:
		http.NotFound(w, r)
	}
}

func formOf(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLoginWithCaptcha(t *testing.T) {
	fake := newFake(t, true)
	ctx := context.Background()
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "ThunderBrowser"}
	add := Addition{Username: "user@example.com", Password: "secret", RemoveWay: "trash"}

	if ms := (&ThunderBrowser{}).LoginMethods(); len(ms) != 1 || ms[0].Name != "password" ||
		strings.Join(ms[0].Fields, ",") != "username,password" {
		t.Fatalf("login methods: %+v", ms)
	}

	id, step, err := m.Start(ctx, tgt, &ThunderBrowser{}, "password", formOf(t, add))
	if err != nil || step.State != driver.LoginStateInput || step.Prompt != "solve_captcha" || step.URL != captchaURL ||
		len(step.Inputs) != 1 || step.Inputs[0].Name != "captcha_token" {
		t.Fatalf("captcha step: %+v %v", step, err)
	}
	// polling does not call Xunlei
	calls := len(fake.captchas)
	if step, err = m.Step(ctx, id, tgt, nil); err != nil || step.URL != captchaURL || len(fake.captchas) != calls {
		t.Fatalf("poll: %+v %v", step, err)
	}
	// continuing without a token retries with the issued one
	if step, err = m.Step(ctx, id, tgt, map[string]string{"captcha_token": ""}); err == nil || step.URL != captchaURL {
		t.Fatalf("empty token: %+v %v", step, err)
	}
	if got := fake.captchas[len(fake.captchas)-1]; got != "issued" {
		t.Fatalf("retry sent %q, want the issued token", got)
	}
	step, err = m.Step(ctx, id, tgt, map[string]string{"captcha_token": "xlaccsdk01://xunlei.com/callback?state=harbor&captcha_token=" + solvedToken})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("solved: %+v %v", step, err)
	}
	if n := len(fake.signins); n != 1 || fake.signins[0].CaptchaToken != freshCaptcha || fake.signins[0].Username != add.Username {
		t.Fatalf("sign-in requests: %+v", fake.signins)
	}
	result, err := m.Claim(id, tgt)
	if err != nil || len(result) != 1 || result["captcha_token"] != freshCaptcha {
		t.Fatalf("result: %v %v", result, err)
	}
}

func TestExpertLoginWithoutVerification(t *testing.T) {
	newFake(t, false)
	ctx := context.Background()
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "ThunderBrowserExpert"}
	add := ExpertAddition{LoginType: "user", Username: "user@example.com", Password: "secret",
		ClientID: ClientID, ClientSecret: ClientSecret, ClientVersion: ClientVersion, PackageName: PackageName,
		Algorithms: strings.Join(Algorithms, ",")}

	// a wrong password ends the flow with Xunlei's error
	bad := add
	bad.Password = "nope"
	if _, _, err := m.Start(ctx, tgt, &ThunderBrowserExpert{}, "password", formOf(t, bad)); err == nil || !strings.Contains(err.Error(), "invalid_account_or_password") {
		t.Fatalf("wrong password: %v", err)
	}

	id, step, err := m.Start(ctx, tgt, &ThunderBrowserExpert{}, "password", formOf(t, add))
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("sign-in: %+v %v", step, err)
	}
	result, _ := m.Claim(id, tgt)
	var back ExpertAddition
	if err := json.Unmarshal(formOf(t, result), &back); err != nil || len(result) != 3 ||
		back.RefreshToken != "rt-1" || back.CaptchaToken != freshCaptcha || len(back.DeviceID) != 32 {
		t.Fatalf("result: %v (%v)", result, err)
	}
}

func TestInitErrorsArePlain(t *testing.T) {
	newFake(t, true)
	x := &ThunderBrowser{Addition: Addition{Username: "user@example.com", Password: "secret"}}
	err := x.Init(context.Background())
	if err == nil || strings.ContainsAny(err.Error(), "<>") || !strings.Contains(err.Error(), "sign in on the storage page") {
		t.Fatalf("captcha: %v", err)
	}

	e := &ThunderBrowserExpert{Storage: model.Storage{MountPath: "/tb-expert"}}
	e.LoginType, e.ExpertAddition.RefreshToken, e.ClientID = "refresh_token", "rt-stale", ClientID
	err = e.Init(context.Background())
	if err == nil || !strings.Contains(err.Error(), "expired") || !strings.Contains(err.Error(), "sign in on the storage page") {
		t.Fatalf("expired refresh token: %v", err)
	}
}
