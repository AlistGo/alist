package quark

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/go-resty/resty/v2"
	"github.com/google/uuid"
)

type qrTestTransport func(*http.Request) (*http.Response, error)

func (f qrTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func qrTestResponse(status int, body string, cookies ...string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Set-Cookie": cookies},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestQRClientKeepsSessionAndUsesOnlyIssuedCookieForMount(t *testing.T) {
	client := NewQRClient()
	var polls, exchanges, probes int
	requestIDs := make(map[string]bool)
	client.HTTPClient.Transport = qrTestTransport(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		if endpoint != quarkQRListURL && (req.Header.Get("Referer") != quarkQRHomeURL || req.Header.Get("User-Agent") != quarkQRUserAgent) {
			t.Fatal("CAS browser headers are missing")
		}
		if req.URL.Host == "uop.quark.cn" {
			requestID := q.Get("request_id")
			if parsed, err := uuid.Parse(requestID); err != nil || parsed.Version() != 4 || requestIDs[requestID] {
				t.Fatal("expected unique UUIDv4 on each CAS request")
			}
			requestIDs[requestID] = true
			if q.Get("client_id") != "532" || q.Get("v") != "1.2" {
				t.Fatalf("unexpected CAS query fields: %v", q)
			}
		}
		switch endpoint {
		case quarkQRHomeURL:
			return qrTestResponse(200, "<html>", "ctoken=csrf-challenge; Secure; Path=/"), nil
		case quarkQRTokenURL:
			if req.Header.Get("Cookie") != "" {
				t.Fatal("host-scoped CSRF cookie leaked from pan to uop")
			}
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"token":"qr+token"}}}`, "_UP_example=qr-session; Domain=.quark.cn; Path=/; Secure"), nil
		case quarkQRTicketURL:
			polls++
			if q.Get("token") != "qr+token" || req.Header.Get("Cookie") != "_UP_example=qr-session" {
				t.Fatal("CAS QR token and cookie jar session were not reused")
			}
			if polls == 1 {
				return qrTestResponse(200, `{"status":50004001}`), nil
			}
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"service_ticket":"ST-confirmed"}}}`), nil
		case quarkQRExchangeURL:
			exchanges++
			_, csrfErr := req.Cookie("ctoken")
			_, sessionErr := req.Cookie("_UP_example")
			if q.Get("st") != "ST-confirmed" || q.Get("lw") != "scan" || req.Header.Get("X-CSRF-Token") != "csrf-challenge" || csrfErr != nil || sessionErr != nil {
				t.Fatal("ticket exchange did not carry the expected session and CSRF state")
			}
			return qrTestResponse(200, `{"success":true}`, "__puus=authenticated; Domain=pan.quark.cn; Path=/; Secure; HttpOnly"), nil
		case quarkQRListURL:
			probes++
			if req.Header.Get("Cookie") != "__puus=authenticated" || req.Header.Get("Referer") != "https://pan.quark.cn" {
				t.Fatal("directory probe must validate the issued cookie by itself")
			}
			if q.Get("pdir_fid") != "selected-folder" || q.Get("pr") != "ucpro" || q.Get("fr") != "pc" || q.Get("_page") != "1" || q.Get("_size") != "100" {
				t.Fatalf("unexpected Quark directory query: %v", q)
			}
			return qrTestResponse(200, `{"status":200,"code":0,"data":{"list":[{"fid":"movie-id"}]}}`), nil
		default:
			t.Fatalf("unexpected endpoint: %s", endpoint)
			return nil, nil
		}
	})

	ctx := context.Background()
	rawQR, err := client.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	qr, err := url.Parse(rawQR)
	if err != nil || qr.Scheme != "https" || qr.Host != "su.quark.cn" || qr.Path != "/4_eMHBJ" || qr.Query().Get("token") != "qr+token" {
		t.Fatalf("unexpected Quark QR payload: %q", rawQR)
	}
	if state, ck, err := client.Poll(ctx); state != "waiting" || ck != "" || err != nil {
		t.Fatalf("first poll state=%s, cookie=%q, err=%v", state, ck, err)
	}
	state, ck, err := client.Poll(ctx)
	if state != "authorized" || ck != "__puus=authenticated" || err != nil {
		t.Fatalf("second poll state=%s, cookie=%q, err=%v", state, ck, err)
	}
	if err := client.CheckMount(ctx, ck, "selected-folder"); err != nil {
		t.Fatal(err)
	}
	_, _, _ = client.Poll(ctx)
	if polls != 2 || exchanges != 1 || probes != 1 {
		t.Fatalf("expected 2 polls, 1 exchange, 1 probe. Got %d, %d, %d", polls, exchanges, probes)
	}
}

func TestQRClientCompletesWebCredentialsAfterExchange(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refreshURL string
	}{
		{name: "driver config issues cookie", refreshURL: quarkQRConfigURL},
		{name: "web listing issues cookie", refreshURL: quarkQRPCListURL},
		{name: "neither endpoint issues cookie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := NewQRClient()
			client.token = "approved-token"
			var exchanges, configCalls, webCalls int
			client.HTTPClient.Transport = qrTestTransport(func(req *http.Request) (*http.Response, error) {
				endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
				switch endpoint {
				case quarkQRTicketURL:
					return qrTestResponse(200, `{"status":2000000,"data":{"members":{"service_ticket":"ST-once"}}}`), nil
				case quarkQRExchangeURL:
					exchanges++
					return qrTestResponse(200, `{"success":true}`,
						"__pus=web-account; Domain=pan.quark.cn; Path=/; Secure; HttpOnly",
						"__uid=account-id; Domain=.quark.cn; Path=/; Secure",
						"__puus=; Max-Age=0; Path=/; Secure",
						"_UP_example=cas-session; Domain=.quark.cn; Path=/; Secure",
					), nil
				case quarkQRConfigURL, quarkQRPCListURL:
					if endpoint == quarkQRConfigURL {
						configCalls++
					} else {
						webCalls++
					}
					if got := req.Header.Get("Cookie"); got != "__pus=web-account; __uid=account-id" {
						t.Fatalf("%s received wrong auth cookie fields: %q", endpoint, got)
					}
					if endpoint == tc.refreshURL {
						return qrTestResponse(200, `{"status":200,"code":0}`, "__puus=download-session; Path=/; Secure; HttpOnly"), nil
					}
					return qrTestResponse(200, `{"status":200,"code":0}`), nil
				default:
					t.Fatalf("unexpected request %s", endpoint)
					return nil, nil
				}
			})

			state, ck, err := client.Poll(ctx)
			wantWebCalls := 1
			if tc.refreshURL == quarkQRConfigURL {
				wantWebCalls = 0
			}
			if exchanges != 1 || configCalls != 1 || webCalls != wantWebCalls {
				t.Fatalf("unexpected exchange/follow-up counts: %d/%d/%d", exchanges, configCalls, webCalls)
			}
			if tc.refreshURL == "" {
				if state != "" || ck != "" || err == nil || !strings.Contains(err.Error(), "drive API issued no credentials") {
					t.Fatalf("unexpected missing session cookie result: %q %q %v", state, ck, err)
				}
				return
			}
			if state != "authorized" || ck != "__pus=web-account; __puus=download-session; __uid=account-id" || err != nil {
				t.Fatalf("unexpected completed login: %q %q %v", state, ck, err)
			}
		})
	}
}

func TestQRClientDoesNotFollowRedirectAndSanitizesSecrets(t *testing.T) {
	client := NewQRClient()
	client.token = "secret-token"
	var requests int
	client.HTTPClient.Transport = qrTestTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "uop.quark.cn" {
			t.Fatal("CAS followed an unexpected redirect")
		}
		resp := qrTestResponse(http.StatusFound, "")
		resp.Header.Set("Location", "https://untrusted.example/test?token=secret-token")
		return resp, nil
	})
	state, _, err := client.Poll(context.Background())
	if requests != 1 || state != "" || err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("unexpected redirect behavior: requests=%d, state=%q, err=%v", requests, state, err)
	}
}

func TestQRClientCheckMountAuthFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"encrypted 401", 401, "not-json"},
		{"business auth code", 403, `{"status":401,"code":31001}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewQRClient()
			client.HTTPClient.Transport = qrTestTransport(func(req *http.Request) (*http.Response, error) {
				return qrTestResponse(tc.status, tc.body), nil
			})
			err := client.CheckMount(context.Background(), "__puus=bad", "")
			if !errors.Is(err, ErrQRInvalidCookie) {
				t.Fatalf("got err=%v, want ErrQRInvalidCookie", err)
			}
		})
	}
}

func TestQuarkDriverInitShowsQRAndAutoCompletesLogin(t *testing.T) {
	// Mock Quark driver API server for /config after QR auth succeeds
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1/clouddrive/config" {
			writeJSON(w, http.StatusOK, Resp{Status: 200, Code: 0, Message: "ok"})
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	var pollCount atomic.Int32
	qrTransport := qrTestTransport(func(req *http.Request) (*http.Response, error) {
		endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		switch endpoint {
		case quarkQRHomeURL:
			return qrTestResponse(200, "<html>", "ctoken=csrf-1; Secure; Path=/"), nil
		case quarkQRTokenURL:
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"token":"drv-qr-token"}}}`), nil
		case quarkQRTicketURL:
			if pollCount.Add(1) == 1 {
				return qrTestResponse(200, `{"status":50004001}`), nil
			}
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"service_ticket":"ST-drv"}}}`), nil
		case quarkQRExchangeURL:
			return qrTestResponse(200, `{"success":true}`, "__pus=p1; Path=/; Secure", "__puus=u1; Path=/; Secure"), nil
		case quarkQRListURL:
			return qrTestResponse(200, `{"status":200,"code":0,"data":{"list":[{"fid":"f1"}]}}`), nil
		default:
			return qrTestResponse(404, `{}`), nil
		}
	})

	d := &QuarkOrUC{
		Storage: model.Storage{MountPath: "/quark-qr-auto"},
		config:  driver.Config{Name: "Quark", DefaultRoot: "0"},
		conf: Conf{
			ua:      "test-ua",
			referer: "https://pan.quark.cn",
			api:     apiSrv.URL + "/1/clouddrive",
			pr:      "ucpro",
		},
		client:         resty.New(),
		qrPollInterval: 10 * time.Millisecond,
		qrClientFactory: func() *QRClient {
			c := NewQRClient()
			c.HTTPClient.Transport = qrTransport
			return c
		},
	}
	defer func() { _ = d.Drop(context.Background()) }()

	err := d.Init(context.Background())
	if err == nil || !strings.Contains(err.Error(), `data:image/png;base64,`) {
		t.Fatalf("expected QR HTML prompt on empty cookie init, got: %v", err)
	}
	// Verify the embedded base64 payload decodes to a valid PNG image
	idx := strings.Index(err.Error(), "data:image/png;base64,")
	b64 := err.Error()[idx+len("data:image/png;base64,"):]
	b64 = b64[:strings.Index(b64, `"`)]
	pngBytes, decErr := base64.StdEncoding.DecodeString(b64)
	if decErr != nil || !strings.HasPrefix(string(pngBytes), "\x89PNG") {
		t.Fatalf("embedded QR payload is not a valid PNG: err=%v", decErr)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.cookieMu.Lock()
		ck := d.Cookie
		d.cookieMu.Unlock()
		if ck == "__pus=p1; __puus=u1" && d.Storage.Status == op.WORK {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected background QR poller to save cookie and set status=work, got cookie=%q status=%q", d.Cookie, d.Storage.Status)
}

func TestUCDriverDoesNotStartQuarkQR(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnauthorized, Resp{Status: 401, Code: 31001, Message: "unauthorized"})
	}))
	defer srv.Close()

	var qrStarted atomic.Bool
	d := &QuarkOrUC{
		Storage: model.Storage{MountPath: "/uc-empty"},
		config:  driver.Config{Name: "UC", DefaultRoot: "0"},
		conf:    Conf{ua: "test-ua", referer: "https://drive.uc.cn", api: srv.URL + "/1/clouddrive", pr: "UCBrowser"},
		client:  resty.New(),
		qrClientFactory: func() *QRClient {
			qrStarted.Store(true)
			return NewQRClient()
		},
	}
	defer func() { _ = d.Drop(context.Background()) }()

	err := d.Init(context.Background())
	if qrStarted.Load() || (err != nil && strings.Contains(err.Error(), "data:image/png")) {
		t.Fatalf("UC driver must not start Quark QR login: qrStarted=%v err=%v", qrStarted.Load(), err)
	}
}
