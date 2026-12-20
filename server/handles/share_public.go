package handles

import (
	"errors"
	stdpath "path"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/dlclark/regexp2"
	"github.com/gin-gonic/gin"
	pkgerrors "github.com/pkg/errors"
	shareauth "github.com/alist-org/alist/v3/internal/share"
)

// hideRuleBlocks reports whether any Hide rule blocks name. A rule that cannot
// be compiled is treated as blocking (fail-closed): silently skipping it would
// expose paths an administrator intended to hide.
func hideRuleBlocks(hide, name string) bool {
	for _, rule := range strings.Split(hide, "\n") {
		if rule == "" {
			continue
		}
		re, err := regexp2.Compile(rule, regexp2.None)
		if err != nil {
			utils.Log.Errorf("invalid hide rule %q: %v; treating as blocking", rule, err)
			return true
		}
		if matched, _ := re.MatchString(name); matched {
			return true
		}
	}
	return false
}

// publicSharePathBlocked reports whether the nearest meta of targetPath hides
// it or requires a meta password, which anonymous share visitors cannot supply.
func publicSharePathBlocked(targetPath string) (bool, error) {
	meta, err := op.GetNearestMeta(targetPath)
	if err != nil {
		if errors.Is(pkgerrors.Cause(err), errs.MetaNotFound) {
			return false, nil
		}
		return false, err
	}
	if meta == nil {
		return false, nil
	}
	if meta.Hide != "" && common.IsApply(meta.Path, stdpath.Dir(targetPath), meta.HSub) && hideRuleBlocks(meta.Hide, stdpath.Base(targetPath)) {
		return true, nil
	}
	if meta.Password != "" && (utils.PathEqual(meta.Path, targetPath) || meta.PSub) {
		return true, nil
	}
	return false, nil
}

// ensurePublicSharePathAccessible rejects paths that are protected by a meta
// password or hidden by meta rules, mirroring CanAccessWithRoles for anonymous
// share visitors (who have no role permissions).
func ensurePublicSharePathAccessible(c *gin.Context, targetPath string) bool {
	blocked, err := publicSharePathBlocked(targetPath)
	if err != nil {
		common.ErrorResp(c, err, 500, true)
		return false
	}
	if blocked {
		common.ErrorStrResp(c, "path is protected", 403)
		return false
	}
	return true
}

// filterVisibleShareObjs drops children that are hidden or meta-password
// protected, since anonymous share visitors cannot pass those checks.
func filterVisibleShareObjs(share *model.Share, relPath string, objs []model.Obj) ([]model.Obj, error) {
	filtered := make([]model.Obj, 0, len(objs))
	for _, item := range objs {
		itemTargetPath, _, err := resolveShareTarget(share, stdpath.Join(relPath, item.GetName()))
		if err != nil {
			continue
		}
		blocked, err := publicSharePathBlocked(itemTargetPath)
		if err != nil {
			return nil, err
		}
		if blocked {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, nil
}

func GetPublicShareInfo(c *gin.Context) {
	shareID := c.Query("share_id")
	if shareID == "" {
		common.ErrorStrResp(c, "share_id is required", 400)
		return
	}
	share, err := db.GetShareByShareID(shareID)
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	token := getShareAccessToken(c, "")
	authed := !share.HasPassword()
	if share.HasPassword() && token != "" {
		authed = shareauth.VerifyAccess(share, token) == nil
	}
	if authed {
		_ = db.TouchShareView(share.ShareID)
	}
	common.SuccessResp(c, PublicShareInfoResp{
		ShareID:           share.ShareID,
		Name:              share.Name,
		IsDir:             share.IsDir,
		HasPassword:       share.HasPassword(),
		BurnAfterRead:     share.EffectiveAccessLimit() == 1,
		AccessLimit:       share.EffectiveAccessLimit(),
		AccessCount:       share.AccessCount,
		RemainingAccesses: share.RemainingAccesses(),
		AllowPreview:      share.AllowPreview,
		AllowDownload:     share.AllowDownload,
		Authed:            authed,
		ConsumedAt:        share.ConsumedAt,
		ExpiresAt:         share.ExpiresAt,
		CreatedAt:         share.CreatedAt,
	})
}

func AuthPublicShare(c *gin.Context) {
	var req ShareAuthReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	share, err := db.GetShareByShareID(req.ShareID)
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	if !sharePasswordMatched(share, req.Password) {
		common.ErrorStrResp(c, "password is incorrect", 403)
		return
	}
	token := ""
	if share.HasPassword() {
		ttl := shareAccessTokenLifetime
		if share.ExpiresAt != nil {
			remaining := time.Until(*share.ExpiresAt)
			if remaining <= 0 {
				common.ErrorStrResp(c, "share is expired", 410)
				return
			}
			if remaining < ttl {
				ttl = remaining
			}
		}
		token = shareauth.SignAccess(share, ttl)
	}
	_ = db.TouchShareView(share.ShareID)
	common.SuccessResp(c, gin.H{"token": token})
}

func ListPublicShare(c *gin.Context) {
	var req PublicShareListReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	req.Page, req.PerPage = normalizeListPage(req.Page, req.PerPage)
	share, err := db.GetShareByShareID(req.ShareID)
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	token := getShareAccessToken(c, req.Token)
	if !ensureShareAccess(c, share, token) {
		return
	}
	targetPath, relPath, err := resolveShareTarget(share, req.Path)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if !ensurePublicSharePathAccessible(c, targetPath) {
		return
	}
	obj, err := fs.Get(c, targetPath, &fs.GetArgs{})
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !obj.IsDir() {
		common.ErrorStrResp(c, "path is not a directory", 400)
		return
	}
	objs, err := fs.List(c, targetPath, &fs.ListArgs{})
	if err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	visibleObjs, err := filterVisibleShareObjs(share, relPath, objs)
	if err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	total, pageObjs := pagination(visibleObjs, &req.PageReq)
	content := make([]PublicShareObjResp, 0, len(pageObjs))
	for _, item := range pageObjs {
		itemRelPath := stdpath.Join(relPath, item.GetName())
		itemTargetPath, _, err := resolveShareTarget(share, itemRelPath)
		if err != nil {
			continue
		}
		content = append(content, toPublicShareObjResp(c, share, item, itemTargetPath, itemRelPath, token))
	}
	common.SuccessResp(c, PublicShareListResp{
		Content:    content,
		Total:      int64(total),
		Page:       req.Page,
		PerPage:    req.PerPage,
		HasMore:    req.PerPage != AllPerPage && req.Page*req.PerPage < total,
		PagesTotal: calcPagesTotal(total, req.PerPage),
	})
}

func GetPublicShare(c *gin.Context) {
	var req PublicShareReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	share, err := db.GetShareByShareID(req.ShareID)
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	token := getShareAccessToken(c, req.Token)
	if !ensureShareAccess(c, share, token) {
		return
	}
	targetPath, relPath, err := resolveShareTarget(share, req.Path)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if !ensurePublicSharePathAccessible(c, targetPath) {
		return
	}
	obj, err := fs.Get(c, targetPath, &fs.GetArgs{})
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	provider := "unknown"
	storage, storageErr := fs.GetStorage(targetPath, &fs.GetStoragesArgs{})
	if storageErr == nil {
		provider = storage.GetStorage().Driver
	}
	common.SuccessResp(c, PublicShareGetResp{
		Item:     toPublicShareObjResp(c, share, obj, targetPath, relPath, token),
		Provider: provider,
	})
}

func ShareDown(c *gin.Context) {
	share, err := db.GetShareByShareID(c.Param("share_id"))
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	if !share.AllowDownload {
		common.ErrorStrResp(c, "download is not allowed", 403)
		return
	}
	token := getShareAccessToken(c, "")
	if !ensureShareAccess(c, share, token) {
		return
	}
	targetPath, _, err := resolveShareWildcardTarget(share, c.Param("path"))
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if !ensurePublicSharePathAccessible(c, targetPath) {
		return
	}
	obj, err := fs.Get(c, targetPath, &fs.GetArgs{})
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if obj.IsDir() {
		common.ErrorStrResp(c, "directory download is not supported", 400)
		return
	}
	if shouldTrackShareContentAccess(c) {
		_ = db.TouchShareDownload(share.ShareID)
		if err := recordShareAccess(share); err != nil {
			common.ErrorResp(c, err, 500, true)
			return
		}
	}
	c.Set("path", targetPath)
	Down(c)
}

func ShareProxy(c *gin.Context) {
	share, err := db.GetShareByShareID(c.Param("share_id"))
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if !ensureShareAvailable(c, share) {
		return
	}
	if !share.AllowPreview {
		common.ErrorStrResp(c, "preview is not allowed", 403)
		return
	}
	token := getShareAccessToken(c, "")
	if !ensureShareAccess(c, share, token) {
		return
	}
	targetPath, _, err := resolveShareWildcardTarget(share, c.Param("path"))
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if !ensurePublicSharePathAccessible(c, targetPath) {
		return
	}
	obj, err := fs.Get(c, targetPath, &fs.GetArgs{})
	if err != nil {
		common.ErrorResp(c, err, 404)
		return
	}
	if obj.IsDir() {
		common.ErrorStrResp(c, "directory preview is not supported", 400)
		return
	}
	if shouldTrackShareContentAccess(c) {
		if err := recordShareAccess(share); err != nil {
			common.ErrorResp(c, err, 500, true)
			return
		}
	}
	c.Set("path", targetPath)
	Proxy(c)
}
