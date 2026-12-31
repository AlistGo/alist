package mcp

import (
	"context"
	"net/http"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	log "github.com/sirupsen/logrus"
)

// NewServer creates an MCP server with all alist tools registered.
func NewServer() *mcpserver.MCPServer {
	s := mcpserver.NewMCPServer(
		"alist",
		conf.Version,
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithResourceCapabilities(false, false),
		mcpserver.WithPromptCapabilities(false),
		mcpserver.WithRecovery(),
		mcpserver.WithToolFilter(filterTools),
	)
	registerReadTools(s)
	registerDiscovery(s)
	registerTextTool(s)
	registerAnalysisTools(s)
	registerPlanTools(s)
	registerManageTools(s)
	registerUploadTools(s)
	return s
}

// NewHTTPHandler creates a Streamable HTTP handler for the MCP server.
func NewHTTPHandler() http.Handler {
	s := NewServer()
	return httpTransport(s, false)
}

// NewSiteHandler is opt-in and only accepts MCP API keys.
func NewSiteHandler() http.Handler { return httpTransport(NewServer(), true) }

// NewStdioServer creates an MCP server configured for STDIO mode with a fixed user.
func NewStdioServer(username string) (*mcpserver.MCPServer, *model.User, error) {
	user, err := resolveUserForStdio(username)
	if err != nil {
		return nil, nil, err
	}
	if !legacyAllowed(user) {
		return nil, nil, db.ErrMCPAccessDenied
	}
	s := NewServer()
	return s, user, nil
}

// ServeStdio starts the MCP server in STDIO mode.
func ServeStdio(username string) error {
	s, user, err := NewStdioServer(username)
	if err != nil {
		return err
	}
	ctxFunc := userContextMiddleware(user)
	// A standalone STDIO process has no HTTP review-store maintenance loop.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if db.PruneMCPCalls() != nil {
				log.Warn("MCP call cleanup failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return mcpserver.ServeStdio(s, mcpserver.WithStdioContextFunc(ctxFunc))
}

// toolHandlerWithAuth wraps a tool handler to require authentication.
func toolHandlerWithAuth(fn func(ctx context.Context, user *model.User, request mcp.CallToolRequest) (*mcp.CallToolResult, error)) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
		ctx = currentStdio(ctx)
		user, err := resolveUser(ctx)
		if err != nil {
			return toolError("authentication required")
		}
		started := time.Now()
		defer func() { recordToolCall(ctx, user.ID, started, request, result, err) }()
		if !permittedTool(ctx, request.Params.Name) {
			return toolError("FORBIDDEN")
		}
		if _, ok := request.GetArguments()["cursor"]; ok && policy(ctx) == nil && (request.Params.Name == "fs_list" || request.Params.Name == "fs_search") {
			return toolError("INVALID_CURSOR")
		}
		quota, ok := ctx.Value(quotaKey).(model.MCPQuota)
		if !ok {
			return toolError("QUOTA_UNAVAILABLE")
		}
		blocked, err := db.TakeMCPCall(ctx, user.ID, quota)
		if err != nil {
			return toolError("QUOTA_UNAVAILABLE")
		}
		if blocked != nil {
			result = mcp.NewToolResultError(blocked.Code)
			result.StructuredContent = blocked
			return result, nil
		}
		if name := request.Params.Name; policy(ctx) != nil && (name == "fs_list" || name == "fs_get" || name == "fs_search") {
			result, err = handleScoped(ctx, user, request)
		} else {
			result, err = fn(ctx, user, request)
		}
		if key := identity(ctx); key != nil && err == nil && result != nil && !result.IsError {
			// A telemetry failure must not cause a client to retry a completed write.
			if db.RecordMCPCall(key) != nil {
				if key.PolicyVersion == 1 {
					return toolError("ACCESS_EXPIRED")
				}
				log.Warn("MCP: unable to record successful tool call")
			}
		}
		return result, err
	}
}
