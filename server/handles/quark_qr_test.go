package handles

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	quark "github.com/alist-org/alist/v3/drivers/quark_uc"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/gin-gonic/gin"
)

type handleQRTransport func(*http.Request) (*http.Response, error)

func (f handleQRTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAdminQuarkQRStartPollAndApply(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origTransport := http.DefaultTransport
	probeStatus := http.StatusOK
	http.DefaultTransport = handleQRTransport(func(r *http.Request) (*http.Response, error) {
		headers := make(http.Header)
		status := http.StatusOK
		body := ""
		switch r.URL.Host + r.URL.Path {
		case "pan.quark.cn/":
		case "uop.quark.cn/cas/ajax/getTokenForQrcodeLogin":
			body = `{"status":2000000,"data":{"members":{"token":"admin-qr-token"}}}`
		case "uop.quark.cn/cas/ajax/getServiceTicketByQrcodeToken":
			body = `{"status":2000000,"data":{"members":{"service_ticket":"ST-admin"}}}`
		case "pan.quark.cn/account/info":
			headers.Set("Set-Cookie", "__pus=adm-pus; Path=/; Secure")
			body = `{"success":true}`
		case "drive.quark.cn/1/clouddrive/config":
			headers.Set("Set-Cookie", "__puus=adm-puus; Path=/; Secure")
			body = `{"status":200,"code":0}`
		case "drive.quark.cn/1/clouddrive/file/sort":
			status = probeStatus
			body = `{"status":200,"code":0,"data":{"list":[]}}`
		default:
			t.Fatalf("unexpected upstream request: %s%s", r.URL.Host, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	origMgr := quarkQRManager
	quarkQRManager = quark.NewQRSessionManager()
	t.Cleanup(func() { quarkQRManager = origMgr })

	router := gin.New()
	router.POST("/api/admin/storage/quark_qr/start", StartQuarkQRLogin)
	router.POST("/api/admin/storage/quark_qr/poll", PollQuarkQRLogin)

	// 1. Start session
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/storage/quark_qr/start", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected start response: status=%d cache=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	var startEnv struct {
		Code int                 `json:"code"`
		Data quark.QRStartResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startEnv); err != nil || startEnv.Code != 200 || startEnv.Data.SessionID == "" {
		t.Fatalf("invalid start payload: err=%v body=%s", err, rec.Body.String())
	}
	pngBytes, err := base64.StdEncoding.DecodeString(startEnv.Data.QRCode)
	if err != nil || !strings.HasPrefix(string(pngBytes), "\x89PNG") {
		t.Fatalf("expected PNG qr_code, err=%v", err)
	}

	// 2. Immediate poll respects rate limit and returns waiting
	pollReq := func(sid string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"session_id":"` + sid + `"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/admin/storage/quark_qr/poll", body)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), "__puus") || strings.Contains(w.Body.String(), "__pus") || strings.Contains(w.Body.String(), "ST-admin") {
			t.Fatalf("sensitive credential leaked in poll response: %s", w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	first := pollReq(startEnv.Data.SessionID)
	if first["data"].(map[string]any)["status"] != "waiting" {
		t.Fatalf("expected initial poll waiting, got %+v", first)
	}

	// Wait past QRPollDelay to authorize
	time.Sleep(quark.QRPollDelay + 50*time.Millisecond)
	second := pollReq(startEnv.Data.SessionID)
	if second["data"].(map[string]any)["status"] != "authorized" {
		t.Fatalf("expected authorized after poll delay, got %+v", second)
	}

	// 3. Apply session to non-Quark driver fails with 400
	wBad := httptest.NewRecorder()
	cBad, _ := gin.CreateTestContext(wBad)
	cBad.Request = httptest.NewRequest(http.MethodPost, "/api/admin/storage/create", nil)
	nonQuark := model.Storage{Driver: "QuarkTV", Addition: `{}`}
	if applyQuarkQRSessionToStorage(cBad, &nonQuark, startEnv.Data.SessionID) {
		t.Fatal("expected non-Quark driver to reject quark_qr_session_id")
	}

	// 4. Apply session to Quark driver injects verified cookie into Addition JSON
	wOK := httptest.NewRecorder()
	cOK, _ := gin.CreateTestContext(wOK)
	cOK.Request = httptest.NewRequest(http.MethodPost, "/api/admin/storage/create", nil)
	storage := model.Storage{Driver: "Quark", Addition: `{"root_folder_id":"0"}`}
	if !applyQuarkQRSessionToStorage(cOK, &storage, startEnv.Data.SessionID) {
		t.Fatalf("expected applyQuarkQRSessionToStorage to succeed, body=%s", wOK.Body.String())
	}
	if !strings.Contains(storage.Addition, "__pus=adm-pus; __puus=adm-puus") {
		t.Fatalf("cookie not injected into storage.Addition: %s", storage.Addition)
	}
}
