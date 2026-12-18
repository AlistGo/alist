package handles

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

// Interactive storage sign-in for drivers implementing driver.Login.
//
//	POST /admin/storage/login/start  {driver, storage_id, method, addition} -> {session_id, step}
//	POST /admin/storage/login/step   {driver, storage_id, session_id, input?} -> {step, error?}
//	POST /admin/storage/login/cancel {driver, storage_id, session_id}
//
// Saving the storage with login_id merges the result into the Addition.

const storageLoginTimeout = 30 * time.Second

type storageLoginRequest struct {
	SessionID string            `json:"session_id"`
	Driver    string            `json:"driver"`
	StorageID uint              `json:"storage_id"`
	Method    string            `json:"method"`
	Addition  string            `json:"addition"`
	Input     map[string]string `json:"input"`
}

func readStorageLoginRequest(c *gin.Context) (storageLoginRequest, storagelogin.Target, bool) {
	c.Header("Cache-Control", "no-store")
	var req storageLoginRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	owner := c.GetString("device_key")
	if owner == "" {
		common.ErrorStrResp(c, "sign in to AList again", http.StatusUnauthorized)
		return req, storagelogin.Target{}, false
	}
	if c.ShouldBindJSON(&req) != nil || req.Driver == "" {
		common.ErrorStrResp(c, "invalid storage sign-in request", http.StatusBadRequest)
		return req, storagelogin.Target{}, false
	}
	return req, storagelogin.Target{Owner: owner, Driver: req.Driver, StorageID: req.StorageID}, true
}

func StartStorageLogin(c *gin.Context) {
	req, target, ok := readStorageLoginRequest(c)
	if !ok {
		return
	}
	newDriver, err := op.GetDriver(req.Driver)
	if err != nil {
		common.ErrorResp(c, err, http.StatusBadRequest)
		return
	}
	l, ok := newDriver().(driver.Login)
	if !ok {
		common.ErrorResp(c, storagelogin.ErrMethod, http.StatusBadRequest)
		return
	}
	form, err := loginForm(req)
	if err != nil {
		common.ErrorResp(c, err, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), storageLoginTimeout)
	defer cancel()
	id, step, err := storagelogin.Default.Start(ctx, target, l, req.Method, form)
	if err != nil && step.State == "" {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, storagelogin.ErrTooManySessions):
			status = http.StatusTooManyRequests
		case errors.Is(err, storagelogin.ErrMethod):
			status = http.StatusBadRequest
		}
		common.ErrorResp(c, err, status)
		return
	}
	common.SuccessResp(c, stepResponse(id, step, err))
}

func StepStorageLogin(c *gin.Context) {
	req, target, ok := readStorageLoginRequest(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), storageLoginTimeout)
	defer cancel()
	step, err := storagelogin.Default.Step(ctx, req.SessionID, target, req.Input)
	if err != nil && step.State == "" {
		status := http.StatusBadGateway
		if errors.Is(err, storagelogin.ErrNoSession) {
			status = http.StatusConflict
		}
		common.ErrorResp(c, err, status)
		return
	}
	common.SuccessResp(c, stepResponse(req.SessionID, step, err))
}

func CancelStorageLogin(c *gin.Context) {
	req, target, ok := readStorageLoginRequest(c)
	if !ok {
		return
	}
	storagelogin.Default.Cancel(req.SessionID, target)
	common.SuccessResp(c)
}

func stepResponse(id string, step driver.LoginStep, err error) gin.H {
	res := gin.H{"session_id": id, "step": step}
	if err != nil {
		res["error"] = err.Error()
	}
	return res
}

// loginForm overlays the non-empty form values on the saved Addition when an
// existing storage is edited, because the page does not get hidden secrets.
func loginForm(req storageLoginRequest) ([]byte, error) {
	form := map[string]any{}
	if strings.TrimSpace(req.Addition) != "" {
		if err := json.Unmarshal([]byte(req.Addition), &form); err != nil {
			return nil, errors.New("invalid storage settings")
		}
	}
	if req.StorageID == 0 {
		return json.Marshal(form)
	}
	storage, err := db.GetStorageById(req.StorageID)
	if err != nil || storage.Driver != req.Driver {
		return nil, errors.New("cannot read the saved storage settings")
	}
	saved := map[string]any{}
	if storage.Addition != "" && json.Unmarshal([]byte(storage.Addition), &saved) != nil {
		return nil, errors.New("cannot read the saved storage settings")
	}
	for k, v := range form {
		if s, isStr := v.(string); v == nil || isStr && strings.TrimSpace(s) == "" {
			continue
		}
		saved[k] = v
	}
	return json.Marshal(saved)
}

// applyStorageLogin merges the result of a finished sign-in into the Addition.
func applyStorageLogin(c *gin.Context, req *storageSaveRequest) bool {
	if req.LoginID == "" {
		return true
	}
	result, err := storagelogin.Default.Claim(req.LoginID, storagelogin.Target{
		Owner: c.GetString("device_key"), Driver: req.Driver, StorageID: req.ID,
	})
	if err != nil {
		common.ErrorResp(c, err, http.StatusConflict)
		return false
	}
	addition := map[string]any{}
	if strings.TrimSpace(req.Addition) != "" && json.Unmarshal([]byte(req.Addition), &addition) != nil {
		storagelogin.Default.Finish(req.LoginID, false)
		common.ErrorStrResp(c, "invalid storage settings", http.StatusBadRequest)
		return false
	}
	for k, v := range result {
		addition[k] = v
	}
	raw, err := json.Marshal(addition)
	if err != nil {
		storagelogin.Default.Finish(req.LoginID, false)
		common.ErrorResp(c, err, http.StatusInternalServerError)
		return false
	}
	req.Addition = string(raw)
	req.loginResult = result
	return true
}

func finishStorageLogin(id string, saved bool) {
	if id != "" {
		storagelogin.Default.Finish(id, saved)
	}
}
