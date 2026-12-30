package quark

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// quarkQRProvider fakes the Quark CAS and drive endpoints used by the QR sign-in.
type quarkQRProvider struct {
	ticket   func(r *http.Request, n int32) (*http.Response, error)
	list     func(r *http.Request) *http.Response
	polls    atomic.Int32
	rootSeen atomic.Value
}

func (p *quarkQRProvider) transport() http.RoundTripper {
	return qrTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
		case quarkQRHomeURL:
			return qrTestResponse(200, "<html>", "ctoken=csrf-1; Secure; Path=/"), nil
		case quarkQRTokenURL:
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"token":"flow-token"}}}`), nil
		case quarkQRTicketURL:
			return p.ticket(r, p.polls.Add(1))
		case quarkQRExchangeURL:
			return qrTestResponse(200, `{"success":true}`, "__pus=p1; Path=/; Secure", "__puus=u1; Path=/; Secure"), nil
		case quarkQRListURL:
			p.rootSeen.Store(r.URL.Query().Get("pdir_fid"))
			if p.list != nil {
				return p.list(r), nil
			}
			return qrTestResponse(200, `{"status":200,"code":0,"data":{"list":[{"fid":"f1"}]}}`), nil
		default:
			return qrTestResponse(404, `{}`), nil
		}
	})
}

func newQuarkLoginDriver(name string, p *quarkQRProvider, started *atomic.Int32) *QuarkOrUC {
	return &QuarkOrUC{
		config:         driver.Config{Name: name, DefaultRoot: "0"},
		qrPollInterval: 5 * time.Millisecond,
		qrClientFactory: func() *QRClient {
			if started != nil {
				started.Add(1)
			}
			c := NewQRClient()
			if p != nil {
				c.HTTPClient.Transport = p.transport()
			}
			return c
		},
	}
}

// pollUntil polls the session until the step leaves pending or fails.
func pollUntil(t *testing.T, m *storagelogin.Manager, id string, tgt storagelogin.Target) (driver.LoginStep, error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		step, err := m.Step(context.Background(), id, tgt, nil)
		if err != nil || step.State != driver.LoginStatePending {
			return step, err
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the sign-in never left the pending step")
	return driver.LoginStep{}, nil
}

func TestQuarkQRLoginFlow(t *testing.T) {
	p := &quarkQRProvider{ticket: func(r *http.Request, n int32) (*http.Response, error) {
		if r.URL.Query().Get("token") != "flow-token" {
			t.Errorf("poll used token %q", r.URL.Query().Get("token"))
		}
		if n < 3 {
			return qrTestResponse(200, `{"status":50004001}`), nil
		}
		return qrTestResponse(200, `{"status":2000000,"data":{"members":{"service_ticket":"ST-flow"}}}`), nil
	}}
	d := newQuarkLoginDriver("Quark", p, nil)

	methods := d.LoginMethods()
	if len(methods) != 1 || methods[0].Name != "qr" || len(methods[0].Fields) != 0 {
		t.Fatalf("LoginMethods = %+v", methods)
	}

	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "Quark"}
	id, step, err := m.Start(context.Background(), tgt, d, "qr", json.RawMessage(`{"cookie":"","root_folder_id":" folder-1 "}`))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if step.State != driver.LoginStatePending || step.Prompt != "scan_qr" || step.Params["app"] != "Quark" || step.Message == "" {
		t.Fatalf("first step = %+v", step)
	}
	if !strings.HasPrefix(step.QRCode, quarkQRScanURL+"?") || !strings.Contains(step.QRCode, "token=flow-token") {
		t.Fatalf("QR code content = %q", step.QRCode)
	}
	if !strings.HasPrefix(string(step.QRImage), "\x89PNG") {
		t.Fatal("the QR code was not rendered as a PNG")
	}
	if step.ExpiresIn <= 0 || step.ExpiresIn > int(QRDuration/time.Second) {
		t.Fatalf("ExpiresIn = %d", step.ExpiresIn)
	}

	step, err = pollUntil(t, m, id, tgt)
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step = %+v, err = %v", step, err)
	}
	if raw, _ := json.Marshal(step); strings.Contains(string(raw), "p1") || strings.Contains(string(raw), "u1") {
		t.Fatalf("the step sent to the page leaks the Cookie: %s", raw)
	}
	result, err := m.Claim(id, tgt)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if len(result) != 1 || result["cookie"] != "__pus=p1; __puus=u1" {
		t.Fatalf("result = %#v", result)
	}
	m.Finish(id, true)
	if got, _ := p.rootSeen.Load().(string); got != "folder-1" {
		t.Fatalf("the Cookie was checked on folder %q, want folder-1", got)
	}
}

func TestQuarkQRLoginPollDoesNotWaitAndCancelStopsPolling(t *testing.T) {
	inFlight := make(chan struct{})
	released := make(chan struct{})
	var once sync.Once
	p := &quarkQRProvider{ticket: func(r *http.Request, n int32) (*http.Response, error) {
		// a provider that never answers: the request ends only when canceled
		once.Do(func() { close(inFlight) })
		<-r.Context().Done()
		close(released)
		return nil, r.Context().Err()
	}}
	d := newQuarkLoginDriver("Quark", p, nil)
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "Quark", StorageID: 7}
	id, _, err := m.Start(context.Background(), tgt, d, "qr", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("the background poll never reached the provider")
	}
	for i := 0; i < 3; i++ {
		begin := time.Now()
		step, err := m.Step(context.Background(), id, tgt, nil)
		if err != nil || step.State != driver.LoginStatePending || step.Prompt != "scan_qr" {
			t.Fatalf("poll = %+v, %v", step, err)
		}
		if time.Since(begin) > 500*time.Millisecond {
			t.Fatal("a poll waited for the provider")
		}
	}

	m.Cancel(id, tgt)
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("canceling the sign-in did not stop the background poll")
	}
	if _, err := m.Step(context.Background(), id, tgt, nil); !errors.Is(err, storagelogin.ErrNoSession) {
		t.Fatalf("step after cancel: %v", err)
	}
	if n := p.polls.Load(); n != 1 {
		t.Fatalf("polls = %d, want 1", n)
	}
}

func TestQuarkQRLoginExpired(t *testing.T) {
	p := &quarkQRProvider{ticket: func(r *http.Request, n int32) (*http.Response, error) {
		return qrTestResponse(200, `{"status":50004002}`), nil
	}}
	d := newQuarkLoginDriver("Quark", p, nil)
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "Quark"}
	id, _, err := m.Start(context.Background(), tgt, d, "qr", nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	step, err := pollUntil(t, m, id, tgt)
	if !errors.Is(err, errQRExpired) || step.State != "" {
		t.Fatalf("step = %+v, err = %v, want the flow to end as expired", step, err)
	}
	if _, err := m.Claim(id, tgt); !errors.Is(err, storagelogin.ErrNotDone) {
		t.Fatalf("Claim after expiry: %v", err)
	}
}

func TestQuarkQRLoginRejectsCookieThatCannotListRoot(t *testing.T) {
	p := &quarkQRProvider{
		ticket: func(r *http.Request, n int32) (*http.Response, error) {
			return qrTestResponse(200, `{"status":2000000,"data":{"members":{"service_ticket":"ST-x"}}}`), nil
		},
		list: func(r *http.Request) *http.Response {
			return qrTestResponse(403, `{"status":401,"code":31001}`)
		},
	}
	d := newQuarkLoginDriver("Quark", p, nil)
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "Quark"}
	id, _, err := m.Start(context.Background(), tgt, d, "qr", json.RawMessage(`{"root_folder_id":"other"}`))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := pollUntil(t, m, id, tgt); !errors.Is(err, ErrQRInvalidCookie) {
		t.Fatalf("err = %v, want ErrQRInvalidCookie", err)
	}
}

func TestQuarkQRLoginStartErrors(t *testing.T) {
	var started atomic.Int32
	uc := newQuarkLoginDriver("UC", nil, &started)
	if methods := uc.LoginMethods(); len(methods) != 0 {
		t.Fatalf("UC LoginMethods = %+v, want none", methods)
	}
	m := storagelogin.NewManager()
	if _, _, err := m.Start(context.Background(), storagelogin.Target{Owner: "dev", Driver: "UC"}, uc, "qr", nil); !errors.Is(err, storagelogin.ErrMethod) {
		t.Fatalf("UC start: %v", err)
	}
	if _, err := uc.StartLogin(context.Background(), "qr", nil); err == nil {
		t.Fatal("UC must not start a Quark QR sign-in")
	}
	quark := newQuarkLoginDriver("Quark", nil, &started)
	if _, err := quark.StartLogin(context.Background(), "qr", json.RawMessage(`{"root_folder_id":`)); err == nil {
		t.Fatal("invalid settings were accepted")
	}
	if _, err := quark.StartLogin(context.Background(), "password", nil); err == nil {
		t.Fatal("an unknown method was accepted")
	}
	if n := started.Load(); n != 0 {
		t.Fatalf("%d QR sessions were started", n)
	}
}

func TestInitNeverStartsQRSignIn(t *testing.T) {
	for _, name := range []string{"Quark", "UC"} {
		t.Run(name, func(t *testing.T) {
			var started atomic.Int32
			d := newQuarkLoginDriver(name, nil, &started)
			err := d.Init(context.Background())
			if err == nil || !strings.Contains(err.Error(), "edit the storage") || strings.Contains(err.Error(), "data:image") {
				t.Fatalf("Init without a Cookie: %v", err)
			}
			if name == "Quark" && !strings.Contains(err.Error(), "QR code on the storage page") {
				t.Fatalf("the Quark error does not point to the storage page sign-in: %v", err)
			}
			if started.Load() != 0 {
				t.Fatal("Init started a QR sign-in")
			}
		})
	}
}

func TestInitReportsExpiredCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnauthorized, Resp{Status: 401, Code: 31001, Message: "require login [guest]"})
	}))
	defer srv.Close()

	var started atomic.Int32
	d := newTestDriver(srv.URL)
	d.config = driver.Config{Name: "Quark", DefaultRoot: "0"}
	d.Cookie = "__puus=stale"
	d.qrClientFactory = func() *QRClient {
		started.Add(1)
		return NewQRClient()
	}
	err := d.Init(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid or expired") || !strings.Contains(err.Error(), "sign in again") {
		t.Fatalf("Init with an expired Cookie: %v", err)
	}
	if started.Load() != 0 {
		t.Fatal("Init started a QR sign-in")
	}
}
