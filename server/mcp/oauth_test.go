package mcp

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestOAuthBoundaries(t *testing.T) {
	previous := conf.Conf
	conf.Conf = conf.DefaultConfig()
	t.Cleanup(func() { conf.Conf = previous })
	conf.Conf.MCP = conf.MCP{SiteEndpoint: true, Enable: true, OAuthClientID: "desktop", OAuthRedirect: "http://127.0.0.1:4040/callback"}
	for _, base := range []string{"https://example.org/alist", "http://example.org", "https://user@example.org", "https://example.org?extra=1"} {
		conf.Conf.SiteURL = base
		require.Empty(t, issuer())
	}
	conf.Conf.SiteURL = "https://example.org"
	require.NotEmpty(t, issuer())
	require.Equal(t, "Bearer", challenge(false))
	verifier := oauth2.GenerateVerifier()
	a := authorization{challenge: oauth2.S256ChallengeFromVerifier(verifier)}
	expired := saveGrant(a, "code", -time.Second)
	_, ok := loadGrant(expired, "code", false)
	require.False(t, ok)
	code := saveGrant(a, "code", time.Minute)
	_, ok = loadGrant(code, "access", true)
	require.False(t, ok)
	app := gin.New()
	RegisterOAuth(app.Group(""))
	values := url.Values{"code": {code}, "grant_type": {"authorization_code"}, "client_id": {"desktop"}, "redirect_uri": {conf.Conf.MCP.OAuthRedirect}, "resource": {issuer() + "/mcp"}, "code_verifier": {oauth2.GenerateVerifier()}}
	post := func() string {
		req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp := httptest.NewRecorder()
		app.ServeHTTP(resp, req)
		require.Equal(t, 400, resp.Code)
		require.Equal(t, "no-store", resp.Header().Get("Cache-Control"))
		return resp.Body.String()
	}
	values.Set("resource", issuer()+"/other")
	require.Contains(t, post(), "invalid_request")
	values.Set("resource", issuer()+"/mcp")
	require.Contains(t, post(), "invalid_grant")
	values.Set("code_verifier", verifier)
	require.Contains(t, post(), "invalid_grant")
}
