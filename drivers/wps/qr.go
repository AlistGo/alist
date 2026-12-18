package wps

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/skip2/go-qrcode"
	"golang.org/x/net/publicsuffix"
)

const (
	qrEndpoint  = "https://qr.wps.cn/api/v3/login_qrcode"
	wpsAccount  = "https://account.wps.cn"
	docsAccount = "https://account.kdocs.cn"
)

var (
	ErrQRExpired  = errors.New("WPS QR code expired")
	ErrQRCanceled = errors.New("WPS QR login canceled")
	errQRNetwork  = errors.New("cannot reach WPS, try again")
	errQRResponse = errors.New("unexpected response from the WPS QR service, refresh the QR code")
	errQRGrant    = errors.New("WPS authorization is not finished: refresh the QR code or use a KDocs Cookie")
)

// QRLogin belongs to one scan only. The jar, PKCE verifier and grants never go
// to the AList browser, nor are they shared with the drive's HTTP client.
type QRLogin struct {
	client                *http.Client
	ua, loginID, verifier string
}

type qrResponse struct {
	Result   string `json:"result"`
	LoginID  string `json:"loginid"`
	State    string `json:"state"`
	AuthCode string `json:"authcode"`
	KSOCode  string `json:"kso_authcode"`
	Data     struct {
		AuthorizationCode string `json:"authorization_code"`
	} `json:"data"`
}

func newPKCE() (verifier, challenge string) {
	var key [32]byte
	rand.Read(key[:])
	verifier = base64.RawURLEncoding.EncodeToString(key[:])
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func StartQRLogin(ctx context.Context, ua string) (*QRLogin, []byte, error) {
	if ua == "" {
		ua = base.UserAgent
	}
	client := newClient()
	client.Timeout = 40 * time.Second // WPS long polls for ~30 seconds.
	client.Jar, _ = cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	verifier, challenge := newPKCE()
	q := &QRLogin{client: client, ua: ua, verifier: verifier}
	values := url.Values{"accessid": {"375024576"}, "code_challenge": {challenge}}
	res, err := q.request(ctx, qrEndpoint+"?"+values.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	if res.LoginID == "" || len(res.LoginID) > 256 || url.PathEscape(res.LoginID) != res.LoginID || strings.ContainsAny(res.LoginID, ".?#") {
		return nil, nil, errQRResponse
	}
	q.loginID = res.LoginID
	// Same text as WPS /login_qrcode/url with data={}. Render it locally.
	png, err := qrcode.Encode(wpsAccount+"/qr/"+q.loginID, qrcode.Medium, 320)
	if err != nil {
		return nil, nil, errQRResponse
	}
	return q, png, nil
}

func (q *QRLogin) request(ctx context.Context, endpoint string, payload any) (qrResponse, error) {
	var res qrResponse
	method, contentType := http.MethodGet, "application/json"
	var body io.Reader
	if payload != nil {
		method = http.MethodPost
		if form, ok := payload.(url.Values); ok {
			contentType = "application/x-www-form-urlencoded"
			body = strings.NewReader(form.Encode())
		} else {
			data, err := json.Marshal(payload)
			if err != nil {
				return res, errQRResponse
			}
			body = bytes.NewReader(data)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return res, errQRResponse
	}
	req.Header.Set("User-Agent", q.ua)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", wpsAccount+"/")
	if method == http.MethodPost {
		origin := "https://" + req.URL.Host
		req.Header.Set("Origin", origin)
		req.Header.Set("Referer", origin+"/")
		req.Header.Set("Content-Type", contentType)
		csrf := ""
		for _, c := range q.client.Jar.Cookies(req.URL) {
			if c.Name == "csrf" {
				csrf = c.Value
			}
		}
		if csrf == "" {
			var nonce [16]byte
			rand.Read(nonce[:])
			csrf = hex.EncodeToString(nonce[:])
			q.client.Jar.SetCookies(req.URL, []*http.Cookie{{Name: "csrf", Value: csrf, Path: "/", Secure: true}})
		}
		req.Header.Set("X-CSRFToken", csrf)
	}
	resp, err := q.client.Do(req)
	if err != nil {
		// url.Error includes the full loginid in its URL.
		return res, errQRNetwork
	}
	defer resp.Body.Close()
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res)
	switch res.Result {
	case "InvalidQRLoginId", "QRCodeExpired":
		return res, ErrQRExpired
	case "QRCodeCanceled", "QRCodeCancelled", "UserCancel":
		return res, ErrQRCanceled
	case "RiskUserDeviceLimit":
		return res, errors.New("too many devices are signed in to WPS, remove one in WPS first")
	}
	if resp.StatusCode >= 500 {
		return res, errQRNetwork
	}
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || (res.Result != "" && res.Result != "ok") {
		if method == http.MethodPost {
			return res, errQRGrant
		}
		return res, errQRResponse
	}
	return res, nil
}

// Wait runs a single upstream long poll at a time. A canceled or expired
// session stops even if WPS has not returned from a pending poll.
func (q *QRLogin) Wait(ctx context.Context, scanned func()) (string, error) {
	state := "scan"
	failures := 0
	for {
		query := url.Values{"loginid": {q.loginID}, "state": {state}}
		res, err := q.request(ctx, qrEndpoint+"/login?"+query.Encode(), nil)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			failures++
			if !errors.Is(err, errQRNetwork) || failures > 3 {
				return "", err
			}
		} else {
			failures = 0
			switch res.State {
			case "scan":
				if state == "scan" {
					scanned()
					state = "confirm"
					continue
				}
			case "pending":
			case "logined":
				return q.exchange(ctx, res)
			case "cancel", "canceled", "cancelled":
				return "", ErrQRCanceled
			case "expired":
				return "", ErrQRExpired
			default:
				return "", errQRResponse
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second * time.Duration(1+failures)):
		}
	}
}

// WPS uses the WebCrypto representation: an encoded public JWK and a
// 64-byte P-256 signature (R || S, not ASN.1).
func qrGrant(code, verifier string) (map[string]any, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, errQRGrant
	}
	sum := sha256.Sum256([]byte(code))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return nil, errQRGrant
	}
	var signature [64]byte
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	encode := base64.RawURLEncoding.EncodeToString
	jwk, err := json.Marshal(map[string]any{
		"kty": "EC", "crv": "P-256", "ext": true, "key_ops": []string{"verify"},
		"x": encode(key.X.FillBytes(make([]byte, 32))), "y": encode(key.Y.FillBytes(make([]byte, 32))),
	})
	if err != nil {
		return nil, errQRGrant
	}
	return map[string]any{
		"grant_type": "authorization_code", "login_scenario": "qr", "is_append": false,
		"code": code, "code_verifier": verifier, "slv": "ecdsa_itk",
		"public_key": encode(jwk), "code_sign": encode(signature[:]),
	}, nil
}

func (q *QRLogin) exchange(ctx context.Context, res qrResponse) (string, error) {
	var err error
	switch {
	case res.KSOCode != "":
		payload, e := qrGrant(res.KSOCode, q.verifier)
		if e != nil {
			return "", e
		}
		_, err = q.request(ctx, wpsAccount+"/passport/secure/api/grant_token", payload)
	case res.AuthCode != "":
		_, err = q.request(ctx, wpsAccount+"/api/session/exchange/login", url.Values{"authcode": {res.AuthCode}})
	default:
		return "", errQRGrant
	}
	if err != nil {
		return "", err
	}
	if cookie := q.validSession(ctx, wpsAccount); cookie != "" {
		return cookie, nil
	}

	// For accounts with a separate KDocs session follow the two exchanges
	// used by /passport/singlesso and /passport/singlesign.
	verifier, challenge := newPKCE()
	auth, err := q.request(ctx, wpsAccount+"/passport/secure/api/grant_authorize_code",
		map[string]string{"mode": "authorize", "code_challenge": challenge})
	if err != nil || auth.Data.AuthorizationCode == "" {
		return "", errQRGrant
	}
	_, err = q.request(ctx, docsAccount+"/passport/secure/api/grant_token", map[string]string{
		"grant_type": "authorization_code", "code": auth.Data.AuthorizationCode, "code_verifier": verifier,
		"login_scenario": "cross_domain", "slv": "ecdsa_itk",
	})
	if err != nil {
		return "", err
	}
	if cookie := q.validSession(ctx, docsAccount); cookie != "" {
		return cookie, nil
	}
	return "", errQRGrant
}

func (q *QRLogin) validSession(ctx context.Context, account string) string {
	u, _ := url.Parse(account + "/")
	for _, c := range q.client.Jar.Cookies(u) {
		if c.Name == "wps_sid" && c.Value != "" {
			cookie := c.String()
			if CheckLogin(ctx, cookie, q.ua) == nil {
				return cookie
			}
		}
	}
	return ""
}
