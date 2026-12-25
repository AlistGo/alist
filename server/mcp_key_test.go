//go:build cgo

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/alist-org/alist/v3/drivers/local"
	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/mcp"
	"github.com/alist-org/alist/v3/server/middlewares"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMCPKeys(t *testing.T) {
	old := conf.Conf
	conf.Conf = conf.DefaultConfig()
	conf.Conf.TempDir = t.TempDir()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mcp.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	db.Init(database)
	t.Cleanup(func() {
		op.ClearRoleCache()
		op.ClearUserCache()
		op.SettingCacheUpdate()
		db.Close()
		conf.Conf = old
	})

	role := &model.Role{ID: 104, Name: "agent", PermissionScopes: []model.PermissionEntry{
		{Path: "/agentfile", Permission: 1<<common.PermMCPAccess | 1<<common.PermMCPManage | 1<<common.PermWrite | 1<<common.PermRemove | 1<<common.PermMove | 1<<common.PermCopy},
		{Path: "/other", Permission: 1 << common.PermWrite},
	}}
	require.NoError(t, db.CreateRole(role))
	require.NoError(t, db.CreateRole(&model.Role{ID: model.ADMIN, Name: "admin"}))
	require.NoError(t, db.CreateRole(&model.Role{ID: model.GUEST, Name: "guest"}))
	require.NoError(t, op.SaveSettingItem(&model.SettingItem{Key: conf.Token, Value: "test-static-admin"}))
	agent := &model.User{Username: "agent", Role: model.Roles{104}, BasePath: "/"}
	admin := &model.User{Username: "admin", Role: model.Roles{model.ADMIN}, BasePath: "/"}
	guest := &model.User{Username: "guest", Role: model.Roles{model.GUEST}, BasePath: "/"}
	for _, user := range []*model.User{agent, admin, guest} {
		require.NoError(t, db.CreateUser(user))
	}

	// Exercise the same handlers and parameter binding as both management routes.
	router := gin.New()
	router.Use(middlewares.Auth)
	mcpKeys(router.Group("/me/mcp-keys", middlewares.AuthNotGuest))
	mcpKeys(router.Group("/admin/user/:uid/mcp-keys", middlewares.AuthAdmin))
	jwt, err := common.GenerateToken(agent)
	require.NoError(t, err)
	const staticToken = "test-static-admin"
	api := func(auth, method, path, body string, code int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var resp common.Resp[json.RawMessage]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, code, resp.Code, resp.Message)
		if method == "POST" && code == 200 {
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		}
		return string(resp.Data)
	}
	const mine = "/me/mcp-keys"
	target := fmt.Sprintf("/admin/user/%d/mcp-keys", agent.ID)
	api("", "POST", mine, "{}", 403)
	api(jwt, "GET", target, "", 403)
	api(jwt, "POST", mine, `{"expires_at":"2000-01-01T00:00:00Z"}`, 400)
	var created struct {
		Key      string
		Metadata model.MCPKey
	}
	require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine, `{"label":"host"}`, 200)), &created))
	api(created.Key, "GET", mine, "", 401)
	require.True(t, strings.HasPrefix(created.Key, model.MCPKeyPrefix))
	require.Nil(t, created.Metadata.ExpiresAt)
	var stored model.MCPKey
	require.NoError(t, database.First(&stored).Error)
	require.Len(t, stored.Hash, 64)
	listing := api(staticToken, "GET", target, "", 200)
	require.Contains(t, listing, "host")
	require.NotContains(t, listing, created.Key)
	require.NotContains(t, listing, stored.Hash)
	suffix := fmt.Sprintf("/%d", stored.ID)
	api(staticToken, "DELETE", mine+suffix, "", 404)

	root := t.TempDir()
	for _, name := range []string{"agentfile", "other", "agentfile2"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0700))
	}
	addition, err := json.Marshal(map[string]string{"root_folder_path": root})
	require.NoError(t, err)
	id, err := op.CreateStorage(t.Context(), model.Storage{MountPath: "/", Driver: "Local", Addition: string(addition)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, op.DisableStorage(context.Background(), id)) })

	handler := mcp.NewHTTPHandler()
	initReq := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Authorization", created.Key)
	initResp := httptest.NewRecorder()
	handler.ServeHTTP(initResp, initReq)
	session := initResp.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, session, initResp.Body.String())
	call := func(token, tool, args string, wantError bool) string {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"%s","arguments":%s}}`, tool, args)
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", token)
		req.Header.Set("Mcp-Session-Id", session)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var response struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response), w.Body.String())
		require.Len(t, response.Result.Content, 1, w.Body.String())
		text := response.Result.Content[0].Text
		require.Equal(t, wantError, response.Result.IsError, text)
		return text
	}
	token := "Bearer " + created.Key
	const rootArgs = `{"path":"/"}`
	files := call(token, "fs_list", rootArgs, false)
	require.Contains(t, files, `"total":1`)
	require.Contains(t, files, `"name":"agentfile"`)
	require.NotContains(t, files, "other")
	require.NoError(t, database.First(&stored).Error)
	require.NotNil(t, stored.LastUsedAt)
	call(created.Key, "fs_get", `{"path":"/other"}`, true)
	call(token, "fs_search", `{"path":"/other","keywords":"abc"}`, true)
	call(token, "fs_upload", `{"path":"/other/doc","content_base64":"YQ=="}`, true)
	require.Contains(t, call(token, "fs_upload", `{"path":"/agentfile/doc","local_path":"test"}`, true), "content_base64")
	call(token, "fs_upload", `{"path":"/agentfile/doc","content_base64":"YQ=="}`, false)
	doc := filepath.Join(root, "agentfile", "doc")
	require.FileExists(t, doc)
	for _, tool := range []string{"fs_copy", "fs_move"} {
		call(token, tool, `{"src_dir":"/agentfile","dst_dir":"/other","names":["doc"]}`, true)
	}
	call(token, "fs_rename", `{"path":"/agentfile/doc","name":"new"}`, true)
	call(token, "fs_remove", `{"dir":"/agentfile","names":["doc"]}`, false)
	require.NoFileExists(t, doc)
	role.PermissionScopes[0].Permission = 1 << common.PermMCPAccess
	require.NoError(t, op.UpdateRole(role))
	require.Contains(t, call(token, "fs_mkdir", `{"path":"/agentfile/new"}`, true), "MCP manage")
	call(jwt, "fs_list", rootArgs, false)
	call(staticToken, "fs_list", rootArgs, false)
	agent.Disabled = true
	require.NoError(t, db.UpdateUser(agent))
	require.Equal(t, "authentication required", call(token, "fs_list", rootArgs, true))
	agent.Disabled = false
	require.NoError(t, db.UpdateUser(agent))
	api(staticToken, "DELETE", target+suffix, "", 200)
	require.Equal(t, "authentication required", call(token, "fs_list", rootArgs, true))

	// Admin-owned keys still need the MCP manage bit, absent from the default admin mask.
	adminKey, err := db.CreateMCPKey(&model.MCPKey{UserID: admin.ID})
	require.NoError(t, err)
	require.Contains(t, call(adminKey, "fs_mkdir", `{"path":"/new"}`, true), "MCP manage")
	past := time.Now().Add(-time.Hour)
	expired, err := db.CreateMCPKey(&model.MCPKey{UserID: agent.ID, ExpiresAt: &past})
	require.NoError(t, err)
	require.Equal(t, "authentication required", call(expired, "fs_list", rootArgs, true))
	require.NoError(t, db.DeleteUserById(agent.ID))
	keys, err := db.ListMCPKeys(agent.ID)
	require.NoError(t, err)
	require.Empty(t, keys)
}
