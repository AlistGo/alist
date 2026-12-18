package handles

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/micloud"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

const (
	cloudLoginTTL    = 5 * time.Minute
	cloudMaxSessions = 32
)

// A grant never goes through the browser. It belongs to one admin device,
// driver and target storage (ID 0 denotes a new mount).
type cloudLogin struct {
	id, owner string
	storageID uint
	status    string
	expires   time.Time
	timer     *time.Timer
	cancel    context.CancelFunc
	sms       *micloud.SMSLogin
	grant     micloud.Credentials
	err       error
}

var cloudLogins = struct {
	sync.Mutex
	sessions map[string]*cloudLogin
	smsUntil map[[32]byte]time.Time
}{sessions: make(map[string]*cloudLogin), smsUntil: make(map[[32]byte]time.Time)}

type cloudLoginRequest struct {
	SessionID string `json:"session_id"`
	Driver    string `json:"driver"`
	StorageID uint   `json:"storage_id"`
	Method    string `json:"method"`
	Phone     string `json:"phone"`
	Code      string `json:"code"`
}

func readCloudRequest(c *gin.Context) (cloudLoginRequest, bool) {
	c.Header("Cache-Control", "no-store")
	var req cloudLoginRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	if c.GetString("device_key") == "" {
		common.ErrorStrResp(c, "sign in to AList again", http.StatusUnauthorized)
		return req, false
	}
	if c.ShouldBindJSON(&req) != nil {
		common.ErrorStrResp(c, "invalid storage sign-in request", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

// Keep only a short-lived digest of each phone, admin device and source IP.
func allowCloudSMS(phone, owner, ip string, seconds int) bool {
	keys := [][32]byte{sha256.Sum256([]byte("phone:" + phone)), sha256.Sum256([]byte("owner:" + owner)), sha256.Sum256([]byte("ip:" + ip))}
	cloudLogins.Lock()
	defer cloudLogins.Unlock()
	now := time.Now()
	for key, expiry := range cloudLogins.smsUntil {
		if !expiry.After(now) {
			delete(cloudLogins.smsUntil, key)
		}
	}
	if seconds == 0 {
		for _, key := range keys {
			if _, ok := cloudLogins.smsUntil[key]; ok {
				return false
			}
		}
	}
	until := now.Add(time.Duration(min(max(seconds, 60), 3600)) * time.Second)
	for _, key := range keys {
		cloudLogins.smsUntil[key] = until
	}
	return true
}

func newCloudSession(owner string, req cloudLoginRequest) (*cloudLogin, context.Context) {
	cloudLogins.Lock()
	defer cloudLogins.Unlock()
	if len(cloudLogins.sessions) >= cloudMaxSessions {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &cloudLogin{id: rand.Text(), owner: owner, storageID: req.StorageID,
		status: "starting", expires: time.Now().Add(cloudLoginTTL), cancel: cancel}
	cloudLogins.sessions[s.id] = s
	s.timer = time.AfterFunc(cloudLoginTTL, func() {
		cloudLogins.Lock()
		defer cloudLogins.Unlock()
		if time.Now().Before(s.expires) {
			return
		}
		s.removeLocked()
	})
	return s, ctx
}

func (s *cloudLogin) removeLocked() {
	s.timer.Stop()
	s.cancel()
	delete(cloudLogins.sessions, s.id)
}

func (s *cloudLogin) complete(grant micloud.Credentials, err error) {
	cloudLogins.Lock()
	defer cloudLogins.Unlock()
	if cloudLogins.sessions[s.id] != s {
		return
	}
	s.cancel()
	s.sms = nil
	if errors.Is(err, micloud.ErrQRExpired) || !time.Now().Before(s.expires) {
		s.removeLocked()
		return
	}
	if errors.Is(err, micloud.ErrQRCanceled) {
		s.status = "canceled"
		return
	}
	if err != nil {
		s.status, s.err = "failed", err
		return
	}
	s.status, s.grant = "authorized", grant
	s.expires = time.Now().Add(cloudLoginTTL)
	s.timer.Reset(cloudLoginTTL)
}

func StartCloudLogin(c *gin.Context) {
	req, ok := readCloudRequest(c)
	if !ok {
		return
	}
	owner := c.GetString("device_key")
	if req.Driver != "MiCloud" || (req.Method != "qr" && req.Method != "sms") {
		common.ErrorStrResp(c, "this storage does not support that sign-in method", http.StatusBadRequest)
		return
	}
	s, waitCtx := newCloudSession(owner, req)
	if s == nil {
		common.ErrorStrResp(c, "too many sign-in sessions, try again later", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	result := gin.H{"session_id": s.id}
	var qr *micloud.QRLogin
	var sms *micloud.SMSLogin
	var err error
	status := http.StatusBadGateway
	switch req.Method {
	case "qr":
		var png []byte
		qr, png, err = micloud.StartQRLogin(ctx)
		result["qr_code"] = base64.StdEncoding.EncodeToString(png)
	case "sms":
		phone := strings.TrimSpace(req.Phone)
		if len(phone) != 11 || phone[0] != '1' || phone[1] < '3' || strings.Trim(phone, "0123456789") != "" {
			status, err = http.StatusBadRequest, errors.New("enter an 11-digit mainland China mobile number")
			break
		}
		if !allowCloudSMS(phone, owner, c.ClientIP(), 0) {
			status, err = http.StatusTooManyRequests, errors.New("wait a moment before requesting another code")
			break
		}
		sms, err = micloud.StartSMSLogin(ctx, phone)
		if err == nil {
			allowCloudSMS(phone, owner, c.ClientIP(), sms.Cooldown)
			result["cooldown"], result["code_length"] = max(60, sms.Cooldown), sms.CodeLength
		}
	}
	cloudLogins.Lock()
	if err != nil {
		s.removeLocked()
		cloudLogins.Unlock()
		common.ErrorResp(c, err, status)
		return
	}
	s.sms, s.status = sms, "waiting"
	result["expires_in"] = int(math.Ceil(time.Until(s.expires).Seconds()))
	cloudLogins.Unlock()
	if qr != nil {
		go func() {
			grant, err := qr.Wait(waitCtx)
			s.complete(grant, err)
		}()
	}
	common.SuccessResp(c, result)
}

// Atomically consume the one-shot challenge before contacting the provider.
func claimCloudChallenge(id, owner string) (*cloudLogin, *micloud.SMSLogin) {
	cloudLogins.Lock()
	defer cloudLogins.Unlock()
	s := cloudLogins.sessions[id]
	if s == nil || s.status != "waiting" || s.sms == nil || !time.Now().Before(s.expires) || s.owner != owner {
		return nil, nil
	}
	sms := s.sms
	s.status, s.sms = "verifying", nil
	return s, sms
}

func VerifyCloudSMS(c *gin.Context) {
	req, ok := readCloudRequest(c)
	if !ok {
		return
	}
	s, sms := claimCloudChallenge(req.SessionID, c.GetString("device_key"))
	if s == nil {
		common.ErrorStrResp(c, "the SMS sign-in expired, request a new code", http.StatusConflict)
		return
	}
	ctx, stop := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer stop()
	grant, err := sms.Verify(ctx, strings.TrimSpace(req.Code))
	s.complete(grant, err)
	if err != nil {
		common.ErrorResp(c, err, http.StatusBadRequest)
		return
	}
	common.SuccessResp(c)
}

func PollCloudLogin(c *gin.Context) {
	req, ok := readCloudRequest(c)
	if !ok {
		return
	}
	status, ttl := "expired", 0
	var err error
	cloudLogins.Lock()
	if s := cloudLogins.sessions[req.SessionID]; s != nil && s.owner == c.GetString("device_key") && time.Now().Before(s.expires) {
		status, ttl, err = s.status, int(math.Ceil(time.Until(s.expires).Seconds())), s.err
	}
	cloudLogins.Unlock()
	if err != nil {
		common.ErrorResp(c, err, http.StatusBadGateway)
		return
	}
	common.SuccessResp(c, gin.H{"status": status, "expires_in": ttl})
}

func CancelCloudLogin(c *gin.Context) {
	req, ok := readCloudRequest(c)
	if !ok {
		return
	}
	cloudLogins.Lock()
	if s := cloudLogins.sessions[req.SessionID]; s != nil && s.owner == c.GetString("device_key") && s.status != "saving" {
		s.removeLocked()
	}
	cloudLogins.Unlock()
	common.SuccessResp(c)
}
