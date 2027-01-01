package handles

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc"
)

func oidcTestEncodeJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

func oidcTestToken(t *testing.T, issuer, clientID, kid, alg string, sign func([]byte) ([]byte, error)) string {
	t.Helper()
	now := time.Now()
	header := oidcTestEncodeJSON(t, map[string]any{"alg": alg, "typ": "JWT", "kid": kid})
	claims := oidcTestEncodeJSON(t, map[string]any{
		"iss": issuer,
		"sub": "user-1",
		"aud": clientID,
		"exp": now.Add(time.Hour).Unix(),
		"iat": now.Add(-time.Minute).Unix(),
	})
	signingInput := header + "." + claims
	sig, err := sign([]byte(signingInput))
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// newOIDCTestProvider starts a minimal OIDC discovery + JWKS server backed by
// an Ed25519 key, mirroring providers such as Pocket-ID that sign ID tokens
// with EdDSA.
func newOIDCTestProvider(t *testing.T) (issuer string, priv ed25519.PrivateKey, kid string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	const testKeyID = "eddsa-test-key"
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                server.URL,
				"authorization_endpoint":                server.URL + "/authorize",
				"token_endpoint":                        server.URL + "/token",
				"jwks_uri":                              server.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{"EdDSA"},
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{map[string]any{
					"kty": "OKP",
					"crv": "Ed25519",
					"kid": testKeyID,
					"use": "sig",
					"alg": "EdDSA",
					"x":   base64.RawURLEncoding.EncodeToString(pub),
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, priv, testKeyID
}

func TestOIDCLoginVerifierAcceptsEdDSAToken(t *testing.T) {
	ctx := context.Background()
	issuer, priv, kid := newOIDCTestProvider(t)
	const clientID = "test-client"
	token := oidcTestToken(t, issuer, clientID, kid, "EdDSA", func(input []byte) ([]byte, error) {
		return ed25519.Sign(priv, input), nil
	})

	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		t.Fatalf("create OIDC provider: %v", err)
	}
	if _, err := provider.Verifier(oidcVerifierConfig(clientID)).Verify(ctx, token); err != nil {
		t.Fatalf("EdDSA-signed ID token rejected: %v", err)
	}
}

func TestOIDCLoginVerifierRejectsHS256(t *testing.T) {
	ctx := context.Background()
	issuer, _, kid := newOIDCTestProvider(t)
	const clientID = "test-client"
	const secret = "symmetric-secret"
	token := oidcTestToken(t, issuer, clientID, kid, "HS256", func(input []byte) ([]byte, error) {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(input)
		return mac.Sum(nil), nil
	})

	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		t.Fatalf("create OIDC provider: %v", err)
	}
	_, err = provider.Verifier(oidcVerifierConfig(clientID)).Verify(ctx, token)
	if err == nil {
		t.Fatal("HS256-signed ID token was accepted")
	}
	if !strings.Contains(err.Error(), "unsupported algorithm") {
		t.Fatalf("unexpected error for HS256 token: %v", err)
	}
}
