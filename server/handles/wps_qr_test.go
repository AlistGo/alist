package handles

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func wpsTestRequest(owner, body string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("device_key", owner)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, w
}

func TestWPSQRSession(t *testing.T) {
	const owner, id = "device-1", "test-session"
	const input = `{"session_id":"test-session"}`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &wpsQRSession{owner: owner, status: "waiting", cancel: cancel, expires: time.Now().Add(time.Minute)}
	wpsQR.Lock()
	wpsQR.sessions[id] = s
	wpsQR.Unlock()
	t.Cleanup(func() { removeWPSQR(id, owner) })

	poll := func(device, state string) {
		t.Helper()
		c, w := wpsTestRequest(device, input)
		PollWPSQRLogin(c)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var resp common.Resp[struct {
			Status string `json:"status"`
		}]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, 200, resp.Code)
		require.Equal(t, state, resp.Data.Status)
		require.NotContains(t, w.Body.String(), "wps_sid")
		require.NotContains(t, w.Body.String(), id)
	}
	poll(owner, "waiting")
	poll("other", "expired")
	require.Empty(t, reserveWPSCookie(id, owner))
	c, _ := wpsTestRequest("other", input)
	CancelWPSQRLogin(c)
	require.NoError(t, ctx.Err())
	s.status = "scanned"
	poll(owner, "scanned")
	s.status, s.cookie = "authorized", "wps_sid=private"
	poll(owner, "authorized")
	require.Empty(t, reserveWPSCookie(id, "other"))

	req := storageSaveRequest{Storage: model.Storage{Driver: "Quark", Addition: "{}"}, WPSQRSessionID: id}
	c, _ = wpsTestRequest(owner, input)
	require.False(t, applyWPSLogin(c, &req, false))
	req.Driver = "WPS"
	req.Addition = `{"mode":"Auto","cookie":"stale","root_folder_path":"/Group"}`
	c, _ = wpsTestRequest(owner, input)
	require.True(t, applyWPSLogin(c, &req, false))
	require.Contains(t, req.Addition, s.cookie)
	require.NotContains(t, req.Addition, "stale")
	require.Empty(t, reserveWPSCookie(id, owner))
	finishWPSLogin(id, false)
	require.Equal(t, s.cookie, reserveWPSCookie(id, owner))
	finishWPSLogin(id, true)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, reserveWPSCookie(id, owner))
	poll(owner, "expired")
	hideWPSCookie(&req.Storage)
	require.NotContains(t, req.Addition, "private")
	require.Contains(t, req.Addition, "/Group")
}

func TestWPSQRRejectMissingAndExpired(t *testing.T) {
	c, w := wpsTestRequest("", "{}")
	StartWPSQRLogin(c)
	require.Contains(t, w.Body.String(), `"code":401`)
	c, w = wpsTestRequest("device", `{"custom_ua":"\r\n"}`)
	StartWPSQRLogin(c)
	require.Contains(t, w.Body.String(), `"code":400`)
	c, w = wpsTestRequest("device", `{}`)
	PollWPSQRLogin(c)
	require.Contains(t, w.Body.String(), `"code":400`)
	c, w = wpsTestRequest("device", `{}`)
	req := storageSaveRequest{Storage: model.Storage{Driver: "WPS", Addition: `{"cookie":"wps_sid=manual"}`}}
	require.True(t, applyWPSLogin(c, &req, false))
	require.Contains(t, req.Addition, "wps_sid=manual")
	req.WPSQRSessionID = "expired"
	require.False(t, applyWPSLogin(c, &req, true))
	require.Contains(t, w.Body.String(), `"code":409`)
	require.NotContains(t, w.Body.String(), "manual")
}

// Run the real storage handlers and driver against a disposable DB. The only
// simulated part is the upstream WPS service, including mobile confirmation.
func TestWPSQRStorageLifecycle(t *testing.T) {
	oldConf, oldClient := conf.Conf, base.HttpClient
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wps.db")), &gorm.Config{})
	require.NoError(t, err)
	db.Init(database)
	t.Cleanup(func() {
		db.Close()
		conf.Conf, base.HttpClient = oldConf, oldClient
	})
	const secret = "wps_sid=test-grant"
	base.HttpClient = &http.Client{Transport: handleQRTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		header := make(http.Header)
		switch r.URL.Host + r.URL.Path {
		case "qr.wps.cn/api/v3/login_qrcode":
			body = `{"loginid":"example","result":"ok"}`
		case "qr.wps.cn/api/v3/login_qrcode/login":
			if r.URL.Query().Get("state") == "scan" {
				body = `{"state":"scan"}`
			} else {
				body = `{"state":"logined","authcode":"test-code"}`
			}
		case "account.wps.cn/api/session/exchange/login":
			header.Add("Set-Cookie", secret+"; HttpOnly; Secure; Path=/")
			body = `{"result":"ok"}`
		case "account.kdocs.cn/api/v3/islogin":
			if r.Header.Get("Cookie") != secret {
				return nil, fmt.Errorf("unexpected credential")
			}
			body = `{"userid":123,"is_company_account":false}`
		default:
			return nil, fmt.Errorf("unexpected WPS request")
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	call := func(h gin.HandlerFunc, path string, request any) map[string]any {
		t.Helper()
		body, err := json.Marshal(request)
		require.NoError(t, err)
		c, w := wpsTestRequest("local", string(body))
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		c.Request.Header.Set("Content-Type", "application/json")
		h(c)
		require.NotContains(t, w.Body.String(), secret)
		require.NotContains(t, w.Body.String(), "test-code")
		var resp common.Resp[map[string]any]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, 200, resp.Code, resp.Message)
		return resp.Data
	}
	sid := call(StartWPSQRLogin, "/", map[string]string{})["session_id"].(string)
	t.Cleanup(func() { removeWPSQR(sid, "local") })
	require.Eventually(t, func() bool {
		return call(PollWPSQRLogin, "/", map[string]string{"session_id": sid})["status"] == "authorized"
	}, 2*time.Second, 10*time.Millisecond)
	created := call(CreateStorage, "/", storageSaveRequest{
		Storage:        model.Storage{Driver: "WPS", MountPath: "/wps-qr-test", Addition: `{"mode":"Auto","root_folder_path":"/Group/Team"}`},
		WPSQRSessionID: sid,
	})
	id := uint(created["id"].(float64))
	defer op.DeleteStorageById(t.Context(), id)
	require.Empty(t, reserveWPSCookie(sid, "local"))
	read := call(GetStorage, fmt.Sprintf("/?id=%d", id), nil)
	call(ListStorages, "/", map[string]int{"page": 1, "per_page": 10})
	read["remark"] = "edited without a new login"
	call(UpdateStorage, "/", read)
	saved, err := db.GetStorageById(id)
	require.NoError(t, err)
	require.Equal(t, read["remark"], saved.Remark)
	require.Equal(t, op.WORK, saved.Status)
	require.Contains(t, saved.Addition, secret)

	for _, tc := range []struct{ patch, root string }{
		{`{"cookie":""}`, "/Group/Team"},
		{`{"root_folder_path":""}`, "/Group/Team"},
		{`{"root_folder_path":"/"}`, "/"},
	} {
		read["addition"] = tc.patch
		call(UpdateStorage, "/", read)
		saved, err := db.GetStorageById(id)
		require.NoError(t, err)
		var settings map[string]string
		require.NoError(t, json.Unmarshal([]byte(saved.Addition), &settings))
		require.Equal(t, tc.root, settings["root_folder_path"])
		require.Equal(t, "Auto", settings["mode"])
		require.Equal(t, secret, settings["cookie"])
	}
}
