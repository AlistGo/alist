package guangyapan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/go-resty/resty/v2"
)

func TestMain(m *testing.M) {
	conf.Conf = conf.DefaultConfig()
	saveStorage = func(driver.Driver) {}
	m.Run()
}

const (
	testPhone       = "+86 13800001234"
	testCode        = "123456"
	testAccessToken = "at-1"
)

// fakeAccount is account.guangyapan.com: a captcha, the SMS code, the
// sign-in and the token endpoints.
type fakeAccount struct {
	t  *testing.T
	mu sync.Mutex
	// needPage makes the captcha need the verification page until pageDone
	needPage, pageDone bool
	captcha            string // last issued captcha token
	captchaInits       int
	sends              int
	vid                string // last verification ID
	devices            map[string]bool
	refreshes          int
}

func newFakeAccount(t *testing.T) *fakeAccount {
	f := &fakeAccount{t: t, devices: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := accountBaseURL
	accountBaseURL = srv.URL
	t.Cleanup(func() { accountBaseURL = old })
	return f
}

func (f *fakeAccount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]string
	if r.Method == http.MethodPost {
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		body = map[string]string{}
		for k, v := range raw {
			if s, ok := v.(string); ok {
				body[k] = s
			}
		}
	}
	f.devices[r.Header.Get("X-Device-Id")] = true
	w.Header().Set("Content-Type", "application/json")
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/v1/shield/captcha/init":
		f.captchaInits++
		f.captcha = fmt.Sprintf("cap-%d", f.captchaInits)
		out := map[string]any{"captcha_token": f.captcha, "expires_in": 300}
		if f.needPage && !f.pageDone {
			out["url"] = "https://captcha.example/verify?token=" + f.captcha
		}
		reply(http.StatusOK, out)
	case "/v1/auth/verification":
		if body["phone_number"] != testPhone {
			f.t.Errorf("phone_number = %q", body["phone_number"])
		}
		if r.Header.Get("X-Captcha-Token") != f.captcha || (f.needPage && !f.pageDone) {
			reply(http.StatusBadRequest, map[string]any{"error": "captcha_invalid", "error_description": "captcha_token expired"})
			return
		}
		f.sends++
		f.vid = fmt.Sprintf("vid-%d", f.sends)
		reply(http.StatusOK, map[string]any{"verification_id": f.vid})
	case "/v1/auth/verification/verify":
		if body["verification_id"] != f.vid || body["verification_code"] != testCode {
			reply(http.StatusBadRequest, map[string]any{"error": "invalid_argument", "error_description": "verification code is incorrect"})
			return
		}
		reply(http.StatusOK, map[string]any{"verification_token": "vt-" + f.vid})
	case "/v1/auth/signin":
		if body["verification_token"] != "vt-"+f.vid || body["username"] != testPhone {
			reply(http.StatusBadRequest, map[string]any{"error": "invalid_argument"})
			return
		}
		reply(http.StatusOK, map[string]any{"access_token": testAccessToken, "refresh_token": "rt-1", "expires_in": 7200})
	case "/v1/auth/token":
		f.refreshes++
		if body["grant_type"] != "refresh_token" || body["refresh_token"] != "rt-1" {
			reply(http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "refresh token expired"})
			return
		}
		reply(http.StatusOK, map[string]any{"access_token": "at-2", "refresh_token": "rt-2"})
	case "/v1/user/me":
		switch r.Header.Get("Authorization") {
		case "Bearer " + testAccessToken, "Bearer at-2":
			reply(http.StatusOK, map[string]any{"sub": "user-1"})
		default:
			reply(http.StatusUnauthorized, map[string]any{"error": "unauthenticated"})
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAccount) counts() (captchaInits, sends int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.captchaInits, f.sends
}

func loginForm(a Addition) []byte {
	b, _ := json.Marshal(a)
	return b
}

func TestSMSLogin(t *testing.T) {
	fake := newFakeAccount(t)
	ctx := t.Context()
	add := Addition{PhoneNumber: " 138 0000 1234 ", PageSize: 100, OrderBy: 3, SortType: 1}

	if _, err := (&GuangYaPan{}).StartLogin(ctx, loginMethodSMS, loginForm(Addition{})); err == nil || !strings.Contains(err.Error(), "phone number") {
		t.Fatalf("missing phone: got %v", err)
	}
	flow, err := (&GuangYaPan{}).StartLogin(ctx, loginMethodSMS, loginForm(add))
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	now := time.Now()
	flow.(*smsLogin).now = func() time.Time { return now }

	// the first step sends the code
	step, err := flow.Step(ctx, nil)
	if err != nil || step.State != driver.LoginStateInput || step.Prompt != "enter_sms_code" ||
		step.Params["phone"] != "+86 138****1234" || len(step.Inputs) != 1 || step.Inputs[0].Name != "code" ||
		step.Inputs[0].Length != smsCodeLength || !slices.Equal(step.Actions, []string{"resend"}) {
		t.Fatalf("code step: %+v %v", step, err)
	}
	if inits, sends := fake.counts(); inits != 1 || sends != 1 {
		t.Fatalf("captcha inits %d, sends %d", inits, sends)
	}
	// a poll sends nothing
	if step, err = flow.Step(ctx, nil); err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("poll: %+v %v", step, err)
	}
	// a wrong code keeps the step
	if step, err = flow.Step(ctx, map[string]string{"code": "000000"}); err == nil || step.State != driver.LoginStateInput || !strings.Contains(err.Error(), "incorrect") {
		t.Fatalf("wrong code: %+v %v", step, err)
	}
	// resending too early is refused
	now = now.Add(20 * time.Second)
	if step, err = flow.Step(ctx, map[string]string{"action": "resend"}); err == nil || step.State != driver.LoginStateInput || !strings.Contains(err.Error(), "40 seconds") {
		t.Fatalf("early resend: %+v %v", step, err)
	}
	if _, sends := fake.counts(); sends != 1 {
		t.Fatalf("early resend sent a code (%d)", sends)
	}
	// after the interval a new code is sent with the same captcha token
	now = now.Add(smsResendInterval)
	if step, err = flow.Step(ctx, map[string]string{"action": "resend"}); err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("resend: %+v %v", step, err)
	}
	if inits, sends := fake.counts(); inits != 1 || sends != 2 {
		t.Fatalf("resend: captcha inits %d, sends %d", inits, sends)
	}
	if step, err = flow.Step(ctx, map[string]string{"code": ""}); err == nil || step.State != driver.LoginStateInput {
		t.Fatalf("empty code: %+v %v", step, err)
	}
	step, err = flow.Step(ctx, map[string]string{"code": " 123 456 "})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("right code: %+v %v", step, err)
	}
	deviceID, _ := step.Result["device_id"].(string)
	if step.Result["access_token"] != testAccessToken || step.Result["refresh_token"] != "rt-1" || normalizeDeviceID(deviceID) == "" {
		t.Fatalf("result: %+v", step.Result)
	}
	if len(fake.devices) != 1 || !fake.devices[deviceID] {
		t.Fatalf("device IDs used: %v, result %q", fake.devices, deviceID)
	}

	// saving merges the result over the form; Init then works without SMS
	saved := map[string]any{}
	_ = json.Unmarshal(loginForm(add), &saved)
	for k, v := range step.Result {
		saved[k] = v
	}
	raw, _ := json.Marshal(saved)
	d := &GuangYaPan{}
	if err := json.Unmarshal(raw, &d.Addition); err != nil {
		t.Fatal(err)
	}
	if err := d.Init(ctx); err != nil {
		t.Fatalf("init after sign-in: %v", err)
	}
	if inits, sends := fake.counts(); inits != 1 || sends != 2 || d.DeviceID != deviceID {
		t.Fatalf("init: captcha inits %d, sends %d, device %q", inits, sends, d.DeviceID)
	}
}

func TestSMSLoginVerificationPage(t *testing.T) {
	fake := newFakeAccount(t)
	fake.needPage = true
	ctx := t.Context()
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: config.Name}

	// the captcha needs the verification page before a code is sent
	id, step, err := m.Start(ctx, tgt, &GuangYaPan{}, loginMethodSMS, loginForm(Addition{PhoneNumber: testPhone}))
	if err != nil || step.State != driver.LoginStateInput || step.Prompt != "open_url" || step.URL != "https://captcha.example/verify?token=cap-1" || len(step.Inputs) != 0 {
		t.Fatalf("verification page step: %+v %v", step, err)
	}
	if step, err = m.Step(ctx, id, tgt, nil); err != nil || step.Prompt != "open_url" {
		t.Fatalf("poll: %+v %v", step, err)
	}
	// continuing before the page is done keeps the step
	if step, err = m.Step(ctx, id, tgt, map[string]string{}); err == nil || step.Prompt != "open_url" || !strings.Contains(step.URL, "cap-2") {
		t.Fatalf("early continue: %+v %v", step, err)
	}
	if _, sends := fake.counts(); sends != 0 {
		t.Fatalf("sent %d codes before the verification", sends)
	}
	fake.mu.Lock()
	fake.pageDone = true
	fake.mu.Unlock()
	if step, err = m.Step(ctx, id, tgt, map[string]string{}); err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("continue: %+v %v", step, err)
	}
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": testCode}); err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("code: %+v %v", step, err)
	}
	result, err := m.Claim(id, tgt)
	if err != nil || result["access_token"] != testAccessToken {
		t.Fatalf("claim: %v %v", result, err)
	}
}

func TestInitNeverSendsSMS(t *testing.T) {
	fake := newFakeAccount(t)
	ctx := t.Context()

	// no token: sign in on the storage page
	err := (&GuangYaPan{Addition: Addition{PhoneNumber: testPhone}}).Init(ctx)
	if err == nil || !strings.Contains(err.Error(), "sign in") || !strings.Contains(err.Error(), "storage page") {
		t.Fatalf("no token: got %v", err)
	}
	// an expired access token is renewed with the refresh token
	d := &GuangYaPan{Addition: Addition{PhoneNumber: testPhone, AccessToken: "expired", RefreshToken: "rt-1"}}
	if err := d.Init(ctx); err != nil || d.AccessToken != "at-2" || d.RefreshToken != "rt-2" {
		t.Fatalf("refresh: %v (%q, %q)", err, d.AccessToken, d.RefreshToken)
	}
	// a rejected refresh token asks to sign in again
	err = (&GuangYaPan{Addition: Addition{PhoneNumber: testPhone, AccessToken: "expired", RefreshToken: "rt-old"}}).Init(ctx)
	if err == nil || !strings.Contains(err.Error(), "refresh token expired") || !strings.Contains(err.Error(), "sign in again") {
		t.Fatalf("expired refresh token: got %v", err)
	}
	if inits, sends := fake.counts(); inits != 0 || sends != 0 || fake.refreshes != 2 {
		t.Fatalf("Init used SMS: captcha inits %d, sends %d, refreshes %d", inits, sends, fake.refreshes)
	}
}

func TestDriverRegistered(t *testing.T) {
	info, ok := op.GetDriverInfoMap()[config.Name]
	if !ok {
		t.Fatal("driver not registered")
	}
	fields := map[string]bool{}
	for _, it := range info.Additional {
		fields[it.Name] = true
	}
	for _, name := range []string{"phone_number", "access_token", "refresh_token", "device_id"} {
		if !fields[name] {
			t.Errorf("form field %q missing", name)
		}
	}
	for _, name := range []string{"verify_code", "send_code", "verification_id", "captcha_token"} {
		if fields[name] {
			t.Errorf("form field %q should be gone", name)
		}
	}
	if len(info.Login) != 1 || info.Login[0].Name != loginMethodSMS || !slices.Equal(info.Login[0].Fields, []string{"phone_number"}) {
		t.Errorf("login methods: %+v", info.Login)
	}
}

func TestLinkDownloadEndpoints(t *testing.T) {
	const (
		current = "/userres/v1/get_res_download_url"
		legacy  = "/nd.bizuserres.s/v1/get_res_download_url"
	)
	for _, tt := range []struct {
		name        string
		status      int
		currentBody string
		legacyBody  string
		wantURL     string
		wantErrors  []string
	}{
		{
			name:        "prefer signed URL without fallback",
			currentBody: `{"data":{"signedURL":" https://example.com/signed ","downloadUrl":"https://example.com/other"}}`,
			wantURL:     "https://example.com/signed",
		},
		{
			name:        "use downloadUrl before trying legacy",
			currentBody: `{"data":{"signedURL":" ","downloadUrl":" https://example.com/new "}}`,
			wantURL:     "https://example.com/new",
		},
		{
			name:       "HTTP failure",
			status:     http.StatusNotFound,
			legacyBody: `{"data":{"signedURL":"https://example.com/legacy"}}`,
			wantURL:    "https://example.com/legacy",
		},
		{
			name:        "empty URLs",
			currentBody: `{"data":{"signedURL":" ","downloadUrl":" "}}`,
			legacyBody:  `{"data":{"downloadUrl":" https://example.com/legacy "}}`,
			wantURL:     "https://example.com/legacy",
		},
		{
			name:        "discard partially decoded response",
			currentBody: `{"data":{"signedURL":"https://example.com/bad"},"code":"invalid"}`,
			legacyBody:  `{"data":{"downloadUrl":"https://example.com/legacy"}}`,
			wantURL:     "https://example.com/legacy",
		},
		{
			name:        "report both failures",
			currentBody: `{"code":101,"msg":" unavailable "}`,
			legacyBody:  `{"code":102,"msg":" missing "}`,
			wantErrors:  []string{current, "code=101 msg=unavailable", legacy, "code=102 msg=missing"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					FileID string `json:"fileId"`
				}
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test" {
					t.Error("expected authenticated POST")
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.FileID != "file-1" {
					t.Errorf("fileId = %q, err = %v", body.FileID, err)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case current:
					if tt.status != 0 {
						w.WriteHeader(tt.status)
					}
					io.WriteString(w, tt.currentBody)
				case legacy:
					io.WriteString(w, tt.legacyBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			var paths []string
			d := &GuangYaPan{
				Addition:  Addition{AccessToken: "test"},
				apiClient: resty.New().SetBaseURL(server.URL),
			}
			d.apiClient.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
				paths = append(paths, r.URL)
				return nil
			})
			link, err := d.Link(t.Context(), &model.Object{ID: "file-1"}, model.LinkArgs{})

			wantPaths := []string{current}
			if tt.legacyBody != "" {
				wantPaths = append(wantPaths, legacy)
			}
			if !slices.Equal(paths, wantPaths) {
				t.Errorf("paths = %v, want %v", paths, wantPaths)
			}
			if len(tt.wantErrors) > 0 {
				if err == nil || link != nil {
					t.Fatalf("expected error only, got link=%v err=%v", link, err)
				}
				for _, part := range tt.wantErrors {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("error %q missing %q", err, part)
					}
				}
			} else if err != nil || link == nil || link.URL != tt.wantURL {
				t.Fatalf("got link=%v err=%v, want %q", link, err, tt.wantURL)
			}
		})
	}
}

func TestLinkCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := &GuangYaPan{Addition: Addition{AccessToken: "test"}, apiClient: resty.New()}
	d.apiClient.OnBeforeRequest(func(_ *resty.Client, _ *resty.Request) error {
		cancel()
		return ctx.Err()
	})
	_, err := d.Link(ctx, &model.Object{ID: "file-1"}, model.LinkArgs{})
	if err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
