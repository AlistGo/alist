package vivo_cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// In-page sign-in (driver.Login): the vivo account QR code, scanned with a
// vivo phone, or a mainland China mobile number and the SMS code. SMS may
// ask for a DingXiang slider first. The result is the vivo account cookies
// vivo Cloud accepts.

const (
	loginMethodQR  = "qr"
	loginMethodSMS = "sms"
)

// QR code answers of passport.vivo.com.cn.
const (
	qrWaitScan    = 15015 // not scanned yet
	qrExpired     = 15016 // expired: a new code is needed
	qrWaitConfirm = 15021 // scanned, not confirmed yet
	qrRenew       = 15022 // the page fetches a new code
)

const (
	qrPollFailures = 3 // consecutive failed polls that end the sign-in
	qrRenewals     = 3 // new codes fetched for one sign-in at most
)

// Variables so tests can point at fakes and poll faster.
var (
	passportBase   = "https://passport.vivo.com.cn"
	webcloudBase   = "https://webcloud.vivo.com.cn"
	diskBase       = "https://clouddisk-api.vivo.com.cn"
	qrPollInterval = 2 * time.Second
)

var errQRExpired = errors.New("the QR code expired: start the sign-in again")

func (d *VivoCloud) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodQR}, {Name: loginMethodSMS}}
}

// StartLogin needs nothing from the form: every sign-in starts a new vivo
// account session.
func (d *VivoCloud) StartLogin(ctx context.Context, method string, _ json.RawMessage) (driver.LoginFlow, error) {
	if method == loginMethodSMS {
		return newSMSFlow(), nil
	}
	if method != loginMethodQR {
		return nil, storagelogin.ErrMethod
	}
	s := newPassportSession()
	code, err := s.newQRCode(ctx)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithCancel(context.Background())
	f := &qrLogin{s: s, code: code, cancel: cancel, done: make(chan struct{}), step: scanStep(code)}
	go f.poll(pctx)
	return f, nil
}

func passportError(e envelope) error {
	if e.Msg != "" {
		return fmt.Errorf("vivo account sign-in failed: %s (code %d)", e.Msg, e.Code)
	}
	return fmt.Errorf("vivo account sign-in failed (code %d)", e.Code)
}

func (s *passportSession) newQRCode(ctx context.Context) (string, error) {
	e, err := s.call(ctx, "/pass/QRCode/login/generateQRCode", []param{
		{"QRCodeScene", "pcLogin"},
		{"client_id", passportClientID},
	})
	if err != nil {
		return "", err
	}
	if e.Code != 0 {
		return "", passportError(e)
	}
	var data struct {
		ScanCodeNum string `json:"scanCodeNum"`
	}
	if json.Unmarshal(e.Data, &data) != nil || data.ScanCodeNum == "" {
		return "", errBadResponse
	}
	return data.ScanCodeNum, nil
}

func scanStep(code string) driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the vivo Account app.",
		Params:  map[string]string{"app": "vivo Account"},
		QRCode:  code,
	}
}

func scannedStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scanned",
		Message: "Scanned. Confirm the sign-in on your phone.",
	}
}

// qrLogin polls the QR code in the background, so Step returns at once.
type qrLogin struct {
	s      *passportSession
	code   string
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu   sync.Mutex
	step driver.LoginStep
	err  error
}

func (f *qrLogin) Step(context.Context, map[string]string) (driver.LoginStep, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.step, f.err
}

func (f *qrLogin) Close() {
	f.once.Do(f.cancel)
	<-f.done
}

func (f *qrLogin) set(step driver.LoginStep, err error) {
	f.mu.Lock()
	f.step, f.err = step, err
	f.mu.Unlock()
}

func (f *qrLogin) poll(ctx context.Context) {
	defer close(f.done)
	failures, renewals, scanned := 0, 0, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(qrPollInterval):
		}
		var e envelope
		var err error
		if scanned {
			// The page asks with rememberMe and a device ID from a
			// fingerprinting script; it sends an empty one when that
			// script does not load.
			e, err = f.s.call(ctx, "/pass/QRCode/login/checkUserConfirm", []param{
				{"scanCodeNum", f.code},
				{"rememberMe", "true"},
				{"clientId", passportClientID},
				{"client_id", passportClientID},
				{"smDeviceId", ""},
			})
		} else {
			e, err = f.s.call(ctx, "/pass/QRCode/login/checkQRCodeState", []param{
				{"scanCodeNum", f.code},
				{"client_id", passportClientID},
			})
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// ride out a short network problem
			if failures++; failures >= qrPollFailures {
				f.set(driver.LoginStep{}, err)
				return
			}
			continue
		}
		failures = 0
		switch {
		case e.Code == qrWaitScan || e.Code == qrWaitConfirm:
		case e.Code == qrExpired:
			f.set(driver.LoginStep{}, errQRExpired)
			return
		case e.Code == qrRenew:
			if renewals++; renewals > qrRenewals {
				f.set(driver.LoginStep{}, errQRExpired)
				return
			}
			code, err := f.s.newQRCode(ctx)
			if err != nil {
				f.set(driver.LoginStep{}, err)
				return
			}
			f.code, scanned = code, false
			f.set(scanStep(code), nil)
		case e.Code != 0:
			f.set(driver.LoginStep{}, passportError(e))
			return
		case !scanned:
			scanned = true
			f.set(scannedStep(), nil)
		default:
			cookie, err := f.s.finish(ctx, e.Data)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				f.set(driver.LoginStep{}, err)
				return
			}
			f.set(driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{"cookie": cookie}}, nil)
			return
		}
	}
}

// finish does what the vivo account page does after a confirmed QR code:
// it hands the sign-in tickets to the other vivo domains and authorizes the
// vivo Cloud client. Then it checks that vivo Cloud accepts the session.
func (s *passportSession) finish(ctx context.Context, data json.RawMessage) (string, error) {
	var confirmed struct {
		MultiDomain []struct {
			ReqPath string `json:"reqPath"`
			Ticket  string `json:"ticket"`
		} `json:"multiDomain"`
	}
	_ = json.Unmarshal(data, &confirmed)
	base, _ := url.Parse(passportBase + "/")
	for _, m := range confirmed.MultiDomain {
		u, err := base.Parse(m.ReqPath)
		if err != nil || m.Ticket == "" || !trustedURL(u) {
			continue
		}
		s.visit(ctx, http.MethodPost, u.String(), url.Values{"ticket": {m.Ticket}})
	}
	authorize := url.Values{
		"client_id":     {passportClientID},
		"redirect_uri":  {passportRedirect},
		"response_type": {"code"},
	}
	s.visit(ctx, http.MethodGet, passportBase+"/v3/web/login/authorize?"+authorize.Encode(), nil)

	if err := s.checkCloud(ctx); err != nil {
		return "", err
	}
	cookie := s.cookieHeader()
	if cookie == "" {
		return "", errors.New("the vivo account sign-in returned no session")
	}
	return cookie, nil
}

// checkCloud asks vivo Cloud whether the new session is signed in.
func (s *passportSession) checkCloud(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, webcloudBase+"/queryaccount", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Referer", "https://yun.vivo.com.cn/")
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var e envelope
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if json.Unmarshal(body, &e) != nil {
		return errBadResponse
	}
	if e.Code != 0 {
		return fmt.Errorf("signed in to the vivo account, but vivo Cloud did not accept the session (code %d)", e.Code)
	}
	return nil
}

// trustedURL reports whether cookies and tokens may be sent to u: a vivo
// host over HTTPS, or one of the configured API hosts.
func trustedURL(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	for _, b := range []string{passportBase, webcloudBase, diskBase} {
		if bu, err := url.Parse(b); err == nil && bu.Scheme == u.Scheme && bu.Host == u.Host {
			return true
		}
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (strings.HasSuffix(host, ".vivo.com.cn") || strings.HasSuffix(host, ".vivo.com"))
}

var (
	_ driver.Login     = (*VivoCloud)(nil)
	_ driver.LoginFlow = (*qrLogin)(nil)
)
