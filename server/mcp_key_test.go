//go:build cgo

package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"golang.org/x/oauth2"
	"net/http/httptest"
	"net/url"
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
	"github.com/alist-org/alist/v3/internal/search"
	_ "github.com/alist-org/alist/v3/internal/search/db_non_full_text"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/handles"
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
	mcpKeys(router.Group("/me/mcp-keys", middlewares.AuthNotGuest), true)
	mcpKeys(router.Group("/admin/user/:uid/mcp-keys", middlewares.AuthAdmin), false)
	router.GET("/admin/mcp-audit", middlewares.AuthAdmin, handles.MCPAudit)
	router.GET("/admin/mcp-keys", middlewares.AuthAdmin, handles.ListAdminMCPKeys)
	router.PUT("/admin/mcp-keys/alert-rules", middlewares.AuthAdmin, handles.SaveMCPAlertRules)
	router.PUT("/admin/mcp-keys/alert-review", middlewares.AuthAdmin, handles.ReviewMCPAlerts)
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
	cfg := &conf.Conf.MCP
	require.Contains(t, api(jwt, "GET", mine+"/capabilities", "", 200), `"enabled":false`)
	cfg.Enable = true
	cfg.SiteEndpoint = true
	cfg.Port = -1
	conf.Conf.SiteURL = "https://example.com/alist/"
	require.Contains(t, api(jwt, "GET", mine+"/capabilities", "", 200), "https://example.com/alist/mcp")
	cfg.Port = 5248
	cfg.PublicURL = "https://example.com/mcp?token=test"
	require.Contains(t, api(jwt, "GET", mine+"/capabilities", "", 200), `"endpoint":null`)
	cfg.PublicURL = "https://example.com/alist/mcp"
	require.Contains(t, api(staticToken, "GET", target+"/capabilities", "", 200), cfg.PublicURL)
	api(jwt, "GET", target+"/capabilities", "", 403)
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
	t.Run("site", func(t *testing.T) {
		handler := mcp.NewSiteHandler()
		for _, tc := range []struct {
			auth, origin string
			status       int
		}{
			{"", "", 401}, {staticToken, "", 401}, {"Bearer " + jwt, "", 401}, {"Bearer " + created.Key, "https://other.example.com", 403}, {"Bearer " + created.Key, "https://example.com", 200},
		} {
			req := httptest.NewRequest("POST", "/alist/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", tc.auth)
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code)
		}
	})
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
	call(token, "fs_get", `{"path":"/other"}`, true)
	require.NoError(t, database.First(&stored).Error)
	require.NotNil(t, stored.LastUsedAt)
	require.Nil(t, stored.LastCallAt)
	const rootArgs = `{"path":"/"}`
	files := call(token, "fs_list", rootArgs, false)
	require.Contains(t, files, `"total":1`)
	require.Contains(t, files, `"name":"agentfile"`)
	require.NotContains(t, files, "other")
	require.NoError(t, database.First(&stored).Error)
	require.NotNil(t, stored.LastUsedAt)
	require.NotNil(t, stored.LastCallAt)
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
	t.Run("scoped", func(t *testing.T) {
		original := session
		defer func() { session = original }()
		api(jwt, "POST", mine, `{"roots":["/agentfile"]}`, 400)
		api(jwt, "POST", mine+"/scoped", `{"label":"bad","policy_version":1,"operations":["browse"],"roots":["/other"]}`, 403)
		api(jwt, "POST", mine+"/scoped", `{"label":"bad","policy_version":1,"operations":["browse","write"],"roots":["/agentfile"]}`, 400)
		dirs := api(jwt, "GET", mine+"/directories", "", 200)
		require.Contains(t, dirs, `"path":"/agentfile"`)
		require.NotContains(t, dirs, "agentfile2")
		project := filepath.Join(root, "agentfile", "project")
		require.NoError(t, os.Mkdir(project, 0700))
		require.NoError(t, os.Mkdir(filepath.Join(root, "agentfile", "project2"), 0700))
		second := t.TempDir()
		addition, _ := json.Marshal(map[string]string{"root_folder_path": second})
		mount, err := op.CreateStorage(t.Context(), model.Storage{MountPath: "/agentfile/backup", Driver: "Local", Addition: string(addition)})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, op.DisableStorage(context.Background(), mount)) })
		doc := filepath.Join(project, "report.md")
		require.NoError(t, os.WriteFile(doc, []byte(strings.Repeat("x", 65535)+"周报"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(second, "report.md"), []byte("second"), 0600))
		cfg := `{"label":"test","policy_version":1,"operations":["browse","read_text"],"roots":["/agentfile/project","/agentfile/backup"]}`
		var item struct {
			Key      string
			Metadata model.MCPKey
		}
		require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", cfg, 200)), &item))
		require.Equal(t, 1, item.Metadata.PolicyVersion)
		_, err = db.ResolveMCPKey(item.Key)
		require.Error(t, err)
		require.NotContains(t, api(jwt, "GET", mine, "", 200), root)
		rpc := func(token, method, sid string) *httptest.ResponseRecorder {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"%s","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, method)
			req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Mcp-Session-Id", sid)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			return w
		}
		session = rpc(item.Key, "initialize", "").Header().Get("Mcp-Session-Id")
		require.NotEmpty(t, session)
		tools := rpc(item.Key, "tools/list", session).Body.String()
		require.Contains(t, tools, "fs_read_text")
		require.NotContains(t, tools, "fs_read_document")
		t.Run("manage active connection", func(t *testing.T) {
			p := fmt.Sprintf("%s/%d", mine, item.Metadata.ID)
			api(jwt, "PUT", p, `{"label":"oops","expires_at":null}`, 400)
			api(jwt, "PUT", p+"?revision=0", `{"label":"oops","expires_at":null}`, 409)
			api(jwt, "PUT", p+"/state?revision=0", `{"paused":true,"policy_version":1}`, 200)
			require.Equal(t, 401, rpc(item.Key, "tools/list", session).Code)
			api(jwt, "PUT", p+"/state?revision=0", `{"paused":false,"policy_version":1}`, 409)
			api(jwt, "PUT", p+"/state?revision=1", `{"paused":false,"policy_version":1}`, 200)
			api(jwt, "PUT", p+"?revision=2", `{"policy_version":1,"roots":["/agentfile/project"],"operations":["browse"],"label":"renamed","expires_at":null}`, 200)
			require.NotContains(t, rpc(item.Key, "tools/list", session).Body.String(), "fs_read_text")
			call(item.Key, "fs_get", `{"path":"/agentfile/backup/report.md"}`, true)
			require.Contains(t, api(jwt, "GET", mine, "", 200), "renamed")
			api(jwt, "PUT", p+"?revision=3", strings.Replace(cfg, "{", `{"expires_at":null,`, 1), 200)
			require.Contains(t, rpc(item.Key, "tools/list", session).Body.String(), "fs_read_text")
		})
		require.NotContains(t, tools, "fs_download_url")
		require.NotContains(t, tools, "fs_upload")
		require.Equal(t, 404, rpc(item.Key, "tools/list", original).Code)
		require.Equal(t, 404, rpc(created.Key, "tools/list", session).Code)
		listing := call(item.Key, "fs_list", `{"path":"/agentfile"}`, false)
		require.Contains(t, listing, `"total":2`)
		require.NotContains(t, listing, "project2")
		call(item.Key, "fs_get", `{"path":"/agentfile/project2"}`, true)
		call(item.Key, "fs_remove", `{"dir":"/agentfile/project","names":["report.md"]}`, true)
		const fileArgs = `{"path":"/agentfile/project/report.md"}`
		call(item.Key, "fs_download_url", fileArgs, true)
		call(item.Key, "fs_list", `{"path":"/","page":1.5}`, true)
		call(item.Key, "fs_list", `{"path":"/","refresh":true}`, true)
		require.NoError(t, os.WriteFile(filepath.Join(project, "binary.txt"), []byte{0, 1, 2}, 0600))
		call(item.Key, "fs_read_text", `{"path":"/agentfile/project/binary.txt"}`, true)
		require.NoError(t, os.WriteFile(filepath.Join(project, "large.txt"), make([]byte, (2<<20)+1), 0600))
		call(item.Key, "fs_read_text", `{"path":"/agentfile/project/large.txt"}`, true)
		const query = `{"path":"/","keywords":"report"}`
		require.Contains(t, call(item.Key, "fs_search", query, true), "SEARCH_UNAVAILABLE")
		require.NoError(t, search.Init("database_non_full_text"))
		t.Cleanup(func() { require.NoError(t, search.Init("none")) })
		for _, dir := range []string{"project", "project2", "backup"} {
			require.NoError(t, db.CreateSearchNode(&model.SearchNode{Parent: "/agentfile/" + dir, Name: "report.md"}))
		}
		results := call(item.Key, "fs_search", query, false)
		require.Contains(t, results, "/agentfile/project/report.md")
		require.Contains(t, results, "/agentfile/backup/report.md")
		require.Contains(t, results, "https://example.com/alist/agentfile/backup/report.md")
		require.NotContains(t, results, "project2")
		t.Run("large index and ranged UTF-8 text", func(t *testing.T) {
			previous := session
			defer func() { session = previous }()
			var k struct {
				Key      string
				Metadata model.MCPKey
			}
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", strings.Replace(cfg, "read_text", `read_text","read_large_text","analyze","hash_local`, 1), 200)), &k))
			session = rpc(k.Key, "initialize", "").Header().Get("Mcp-Session-Id")
			require.NotEmpty(t, session)
			bulk := filepath.Join(project, "bulk")
			require.NoError(t, os.Mkdir(bulk, 0700))
			rows := make([]model.SearchNode, 1002)
			for i := range rows {
				rows[i] = model.SearchNode{Parent: "/agentfile/project/bulk", Name: fmt.Sprintf("bulk-%04d.bin", i)}
				// An orphaned index entry must not cause the final batch to be lost.
				if i != 42 {
					require.NoError(t, os.WriteFile(filepath.Join(bulk, rows[i].Name), nil, 0600))
				}
			}
			require.NoError(t, db.BatchCreateSearchNodes(&rows))
			_, total, err := db.SearchNode(model.SearchReq{Parent: "/agentfile/project", Keywords: "bulk", PageReq: model.PageReq{Page: 1, PerPage: 1000}}, false)
			require.NoError(t, err)
			require.Equal(t, int64(len(rows)), total)
			args := map[string]any{"path": "/agentfile/project", "keywords": "bulk", "per_page": 100}
			seen := map[string]bool{}
			for i := 0; i < 11; i++ {
				raw, _ := json.Marshal(args)
				var page struct {
					Content []struct{ Path string }
					Next    string `json:"next_cursor"`
					Window  int
				}
				require.NoError(t, json.Unmarshal([]byte(call(k.Key, "fs_search", string(raw), false)), &page))
				for _, row := range page.Content {
					require.False(t, seen[row.Path])
					seen[row.Path] = true
				}
				if i < 10 {
					require.NotEmpty(t, page.Next, "window %d page %d rows %d seen %d", page.Window, i+1, len(page.Content), len(seen))
					args["cursor"] = page.Next
				} else {
					require.Empty(t, page.Next)
					require.Equal(t, 2, page.Window)
				}
			}
			require.Len(t, seen, len(rows)-1)
			require.False(t, seen["/agentfile/project/bulk/bulk-0042.bin"])
			require.True(t, seen["/agentfile/project/bulk/bulk-1001.bin"])
			const file = "/agentfile/project/ranged.txt"
			large := filepath.Join(project, "ranged.txt")
			require.NoError(t, os.WriteFile(large, []byte(strings.Repeat("a", 1023)+"🌱中文"+strings.Repeat("b", 2<<20)), 0600))
			var chunk struct {
				Text   string
				Next   string `json:"next_cursor"`
				Offset int
			}
			read := func(cursor string, bad bool) string {
				raw, _ := json.Marshal(map[string]any{"path": file, "max_bytes": 1024, "cursor": cursor})
				return call(k.Key, "fs_read_text", string(raw), bad)
			}
			require.NoError(t, json.Unmarshal([]byte(read("", false)), &chunk))
			require.Len(t, chunk.Text, 1023)
			require.NotEmpty(t, chunk.Next)
			require.NoError(t, json.Unmarshal([]byte(read(chunk.Next, false)), &chunk))
			require.Equal(t, 1023, chunk.Offset)
			require.True(t, strings.HasPrefix(chunk.Text, "🌱中文"))
			require.NoError(t, os.Truncate(large, (2<<20)+100))
			require.Contains(t, read(chunk.Next, true), "FILE_CHANGED")
			api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, k.Metadata.ID), "", 200)
		})
		t.Run("navigation, analysis, delegation and rotation", func(t *testing.T) {
			saved := session
			defer func() { session = saved }()
			var k struct {
				Key      string
				Metadata model.MCPKey
			}
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", strings.Replace(cfg, "read_text", `read_text","analyze`, 1), 200)), &k))
			session = rpc(k.Key, "initialize", "").Header().Get("Mcp-Session-Id")
			require.NotEmpty(t, session)
			for method, capability := range map[string]string{"resources/list": "alist://connection", "prompts/list": "alist_search", "tools/list": "fs_search_content"} {
				require.Contains(t, rpc(k.Key, method, session).Body.String(), capability)
			}
			for _, tool := range []string{"fs_list", "fs_search"} {
				args := map[string]any{"path": "/agentfile", "per_page": 1}
				if tool == "fs_search" {
					args["keywords"] = "report"
				}
				invoke := func(bad bool) string { b, _ := json.Marshal(args); return call(k.Key, tool, string(b), bad) }
				var result struct {
					Next string `json:"next_cursor"`
				}
				first := invoke(false)
				require.NoError(t, json.Unmarshal([]byte(first), &result))
				require.NotEmpty(t, result.Next, first)
				args["cursor"] = result.Next
				require.NotEqual(t, first, invoke(false))
				args["path"] = "/agentfile/backup"
				require.Contains(t, invoke(true), "INVALID_CURSOR")
				args["path"] = "/agentfile"
				args["cursor"] = result.Next + "a"
				require.Contains(t, invoke(true), "INVALID_CURSOR")
			}
			require.Contains(t, call(k.Key, "fs_search_content", `{"path":"/","keywords":"周报"}`, false), "report.md")
			require.Contains(t, call(k.Key, "fs_search_content", `{"path":"/agentfile/project2","keywords":"周报"}`, true), "NOT_FOUND")
			for _, tool := range []string{"fs_directory_usage", "fs_largest_files", "fs_find_duplicates"} {
				require.Contains(t, call(k.Key, tool, `{"path":"/"}`, false), "coverage")
				call(k.Key, tool, `{"path":"/agentfile/project2"}`, true)
			}
			call(k.Key, "fs_find_duplicates", `{"verify_local":true}`, true)
			api(staticToken, "GET", mine+"/notifications", "", 403)
			require.NotContains(t, api(jwt, "GET", mine+"/notifications", "", 200), project)
			previousURL, previous := conf.Conf.SiteURL, conf.Conf.MCP
			defer func() { conf.Conf.SiteURL, conf.Conf.MCP = previousURL, previous }()
			conf.Conf.SiteURL = "https://example.com"
			conf.Conf.MCP = conf.MCP{Enable: true, SiteEndpoint: true, OAuthClientID: "desktop", OAuthRedirect: "http://127.0.0.1:4000/callback"}
			public := gin.New()
			mcp.RegisterOAuth(public.Group(""))
			siteHandler := mcp.NewSiteHandler()
			public.POST("/mcp", gin.WrapH(siteHandler))
			send := func(method, path, body, auth string, code int) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				if path == "/mcp" {
					r.Header.Set("Content-Type", "application/json")
				} else {
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				if auth != "" {
					r.Header.Set("Authorization", "Bearer "+auth)
				}
				w := httptest.NewRecorder()
				public.ServeHTTP(w, r)
				require.Equal(t, code, w.Code)
				return w
			}
			require.Contains(t, send("POST", "/mcp", "", "", 401).Header().Get("WWW-Authenticate"), "resource_metadata")
			send("GET", "/.well-known/oauth-protected-resource/mcp", "", "", 200)
			send("GET", "/.well-known/oauth-authorization-server", "", "", 200)
			verifier := oauth2.GenerateVerifier()
			v := url.Values{"client_id": {"desktop"}, "redirect_uri": {conf.Conf.MCP.OAuthRedirect}, "response_type": {"code"}, "resource": {"https://example.com/mcp"}, "code_challenge_method": {"S256"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "state": {"state"}}
			send("GET", "/oauth/authorize?"+v.Encode()+"&client_id=unexpected", "", "", 400)
			v.Set("redirect_uri", "https://untrusted.example")
			send("GET", "/oauth/authorize?"+v.Encode(), "", "", 400)
			v.Set("redirect_uri", conf.Conf.MCP.OAuthRedirect)
			response := send("GET", "/oauth/authorize?"+v.Encode(), "", "", 302)
			loc, err := url.Parse(response.Header().Get("Location"))
			require.NoError(t, err)
			handle := loc.Query().Get("mcp_consent")
			require.NotEmpty(t, handle)
			consent := fmt.Sprintf(`{"request":"%s","key_id":%d,"revision":0,"decision":"allow"}`, handle, k.Metadata.ID)
			api(staticToken, "POST", mine+"/consent", consent, 403)
			var callback struct{ Location string }
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/consent", consent, 200)), &callback))
			api(jwt, "POST", mine+"/consent", consent, 400)
			loc, err = url.Parse(callback.Location)
			require.NoError(t, err)
			require.Equal(t, "state", loc.Query().Get("state"))
			tokenArgs := url.Values{"client_id": {"desktop"}, "redirect_uri": {conf.Conf.MCP.OAuthRedirect}, "grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "code_verifier": {verifier}, "resource": {"https://example.com/mcp"}}
			var grant struct {
				Token string `json:"access_token"`
			}
			require.NoError(t, json.Unmarshal(send("POST", "/oauth/token", tokenArgs.Encode(), "", 200).Body.Bytes(), &grant))
			require.NotEmpty(t, grant.Token)
			send("POST", "/oauth/token", tokenArgs.Encode(), "", 400)
			const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
			send("POST", "/mcp", initBody, grant.Token, 200)
			rotate := fmt.Sprintf("%s/%d/rotate?revision=", mine, k.Metadata.ID)
			api(staticToken, "POST", rotate+"0", `{"grace":true}`, 403)
			var replacement struct{ Key string }
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", rotate+"0", `{"grace":true}`, 200)), &replacement))
			require.NotEmpty(t, replacement.Key)
			send("POST", "/mcp", initBody, grant.Token, 401)
			send("POST", "/mcp", initBody, k.Key, 200)
			send("POST", "/mcp", initBody, replacement.Key, 200)
			api(jwt, "POST", rotate+"0", `{"grace":true}`, 409)
			api(jwt, "POST", rotate+"1", `{"grace":false}`, 200)
			send("POST", "/mcp", initBody, k.Key, 401)
			send("POST", "/mcp", initBody, replacement.Key, 401)
			api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, k.Metadata.ID), "", 200)
		})
		var first struct {
			Text   string
			Cursor string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal([]byte(call(item.Key, "fs_read_text", fileArgs, false)), &first))
		require.Len(t, first.Text, 65535)
		t.Run("private call history", func(t *testing.T) {
			api(staticToken, "GET", mine+"/activity", "", 403)
			events := api(jwt, "GET", mine+"/activity", "", 200)
			require.Contains(t, events, "fs_read_text")
			require.Contains(t, events, "/agentfile/project/report.md")
			require.Contains(t, events, `"outcome":"denied"`)
			require.NotContains(t, events, "project2")
			require.NotContains(t, events, item.Key)
			require.NotContains(t, events, strings.Repeat("x", 30))
			require.NotContains(t, events, "content_base64")
			var row model.MCPActivity
			require.NoError(t, database.Where("action = ? AND outcome = ?", "fs_read_text", "succeeded").Last(&row).Error)
			require.NotEmpty(t, row.Location)
			require.NotContains(t, string(row.Location), "report.md")
			other, err := common.GenerateToken(admin)
			require.NoError(t, err)
			require.NotContains(t, api(other, "GET", mine+"/activity", "", 200), "report.md")
		})
		next := fmt.Sprintf(`{"path":"/agentfile/project/report.md","cursor":"%s"}`, first.Cursor)
		require.Contains(t, call(item.Key, "fs_read_text", next, false), "周报")
		require.NoError(t, os.WriteFile(doc, []byte("changed"), 0600))
		require.Contains(t, call(item.Key, "fs_read_text", next, true), "FILE_CHANGED")
		t.Run("document access is independent", func(t *testing.T) {
			old := session
			defer func() { session = old }()
			var buf bytes.Buffer
			z := zip.NewWriter(&buf)
			w, e := z.Create("word/document.xml")
			require.NoError(t, e)
			_, e = w.Write([]byte("<document><p><t>doc-body</t></p></document>"))
			require.NoError(t, e)
			require.NoError(t, z.Close())
			require.NoError(t, os.WriteFile(filepath.Join(project, "sample.docx"), buf.Bytes(), 0600))
			const args = `{"path":"/agentfile/project/sample.docx"}`
			require.NotContains(t, rpc(item.Key, "tools/list", session).Body.String(), "fs_read_document")
			call(item.Key, "fs_read_document", args, true)
			var docKey struct {
				Key      string
				Metadata model.MCPKey
			}
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", strings.Replace(cfg, "read_text", "read_document", 1), 200)), &docKey))
			session = rpc(docKey.Key, "initialize", "").Header().Get("Mcp-Session-Id")
			tools := rpc(docKey.Key, "tools/list", session).Body.String()
			require.Contains(t, tools, "fs_read_document")
			require.NotContains(t, tools, "fs_read_text")
			call(docKey.Key, "fs_read_text", fileArgs, true)
			call(docKey.Key, "fs_read_document", fileArgs, true)
			call(docKey.Key, "fs_read_document", strings.Replace(args, "project", "project2", 1), true)
			require.Contains(t, call(docKey.Key, "fs_read_document", args, false), "doc-body")
			api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, docKey.Metadata.ID), "", 200)
		})
		var browse struct{ Key string }
		require.NoError(t, json.Unmarshal([]byte(api(staticToken, "POST", target+"/scoped", strings.Replace(cfg, `,"read_text"`, "", 1), 200)), &browse))
		require.Equal(t, 404, rpc(browse.Key, "tools/list", session).Code)
		api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, item.Metadata.ID), "", 200)
		require.NotEqual(t, 200, rpc(item.Key, "tools/list", session).Code)
		session = rpc(browse.Key, "initialize", "").Header().Get("Mcp-Session-Id")
		require.NotContains(t, rpc(browse.Key, "tools/list", session).Body.String(), "fs_read_text")
		call(browse.Key, "fs_read_text", fileArgs, true)
		call(browse.Key, "fs_get", fileArgs, false)
		role.PermissionScopes[0].Permission = 0
		require.NoError(t, op.UpdateRole(role))
		require.Equal(t, 401, rpc(browse.Key, "tools/list", session).Code)
		role.PermissionScopes[0].Permission = 1 << common.PermMCPAccess
		require.NoError(t, op.UpdateRole(role))
		call(browse.Key, "fs_get", fileArgs, false)
		t.Run("approve directory creation and file organization", func(t *testing.T) {
			previousSession := session
			defer func() { session = previousSession }()
			original := role.PermissionScopes[0].Permission
			role.PermissionScopes[0].Permission |= 1<<common.PermMCPManage | 1<<common.PermWrite | 1<<common.PermRename | 1<<common.PermMove | 1<<common.PermRemove
			require.NoError(t, op.UpdateRole(role))
			defer func() { role.PermissionScopes[0].Permission = original; require.NoError(t, op.UpdateRole(role)) }()
			var k struct {
				Key      string
				Metadata model.MCPKey
			}
			require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", strings.Replace(cfg, "read_text", `request_organize","request_mkdir`, 1), 200)), &k))
			session = rpc(k.Key, "initialize", "").Header().Get("Mcp-Session-Id")
			require.NotEmpty(t, session)
			other, err := common.GenerateToken(admin)
			require.NoError(t, err)
			approve := func(opName, args string) {
				t.Helper()
				var p mcp.Plan
				require.NoError(t, json.Unmarshal([]byte(call(k.Key, "fs_plan_"+opName, args, false)), &p))
				require.Equal(t, "pending", p.State, "%+v", p)
				tasks := api(jwt, "GET", mine+"/tasks", "", 200)
				require.Contains(t, tasks, p.ID)
				require.NotContains(t, tasks, "/agentfile")
				require.NotContains(t, api(other, "GET", mine+"/tasks", "", 200), p.ID)
				require.Contains(t, api(jwt, "GET", mine+"/notifications", "", 200), p.ID)
				endpoint := fmt.Sprintf("%s/%d/plans/%s/approve?operation=", mine, k.Metadata.ID, p.ID)
				api(jwt, "POST", endpoint+"different", "", 409)
				api(jwt, "POST", endpoint+opName, "", 200)
				require.Eventually(t, func() bool {
					plans, e := mcp.ListPlans(agent.ID, k.Metadata.ID)
					if e != nil {
						return false
					}
					for _, q := range plans {
						if q.ID == p.ID {
							if q.State != "queued" && q.State != "running" && q.State != "succeeded" {
								t.Errorf("task %s: %+v", q.State, q.Items)
								return true
							}
							return q.State == "succeeded"
						}
					}
					return false
				}, 4*time.Second, 20*time.Millisecond)
				api(jwt, "POST", endpoint+opName, "", 409)
			}
			require.NoError(t, os.WriteFile(filepath.Join(project, "test-move.txt"), []byte("sample"), 0600))
			approve("mkdir", `{"base_dir":"/agentfile/project","paths":["reports/archive","reports/inbox"]}`)
			require.DirExists(t, filepath.Join(project, "reports", "inbox"))
			approve("rename", `{"sources":["/agentfile/project/test-move.txt"],"rule":{"prefix":"new-"}}`)
			require.FileExists(t, filepath.Join(project, "new-test-move.txt"))
			approve("move", `{"sources":["/agentfile/project/new-test-move.txt"],"dst_dir":"/agentfile/project/reports/inbox"}`)
			approve("organize", `{"sources":["/agentfile/project/reports/inbox/new-test-move.txt"],"rules":[{"extension":"txt","dst_dir":"/agentfile/project/reports/archive"}]}`)
			data, err := os.ReadFile(filepath.Join(project, "reports", "archive", "new-test-move.txt"))
			require.NoError(t, err)
			require.Equal(t, "sample", string(data))
			api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, k.Metadata.ID), "", 200)
		})
		t.Run("owner reviewed tasks", func(t *testing.T) {
			const copyArgs = `{"sources":["/agentfile/project/copy.md"],"dst_dir":"/agentfile/backup"}`
			const textArgs = `{"path":"/agentfile/backup/new.md","text":"# 新文档"}`
			call(browse.Key, "fs_plan_copy", copyArgs, true)
			require.NotContains(t, rpc(browse.Key, "tools/list", session).Body.String(), "fs_plan_copy")
			type credential struct {
				Key      string
				Metadata model.MCPKey
			}
			newKey := func() credential {
				var k credential
				require.NoError(t, json.Unmarshal([]byte(api(jwt, "POST", mine+"/scoped", strings.Replace(cfg, "read_text", "request_write", 1), 200)), &k))
				session = rpc(k.Key, "initialize", "").Header().Get("Mcp-Session-Id")
				require.NotEmpty(t, session)
				return k
			}
			k := newKey()
			endpoint := fmt.Sprintf("%s/%d/plans", mine, k.Metadata.ID)
			api(staticToken, "GET", endpoint, "", 403)
			require.Contains(t, rpc(k.Key, "tools/list", session).Body.String(), "fs_plan_copy")
			call(k.Key, "fs_copy", copyArgs, true)
			call(k.Key, "fs_read_text", fileArgs, true)
			require.Contains(t, call(k.Key, "fs_plan_text", textArgs, false), "blocked")
			role.PermissionScopes[0].Permission |= 1<<common.PermMCPManage | 1<<common.PermCopy | 1<<common.PermWrite
			require.NoError(t, op.UpdateRole(role))
			defer func() {
				role.PermissionScopes[0].Permission = 1 << common.PermMCPAccess
				require.NoError(t, op.UpdateRole(role))
			}()
			src := filepath.Join(project, "copy.md")
			dst := filepath.Join(second, "copy.md")
			newDoc := filepath.Join(second, "new.md")
			require.NoError(t, os.WriteFile(src, []byte("copy me"), 0600))
			require.Contains(t, call(k.Key, "fs_plan_copy", strings.Replace(copyArgs, "copy.md", "report.md", 1), false), "conflict")
			require.Contains(t, call(k.Key, "fs_plan_copy", strings.Replace(copyArgs, "backup", "project2", 1), false), "blocked")
			call(k.Key, "fs_plan_text", strings.Replace(textArgs, "new.md", "../new.md", 1), true)
			call(k.Key, "fs_plan_text", strings.Replace(textArgs, "new.md", "new.exe", 1), true)
			plan := func(tool, args string) string {
				var p mcp.Plan
				require.NoError(t, json.Unmarshal([]byte(call(k.Key, tool, args, false)), &p))
				require.Equal(t, "pending", p.State, "%+v", p)
				require.NotEmpty(t, p.ID)
				return p.ID
			}
			decision := func(id, action string, code int) string {
				return api(jwt, "POST", endpoint+"/"+id+"/"+action, "", code)
			}
			status := func(id string) string {
				return call(k.Key, "fs_task_status", fmt.Sprintf(`{"task_id":"%s"}`, id), false)
			}
			await := func(id, expected string) {
				require.Eventually(t, func() bool {
					plans, err := mcp.ListPlans(agent.ID, k.Metadata.ID)
					if err != nil {
						return false
					}
					for _, p := range plans {
						if p.ID == id {
							return p.State == expected
						}
					}
					return false
				}, 3*time.Second, 10*time.Millisecond)
				require.Contains(t, status(id), `"state":"`+expected+`"`)
			}
			stale := plan("fs_plan_text", textArgs)
			stateEndpoint := fmt.Sprintf("%s/%d/state?revision=", mine, k.Metadata.ID)
			api(jwt, "PUT", stateEndpoint+"0", `{"paused":true,"policy_version":1}`, 200)
			api(jwt, "PUT", stateEndpoint+"1", `{"paused":false,"policy_version":1}`, 200)
			decision(stale, "approve", 409)
			require.NoFileExists(t, newDoc)
			id := plan("fs_plan_copy", copyArgs)
			require.NoFileExists(t, dst)
			other := newKey()
			call(other.Key, "fs_task_status", fmt.Sprintf(`{"task_id":"%s"}`, id), true)
			api(jwt, "POST", fmt.Sprintf("%s/%d/plans/%s/approve", mine, other.Metadata.ID, id), "", 409)
			session = rpc(k.Key, "initialize", "").Header().Get("Mcp-Session-Id")
			require.Contains(t, decision(id, "approve", 200), "queued")
			decision(id, "approve", 409)
			await(id, "succeeded")
			b, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, "copy me", string(b))
			id = plan("fs_plan_text", textArgs)
			require.Contains(t, api(jwt, "GET", endpoint, "", 200), "# 新文档")
			require.NotContains(t, status(id), "新文档")
			decision(id, "reject", 200)
			decision(id, "approve", 409)
			require.NoFileExists(t, newDoc)
			id = plan("fs_plan_text", textArgs)
			require.NoError(t, os.WriteFile(newDoc, []byte("keep"), 0600))
			decision(id, "approve", 200)
			await(id, "failed")
			require.Contains(t, status(id), "conflict")
			b, err = os.ReadFile(newDoc)
			require.NoError(t, err)
			require.Equal(t, "keep", string(b))
			id = plan("fs_plan_text", strings.Replace(textArgs, "new.md", "approved.md", 1))
			decision(id, "approve", 200)
			await(id, "succeeded")
			b, err = os.ReadFile(filepath.Join(second, "approved.md"))
			require.NoError(t, err)
			require.Equal(t, "# 新文档", string(b))
			require.NoError(t, os.WriteFile(filepath.Join(project, "version.md"), []byte("a"), 0600))
			id = plan("fs_plan_copy", strings.Replace(copyArgs, "copy.md", "version.md", 1))
			require.NoError(t, os.WriteFile(filepath.Join(project, "version.md"), []byte("changed"), 0600))
			decision(id, "approve", 200)
			await(id, "failed")
			require.Contains(t, status(id), "changed")
			require.NoFileExists(t, filepath.Join(second, "version.md"))
			id = plan("fs_plan_text", strings.Replace(textArgs, "new.md", "deny.md", 1))
			role.PermissionScopes[0].Permission = 1 << common.PermMCPAccess
			require.NoError(t, op.UpdateRole(role))
			decision(id, "approve", 200)
			await(id, "failed")
			require.NoFileExists(t, filepath.Join(second, "deny.md"))
			api(jwt, "DELETE", fmt.Sprintf("%s/%d", mine, k.Metadata.ID), "", 200)
			rows, err := db.MCPReviews(agent.ID, k.Metadata.ID, "")
			require.NoError(t, err)
			require.Empty(t, rows)
			decision(id, "approve", 404)
		})
	})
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
	t.Run("audit source and revoked key filters", func(t *testing.T) {
		require.Contains(t, api(staticToken, "GET", mine+"/capabilities", "", 200), `"site_audit_filters":true`)
		for _, caps := range []string{api(jwt, "GET", mine+"/capabilities", "", 200), api(staticToken, "GET", target+"/capabilities", "", 200)} {
			require.Contains(t, caps, `"site_audit_filters":false`)
		}
		const path = "/admin/mcp-audit?tool=fs_fixture&"
		api(jwt, "GET", path+"source=key", "", 403)
		for _, param := range []string{"key_id=", "key_id=-1", "key_id=0", "key_id=abc", "key_id=1&key_id=2", "key_id=1&source=http", "source=unknown", "source=key&source=stdio"} {
			api(staticToken, "GET", path+param, "", 400)
		}
		for _, source := range []string{"http", "stdio", "key", "key"} {
			event := model.MCPCall{UserID: agent.ID, Source: source, Tool: "fs_fixture", Outcome: "succeeded", CreatedAt: time.Now().UTC()}
			if source == "key" {
				event.KeyID = stored.ID
			}
			require.NoError(t, db.RecordMCPEvent(&event))
		}
		require.NoError(t, db.RecordMCPEvent(&model.MCPCall{UserID: agent.ID, KeyID: stored.ID + 1, Source: "key", Tool: "fs_fixture", Outcome: "failed", CreatedAt: time.Now().UTC()}))
		read := func(params string) []db.MCPAuditRow {
			t.Helper()
			var page struct{ Entries []db.MCPAuditRow }
			require.NoError(t, json.Unmarshal([]byte(api(staticToken, "GET", path+params, "", 200)), &page))
			return page.Entries
		}
		require.Len(t, read(""), 5)
		require.Len(t, read("source=key"), 3)
		for _, source := range []string{"http", "stdio"} {
			rows := read("source=" + source)
			require.Len(t, rows, 1)
			require.Equal(t, source, rows[0].Source)
		}
		filter := fmt.Sprintf("period=7d&key_id=%d", stored.ID)
		rows := read(filter + "&username=agent&source=key&outcome=succeeded")
		require.Len(t, rows, 2)
		require.Equal(t, stored.ID, rows[0].KeyID)
		require.Len(t, read(filter+fmt.Sprintf("&before=%d", rows[0].ID)), 1)
		require.Empty(t, read(filter+"&username=admin"))
		require.Empty(t, read(filter+"&outcome=failed"))
	})
	t.Run("role restriction, shared quota and atomic revocation", func(t *testing.T) {
		account := &model.User{Username: "limited-test", Role: model.Roles{104}, BasePath: "/"}
		require.NoError(t, db.CreateUser(account))
		a, b := model.MCPKey{UserID: account.ID}, model.MCPKey{UserID: agent.ID}
		secret, err := db.CreateMCPKey(&a)
		require.NoError(t, err)
		_, err = db.CreateMCPKey(&b)
		require.NoError(t, err)
		rule := model.MCPAccessRule{Kind: "user", SubjectID: account.ID, Mode: model.MCPScoped, Operations: []string{"browse"}, Quota: model.MCPQuota{PerDay: 4}}
		require.NoError(t, db.SaveMCPAccess(rule, true))
		require.ErrorIs(t, db.SaveMCPAccess(rule, true), db.ErrMCPAccessChanged)
		_, err = db.ResolveMCPGrant(secret)
		require.ErrorIs(t, err, db.ErrMCPAccessDenied)
		rule.Mode = model.MCPInherit
		rule.Revision = 1
		rule.Operations = nil
		rule.Quota.PerDay = 0
		require.NoError(t, db.SaveMCPAccess(rule, false))
		grant, err := db.ResolveMCPGrant(secret)
		require.NoError(t, err)
		require.Equal(t, uint(4), grant.Access.Quota.PerDay)
		for i := range 6 {
			limit, err := db.TakeMCPCall(t.Context(), account.ID, grant.Access.Quota)
			require.NoError(t, err)
			require.Equal(t, i >= 4, limit != nil)
		}
		rev, bad := uint(0), uint(1)
		rows := []db.MCPKeySelection{{ID: a.ID, UserID: account.ID, Revision: &rev}, {ID: b.ID, UserID: agent.ID, Revision: &bad}}
		require.Error(t, db.RevokeSelectedMCPKeys(rows))
		_, err = db.ResolveMCPGrant(secret)
		require.NoError(t, err)
		rows[1].Revision = &rev
		require.NoError(t, db.RevokeSelectedMCPKeys(rows))
		_, err = db.ResolveMCPGrant(secret)
		require.Error(t, err)
	})
	t.Run("admin key alerts", func(t *testing.T) {
		const path = "/admin/mcp-keys?username=agent&"
		api(jwt, "GET", path+"alert=idle", "", 403)
		api(staticToken, "GET", path+"alert=bad", "", 400)
		api(staticToken, "GET", path+"alert=any&alert=idle", "", 400)
		require.Contains(t, api(staticToken, "GET", mine+"/capabilities", "", 200), `"site_key_alerts":{`)
		require.NotContains(t, api(jwt, "GET", mine+"/capabilities", "", 200), `"site_key_alerts":{`)
		type page struct {
			Entries []db.AdminMCPKey
			Next    uint
		}
		list := func(query string) page {
			t.Helper()
			var p page
			raw := api(staticToken, "GET", path+query, "", 200)
			require.NotContains(t, raw, "last_used_at")
			require.NotContains(t, raw, "policy_json")
			require.NoError(t, json.Unmarshal([]byte(raw), &p))
			return p
		}
		now := time.Now().UTC()
		old, soon := now.AddDate(0, 0, -31), now.AddDate(0, 0, 6)
		create := func(k model.MCPKey) uint {
			k.UserID = agent.ID
			_, err := db.CreateMCPKey(&k)
			require.NoError(t, err)
			return k.ID
		}
		first := create(model.MCPKey{CreatedAt: old, ExpiresAt: &soon})
		recent := create(model.MCPKey{CreatedAt: old, LastUsedAt: &now})
		create(model.MCPKey{CreatedAt: old, Paused: true, ExpiresAt: &soon})
		create(model.MCPKey{CreatedAt: old, ExpiresAt: &past})
		emit := func(key uint, outcome string, at time.Time) {
			require.NoError(t, db.RecordMCPEvent(&model.MCPCall{UserID: agent.ID, KeyID: key, Source: "key", Tool: "fs_fixture", Outcome: outcome, CreatedAt: at}))
		}
		emit(recent, "failed", now.Add(-25*time.Hour))
		for i := 0; i < 4; i++ {
			emit(first, "throttled", now)
		}
		for i := 0; i < 2; i++ {
			emit(recent, "failed", now)
		}
		require.Empty(t, list("alert=failures").Entries)
		require.Empty(t, list("alert=throttles").Entries)
		emit(first, "throttled", now)
		emit(recent, "failed", now)
		matched := func(kind string, id uint) *db.MCPKeyAlerts {
			t.Helper()
			rows := list("alert=" + kind).Entries
			require.Len(t, rows, 1)
			require.Equal(t, id, rows[0].ID)
			require.NotNil(t, rows[0].Alerts)
			return rows[0].Alerts
		}
		require.Equal(t, 3, matched("failures", recent).Failures)
		require.Equal(t, 5, matched("throttles", first).Throttles)
		require.Len(t, list("alert=any").Entries, 2)
		emit(recent, "denied", now)
		require.Empty(t, list("alert=failures").Entries)
		require.Empty(t, list("alert=any&state=paused").Entries)
		idle := matched("idle", first)
		require.True(t, idle.Expiring)
		require.True(t, idle.Idle)
		require.Len(t, list("alert=any").Entries, 1)
		active := list("state=active")
		for _, r := range active.Entries {
			require.Equal(t, "active", r.State)
		}
		require.GreaterOrEqual(t, len(active.Entries), 2)
		require.Equal(t, first, active.Entries[1].ID)
		require.Equal(t, idle, active.Entries[1].Alerts)
		t.Run("review and configure", func(t *testing.T) {
			const save = "/admin/mcp-keys/alert-rules"
			const mark = "/admin/mcp-keys/alert-review"
			api(jwt, "PUT", save, "{}", 403)
			api(jwt, "PUT", mark, "{}", 403)
			api(staticToken, "PUT", save, "{}", 400)
			api(staticToken, "PUT", mark, "{}", 400)
			put := func(route string, v any, code int) {
				t.Helper()
				raw, err := json.Marshal(v)
				require.NoError(t, err)
				api(staticToken, "PUT", route, string(raw), code)
			}
			get := func() db.AdminMCPKey {
				t.Helper()
				keys := list("alert=idle").Entries
				require.Len(t, keys, 1)
				require.NotNil(t, keys[0].Review)
				return keys[0]
			}
			all := []string{"idle", "expiring", "throttles"}
			d := db.MCPAlertDecision{KeyID: first, UserID: admin.ID, Version: get().Review.Version, Handled: all}
			put(mark, d, 409)
			d.UserID = agent.ID
			put(mark, d, 200)
			put(mark, d, 409)
			require.ElementsMatch(t, all, get().Review.Handled)
			require.Empty(t, list("alert=pending").Entries)
			require.Len(t, list("alert=handled").Entries, 1)
			d.Version = get().Review.Version
			emit(first, "throttled", now)
			put(mark, d, 409)
			require.ElementsMatch(t, []string{"idle", "expiring"}, get().Review.Handled)
			require.Len(t, list("alert=pending").Entries, 1)
			d.Version = get().Review.Version
			d.Handled = []string{"failures"}
			put(mark, d, 400)
			d.Handled = []string{}
			put(mark, d, 200)
			require.Empty(t, list("alert=handled").Entries)
			d.Version = get().Review.Version
			d.Handled = all
			put(mark, d, 200)
			cfg := db.KeyAlertRules()
			cfg.Hours = 169
			put(save, cfg, 400)
			cfg.Hours = 12
			cfg.Disabled = []string{"idle", "idle"}
			put(save, cfg, 400)
			cfg.Disabled = []string{"idle", "expiring"}
			cfg.Throttles = 7
			put(save, cfg, 200)
			put(save, cfg, 409)
			require.Empty(t, list("alert=any").Entries)
			cfg = db.KeyAlertRules()
			cfg.Revision = 1
			put(save, cfg, 200)
			require.Empty(t, get().Review.Handled)
			require.Len(t, list("alert=pending").Entries, 1)
			require.Equal(t, active.Entries[1].Revision, get().Revision)
			cfg.Revision = 2
			cfg.Disabled = []string{"idle", "expiring", "throttles", "failures"}
			put(save, cfg, 200)
			require.Empty(t, list("alert=any").Entries)
			require.Empty(t, list("alert=pending").Entries)
			cfg = db.KeyAlertRules()
			cfg.Revision = 3
			put(save, cfg, 200)
			d.Version = get().Review.Version
			put(mark, d, 200)
			require.NoError(t, db.UpdateMCPKey(&model.MCPKey{ID: first, UserID: agent.ID, Revision: 0, Paused: true}, true))
			require.Empty(t, list("alert=any").Entries)
			require.NoError(t, db.UpdateMCPKey(&model.MCPKey{ID: first, UserID: agent.ID, Revision: 1, Paused: false}, true))
			require.Empty(t, get().Review.Handled)
			put(mark, d, 409)
		})
		for i := 0; i < 21; i++ {
			create(model.MCPKey{ExpiresAt: &soon})
			create(model.MCPKey{})
		}
		p := list("alert=expiring")
		require.Len(t, p.Entries, 20)
		require.NotZero(t, p.Next)
		p = list(fmt.Sprintf("alert=expiring&before=%d", p.Next))
		require.Len(t, p.Entries, 2)
		require.Equal(t, first, p.Entries[1].ID)
		require.Zero(t, p.Next)
		require.NoError(t, db.RevokeMCPKey(agent.ID, first))
		var reviews int64
		require.NoError(t, database.Model(&model.MCPAlertReview{}).Where("key_id = ?", first).Count(&reviews).Error)
		require.Zero(t, reviews)
		key := p.Entries[0]
		api(staticToken, "PUT", "/admin/mcp-keys/alert-review", fmt.Sprintf(`{"key_id":%d,"user_id":%d,"version":%q,"handled":["expiring"]}`, key.ID, agent.ID, key.Review.Version), 200)
	})
	require.NoError(t, db.DeleteUserById(agent.ID))
	var retained int64
	require.NoError(t, database.Model(&model.MCPAlertReview{}).Where("user_id = ?", agent.ID).Count(&retained).Error)
	require.Zero(t, retained)
	keys, err := db.ListMCPKeys(agent.ID)
	require.NoError(t, err)
	require.Empty(t, keys)
}
