package _189pc

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
)

type mockTransport func(*http.Request) (int, string)

func (mock mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := mock(req)
	headers := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusFound {
		headers.Set("Location", body)
	}
	if req.URL.Path == "/login" {
		headers.Set("Set-Cookie", "login=test; Path=/")
	}
	return &http.Response{Request: req, StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func testDriver(mock mockTransport) *Cloud189PC {
	return &Cloud189PC{
		Addition: Addition{FamilyID: "1"},
		client:   resty.New().SetTransport(mock),
	}
}

// useMock routes the clients of sign-in flows to mock.
func useMock(t *testing.T, mock mockTransport) {
	previous := newClient
	newClient = func() *resty.Client { return resty.New().SetTransport(mock) }
	t.Cleanup(func() { newClient = previous })
}

const sessionJSON = `{"res_code":0,"sessionKey":"new","sessionSecret":"0123456789abcdef","familySessionKey":"family","familySessionSecret":"abcdef0123456789","accessToken":"access","refreshToken":"refresh"}`

// withResult returns a driver with the sign-in result merged into its
// Addition, as saving the storage does.
func withResult(t *testing.T, mock mockTransport, base Addition, result map[string]any) *Cloud189PC {
	t.Helper()
	saved := map[string]any{}
	raw, err := json.Marshal(base)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &saved))
	for k, v := range result {
		saved[k] = v
	}
	raw, err = json.Marshal(saved)
	require.NoError(t, err)
	d := testDriver(mock)
	require.NoError(t, json.Unmarshal(raw, &d.Addition))
	return d
}

func TestQRCodeLoginAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls, keep := 0, 0
		mock := mockTransport(func(r *http.Request) (int, string) {
			if strings.Contains(r.URL.Path, "/logbox/") {
				require.Equal(t, "lt1", r.Header.Get("lt"))
				require.Equal(t, "req1", r.Header.Get("REQID"))
				require.NotEmpty(t, r.Header.Get("user-finger"))
				require.Contains(t, r.Referer(), "/login?")
				require.Contains(t, r.Header.Get("Cookie"), "login=test")
			}
			switch r.URL.Path {
			case "/api/portal/unifyLoginForPC.action":
				require.Equal(t, "9317140619", r.FormValue("appId"))
				require.Equal(t, "10020", r.FormValue("clientType"))
				return 302, AUTH_URL + "/login?lt=lt1&reqId=req1"
			case "/login":
				return 200, ""
			case "/api/logbox/oauth2/appConf.do":
				require.Equal(t, APP_ID, r.FormValue("appKey"))
				return 200, `{"result":"0","data":{"paramId":"p"}}`
			case "/api/logbox/oauth2/getUUID.do":
				require.Equal(t, APP_ID, r.FormValue("appId"))
				return 200, `{"uuid":"https://open.e.189.cn/scan","encryuuid":"encrypted"}`
			case "/api/logbox/oauth2/qrcodeLoginState.do":
				require.Equal(t, "1", r.FormValue("clientType"))
				require.Equal(t, "p", r.FormValue("paramId"))
				require.Equal(t, "encrypted", r.FormValue("encryuuid"))
				require.Equal(t, "https://open.e.189.cn/scan", r.FormValue("uuid"))
				polls++
				switch polls {
				case 1:
					return 200, `{"status":-106}`
				case 2:
					return 200, `{"status":-11002}`
				}
				return 200, `{"status":0,"redirectUrl":"https://cloud.189.cn/ok?a=b&c=d"}`
			case "/getSessionForPC.action":
				if r.Method == http.MethodPost {
					require.Equal(t, "https://cloud.189.cn/ok?a=b&c=d", r.FormValue("redirectURL"))
					return 200, sessionJSON
				}
				require.Equal(t, "access", r.FormValue("accessToken"))
				return 200, `{"sessionKey":"restored","sessionSecret":"0123456789abcdef"}`
			case "/keepUserSession.action":
				keep++
				if r.Header.Get("SessionKey") != "restored" {
					t.Error("keepalive used stale session")
				}
				return 200, "{}"
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
				return 500, ""
			}
		})
		useMock(t, mock)
		ctx := t.Context()

		// without credentials Init asks to sign in on the storage page
		d := testDriver(mock)
		err := d.Init(ctx)
		require.ErrorIs(t, err, errNotSignedIn)
		require.NotContains(t, err.Error(), "<")
		require.Nil(t, d.stopKeepAlive)

		methods := d.LoginMethods()
		require.Equal(t, loginMethodQR, methods[0].Name)
		require.Empty(t, methods[0].Fields)
		// saved tokens in the form are not reused by a new sign-in
		flow, err := d.StartLogin(ctx, loginMethodQR, json.RawMessage(`{"access_token":"stale","family_id":"1"}`))
		require.NoError(t, err)
		defer flow.Close()
		step, err := flow.Step(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, driver.LoginStatePending, step.State)
		require.Equal(t, "scan_qr", step.Prompt)
		require.Equal(t, "Tianyi Cloud", step.Params["app"])
		require.Equal(t, "https://open.e.189.cn/scan", step.QRCode)
		require.Zero(t, polls)

		// polls return at once with the state seen by the background poller
		time.Sleep(qrPollInterval)
		synctest.Wait()
		require.Equal(t, 1, polls)
		step, err = flow.Step(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, "scan_qr", step.Prompt)
		time.Sleep(qrPollInterval)
		synctest.Wait()
		step, err = flow.Step(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, driver.LoginStatePending, step.State)
		require.Equal(t, "scanned", step.Prompt)
		time.Sleep(qrPollInterval)
		synctest.Wait()
		step, err = flow.Step(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, driver.LoginStateDone, step.State)
		require.Equal(t, 3, polls)
		require.Equal(t, "access", step.Result["access_token"])
		require.Equal(t, "refresh", step.Result["refresh_token"])
		require.NotEmpty(t, step.Result["user_finger"])
		flow.Close()
		time.Sleep(time.Minute)
		require.Equal(t, 3, polls)

		// saving merges the result; a restart restores the session from it
		restarted := withResult(t, mock, d.Addition, step.Result)
		encoded, err := json.Marshal(restarted.GetAddition())
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "encrypted")
		require.NotContains(t, string(encoded), "login_type")
		require.NotContains(t, string(encoded), "validate_code")
		require.NoError(t, restarted.Init(ctx))
		require.Equal(t, "refresh", restarted.RefreshToken)
		require.Equal(t, "restored", restarted.getTokenInfo().SessionKey)
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.Equal(t, 1, keep)
		require.NoError(t, restarted.Drop(ctx))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.Equal(t, 1, keep)
	})
}

func qrMock(state func() (int, string)) mockTransport {
	return func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			return 200, `lt = "l"; reqId = "r"; paramId = "p";`
		case "/api/logbox/oauth2/getUUID.do":
			return 200, `{"uuid":"scan","encryuuid":"encrypted"}`
		case "/api/logbox/oauth2/qrcodeLoginState.do":
			return state()
		}
		return 500, ""
	}
}

func TestQRExpiryAndPollFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls := 0
		status, body := 200, `{"status":-11002}`
		useMock(t, qrMock(func() (int, string) { polls++; return status, body }))
		d := &Cloud189PC{}
		flow, err := d.StartLogin(t.Context(), loginMethodQR, json.RawMessage(`{}`))
		require.NoError(t, err)
		defer flow.Close()
		time.Sleep(qrPollInterval)
		synctest.Wait()
		step, err := flow.Step(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, "scanned", step.Prompt)

		// an expired QR code ends the flow
		body = `{"status":-11001}`
		time.Sleep(qrPollInterval)
		synctest.Wait()
		step, err = flow.Step(t.Context(), nil)
		require.ErrorContains(t, err, "QR code expired")
		require.Empty(t, step.State)
		flow.Close()

		// a short network problem is ridden out, a lasting one ends the flow
		polls, status, body = 0, 503, "{}"
		flow, err = d.StartLogin(t.Context(), loginMethodQR, nil)
		require.NoError(t, err)
		defer flow.Close()
		time.Sleep(2 * qrPollInterval)
		synctest.Wait()
		step, err = flow.Step(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, "scan_qr", step.Prompt)
		time.Sleep(qrPollInterval)
		synctest.Wait()
		step, err = flow.Step(t.Context(), nil)
		require.ErrorContains(t, err, "503")
		require.Empty(t, step.State)
		require.Equal(t, qrPollFailures, polls)
	})
}

func TestQRCloseStopsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls := 0
		var block atomic.Bool
		mock := qrMock(func() (int, string) { polls++; return 200, `{"status":-106}` })
		useMock(t, func(r *http.Request) (int, string) {
			if block.Load() && strings.HasSuffix(r.URL.Path, "qrcodeLoginState.do") {
				polls++
				<-r.Context().Done()
				return 500, ""
			}
			return mock(r)
		})
		flow, err := (&Cloud189PC{}).StartLogin(t.Context(), loginMethodQR, nil)
		require.NoError(t, err)
		time.Sleep(qrPollInterval)
		synctest.Wait()
		require.Equal(t, 1, polls)
		// Close while a poll is in flight cancels it and waits for the poller
		block.Store(true)
		time.Sleep(qrPollInterval)
		synctest.Wait()
		require.Equal(t, 2, polls)
		flow.Close()
		flow.Close()
		time.Sleep(time.Minute)
		require.Equal(t, 2, polls)
	})
}

// passwordMock serves a password sign-in. With captcha set, 189 Cloud asks for
// a captcha and accepts the code "good".
func passwordMock(t *testing.T, captcha bool) (mockTransport, *int, *[]string) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	pub := base64.StdEncoding.EncodeToString(der)
	images := 0
	var codes []string
	return func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			return 200, `lt = "l"; reqId = "r"; paramId = "p"; 'captchaToken' value='ct'`
		case "/api/logbox/config/encryptConf.do":
			return 200, `{"result":0,"data":{"pre":"{RSA}","pubKey":"` + pub + `"}}`
		case "/api/logbox/oauth2/needcaptcha.do":
			if captcha {
				return 200, "1"
			}
			return 200, "0"
		case "/api/logbox/oauth2/picCaptcha.do":
			require.Equal(t, "ct", r.FormValue("token"))
			images++
			return 200, fmt.Sprintf("captcha image number %d", images)
		case "/api/logbox/oauth2/loginSubmit.do":
			require.True(t, strings.HasPrefix(r.FormValue("userName"), "{RSA}"))
			code := r.FormValue("validateCode")
			codes = append(codes, code)
			if (captcha && code == "good") || (!captcha && code == "") {
				return 200, `{"toUrl":"https://cloud.189.cn/ok"}`
			}
			return 200, `{"result":-1,"msg":"wrong code or password"}`
		case "/getSessionForPC.action":
			return 200, sessionJSON
		}
		t.Errorf("unexpected request %s", r.URL.Path)
		return 500, ""
	}, &images, &codes
}

func TestPasswordLoginInInit(t *testing.T) {
	mock, _, codes := passwordMock(t, false)
	d := testDriver(mock)
	d.Username, d.Password = "user", "pass"
	require.NoError(t, d.initAuth(t.Context()))
	require.Equal(t, "access", d.AccessToken)
	require.Equal(t, []string{""}, *codes)

	// a captcha without OCR asks to sign in on the storage page, no image
	mock, images, codes := passwordMock(t, true)
	d = testDriver(mock)
	d.Username, d.Password, d.NoUseOcr = "user", "pass", true
	err := d.initAuth(t.Context())
	require.ErrorIs(t, err, errCaptchaRequired)
	require.NotContains(t, err.Error(), "<")
	require.Equal(t, 1, *images)
	require.Empty(t, *codes)
	require.Empty(t, d.Status)
}

func TestPasswordLoginWithCaptcha(t *testing.T) {
	ctx := t.Context()
	mock, images, codes := passwordMock(t, true)
	useMock(t, mock)
	d := &Cloud189PC{}
	require.Equal(t, []string{"username", "password"}, d.LoginMethods()[1].Fields)
	_, err := d.StartLogin(ctx, loginMethodPassword, json.RawMessage(`{"username":" "}`))
	require.ErrorContains(t, err, "username and password")

	flow, err := d.StartLogin(ctx, loginMethodPassword, json.RawMessage(`{"username":"user","password":"pass","no_use_ocr":true}`))
	require.NoError(t, err)
	defer flow.Close()
	step, err := flow.Step(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, driver.LoginStateInput, step.State)
	require.Equal(t, "enter_captcha", step.Prompt)
	require.Equal(t, "captcha image number 1", string(step.QRImage))
	require.Equal(t, "captcha", step.Inputs[0].Name)
	// polls keep the step without new requests
	step, err = flow.Step(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "enter_captcha", step.Prompt)
	require.Equal(t, 1, *images)

	step, err = flow.Step(ctx, map[string]string{"captcha": " "})
	require.ErrorContains(t, err, "enter the characters")
	require.Equal(t, "enter_captcha", step.Prompt)
	require.Empty(t, *codes)

	// a wrong code shows the error and a new captcha
	step, err = flow.Step(ctx, map[string]string{"captcha": "bad"})
	require.ErrorContains(t, err, "wrong code")
	require.Equal(t, driver.LoginStateInput, step.State)
	require.Equal(t, "captcha image number 2", string(step.QRImage))

	step, err = flow.Step(ctx, map[string]string{"captcha": " good "})
	require.NoError(t, err)
	require.Equal(t, driver.LoginStateDone, step.State)
	require.Equal(t, []string{"bad", "good"}, *codes)
	require.Equal(t, map[string]any{"access_token": "access", "refresh_token": "refresh", "user_finger": step.Result["user_finger"]}, step.Result)
	require.NotEmpty(t, step.Result["user_finger"])

	// a wrong password without a captcha ends the flow
	mock, _, _ = passwordMock(t, false)
	useMock(t, func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "loginSubmit.do") {
			return 200, `{"msg":"wrong password"}`
		}
		return mock(r)
	})
	flow, err = d.StartLogin(ctx, loginMethodPassword, json.RawMessage(`{"username":"user","password":"nope"}`))
	require.NoError(t, err)
	defer flow.Close()
	step, err = flow.Step(ctx, nil)
	require.ErrorContains(t, err, "wrong password")
	require.Empty(t, step.State)
}

func TestCredentialChangeDropsOldTokens(t *testing.T) {
	var accessTokens []string
	mock, _, codes := passwordMock(t, false)
	d := testDriver(func(r *http.Request) (int, string) {
		if r.URL.Path == "/getSessionForPC.action" && r.Method == http.MethodGet {
			accessTokens = append(accessTokens, r.FormValue("accessToken"))
			return 200, `{"sessionKey":"restored","sessionSecret":"0123456789abcdef"}`
		}
		return mock(r)
	})
	d.Username, d.Password, d.AccessToken = "user", "pass", "old"
	require.NoError(t, d.initAuth(t.Context()))
	require.Equal(t, []string{"old"}, accessTokens)

	// a new account with the old tokens: sign in with the new password
	d.Username = "other"
	require.NoError(t, d.initAuth(t.Context()))
	require.Equal(t, []string{"old"}, accessTokens)
	require.Equal(t, []string{""}, *codes)
	require.Equal(t, "access", d.AccessToken)

	// a new account with tokens from a sign-in on the storage page: keep them
	d.Username, d.AccessToken, d.RefreshToken = "third", "signed-in", "r"
	require.NoError(t, d.initAuth(t.Context()))
	require.Equal(t, []string{"old", "signed-in"}, accessTokens)
	require.Len(t, *codes, 1)
}

func TestConcurrentRefresh(t *testing.T) {
	var rotations atomic.Int32
	d := testDriver(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/files":
			if r.Header.Get("SessionKey") == "old" {
				return 401, `{"code":"InvalidSessionKey"}`
			}
			return 200, "{}"
		case "/getSessionForPC.action":
			switch r.FormValue("accessToken") {
			case "oldAccess":
				return 400, `{"res_code":"UserInvalidOpenToken"}`
			case "newAccess":
				return 200, `{"sessionKey":"fresh","sessionSecret":"0123456789abcdef"}`
			}
		case "/api/oauth2/refreshToken.do":
			if r.FormValue("refreshToken") != "oldRefresh" || r.FormValue("grantType") != "refresh_token" {
				t.Error("wrong refresh parameters")
			}
			rotations.Add(1)
			return 200, `{"result":0,"accessToken":"newAccess","refreshToken":"newRefresh"}`
		}
		t.Errorf("unexpected request %s", r.URL.Path)
		return 500, ""
	})
	d.AccessToken, d.RefreshToken = "oldAccess", "oldRefresh"
	d.tokenInfo.Store(&AppSessionResp{UserSessionResp: UserSessionResp{SessionKey: "old"}})
	ref := &Cloud189PC{ref: d}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := ref.get(API_URL+"/files", nil, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, rotations.Load())
	require.Equal(t, "fresh", ref.getTokenInfo().SessionKey)
	require.Equal(t, "newRefresh", d.RefreshToken)
}

func TestRefreshFailures(t *testing.T) {
	status, body := 503, "{}"
	d := testDriver(func(r *http.Request) (int, string) { return status, body })
	d.RefreshToken = "keep"
	require.ErrorContains(t, d.initAuth(t.Context()), "503")
	require.Equal(t, "keep", d.RefreshToken)
	status, body = 200, `{"result":-1,"msg":"expired"}`
	require.ErrorIs(t, d.initAuth(t.Context()), errLoginExpired)
	require.Empty(t, d.RefreshToken)
	require.Empty(t, d.AccessToken)
	require.Equal(t, errLoginExpired.Error(), d.Status)
	require.Contains(t, d.Status, "sign in again on the storage page")
	// reloading the storage does not use the rejected tokens or start a sign-in
	d.client.SetTransport(mockTransport(func(r *http.Request) (int, string) {
		t.Fatalf("unexpected request %s", r.URL.Path)
		return 500, ""
	}))
	require.ErrorIs(t, d.initAuth(t.Context()), errNotSignedIn)
}

func TestKeepAliveRecoversAndRetryIsBounded(t *testing.T) {
	sessions, requests := 0, 0
	d := testDriver(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/keepUserSession.action":
			return 200, `{"message":"session expired"}`
		case "/getSessionForPC.action":
			sessions++
			return 200, sessionJSON
		case "/files":
			requests++
			return 401, `{"code":"InvalidSessionKey"}`
		}
		t.Fatalf("unexpected request %s", r.URL.Path)
		return 500, ""
	})
	d.AccessToken = "access"
	d.tokenInfo.Store(&AppSessionResp{UserSessionResp: UserSessionResp{SessionKey: "old"}})
	require.NoError(t, d.keepAlive(t.Context()))
	require.Equal(t, "new", d.getTokenInfo().SessionKey)
	require.Equal(t, 1, sessions)
	_, err := d.get(API_URL+"/files", nil, nil)
	require.ErrorContains(t, err, "still invalid")
	require.Equal(t, 2, sessions)
	require.Equal(t, 2, requests)
}

func TestLoginStartErrors(t *testing.T) {
	useMock(t, func(r *http.Request) (int, string) {
		t.Errorf("unexpected request %s", r.URL.Path)
		return 500, ""
	})
	_, err := (&Cloud189PC{}).StartLogin(t.Context(), "sms", nil)
	require.ErrorContains(t, err, "unknown sign-in method")
	_, err = (&Cloud189PC{}).StartLogin(t.Context(), loginMethodQR, json.RawMessage(`[`))
	require.ErrorContains(t, err, "invalid storage settings")
}
