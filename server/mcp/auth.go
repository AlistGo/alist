package mcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/setting"
	"github.com/alist-org/alist/v3/server/common"
	log "github.com/sirupsen/logrus"
)

type ctxKey string

const userKey ctxKey = "user"
const adminBypassKey ctxKey = "adminBypass"
const stdioKey ctxKey = "stdio"
const identityKey ctxKey = "identity"
const deniedKey ctxKey = "accessDenied"
const quotaKey ctxKey = "callQuota"

func identity(ctx context.Context) *model.MCPKey {
	key, _ := ctx.Value(identityKey).(*model.MCPKey)
	return key
}

// HTTPContextFunc authenticates each request, including requests in an existing session.
// Runs before session validation for all Streamable HTTP methods.
func HTTPContextFunc(ctx context.Context, r *http.Request) context.Context {
	token := strings.TrimSpace(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-API-Key"))
		if token != "" && !strings.HasPrefix(token, model.MCPKeyPrefix) {
			return ctx
		}
	}
	if token == "" {
		token = r.URL.Query().Get("token")
		// Keep legacy query tokens, but never accept long-lived keys in URLs.
		if strings.HasPrefix(token, model.MCPKeyPrefix) {
			return ctx
		}
	} else if scheme, value, ok := strings.Cut(token, " "); ok && strings.EqualFold(scheme, "Bearer") {
		token = strings.TrimSpace(value)
	}

	if strings.HasPrefix(token, model.MCPKeyPrefix) || strings.HasPrefix(token, delegatedPrefix) {
		var grant *db.MCPGrant
		var err error
		if strings.HasPrefix(token, delegatedPrefix) {
			if ctx.Value(siteContext{}) != true {
				return ctx
			}
			grant, err = delegatedGrant(token)
		} else {
			grant, err = db.ResolveMCPGrant(token)
		}
		if errors.Is(err, db.ErrMCPAccessDenied) {
			return context.WithValue(ctx, deniedKey, true)
		}
		if err != nil || loadRoles(grant.User) != nil {
			return ctx
		}
		user, key := grant.User, grant.Key
		ctx = context.WithValue(ctx, quotaKey, grant.Access.Quota)
		ctx = context.WithValue(ctx, identityKey, key)
		if key.PolicyVersion == 1 {
			p, unavailable := effectiveRoots(ctx, user, key)
			if p == nil || len(p.Roots) == 0 {
				return ctx
			}
			grant.Access.Restrict(p)
			ctx = context.WithValue(ctx, policyKey, p)
			if unavailable > 0 {
				ctx = context.WithValue(ctx, partialKey, true)
			}
		}
		return context.WithValue(ctx, userKey, user)
	}
	user, err := authenticateToken(token)
	if err != nil {
		log.Debugf("MCP auth failed: %v", err)
		return ctx
	}

	access, err := db.MCPAccessFor(user)
	if err != nil || !access.Allows(0) {
		return context.WithValue(ctx, deniedKey, true)
	}
	ctx = context.WithValue(ctx, quotaKey, access.Quota)
	if user.IsAdmin() {
		ctx = context.WithValue(ctx, adminBypassKey, true)
	}
	return context.WithValue(ctx, userKey, user)
}

func legacyAllowed(u *model.User) bool {
	a, err := db.MCPAccessFor(u)
	return err == nil && a.Allows(0)
}

// The built-in account lookups cache pointers. Reload membership for MCP
// and populate role details on a request-local value.
func builtinAccount(admin bool) (*model.User, error) {
	lookup := op.GetGuest
	if admin {
		lookup = op.GetAdmin
	}
	cached, err := lookup()
	if err != nil {
		return nil, err
	}
	u, err := db.GetUserById(cached.ID)
	if err != nil || u.Disabled || (admin && !u.IsAdmin()) || (!admin && (!u.IsGuest() || u.IsAdmin())) {
		return nil, db.ErrMCPAccessDenied
	}
	if err := loadRoles(u); err != nil {
		return nil, err
	}
	return u, nil
}

func authenticateToken(token string) (*model.User, error) {
	// Check admin static token
	if token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(setting.GetStr(conf.Token))) == 1 {
		return builtinAccount(true)
	}

	// No token: guest
	if token == "" {
		return builtinAccount(false)
	}

	// JWT token
	claims, err := common.ParseToken(token)
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}

	user, err := db.GetUserByName(claims.Username)
	if err != nil {
		return nil, fmt.Errorf("user not found: %w", err)
	}

	if claims.PwdTS != user.PwdTS {
		return nil, fmt.Errorf("password has been changed")
	}
	if user.Disabled {
		return nil, fmt.Errorf("user is disabled")
	}

	if err := loadRoles(user); err != nil {
		return nil, err
	}
	return user, nil
}

func loadRoles(user *model.User) error {
	roles := make([]model.Role, 0, len(user.Role))
	for _, id := range user.Role {
		role, err := op.GetRole(uint(id))
		if err != nil {
			return fmt.Errorf("failed to load roles: %w", err)
		}
		roles = append(roles, *role)
	}
	user.RolesDetail = roles
	return nil
}

// resolveUser extracts the authenticated user from context.
func resolveUser(ctx context.Context) (*model.User, error) {
	user, ok := ctx.Value(userKey).(*model.User)
	if !ok || user == nil {
		return nil, fmt.Errorf("authentication required")
	}
	return user, nil
}

// buildFsContext resolves path and sets meta in context for fs operations.
func buildFsContext(ctx context.Context, user *model.User, path string) (context.Context, string, error) {
	reqPath, err := user.JoinPath(path)
	if err != nil {
		return ctx, "", err
	}
	meta, _ := op.GetNearestMeta(reqPath)
	ctx = context.WithValue(ctx, "meta", meta)
	ctx = context.WithValue(ctx, "user", user)
	return ctx, reqPath, nil
}

// checkAccess checks if user can access the path (read).
func checkAccess(ctx context.Context, user *model.User, reqPath string) error {
	return checkRead(ctx, user, reqPath, false)
}

// Only listings may traverse ancestors of an MCP scope.
func checkRead(ctx context.Context, user *model.User, reqPath string, browse bool) error {
	meta, err := op.GetNearestMeta(reqPath)
	if err != nil && !errors.Is(err, errs.MetaNotFound) {
		return fmt.Errorf("permission denied")
	}
	if !common.CanAccessWithRoles(user, meta, reqPath, "") {
		return fmt.Errorf("permission denied")
	}
	perm := common.MergeRolePermissions(user, reqPath)
	if ctx.Value(adminBypassKey) != true && !common.HasPermission(perm, common.PermMCPAccess) {
		if browse && common.HasChildPermission(user, reqPath, common.PermMCPAccess) {
			return nil
		}
		return fmt.Errorf("MCP access not permitted")
	}
	return nil
}

// checkManage checks if user can perform write operations via MCP.
func checkManage(ctx context.Context, user *model.User, reqPath string, permBit uint) error {
	if policy(ctx) != nil {
		return fmt.Errorf("permission denied")
	}
	if err := checkAccess(ctx, user, reqPath); err != nil {
		return err
	}
	if ctx.Value(adminBypassKey) == true {
		return nil
	}
	perm := common.MergeRolePermissions(user, reqPath)
	if !common.HasPermission(perm, common.PermMCPManage) {
		return fmt.Errorf("MCP manage not permitted")
	}
	if !common.HasPermission(perm, permBit) {
		return fmt.Errorf("permission denied for this operation")
	}
	return nil
}

// UserContextFunc returns an HTTPContextFunc that injects a specific user (for STDIO mode).
func userContextMiddleware(user *model.User) func(ctx context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		ctx = context.WithValue(ctx, stdioKey, true)
		ctx = context.WithValue(ctx, adminBypassKey, user.IsAdmin())
		return context.WithValue(ctx, userKey, user)
	}
}

// A stdio connection can stay open across policy edits and role changes.
func currentStdio(ctx context.Context) context.Context {
	if ctx.Value(stdioKey) != true {
		return ctx
	}
	initial, err := resolveUser(ctx)
	if err != nil {
		return context.WithValue(ctx, deniedKey, true)
	}
	u, err := db.GetUserById(initial.ID)
	if err != nil || u.Disabled || loadRoles(u) != nil {
		return context.WithValue(ctx, deniedKey, true)
	}
	access, err := db.MCPAccessFor(u)
	if err != nil || !access.Allows(0) {
		return context.WithValue(ctx, deniedKey, true)
	}
	ctx = context.WithValue(ctx, quotaKey, access.Quota)
	return userContextMiddleware(u)(ctx)
}

// resolveUserForStdio resolves a user by username for STDIO mode.
func resolveUserForStdio(username string) (*model.User, error) {
	username = strings.TrimSpace(username)
	if username == "" || username == "admin" {
		return builtinAccount(true)
	}
	user, err := db.GetUserByName(username)
	if err != nil {
		return nil, fmt.Errorf("user %q not found: %w", username, err)
	}
	if user.Disabled {
		return nil, fmt.Errorf("user %q is disabled", username)
	}
	if err := loadRoles(user); err != nil {
		return nil, err
	}
	return user, nil
}
