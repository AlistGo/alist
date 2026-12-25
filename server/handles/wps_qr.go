package handles

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/wps"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

const (
	wpsScanTTL   = 3 * time.Minute
	wpsSaveTTL   = 5 * time.Minute
	wpsScanLimit = 32
)

type wpsQRSession struct {
	owner, status, cookie string
	saving                bool
	err                   error
	expires               time.Time
	cancel                context.CancelFunc
}

var wpsQR = struct {
	sync.Mutex
	sessions map[string]*wpsQRSession
}{sessions: make(map[string]*wpsQRSession)}

// Each scan has an isolated upstream client and exactly one polling worker.
// The admin API only returns the local session ID, image and progress.
func StartWPSQRLogin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	owner := c.GetString("device_key")
	if owner == "" {
		common.ErrorStrResp(c, "sign in to AList again", http.StatusUnauthorized)
		return
	}
	var req struct {
		CustomUA string `json:"custom_ua"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if c.Request.ContentLength != 0 && (c.ShouldBindJSON(&req) != nil || strings.ContainsAny(req.CustomUA, "\r\n")) {
		common.ErrorStrResp(c, "invalid WPS QR request", http.StatusBadRequest)
		return
	}
	id := rand.Text()
	wpsQR.Lock()
	if len(wpsQR.sessions) >= wpsScanLimit {
		wpsQR.Unlock()
		common.ErrorStrResp(c, "too many WPS QR sessions, try again later", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &wpsQRSession{owner: owner, status: "waiting", cancel: cancel, expires: time.Now().Add(wpsScanTTL)}
	wpsQR.sessions[id] = s
	wpsQR.Unlock()

	startCtx, stop := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer stop()
	login, png, err := wps.StartQRLogin(startCtx, strings.TrimSpace(req.CustomUA))
	if err != nil {
		removeWPSQR(id, owner)
		common.ErrorResp(c, err, http.StatusBadGateway)
		return
	}
	ttl := time.Until(s.expires)
	go watchWPSQR(ctx, id, s, login)
	common.SuccessResp(c, gin.H{
		"session_id": id, "qr_code": base64.StdEncoding.EncodeToString(png),
		"expires_in": int(math.Ceil(ttl.Seconds())),
	})
}

func watchWPSQR(ctx context.Context, id string, s *wpsQRSession, login *wps.QRLogin) {
	scanCtx, stop := context.WithDeadline(ctx, s.expires)
	cookie, err := login.Wait(scanCtx, func() {
		wpsQR.Lock()
		s.status = "scanned"
		wpsQR.Unlock()
	})
	stop()
	wpsQR.Lock()
	defer wpsQR.Unlock()
	if wpsQR.sessions[id] != s {
		return
	}
	s.cancel()
	switch {
	case errors.Is(err, wps.ErrQRExpired), !time.Now().Before(s.expires):
		delete(wpsQR.sessions, id)
		return
	case errors.Is(err, wps.ErrQRCanceled):
		s.status = "canceled"
	case err != nil:
		s.err = err
	default:
		s.status, s.cookie = "authorized", cookie
		s.expires = time.Now().Add(wpsSaveTTL)
	}
	// Bound retention even if the browser closes before saving.
	timer := time.AfterFunc(time.Until(s.expires), func() { removeWPSQR(id, s.owner) })
	s.cancel = func() { timer.Stop() }
}

func wpsQRRequest(c *gin.Context) (string, string, bool) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		SessionID string `json:"session_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if c.ShouldBindJSON(&req) != nil || req.SessionID == "" {
		common.ErrorStrResp(c, "missing WPS QR session", http.StatusBadRequest)
		return "", "", false
	}
	return req.SessionID, c.GetString("device_key"), true
}

func PollWPSQRLogin(c *gin.Context) {
	id, owner, ok := wpsQRRequest(c)
	if !ok {
		return
	}
	status, ttl := "expired", 0
	var err error
	wpsQR.Lock()
	if s := wpsQR.sessions[id]; s != nil && s.owner == owner && time.Now().Before(s.expires) {
		status, ttl, err = s.status, int(math.Ceil(time.Until(s.expires).Seconds())), s.err
	}
	wpsQR.Unlock()
	if err != nil {
		common.ErrorResp(c, err, http.StatusBadGateway)
		return
	}
	common.SuccessResp(c, gin.H{"status": status, "expires_in": ttl})
}

func CancelWPSQRLogin(c *gin.Context) {
	id, owner, ok := wpsQRRequest(c)
	if ok {
		removeWPSQR(id, owner)
		common.SuccessResp(c)
	}
}

func removeWPSQR(id, owner string) {
	wpsQR.Lock()
	defer wpsQR.Unlock()
	if s := wpsQR.sessions[id]; s != nil && s.owner == owner {
		s.cancel()
		delete(wpsQR.sessions, id)
	}
}

// Reserve the grant while saving so two requests cannot use it concurrently.
// If no storage was created (e.g. a duplicate mount path), allow a retry.
func reserveWPSCookie(id, owner string) string {
	wpsQR.Lock()
	defer wpsQR.Unlock()
	s := wpsQR.sessions[id]
	if s == nil || s.owner != owner || s.status != "authorized" || s.saving || !time.Now().Before(s.expires) {
		return ""
	}
	s.saving = true
	return s.cookie
}

func finishWPSLogin(id string, saved bool) {
	if id == "" {
		return
	}
	wpsQR.Lock()
	defer wpsQR.Unlock()
	if s := wpsQR.sessions[id]; s != nil && s.saving {
		if saved {
			s.cancel()
			delete(wpsQR.sessions, id)
		} else {
			s.saving = false
		}
	}
}

func hideWPSCookie(storage *model.Storage) {
	if storage.Driver != "WPS" {
		return
	}
	var addition wps.Addition
	if json.Unmarshal([]byte(storage.Addition), &addition) != nil {
		storage.Addition = "{}"
		return
	}
	addition.Cookie = ""
	data, _ := json.Marshal(addition)
	storage.Addition = string(data)
}

func applyWPSLogin(c *gin.Context, req *storageSaveRequest, editing bool) bool {
	if req.Driver != "WPS" {
		if req.WPSQRSessionID != "" {
			common.ErrorStrResp(c, "this QR session can only be used with the WPS driver", http.StatusBadRequest)
			return false
		}
		return true
	}
	var saved wps.Addition
	if editing && req.ID != 0 {
		old, err := db.GetStorageById(req.ID)
		if err != nil || old.Driver != "WPS" || json.Unmarshal([]byte(old.Addition), &saved) != nil {
			common.ErrorStrResp(c, "cannot read the saved WPS storage", http.StatusBadRequest)
			return false
		}
	}
	addition := saved
	if req.Addition != "" && json.Unmarshal([]byte(req.Addition), &addition) != nil {
		common.ErrorStrResp(c, "invalid WPS storage settings", http.StatusBadRequest)
		return false
	}
	// A partial edit or a fresh scan must not widen a subfolder mount.
	// An explicit "/" still selects the entire drive.
	if strings.TrimSpace(addition.RootFolderPath) == "" {
		addition.RootFolderPath = saved.RootFolderPath
	}
	if req.WPSQRSessionID != "" {
		addition.Cookie = reserveWPSCookie(req.WPSQRSessionID, c.GetString("device_key"))
		if addition.Cookie == "" {
			common.ErrorStrResp(c, "WPS QR sign-in is not finished or has expired, scan again", http.StatusConflict)
			return false
		}
	} else if strings.TrimSpace(addition.Cookie) == "" {
		addition.Cookie = saved.Cookie
	}
	if strings.TrimSpace(addition.Cookie) == "" {
		common.ErrorStrResp(c, "sign in with the WPS QR code or enter a Cookie", http.StatusBadRequest)
		return false
	}
	raw, _ := json.Marshal(addition)
	req.Addition = string(raw)
	return true
}
