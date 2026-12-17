package wps

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/skip2/go-qrcode"
	"github.com/stretchr/testify/require"
)

// Both the login client and the independent CheckLogin probe must stay offline.
func mockQR(t *testing.T, rt driveTransport) {
	t.Helper()
	old := base.HttpClient
	base.HttpClient = &http.Client{Transport: rt}
	t.Cleanup(func() { base.HttpClient = old })
}

func checkQRGrant(t *testing.T, r *http.Request, challenge string) {
	t.Helper()
	var grant map[string]any
	require.NoError(t, json.NewDecoder(r.Body).Decode(&grant))
	require.Equal(t, "authorization_code", grant["grant_type"])
	require.Equal(t, "qr", grant["login_scenario"])
	require.Equal(t, "approval", grant["code"])
	require.Equal(t, false, grant["is_append"])
	require.Equal(t, "ecdsa_itk", grant["slv"])
	verifier, _ := grant["code_verifier"].(string)
	require.GreaterOrEqual(t, len(verifier), 43)
	sum := sha256.Sum256([]byte(verifier))
	require.Equal(t, challenge, base64.RawURLEncoding.EncodeToString(sum[:]))

	decode := func(field any) []byte {
		value, _ := field.(string)
		data, err := base64.RawURLEncoding.DecodeString(value)
		require.NoError(t, err)
		return data
	}
	var jwk struct{ Kty, Crv, X, Y string }
	require.NoError(t, json.Unmarshal(decode(grant["public_key"]), &jwk))
	require.Equal(t, "EC", jwk.Kty)
	require.Equal(t, "P-256", jwk.Crv)
	key := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(decode(jwk.X)),
		Y:     new(big.Int).SetBytes(decode(jwk.Y)),
	}
	sig := decode(grant["code_sign"])
	require.Len(t, sig, 64)
	hash := sha256.Sum256([]byte("approval"))
	require.True(t, ecdsa.Verify(key, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])))
}

func TestQRLogin(t *testing.T) {
	for _, mode := range []string{"modern", "legacy", "cross-domain", "invalid-session"} {
		t.Run(mode, func(t *testing.T) {
			var challenge, crossChallenge string
			var polls, scans, probes int
			mockQR(t, func(r *http.Request) *http.Response {
				require.Equal(t, "WPS-Test", r.UserAgent())
				if r.Method == http.MethodPost {
					csrf, err := r.Cookie("csrf")
					require.NoError(t, err)
					require.NotEmpty(t, csrf.Value)
					require.Equal(t, csrf.Value, r.Header.Get("X-CSRFToken"))
					require.Equal(t, "https://"+r.URL.Host, r.Header.Get("Origin"))
				}
				query := r.URL.Query()
				switch r.Method + " " + r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
				case "GET " + qrEndpoint:
					require.Equal(t, "375024576", query.Get("accessid"))
					challenge = query.Get("code_challenge")
					require.Len(t, challenge, 43)
					return driveResponse(200, `{"result":"ok","loginid":"QR123"}`)
				case "GET " + qrEndpoint + "/login":
					require.Equal(t, "QR123", query.Get("loginid"))
					polls++
					if polls == 1 {
						require.Equal(t, "scan", query.Get("state"))
						return driveResponse(200, `{"state":"scan"}`)
					}
					require.Equal(t, "confirm", query.Get("state"))
					require.Equal(t, 1, scans)
					if mode == "legacy" {
						return driveResponse(200, `{"state":"logined","authcode":"old+code"}`)
					}
					return driveResponse(200, `{"state":"logined","kso_authcode":"approval","authcode":"ignored"}`)
				case "POST " + wpsAccount + "/api/session/exchange/login":
					require.Equal(t, "legacy", mode)
					require.Equal(t, "old+code", r.PostFormValue("authcode"))
				case "POST " + wpsAccount + "/passport/secure/api/grant_token":
					require.NotEqual(t, "legacy", mode)
					checkQRGrant(t, r, challenge)
					if mode == "cross-domain" || mode == "invalid-session" {
						return driveResponse(200, `{"result":"ok"}`)
					}
				case "POST " + wpsAccount + "/passport/secure/api/grant_authorize_code":
					var payload map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					crossChallenge = payload["code_challenge"]
					require.NotEqual(t, challenge, crossChallenge)
					return driveResponse(200, `{"data":{"authorization_code":"transfer"}}`)
				case "POST " + docsAccount + "/passport/secure/api/grant_token":
					var payload map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					require.Equal(t, "transfer", payload["code"])
					require.Equal(t, "cross_domain", payload["login_scenario"])
					sum := sha256.Sum256([]byte(payload["code_verifier"]))
					require.Equal(t, crossChallenge, base64.RawURLEncoding.EncodeToString(sum[:]))
				case "GET " + loginURL:
					probes++
					require.Equal(t, "wps_sid=approved", r.Header.Get("Cookie"))
					if mode == "invalid-session" {
						return driveResponse(403, `{"result":"userNotLogin"}`)
					}
					return driveResponse(200, `{"userid":123}`)
				default:
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				resp := driveResponse(200, `{"result":"ok"}`)
				resp.Header.Add("Set-Cookie", "wps_sid=approved; Secure; HttpOnly; Path=/")
				resp.Header.Add("Set-Cookie", "unrelated=value; Secure; Path=/")
				return resp
			})

			q, png, err := StartQRLogin(t.Context(), "WPS-Test")
			require.NoError(t, err)
			expected, err := qrcode.Encode("https://account.wps.cn/qr/QR123", qrcode.Medium, 320)
			require.NoError(t, err)
			require.True(t, bytes.Equal(expected, png), "QR must encode the WPS authorization URL")
			cookie, err := q.Wait(t.Context(), func() { scans++ })
			require.Equal(t, 2, polls)
			require.Equal(t, 1, probes)
			if mode == "invalid-session" {
				require.ErrorIs(t, err, errQRGrant)
				require.Empty(t, cookie)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "wps_sid=approved", cookie)
		})
	}
}

func TestQRWaitFailure(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error
	}{
		{`{"result":"InvalidQRLoginId"}`, ErrQRExpired},
		{`{"result":"QRCodeExpired"}`, ErrQRExpired},
		{`{"state":"cancelled"}`, ErrQRCanceled},
		{`{"state":"logined"}`, errQRGrant},
		{`not JSON`, errQRResponse},
		{`{"state":"pending"}`, context.Canceled},
	} {
		t.Run(tc.body, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mockQR(t, func(r *http.Request) *http.Response {
				if r.URL.Path == "/api/v3/login_qrcode" {
					return driveResponse(200, `{"loginid":"QR123"}`)
				}
				require.Equal(t, "/api/v3/login_qrcode/login", r.URL.Path)
				if tc.want == context.Canceled {
					cancel()
				}
				return driveResponse(200, tc.body)
			})
			q, _, err := StartQRLogin(ctx, "")
			require.NoError(t, err)
			cookie, err := q.Wait(ctx, func() { t.Fatal("unexpected scan") })
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, cookie)
		})
	}
}

func TestQRRejectInvalidLoginID(t *testing.T) {
	mockQR(t, func(*http.Request) *http.Response {
		return driveResponse(200, `{"loginid":"../wrong?redirect=1"}`)
	})
	q, png, err := StartQRLogin(t.Context(), "")
	require.ErrorIs(t, err, errQRResponse)
	require.Nil(t, q)
	require.Empty(t, png)
}
