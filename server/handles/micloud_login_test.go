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

type cloudTestTransport func(*http.Request) (*http.Response, error)

func (f cloudTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cloudTestAPI(t *testing.T, fn gin.HandlerFunc, owner, target string, body any, expected int) (map[string]any, *http.Response) {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("device_key", owner)
	c.Request = httptest.NewRequest(http.MethodPost, "https://alist.example"+target, strings.NewReader(string(data)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Origin", "https://alist.example")
	fn(c)
	for _, private := range []string{"test-pass", "test-device", "test-service", "012345", "13800000000"} {
		require.NotContains(t, w.Body.String(), private)
	}
	var resp common.Resp[map[string]any]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, expected, resp.Code, resp.Message)
	return resp.Data, w.Result()
}

func TestCloudSMSAndSessionBinding(t *testing.T) {
	prev := base.HttpClient
	t.Cleanup(func() {
		base.HttpClient = prev
		cloudLogins.Lock()
		clear(cloudLogins.smsUntil)
		cloudLogins.Unlock()
	})
	sends := 0
	base.HttpClient = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		headers := make(http.Header)
		status := 200
		switch r.URL.Path {
		case "/drive/v2/user/folders/children":
			status = http.StatusUnauthorized
			body = `{"R":401,"D":"https://account.xiaomi.com/pass/serviceLogin?sid=i.mi.com&callback=https%3A%2F%2Fi.mi.com%2Fsts&checkSafePhone=true"}`
		case "/pass/serviceLogin":
			body = `{"code":70016,"sid":"i.mi.com","callback":"ok","_sign":"signature","qs":"query","serviceParam":"{}"}`
		case "/pass/sendServiceLoginTicket":
			sends++
			body = `{"code":0,"data":{"vCodeLen":6,"wt":55}}`
		case "/pass/phoneInfo":
			require.Equal(t, "012345", r.PostFormValue("ticket"))
			body = `{"code":0,"data":{"status":2}}`
		case "/pass/serviceLoginTicketAuth":
			body = `{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts"}`
			headers.Add("Set-Cookie", "passToken=test-pass")
			headers.Add("Set-Cookie", "userId=42")
		case "/sts":
			status = 302
			headers.Add("Set-Cookie", "serviceToken=test-service")
		default:
			return nil, fmt.Errorf("unexpected %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	start := cloudLoginRequest{Driver: "MiCloud", Method: "sms", Phone: "13800000000"}
	cloudTestAPI(t, StartCloudLogin, "", "/", start, 401)
	result, _ := cloudTestAPI(t, StartCloudLogin, "device", "/", start, 200)
	require.Equal(t, 60., result["cooldown"])
	cloudTestAPI(t, StartCloudLogin, "device", "/", start, 429)
	require.Equal(t, 1, sends)
	id := result["session_id"].(string)
	verify := cloudLoginRequest{SessionID: id, Code: "012345"}
	cloudTestAPI(t, VerifyCloudSMS, "other", "/", verify, 409)
	cloudTestAPI(t, VerifyCloudSMS, "device", "/", verify, 200)
	cloudTestAPI(t, VerifyCloudSMS, "device", "/", verify, 409)
	cloudTestAPI(t, CancelCloudLogin, "other", "/", verify, 200)
	result, _ = cloudTestAPI(t, PollCloudLogin, "device", "/", verify, 200)
	require.Equal(t, "authorized", result["status"])
	form := storageSaveRequest{CloudLoginID: id, Storage: model.Storage{Driver: "Local", MountPath: "/sms-test", Addition: `{"upload_concurrency":2,"root_folder_id":"77"}`}}
	cloudTestAPI(t, CreateStorage, "device", "/", form, 400)
	form.Driver = "MiCloud"
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("device_key", "device")
	require.True(t, form.applyLogin(c, false))
	require.Contains(t, form.Addition, "test-pass")
	require.Contains(t, form.Addition, "test-service")
	hideCloudCredentials(&form.Storage)
	require.JSONEq(t, `{"user_id":"42","upload_concurrency":2,"root_folder_id":"77"}`, form.Addition)
	cloudTestAPI(t, CreateStorage, "device", "/", form, 409)
	finishCloudLogin(id, false)
	require.True(t, form.applyLogin(c, false))
	finishCloudLogin(id, true)
	cloudTestAPI(t, CreateStorage, "device", "/", form, 409)
}

func TestCloudExpiryAndCancel(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		s, ctx := newCloudSession("owner", cloudLoginRequest{Driver: "MiCloud"})
		if cancel {
			cloudTestAPI(t, CancelCloudLogin, "owner", "/", gin.H{"session_id": s.id}, 200)
		} else {
			cloudLogins.Lock()
			s.expires = time.Now().Add(-time.Second)
			cloudLogins.Unlock()
		}
		s.complete(micloud.Credentials{PassToken: "test-pass"}, nil)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		data, _ := cloudTestAPI(t, PollCloudLogin, "owner", "/", gin.H{"session_id": s.id}, 200)
		require.Equal(t, "expired", data["status"])
	}
}

// Only the upstream HTTP transport is mocked. Exercise the QR worker, the
// storage handlers and the mount's first folder request against a fresh DB.
func TestMiCloudQRStorageLifecycle(t *testing.T) {
	prevConf, prevClient := conf.Conf, base.HttpClient
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "micloud.db")), &gorm.Config{})
	require.NoError(t, err)
	db.Init(database)
	t.Cleanup(func() {
		db.Close()
		conf.Conf, base.HttpClient = prevConf, prevClient
	})
	base.HttpClient = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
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
	start, response := cloudTestAPI(t, StartCloudLogin, "device", "/", cloudLoginRequest{Driver: "MiCloud", Method: "qr"}, 200)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	require.NotEmpty(t, start["qr_code"])
	sid := start["session_id"].(string)
	poll := func(owner string) string {
		data, _ := cloudTestAPI(t, PollCloudLogin, owner, "/", gin.H{"session_id": sid}, 200)
		return data["status"].(string)
	}
	deadline := time.Now().Add(3 * time.Second)
	for poll("device") == "waiting" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	require.Equal(t, "authorized", poll("device"))
	require.Equal(t, "expired", poll("other"))
	save := storageSaveRequest{CloudLoginID: sid, Storage: model.Storage{Driver: "MiCloud", MountPath: "/mi-test", Addition: `{"root_folder_id":"78","upload_concurrency":2,"service_token":"forged","device_id":"forged"}`}}
	cloudTestAPI(t, CreateStorage, "other", "/", save, 409)
	save.WPSQRSessionID = "mixed"
	cloudTestAPI(t, CreateStorage, "device", "/", save, 400)
	save.WPSQRSessionID = ""
	created, _ := cloudTestAPI(t, CreateStorage, "device", "/", save, 200)
	id := uint(created["id"].(float64))
	defer op.DeleteStorageById(t.Context(), id)
	require.Equal(t, "expired", poll("device"))
	cloudTestAPI(t, CreateStorage, "device", "/", save, 409)
	read, _ := cloudTestAPI(t, GetStorage, "device", fmt.Sprintf("/?id=%d", id), nil, 200)
	require.JSONEq(t, `{"user_id":"42","root_folder_id":"78","upload_concurrency":2}`, read["addition"].(string))
	cloudTestAPI(t, ListStorages, "device", "/", gin.H{"page": 1, "per_page": 10}, 200)
	read["addition"] = `{"user_id":"99"}`
	cloudTestAPI(t, UpdateStorage, "device", "/", read, 400)
	read["addition"] = `{"pass_token":"","service_token":"forged"}`
	cloudTestAPI(t, UpdateStorage, "device", "/", read, 200)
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
