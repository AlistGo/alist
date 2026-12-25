package _189pc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
		Addition: Addition{LoginType: "qrcode", FamilyID: "1"},
		client:   resty.New().SetTransport(mock),
	}
}

const sessionJSON = `{"res_code":0,"sessionKey":"new","sessionSecret":"0123456789abcdef","familySessionKey":"family","familySessionSecret":"abcdef0123456789","accessToken":"access","refreshToken":"refresh"}`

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
		d := testDriver(mock)
		ctx := t.Context()
		require.ErrorContains(t, d.Init(ctx), "data:image/png;base64,iVBOR")
		require.Zero(t, polls)
		require.Nil(t, d.stopKeepAlive)
		require.NoError(t, d.Drop(ctx))
		require.NoError(t, d.Init(ctx))
		require.Equal(t, 3, polls)
		require.Nil(t, d.qrParam)
		require.Equal(t, "family", d.getTokenInfo().FamilySessionKey)
		require.NoError(t, d.Drop(ctx))

		encoded, err := json.Marshal(d.GetAddition())
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "encrypted")
		restarted := testDriver(mock)
		require.NoError(t, json.Unmarshal(encoded, restarted.GetAddition()))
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

func TestQRTimeoutAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := `{"status":-11002}`
		d := testDriver(func(r *http.Request) (int, string) { return 200, state })
		d.qrParam = &qrLoginParam{UUID: "scan"}
		start := time.Now()
		require.ErrorContains(t, d.initAuth(t.Context()), "Scanned")
		require.Equal(t, 20*time.Second, time.Since(start))
		require.Equal(t, "scan", d.qrParam.UUID)
		state = `{"status":-11001}`
		require.ErrorContains(t, d.initAuth(t.Context()), "QR code expired")
		require.Nil(t, d.qrParam)
	})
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
	require.ErrorContains(t, d.initAuth(t.Context()), "sign-in expired")
	require.Empty(t, d.RefreshToken)
	require.Empty(t, d.AccessToken)
	require.Equal(t, errLoginExpired.Error(), d.Status)
	// 保存相同存储可以直接重新扫码，不能再使用已失效的令牌。
	d.client.SetTransport(mockTransport(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			return 200, `lt = "l"; reqId = "r"; paramId = "p";`
		case "/api/logbox/oauth2/getUUID.do":
			return 200, `{"uuid":"scan","encryuuid":"encrypted"}`
		}
		t.Fatalf("unexpected request %s", r.URL.Path)
		return 500, ""
	}))
	require.ErrorContains(t, d.initAuth(t.Context()), "data:image/png;base64")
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

func TestQRCodeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := testDriver(func(r *http.Request) (int, string) {
		cancel()
		return 200, `{"status":-106}`
	})
	d.qrParam = &qrLoginParam{UUID: "scan"}
	require.ErrorIs(t, d.initAuth(ctx), context.Canceled)
	require.NotNil(t, d.qrParam)
}

func TestLegacyPasswordLogin(t *testing.T) {
	d := testDriver(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/logbox/oauth2/loginSubmit.do":
			require.Equal(t, "code", r.FormValue("validateCode"))
			require.Equal(t, "account", r.FormValue("userName"))
			return 200, `{"toUrl":"https://cloud.189.cn/ok"}`
		case "/getSessionForPC.action":
			return 200, sessionJSON
		case "/api/portal/unifyLoginForPC.action":
			return 200, `lt = "l"; reqId = "r"; paramId = "p";`
		}
		t.Fatalf("unexpected request %s", r.URL.Path)
		return 500, ""
	})
	p, err := d.initBaseParams(t.Context())
	require.NoError(t, err)
	require.Equal(t, "p", p.ParamId)
	d.LoginType, d.Username, d.Password, d.VCode = "", "user", "pass", "code"
	d.loginParam = &LoginParam{baseLoginParam: p, RsaUsername: "account"}
	require.NoError(t, d.initAuth(context.Background()))
	require.Equal(t, "password", d.LoginType)
	require.Empty(t, d.VCode)
	require.Equal(t, "access", d.AccessToken)
}
