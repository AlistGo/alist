package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/gin-gonic/gin"
	"golang.org/x/oauth2"
)

// Single-instance authorization server for a pre-registered public client.
// Opaque handles are only stored as digests. Restarting drops all grants.
const delegatedPrefix = "al_oauth_"

type siteContext struct{}
type authorization struct {
	stage, state, challenge string
	owner, key, revision    uint
	deadline                time.Time
}

var grants = struct {
	sync.Mutex
	entries map[[32]byte]authorization
}{entries: make(map[[32]byte]authorization)}

func saveGrant(a authorization, stage string, ttl time.Duration) string {
	grants.Lock()
	defer grants.Unlock()
	now := time.Now()
	for k, g := range grants.entries {
		if !now.Before(g.deadline) {
			delete(grants.entries, k)
		}
	}
	if len(grants.entries) >= 2048 {
		return ""
	}
	handle := rand.Text() + rand.Text()
	if stage == "access" {
		handle = delegatedPrefix + handle
	}
	a.stage = stage
	a.deadline = now.Add(ttl)
	grants.entries[sha256.Sum256([]byte(handle))] = a
	return handle
}
func loadGrant(handle, stage string, consume bool) (authorization, bool) {
	grants.Lock()
	defer grants.Unlock()
	digest := sha256.Sum256([]byte(handle))
	a, ok := grants.entries[digest]
	if !ok || a.stage != stage || !time.Now().Before(a.deadline) {
		return authorization{}, false
	}
	if consume {
		delete(grants.entries, digest)
	}
	return a, true
}
func delegatedGrant(token string) (*db.MCPGrant, error) {
	a, ok := loadGrant(token, "access", false)
	if !ok || issuer() == "" {
		return nil, db.ErrMCPAccessDenied
	}
	return db.ResolveMCPDelegation(a.owner, a.key, a.revision)
}
func validOAuthURL(raw string, root bool) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(raw, "#\\") || root && u.Path != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}
func issuer() string {
	cfg := conf.Conf.MCP
	base := strings.TrimSuffix(conf.Conf.SiteURL, "/")
	if !cfg.Enable || !cfg.SiteEndpoint || cfg.OAuthClientID == "" || !validOAuthURL(base, true) || !validOAuthURL(cfg.OAuthRedirect, false) || cfg.PublicURL != "" && cfg.PublicURL != base+"/mcp" {
		return ""
	}
	return base
}
func challenge(site bool) string {
	if base := issuer(); site && base != "" {
		return `Bearer resource_metadata="` + base + `/.well-known/oauth-protected-resource/mcp", scope="alist.mcp"`
	}
	return "Bearer"
}
func RegisterOAuth(g *gin.RouterGroup) {
	base := issuer()
	if base == "" {
		return
	}
	resource := base + "/mcp"
	g.GET("/.well-known/oauth-protected-resource/mcp", func(c *gin.Context) {
		c.JSON(200, gin.H{"resource": resource, "authorization_servers": []string{base}, "scopes_supported": []string{"alist.mcp"}, "bearer_methods_supported": []string{"header"}})
	})
	g.GET("/.well-known/oauth-authorization-server", func(c *gin.Context) {
		c.JSON(200, gin.H{"issuer": base, "authorization_endpoint": base + "/oauth/authorize", "token_endpoint": base + "/oauth/token", "response_types_supported": []string{"code"}, "scopes_supported": []string{"alist.mcp"}, "grant_types_supported": []string{"authorization_code"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
	})
	g.GET("/oauth/authorize", authorize)
	g.POST("/oauth/token", exchange)
}

var verifierPattern = regexp.MustCompile("^[A-Za-z0-9._~-]{43,128}$")
var challengePattern = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")

func validClient(v url.Values) bool {
	for _, xs := range v {
		if len(xs) != 1 {
			return false
		}
	}
	cfg := conf.Conf.MCP
	return issuer() != "" && v.Get("client_id") == cfg.OAuthClientID && v.Get("redirect_uri") == cfg.OAuthRedirect && v.Get("resource") == issuer()+"/mcp"
}
func authorize(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	v, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || !validClient(v) || v.Get("response_type") != "code" || v.Get("code_challenge_method") != "S256" || !challengePattern.MatchString(v.Get("code_challenge")) || v.Get("state") == "" || len(v.Get("state")) > 1024 || v.Get("scope") != "" && v.Get("scope") != "alist.mcp" {
		c.JSON(400, gin.H{"error": "invalid_request"})
		return
	}
	id := saveGrant(authorization{state: v.Get("state"), challenge: v.Get("code_challenge")}, "request", 5*time.Minute)
	if id == "" {
		c.AbortWithStatus(503)
		return
	}
	c.Redirect(302, issuer()+"/@manage/mcp?mcp_consent="+id)
}

func Consent(ctx context.Context, u *model.User, id, decision string, key, revision uint) (gin.H, bool) {
	if issuer() == "" {
		return nil, false
	}
	a, ok := loadGrant(id, "request", false)
	if !ok {
		return nil, false
	}
	cfg := conf.Conf.MCP
	if decision == "inspect" {
		return gin.H{"client": cfg.OAuthClientID, "redirect": cfg.OAuthRedirect}, true
	}
	if decision == "allow" {
		k, err := db.ActiveScopedKey(u.ID, key)
		if err != nil || k.Revision != revision {
			return nil, false
		}
		info := Describe(ctx, u, *k)
		if info.Blocked || info.Reduced || info.Unavailable != 0 || len(info.Roots) == 0 {
			return nil, false
		}
		a.owner, a.key, a.revision = u.ID, key, revision
	} else if decision != "deny" {
		return nil, false
	}
	if _, ok := loadGrant(id, "request", true); !ok {
		return nil, false
	}
	v := url.Values{"state": {a.state}, "iss": {issuer()}}
	if decision == "allow" {
		code := saveGrant(a, "code", time.Minute)
		if code == "" {
			return nil, false
		}
		v.Set("code", code)
		LogActivity(u.ID, key, "authorize", "succeeded", "")
	} else {
		v.Set("error", "access_denied")
	}
	return gin.H{"location": cfg.OAuthRedirect + "?" + v.Encode()}, true
}
func exchange(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	if c.ContentType() != "application/x-www-form-urlencoded" || c.Request.URL.RawQuery != "" || c.GetHeader("Authorization") != "" || c.Request.ParseForm() != nil {
		c.JSON(400, gin.H{"error": "invalid_request"})
		return
	}
	v := c.Request.PostForm
	if !validClient(v) || v.Get("grant_type") != "authorization_code" || !verifierPattern.MatchString(v.Get("code_verifier")) {
		c.JSON(400, gin.H{"error": "invalid_request"})
		return
	}
	a, ok := loadGrant(v.Get("code"), "code", true)
	if !ok || oauth2.S256ChallengeFromVerifier(v.Get("code_verifier")) != a.challenge {
		c.JSON(400, gin.H{"error": "invalid_grant"})
		return
	}
	if _, err := db.ResolveMCPDelegation(a.owner, a.key, a.revision); err != nil {
		c.JSON(400, gin.H{"error": "invalid_grant"})
		return
	}
	a.state, a.challenge = "", ""
	token := saveGrant(a, "access", time.Hour)
	if token == "" {
		c.AbortWithStatus(503)
		return
	}
	c.JSON(200, gin.H{"access_token": token, "token_type": "Bearer", "expires_in": 3600, "scope": "alist.mcp"})
}
