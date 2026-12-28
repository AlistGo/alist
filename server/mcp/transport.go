package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

func permittedTool(ctx context.Context, name string) bool {
	if ctx.Value(deniedKey) == true {
		return false
	}
	if p := policy(ctx); p != nil {
		switch name {
		case "fs_search_content":
			return p.Analyze && p.ReadText
		case "fs_directory_usage", "fs_largest_files", "fs_find_duplicates":
			return p.Analyze
		case "fs_list", "fs_get", "fs_search":
			return true
		case "fs_plan_rename", "fs_plan_move", "fs_plan_organize":
			return p.RequestOrganize
		case "fs_plan_mkdir":
			return p.RequestMkdir
		case "fs_task_status":
			return p.RequestMkdir || p.RequestOrganize || p.RequestWrite
		case "fs_plan_copy", "fs_plan_text":
			return p.RequestWrite
		case "fs_read_document":
			return p.ReadDocument
		case "fs_read_text":
			return p.ReadText
		}
		return false
	}
	switch name {
	case "fs_search_content":
		return false
	case "fs_directory_usage", "fs_largest_files", "fs_find_duplicates", "fs_plan_rename", "fs_plan_move", "fs_plan_organize", "fs_plan_mkdir", "fs_plan_copy", "fs_plan_text", "fs_task_status", "fs_read_text", "fs_read_document":
		return false
	}
	return true
}

func filterTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	ctx = currentStdio(ctx)
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if permittedTool(ctx, t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// Preserve the SDK's existing session format for legacy credentials. Scoped
// sessions get a separate namespace per owner and key, including GET/DELETE.
type sessionResolver struct{}
type scopedSession struct {
	sdk.StatelessGeneratingSessionIdManager
	prefix string
}

func (sessionResolver) ResolveSessionIdManager(r *http.Request) sdk.SessionIdManager {
	if r != nil {
		if key := identity(r.Context()); key != nil && key.PolicyVersion == 1 {
			return &scopedSession{prefix: fmt.Sprintf("scoped-%d-%d-", key.UserID, key.ID)}
		}
	}
	return &sdk.StatelessGeneratingSessionIdManager{}
}
func (s *scopedSession) Generate() string {
	return s.prefix + s.StatelessGeneratingSessionIdManager.Generate()
}
func (s *scopedSession) Validate(id string) (bool, error) {
	suffix, ok := strings.CutPrefix(id, s.prefix)
	if !ok {
		return false, fmt.Errorf("wrong session")
	}
	return s.StatelessGeneratingSessionIdManager.Validate(suffix)
}

func allowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	for _, raw := range []string{conf.Conf.MCP.PublicURL, conf.Conf.SiteURL} {
		u, err := url.Parse(raw)
		if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && strings.EqualFold(origin, u.Scheme+"://"+u.Host) {
			return true
		}
	}
	return false
}

func httpTransport(server *sdk.MCPServer, site bool) http.Handler {
	resolver := sessionResolver{}
	handler := sdk.NewStreamableHTTPServer(server, sdk.WithSessionIdManagerResolver(resolver))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowedOrigin(r.Header.Get("Origin")) {
			http.Error(w, "Invalid origin", http.StatusForbidden)
			return
		}
		if site {
			scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !strings.EqualFold(scheme, "Bearer") || !(strings.HasPrefix(token, model.MCPKeyPrefix) || strings.HasPrefix(token, delegatedPrefix)) || r.URL.Query().Has("token") {
				w.Header().Set("WWW-Authenticate", challenge(site))
				http.Error(w, "MCP key required", http.StatusUnauthorized)
				return
			}
		}
		ctx := r.Context()
		if site {
			ctx = context.WithValue(ctx, siteContext{}, true)
		}
		ctx = HTTPContextFunc(ctx, r)
		if !site && ctx.Value(deniedKey) == true {
			http.Error(w, "MCP access restricted", http.StatusForbidden)
			return
		}
		// The standalone legacy endpoint reports expired and revoked v0
		// credentials as JSON-RPC tool errors for existing clients.
		usingScoped := strings.Contains(r.Header.Get("Authorization"), model.ScopedMCPKeyPrefix) ||
			strings.HasPrefix(r.Header.Get("X-API-Key"), model.ScopedMCPKeyPrefix)
		if _, err := resolveUser(ctx); err != nil && (site || identity(ctx) != nil || usingScoped) {
			w.Header().Set("WWW-Authenticate", challenge(site))
			http.Error(w, "Invalid MCP key", http.StatusUnauthorized)
			return
		}
		r = r.WithContext(ctx)
		if id := r.Header.Get(sdk.HeaderKeySessionID); id != "" {
			if _, err := resolver.ResolveSessionIdManager(r).Validate(id); err != nil {
				http.Error(w, "Invalid session", http.StatusNotFound)
				return
			}
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		}
		handler.ServeHTTP(w, r)
	})
}
