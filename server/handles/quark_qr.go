package handles

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	quark "github.com/alist-org/alist/v3/drivers/quark_uc"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

var quarkQRManager = quark.DefaultQRManager

// StartQuarkQRLogin starts a Quark web CAS QR login session for admin storage setup.
func StartQuarkQRLogin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	res, err := quarkQRManager.Start(c.Request.Context())
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, quark.ErrQRTooManySessions) {
			code = http.StatusTooManyRequests
		}
		common.ErrorStrResp(c, err.Error(), code)
		return
	}
	common.SuccessResp(c, res)
}

// PollQuarkQRLogin polls a Quark QR login session without exposing raw cookies or tickets.
func PollQuarkQRLogin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		SessionID string `json:"session_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
		common.ErrorStrResp(c, "缺少夸克扫码会话", http.StatusBadRequest)
		return
	}
	status, retryable, err := quarkQRManager.Poll(c.Request.Context(), strings.TrimSpace(req.SessionID))
	if err != nil {
		common.ErrorWithDataResp(c, err, http.StatusBadGateway, gin.H{
			"status":    status,
			"retryable": retryable,
		})
		return
	}
	common.SuccessResp(c, gin.H{
		"status": status,
	})
}

type storageSaveRequest struct {
	model.Storage
	QuarkQRSessionID string `json:"quark_qr_session_id"`
}

func applyQuarkQRSessionToStorage(c *gin.Context, storage *model.Storage, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return true
	}
	if storage.Driver != "Quark" {
		common.ErrorStrResp(c, "该扫码会话仅用于夸克网盘驱动", http.StatusBadRequest)
		return false
	}
	addition := make(map[string]any)
	if strings.TrimSpace(storage.Addition) != "" {
		if err := json.Unmarshal([]byte(storage.Addition), &addition); err != nil {
			common.ErrorStrResp(c, "夸克存储参数格式无效", http.StatusBadRequest)
			return false
		}
	}
	rootID, _ := addition["root_folder_id"].(string)
	cookieStr, err := quarkQRManager.ResolveAndCheckCookie(c.Request.Context(), sessionID, rootID)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, quark.ErrQRNotAuthorized) || errors.Is(err, quark.ErrQRInvalidCookie) {
			code = http.StatusConflict
		}
		common.ErrorStrResp(c, err.Error(), code)
		return false
	}
	addition["cookie"] = cookieStr
	raw, err := json.Marshal(addition)
	if err != nil {
		common.ErrorResp(c, err, http.StatusInternalServerError)
		return false
	}
	storage.Addition = string(raw)
	return true
}
