package handles

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/search"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/mcp"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func mcpKeyOwner(c *gin.Context) *model.User {
	user, err := db.GetUserById(c.MustGet("user").(*model.User).ID)
	if err != nil || user.Disabled {
		common.ErrorStrResp(c, "Account unavailable", 403)
		return nil
	}
	if target := c.Param("uid"); target != "" {
		if !user.IsAdmin() {
			common.ErrorStrResp(c, "Administrator required", 403)
			return nil
		}
		id, err := strconv.ParseUint(target, 10, strconv.IntSize)
		if err != nil || id == 0 {
			common.ErrorStrResp(c, "Invalid user ID", 400)
			return nil
		}
		user, err = db.GetUserById(uint(id))
		if err != nil {
			common.ErrorStrResp(c, "User not found", 404)
			return nil
		}
	}
	if user.IsGuest() {
		common.ErrorStrResp(c, "Guest users cannot own MCP keys", 403)
		return nil
	}
	return user
}

// Only advertise a configured client URL. Host headers and the listener are not
// reliable evidence of the externally reachable scheme, path or port.
func mcpEndpoint(raw string) *string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "\\#") {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if ip.IsUnspecified() || (u.Scheme != "https" && !(u.Scheme == "http" && (ip.IsLoopback() || u.Hostname() == "localhost"))) {
		return nil
	}
	endpoint := u.String()
	return &endpoint
}

func MCPCapabilities(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	c.Header("Cache-Control", "no-store")
	access, err := db.MCPAccessFor(owner)
	if err != nil {
		common.ErrorStrResp(c, "Unable to load MCP policy", 500)
		return
	}
	versions := []int{}
	quota, err := db.MCPQuotaFor(owner.ID, access.Quota)
	if err != nil {
		common.ErrorStrResp(c, "Unable to load MCP quota", 500)
		return
	}
	for _, v := range []int{0, 1} {
		if access.Allows(v) {
			versions = append(versions, v)
		}
	}
	cfg := conf.Conf.MCP
	enabled := cfg.Enable && (cfg.Port != -1 || cfg.SiteEndpoint)
	var endpoint *string
	if enabled {
		endpoint = mcpEndpoint(cfg.PublicURL)
		if cfg.SiteEndpoint && cfg.PublicURL == "" {
			endpoint = mcpEndpoint(strings.TrimRight(conf.Conf.SiteURL, "/") + "/mcp")
		}
	}
	state := "unavailable"
	if search.HasIndex() {
		state = "available"
	}
	var alerts *db.MCPKeyAlertRules
	if c.Param("uid") == "" && owner.IsAdmin() {
		rules, err := db.ReadMCPAlertRules(c.Request.Context())
		if err != nil {
			common.ErrorStrResp(c, "Unable to load MCP alert rules", 500)
			return
		}
		alerts = &rules
	}
	common.SuccessResp(c, gin.H{
		"site_key_alerts": alerts,
		"enabled":         enabled, "endpoint": endpoint, "port": cfg.Port,
		"policy_versions": versions, "search_state": state,
		"quota":      quota,
		"can_create": !owner.Disabled && len(versions) > 0, "key_management": true,
		"access_mode": access.Mode, "access_management": c.Param("uid") == "" && owner.IsAdmin(),
		"task_center":        c.Param("uid") == "",
		"connection_center":  c.Param("uid") == "",
		"site_keys":          c.Param("uid") == "" && owner.IsAdmin(),
		"site_stats":         c.Param("uid") == "" && owner.IsAdmin(),
		"site_audit_filters": c.Param("uid") == "" && owner.IsAdmin(),
		"document_formats":   mcp.DocumentFormats(),
		"operations":         access.Operations,
	})
}

func ListMCPKeys(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	keys, err := db.ListMCPKeys(owner.ID)
	if err != nil {
		common.ErrorStrResp(c, "Failed to list MCP keys", 500)
		return
	}
	access, err := db.MCPAccessFor(owner)
	if err != nil {
		common.ErrorStrResp(c, "Unable to load MCP policy", 500)
		return
	}
	infos := make([]mcp.KeyInfo, 0, len(keys))
	for _, key := range keys {
		infos = append(infos, mcp.DescribeAccess(c.Request.Context(), owner, key, access))
	}
	common.SuccessResp(c, infos)
}

func MCPDirectories(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	if !allowMCPKey(c, owner, 1, nil) {
		return
	}
	target := *owner
	dirs, err := mcp.Directories(c.Request.Context(), &target, c.DefaultQuery("path", "/"))
	if err != nil {
		common.ErrorStrResp(c, "Directory unavailable", 403)
		return
	}
	common.SuccessResp(c, dirs)
}

func CreateScopedMCPKey(c *gin.Context) { createMCPKey(c, true) }
func CreateMCPKey(c *gin.Context)       { createMCPKey(c, false) }

// Only an interactive login of the owner may see drafts and decide plans.
func MCPActivity(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	u := c.MustGet("user").(*model.User)
	claims, err := common.ParseToken(c.GetHeader("Authorization"))
	if err != nil || claims.Username != u.Username || u.IsGuest() || c.Param("uid") != "" {
		common.ErrorStrResp(c, "Owner login required", 403)
		return
	}
	before, err := strconv.ParseUint(c.DefaultQuery("before", "0"), 10, strconv.IntSize)
	if err != nil {
		common.ErrorStrResp(c, "Invalid cursor", 400)
		return
	}
	entries, next, err := mcp.ListActivity(u.ID, uint(before))
	if err != nil {
		common.ErrorStrResp(c, "Unable to load activity", 500)
		return
	}
	common.SuccessResp(c, gin.H{"entries": entries, "next": next})
}

func MCPPlans(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	u := c.MustGet("user").(*model.User)
	claims, err := common.ParseToken(c.GetHeader("Authorization"))
	if err != nil || claims.Username != u.Username || u.IsGuest() || c.Param("uid") != "" {
		common.ErrorStrResp(c, "Owner login required", 403)
		return
	}
	if c.Request.Method == http.MethodGet && c.Param("id") == "" {
		tasks, err := mcp.ListTasks(u.ID)
		if err != nil {
			common.ErrorStrResp(c, "Unable to load MCP tasks", 500)
			return
		}
		common.SuccessResp(c, tasks)
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		common.ErrorStrResp(c, "Invalid key", 400)
		return
	}
	key, err := db.ActiveScopedKey(u.ID, uint(id))
	if err != nil {
		common.ErrorStrResp(c, "Key unavailable", 404)
		return
	}
	if c.Request.Method == http.MethodGet {
		if task := c.Param("task"); task != "" {
			check, ok := mcp.VerifyPlan(c.Request.Context(), u.ID, key.ID, task)
			if !ok {
				common.ErrorStrResp(c, "Review unavailable", 404)
				return
			}
			common.SuccessResp(c, check)
			return
		}
		plans, err := mcp.ListPlansForTask(u.ID, key.ID, c.Query("task_id"))
		if err != nil {
			common.ErrorStrResp(c, "Unable to load MCP reviews", 500)
			return
		}
		common.SuccessResp(c, plans)
		return
	}
	p, ok := mcp.DecidePlan(c.Request.Context(), u.ID, key.ID, c.Param("task"), strings.HasSuffix(c.FullPath(), "/approve"), c.Query("operation"))
	if !ok {
		common.ErrorStrResp(c, "Review unavailable or workers busy. Refresh and check the task.", 409)
		return
	}
	mcp.LogActivity(u.ID, key.ID, "review", p.State, "")
	common.SuccessResp(c, p)
}

func EditMCPKey(c *gin.Context) {
	createMCPKey(c, false)
}

func updateID(c *gin.Context) (uint, uint, bool) {
	id, e := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	rev, r := strconv.ParseUint(c.Query("revision"), 10, strconv.IntSize)
	if e != nil || id == 0 || r != nil {
		common.ErrorStrResp(c, "Invalid key or revision", 400)
		return 0, 0, false
	}
	return uint(id), uint(rev), true
}

func saveMCPChange(c *gin.Context, key *model.MCPKey, stateOnly bool) {
	c.Header("Cache-Control", "no-store")
	if err := db.UpdateMCPKey(key, stateOnly); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ErrorStrResp(c, "Key changed or unavailable", 409)
		} else {
			common.ErrorStrResp(c, "Unable to update key", 500)
		}
		return
	}
	action := "edit"
	if stateOnly {
		action = "resume"
		if key.Paused {
			action = "pause"
		}
	}
	logKeyChange(c, key.UserID, key.ID, action)
	common.SuccessResp(c, nil)
}

func logKeyChange(c *gin.Context, owner, id uint, action string) {
	if c.Param("uid") != "" {
		action = "admin_" + action
	}
	mcp.LogActivity(owner, id, action, "succeeded", "")
}

func allowMCPKey(c *gin.Context, owner *model.User, version int, operations []string) bool {
	a, err := db.MCPAccessFor(owner)
	if err != nil {
		common.ErrorStrResp(c, "Unable to load MCP policy", 500)
		return false
	}
	if !a.Allows(version) || slices.ContainsFunc(operations, func(op string) bool { return !slices.Contains(a.Operations, op) }) {
		common.ErrorStrResp(c, "Denied by MCP policy", 403)
		return false
	}
	return true
}

func SetMCPKeyState(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	id, rev, ok := updateID(c)
	if !ok {
		return
	}
	var req struct {
		Paused  *bool `json:"paused"`
		Version *int  `json:"policy_version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Paused == nil || req.Version == nil || (*req.Version != 0 && *req.Version != 1) {
		common.ErrorStrResp(c, "Invalid key state", 400)
		return
	}
	if owner.Disabled && !*req.Paused {
		common.ErrorStrResp(c, "Account disabled", 403)
		return
	}
	if !*req.Paused && !allowMCPKey(c, owner, *req.Version, nil) {
		return
	}
	saveMCPChange(c, &model.MCPKey{ID: id, UserID: owner.ID, Revision: rev, PolicyVersion: *req.Version, Paused: *req.Paused}, true)
}

func createMCPKey(c *gin.Context, scoped bool) {
	editing := c.Request.Method == http.MethodPut
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	if owner.Disabled {
		common.ErrorStrResp(c, "Account disabled", 403)
		return
	}
	type basic struct {
		Label     string          `json:"label"`
		ExpiresAt json.RawMessage `json:"expires_at"`
	}
	var req struct {
		basic
		Version    int      `json:"policy_version"`
		Roots      []string `json:"roots"`
		Operations []string `json:"operations"`
	}
	if c.Request.ContentLength != 0 || scoped || editing {
		dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 65536))
		dec.DisallowUnknownFields()
		var dest any = &req.basic
		if scoped || editing {
			dest = &req
		}
		if dec.Decode(dest) != nil || dec.Decode(new(any)) != io.EOF || len([]rune(req.Label)) > 128 {
			common.ErrorStrResp(c, "Invalid key parameters", 400)
			return
		}
	}
	var expiry *time.Time
	if editing {
		scoped = req.Version == 1
		if len(req.ExpiresAt) == 0 || (!scoped && (req.Version != 0 || req.Operations != nil || req.Roots != nil)) {
			common.ErrorStrResp(c, "Invalid key parameters", 400)
			return
		}
	}
	if req.ExpiresAt != nil && json.Unmarshal(req.ExpiresAt, &expiry) != nil {
		common.ErrorStrResp(c, "Invalid expiry", 400)
		return
	}
	if expiry != nil {
		if !expiry.After(time.Now()) {
			common.ErrorStrResp(c, "Expiry must be in the future", 400)
			return
		}
		utc := expiry.UTC()
		expiry = &utc
	}
	key := &model.MCPKey{UserID: owner.ID, Label: strings.TrimSpace(req.Label), ExpiresAt: expiry}
	if scoped {
		key.PolicyVersion = 1
		slices.Sort(req.Operations)
		policy := model.MCPPolicy{
			Analyze:         slices.Contains(req.Operations, "analyze"),
			HashLocal:       slices.Contains(req.Operations, "hash_local"),
			ReadText:        slices.Contains(req.Operations, "read_text"),
			ReadLargeText:   slices.Contains(req.Operations, "read_large_text"),
			ReadDocument:    slices.Contains(req.Operations, "read_document"),
			RequestWrite:    slices.Contains(req.Operations, "request_write"),
			RequestMkdir:    slices.Contains(req.Operations, "request_mkdir"),
			RequestOrganize: slices.Contains(req.Operations, "request_organize"),
		}
		if req.Version != 1 || key.Label == "" || !slices.Equal(req.Operations, policy.Operations()) {
			common.ErrorStrResp(c, "Invalid policy", 400)
			return
		}
		if !allowMCPKey(c, owner, key.PolicyVersion, req.Operations) {
			return
		}
		target := *owner
		data, err := mcp.NewPolicy(c.Request.Context(), &target, req.Roots, policy)
		if err != nil {
			common.ErrorStrResp(c, "Invalid or inaccessible folders", 403)
			return
		}
		key.PolicyJSON = data
	} else if !allowMCPKey(c, owner, 0, nil) {
		return
	}
	if editing {
		id, rev, ok := updateID(c)
		if !ok {
			return
		}
		key.ID, key.Revision = id, rev
		saveMCPChange(c, key, false)
		return
	}
	token, err := db.CreateMCPKey(key)
	if err != nil {
		common.ErrorStrResp(c, "Failed to create MCP key", 500)
		return
	}
	c.Header("Cache-Control", "no-store")
	logKeyChange(c, owner.ID, key.ID, "create")
	common.SuccessResp(c, gin.H{"key": token, "metadata": mcp.Describe(c.Request.Context(), owner, *key)})
}

func RevokeMCPKey(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		common.ErrorStrResp(c, "Invalid key ID", 400)
		return
	}
	if err := db.RevokeMCPKey(owner.ID, uint(id)); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ErrorStrResp(c, "MCP key not found", 404)
		} else {
			common.ErrorStrResp(c, "Failed to revoke MCP key", 500)
		}
		return
	}
	logKeyChange(c, owner.ID, uint(id), "revoke")
	common.SuccessResp(c)
}
