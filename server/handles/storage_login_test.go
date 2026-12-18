package handles

import (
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
	"github.com/alist-org/alist/v3/drivers/micloud"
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

type loginTestTransport func(*http.Request) (*http.Response, error)

func (f loginTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setupLoginTestDB(t *testing.T) {
	t.Helper()
	prevConf, prevClient := conf.Conf, base.HttpClient
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "login.db")), &gorm.Config{})
	require.NoError(t, err)
	db.Init(database)
	t.Cleanup(func() {
		db.Close()
		conf.Conf, base.HttpClient = prevConf, prevClient
	})
}

// loginAPI calls a handler as an admin device and checks that no secret
// reaches the browser.
func loginAPI(t *testing.T, fn gin.HandlerFunc, owner, target string, body any, expected int, secrets ...string) (map[string]any, *http.Response) {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("device_key", owner)
	c.Request = httptest.NewRequest(http.MethodPost, "https://alist.example"+target, strings.NewReader(string(data)))
	c.Request.Header.Set("Content-Type", "application/json")
	fn(c)
	for _, s := range secrets {
		require.NotContains(t, w.Body.String(), s)
	}
	var resp common.Resp[map[string]any]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, expected, resp.Code, resp.Message)
	return resp.Data, w.Result()
}

// signIn runs a flow until it is done and returns its session ID.
func signIn(t *testing.T, owner, driverName string, storageID uint, method string, secrets ...string) string {
	t.Helper()
	req := gin.H{"driver": driverName, "storage_id": storageID, "method": method}
	data, resp := loginAPI(t, StartStorageLogin, owner, "/", req, 200, secrets...)
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	id := data["session_id"].(string)
	req["session_id"] = id
	require.Eventually(t, func() bool {
		data, _ := loginAPI(t, StepStorageLogin, owner, "/", req, 200, secrets...)
		return data["step"].(map[string]any)["state"] == "done"
	}, 3*time.Second, 10*time.Millisecond)
	return id
}

func TestWPSStorageLoginLifecycle(t *testing.T) {
	setupLoginTestDB(t)
	const secret = "wps_sid=test-grant"
	base.HttpClient = &http.Client{Transport: loginTestTransport(func(r *http.Request) (*http.Response, error) {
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
			return nil, fmt.Errorf("unexpected WPS request %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	secrets := []string{secret, "test-code"}
	sid := signIn(t, "local", "WPS", 0, "qr", secrets...)
	save := storageSaveRequest{
		Storage: model.Storage{Driver: "WPS", MountPath: "/wps-login-test", Addition: `{"mode":"Auto","root_folder_path":"/Group/Team"}`},
		LoginID: sid,
	}
	// another admin device cannot use the session
	loginAPI(t, CreateStorage, "other", "/", save, 409, secrets...)
	created, _ := loginAPI(t, CreateStorage, "local", "/", save, 200, secrets...)
	id := uint(created["id"].(float64))
	defer op.DeleteStorageById(t.Context(), id)
	// a used session cannot be saved again
	save.MountPath = "/wps-login-test-2"
	loginAPI(t, CreateStorage, "local", "/", save, 409, secrets...)

	read, _ := loginAPI(t, GetStorage, "local", fmt.Sprintf("/?id=%d", id), nil, 200, secrets...)
	loginAPI(t, ListStorages, "local", "/", gin.H{"page": 1, "per_page": 10}, 200, secrets...)
	read["remark"] = "edited without a new login"
	loginAPI(t, UpdateStorage, "local", "/", read, 200, secrets...)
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
		loginAPI(t, UpdateStorage, "local", "/", read, 200, secrets...)
		saved, err := db.GetStorageById(id)
		require.NoError(t, err)
		var settings map[string]string
		require.NoError(t, json.Unmarshal([]byte(saved.Addition), &settings))
		require.Equal(t, tc.root, settings["root_folder_path"])
		require.Equal(t, "Auto", settings["mode"])
		require.Equal(t, secret, settings["cookie"])
	}

	// signing in again while editing replaces the cookie for this storage only
	sid = signIn(t, "local", "WPS", id, "qr", secrets...)
	read["addition"] = `{}`
	read["login_id"] = sid
	loginAPI(t, UpdateStorage, "local", "/", read, 200, secrets...)
}

func TestMiCloudStorageLoginLifecycle(t *testing.T) {
	setupLoginTestDB(t)
	base.HttpClient = &http.Client{Transport: loginTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		headers := make(http.Header)
		status := http.StatusOK
		switch r.URL.Host + r.URL.Path {
		case "i.mi.com/drive/v2/user/folders/children":
			if r.Header.Get("Cookie") == "" {
				status = http.StatusUnauthorized
				body = `{"R":401,"D":"https://account.xiaomi.com/pass/serviceLogin?sid=i.mi.com&callback=https%3A%2F%2Fi.mi.com%2Fsts&checkSafePhone=true"}`
			} else if token, err := r.Cookie("serviceToken"); err == nil && token.Value == "test-service" {
				body = `{"code":0,"data":{"records":[]}}`
			} else {
				return nil, fmt.Errorf("missing drive session")
			}
		case "account.xiaomi.com/pass/serviceLogin":
			body = `{"code":70016,"sid":"i.mi.com","callback":"ok","_sign":"signature","qs":"query","serviceParam":"{}"}`
		case "account.xiaomi.com/longPolling/loginUrl":
			body = `{"code":0,"loginUrl":"https://c3.account.xiaomi.com/longPolling/login?ticket=opaque","lp":"https://c3.lp.account.xiaomi.com/lp/s?k=opaque"}`
		case "c3.lp.account.xiaomi.com/lp/s":
			body = `{"code":0,"securityStatus":0,"userId":42,"passToken":"test-pass","location":"https://i.mi.com/sts"}`
		case "i.mi.com/sts":
			status = http.StatusFound
			headers.Add("Set-Cookie", "serviceToken=test-service")
		default:
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	secrets := []string{"test-pass", "test-service"}
	sid := signIn(t, "device", "MiCloud", 0, "qr", secrets...)
	save := storageSaveRequest{LoginID: sid, Storage: model.Storage{Driver: "MiCloud", MountPath: "/mi-test",
		Addition: `{"root_folder_id":"78","upload_concurrency":2,"service_token":"forged","device_id":"forged"}`}}
	loginAPI(t, CreateStorage, "other", "/", save, 409, secrets...)
	// a session for a new storage cannot be used on another driver
	wrong := save
	wrong.Driver = "WPS"
	loginAPI(t, CreateStorage, "device", "/", wrong, 409, secrets...)
	created, _ := loginAPI(t, CreateStorage, "device", "/", save, 200, secrets...)
	id := uint(created["id"].(float64))
	defer op.DeleteStorageById(t.Context(), id)
	loginAPI(t, CreateStorage, "device", "/", save, 409, secrets...)

	read, _ := loginAPI(t, GetStorage, "device", fmt.Sprintf("/?id=%d", id), nil, 200, secrets...)
	require.JSONEq(t, `{"user_id":"42","root_folder_id":"78","upload_concurrency":2}`, read["addition"].(string))
	loginAPI(t, ListStorages, "device", "/", gin.H{"page": 1, "per_page": 10}, 200, secrets...)
	read["addition"] = `{"user_id":"99"}`
	loginAPI(t, UpdateStorage, "device", "/", read, 400, secrets...)
	read["addition"] = `{"pass_token":"","service_token":"forged"}`
	loginAPI(t, UpdateStorage, "device", "/", read, 200, secrets...)
	row, err := db.GetStorageById(id)
	require.NoError(t, err)
	var stored micloud.Addition
	require.NoError(t, json.Unmarshal([]byte(row.Addition), &stored))
	require.NotContains(t, row.Addition, "forged")
	require.Equal(t, "78", stored.RootFolderID)
	require.Equal(t, 2, stored.UploadConcurrency)
	require.Equal(t, "test-pass", stored.PassToken)
	require.Equal(t, "test-service", stored.ServiceToken)
}

func TestStorageLoginRequests(t *testing.T) {
	// no admin device
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"driver":"WPS","method":"qr"}`))
	StartStorageLogin(c)
	require.Contains(t, w.Body.String(), `"code":401`)

	loginAPI(t, StartStorageLogin, "d", "/", gin.H{"driver": "Local", "method": "qr"}, 400)
	loginAPI(t, StartStorageLogin, "d", "/", gin.H{"driver": "WPS", "method": "nope"}, 400)
	loginAPI(t, StartStorageLogin, "d", "/", gin.H{"driver": "NoSuchDriver", "method": "qr"}, 400)
	loginAPI(t, StepStorageLogin, "d", "/", gin.H{"driver": "WPS", "session_id": "missing"}, 409)
	loginAPI(t, CancelStorageLogin, "d", "/", gin.H{"driver": "WPS", "session_id": "missing"}, 200)
	// a save with an unknown login_id is refused before anything is stored
	loginAPI(t, CreateStorage, "d", "/", storageSaveRequest{LoginID: "missing",
		Storage: model.Storage{Driver: "WPS", MountPath: "/x", Addition: `{"cookie":"c"}`}}, 409)
}
