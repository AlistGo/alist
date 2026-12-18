package handles

import (
	"context"
	"strconv"

	"github.com/alist-org/alist/v3/drivers/micloud"
	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

type storageSaveRequest struct {
	model.Storage
	CloudLoginID     string `json:"cloud_login_id"`
	QuarkQRSessionID string `json:"quark_qr_session_id"`
	WPSQRSessionID   string `json:"wps_qr_session_id"`
	// LoginID is a finished interactive sign-in (see storage_login.go).
	LoginID string `json:"login_id"`

	loginResult map[string]any
}

func (req *storageSaveRequest) applyLogin(c *gin.Context, editing bool) bool {
	sessions := 0
	for _, id := range []string{req.CloudLoginID, req.QuarkQRSessionID, req.WPSQRSessionID, req.LoginID} {
		if id != "" {
			sessions++
		}
	}
	if sessions > 1 {
		common.ErrorStrResp(c, "use only one sign-in session at a time", 400)
		return false
	}
	return applyStorageLogin(c, req) && applyQuarkQRSessionToStorage(c, &req.Storage, req.QuarkQRSessionID) &&
		applyWPSLogin(c, req, editing) && applyCloudLogin(c, req, editing)
}

func ListStorages(c *gin.Context) {
	var req model.PageReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	req.Validate()
	log.Debugf("%+v", req)
	storages, total, err := db.GetStorages(req.Page, req.PerPage)
	if err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	for i := range storages {
		hideWPSCookie(&storages[i])
		hideCloudCredentials(&storages[i])
	}
	common.SuccessResp(c, common.PageResp{
		Content: storages,
		Total:   total,
	})
}

func CreateStorage(c *gin.Context) {
	var req storageSaveRequest
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if !req.applyLogin(c, false) {
		return
	}
	id, err := op.CreateStorage(c, req.Storage)
	finishWPSLogin(req.WPSQRSessionID, err == nil || id != 0)
	finishCloudLogin(req.CloudLoginID, err == nil || id != 0)
	finishStorageLogin(req.LoginID, err == nil || id != 0)
	if err != nil {
		common.ErrorWithDataResp(c, err, 500, gin.H{
			"id": id,
		}, true)
	} else {
		if req.QuarkQRSessionID != "" {
			quarkQRManager.Remove(req.QuarkQRSessionID)
		}
		common.SuccessResp(c, gin.H{
			"id": id,
		})
	}
}

func UpdateStorage(c *gin.Context) {
	var req storageSaveRequest
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	var editCtx context.Context = c
	if req.Driver == "MiCloud" && req.ID != 0 {
		// Wait for a pending refresh before retrieving hidden credentials.
		if current, err := db.GetStorageById(req.ID); err == nil && current.Driver == req.Driver && !current.Disabled {
			live, _ := op.GetStorageByMountPath(current.MountPath)
			if drive, ok := live.(*micloud.MiCloud); ok {
				var release func()
				editCtx, release = drive.BeginStorageEdit(c.Request.Context())
				defer release()
			}
		}
	}
	if !req.applyLogin(c, true) {
		return
	}
	err := op.UpdateStorage(editCtx, req.Storage)
	// The updated credentials may already have been persisted before Init failed.
	finishWPSLogin(req.WPSQRSessionID, true)
	finishCloudLogin(req.CloudLoginID, true)
	finishStorageLogin(req.LoginID, true)
	if err != nil && (req.CloudLoginID != "" || req.WPSQRSessionID != "" || req.LoginID != "") {
		common.ErrorResp(c, err, 409, true)
		return
	}
	if err != nil {
		common.ErrorResp(c, err, 500, true)
	} else {
		if req.QuarkQRSessionID != "" {
			quarkQRManager.Remove(req.QuarkQRSessionID)
		}
		common.SuccessResp(c)
	}
}

func DeleteStorage(c *gin.Context) {
	idStr := c.Query("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if err := op.DeleteStorageById(c, uint(id)); err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	common.SuccessResp(c)
}

func DisableStorage(c *gin.Context) {
	idStr := c.Query("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if err := op.DisableStorage(c, uint(id)); err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	common.SuccessResp(c)
}

func EnableStorage(c *gin.Context) {
	idStr := c.Query("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if err := op.EnableStorage(c, uint(id)); err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	common.SuccessResp(c)
}

func GetStorage(c *gin.Context) {
	idStr := c.Query("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	storage, err := db.GetStorageById(uint(id))
	if err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	hideWPSCookie(storage)
	hideCloudCredentials(storage)
	common.SuccessResp(c, storage)
}

func LoadAllStorages(c *gin.Context) {
	storages, err := db.GetEnabledStorages()
	if err != nil {
		log.Errorf("failed get enabled storages: %+v", err)
		common.ErrorResp(c, err, 500, true)
		return
	}
	conf.BeginStorageLoad()
	go func(storages []model.Storage) {
		for _, storage := range storages {
			storageDriver, err := op.GetStorageByMountPath(storage.MountPath)
			if err != nil {
				log.Errorf("failed get storage driver: %+v", err)
				continue
			}
			// drop the storage in the driver
			if err := storageDriver.Drop(context.Background()); err != nil {
				log.Errorf("failed drop storage: %+v", err)
				continue
			}
			if err := op.LoadStorage(context.Background(), storage); err != nil {
				log.Errorf("failed get enabled storages: %+v", err)
				continue
			}
			log.Infof("success load storage: [%s], driver: [%s]",
				storage.MountPath, storage.Driver)
		}
		conf.FinishStorageLoad()
	}(storages)
	common.SuccessResp(c)
}
