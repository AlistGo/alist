package _189pc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	log "github.com/sirupsen/logrus"
)

// In-page sign-in (driver.Login). "qr": scan the QR code with the Tianyi
// Cloud app and confirm on the phone. "password": username and password,
// with the captcha 189 Cloud sometimes asks for. The result is the token
// pair Init restores the session from.

const (
	loginMethodQR       = "qr"
	loginMethodPassword = "password"
)

func (y *Cloud189PC) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{
		{Name: loginMethodQR},
		{Name: loginMethodPassword, Fields: []string{"username", "password"}},
	}
}

func (y *Cloud189PC) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	nd := &Cloud189PC{client: newClient()}
	if len(form) > 0 {
		if err := json.Unmarshal(form, &nd.Addition); err != nil {
			return nil, errors.New("invalid storage settings")
		}
	}
	// a sign-in gets new tokens, never reuses the saved ones
	nd.AccessToken, nd.RefreshToken = "", ""
	switch method {
	case loginMethodQR:
		p, err := nd.getQRCode(ctx)
		if err != nil {
			return nil, err
		}
		return startQRLogin(nd, p), nil
	case loginMethodPassword:
		nd.Username = strings.TrimSpace(nd.Username)
		if nd.Username == "" || nd.Password == "" {
			return nil, errors.New("enter the 189 Cloud username and password first")
		}
		return &passwordLogin{d: nd}, nil
	}
	return nil, errors.New("unknown sign-in method")
}

// signedIn returns the credentials to save.
func signedIn(d *Cloud189PC) driver.LoginStep {
	return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{
		"access_token":  d.AccessToken,
		"refresh_token": d.RefreshToken,
		"user_finger":   d.UserFinger,
	}}
}

// qrLogin polls the QR code state in the background, so Step returns at once.
type qrLogin struct {
	d      *Cloud189PC
	p      *qrLoginParam
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu   sync.Mutex
	step driver.LoginStep
	err  error
}

func startQRLogin(d *Cloud189PC, p *qrLoginParam) *qrLogin {
	ctx, cancel := context.WithCancel(context.Background())
	f := &qrLogin{d: d, p: p, cancel: cancel, done: make(chan struct{}), step: scanStep(p.UUID)}
	go f.poll(ctx)
	return f
}

func scanStep(content string) driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the Tianyi Cloud app.",
		Params:  map[string]string{"app": "Tianyi Cloud"},
		QRCode:  content,
	}
}

func scannedStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scanned",
		Message: "Scanned. Confirm the sign-in on your phone.",
	}
}

func (f *qrLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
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
	failures, last := 0, qrStateWaiting
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(qrPollInterval):
		}
		status, redirect, err := f.d.qrState(ctx, f.p)
		if err == nil && status != last {
			// states only: no tokens or links
			log.Debugf("189pc: QR sign-in state %d -> %d", last, status)
			last = status
		} else if err != nil {
			log.Debugf("189pc: QR sign-in poll failed: %v", err)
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
		switch status {
		case qrStateWaiting:
			f.set(scanStep(f.p.UUID), nil)
		case qrStateScanned:
			f.set(scannedStep(), nil)
		case qrStateDone:
			if err := f.d.exchangeSession(ctx, redirect); err != nil {
				if ctx.Err() == nil {
					f.set(driver.LoginStep{}, err)
				}
				return
			}
			f.set(signedIn(f.d), nil)
			return
		case qrStateExpired:
			f.set(driver.LoginStep{}, errors.New("the QR code expired, start the sign-in again"))
			return
		default:
			f.set(driver.LoginStep{}, fmt.Errorf("189 Cloud QR sign-in failed (status %d)", status))
			return
		}
	}
}

// passwordLogin signs in with the username and password and asks for the
// captcha when 189 Cloud wants one.
type passwordLogin struct {
	d       *Cloud189PC
	param   *LoginParam
	captcha []byte // the image while waiting for the captcha
}

func (f *passwordLogin) Close() {}

func (f *passwordLogin) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if f.captcha == nil {
		return f.begin(ctx, true)
	}
	if in == nil {
		return f.captchaStep(), nil
	}
	code := strings.TrimSpace(in["captcha"])
	if code == "" {
		return f.captchaStep(), errors.New("enter the characters shown in the image")
	}
	err := f.d.submitPassword(ctx, f.param, code)
	if err == nil {
		return signedIn(f.d), nil
	}
	if ctx.Err() != nil {
		return driver.LoginStep{}, err
	}
	// a captcha is good for one attempt: show a new one with the error
	step, beginErr := f.begin(ctx, false)
	if beginErr != nil || step.State == "" {
		return driver.LoginStep{}, err
	}
	return step, err
}

// begin starts a sign-in attempt. Without a captcha it submits at once when
// submit is set, else it ends the flow (a retry after a failed attempt).
func (f *passwordLogin) begin(ctx context.Context, submit bool) (driver.LoginStep, error) {
	param, captcha, err := f.d.startPasswordLogin(ctx)
	if err != nil {
		return driver.LoginStep{}, err
	}
	if captcha != nil {
		f.param, f.captcha = param, captcha
		return f.captchaStep(), nil
	}
	f.param, f.captcha = nil, nil
	if !submit {
		return driver.LoginStep{}, nil
	}
	if err := f.d.submitPassword(ctx, param, ""); err != nil {
		return driver.LoginStep{}, err
	}
	return signedIn(f.d), nil
}

func (f *passwordLogin) captchaStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_captcha",
		Message: "Enter the characters shown in the image.",
		QRImage: f.captcha,
		Inputs:  []driver.LoginInput{{Name: "captcha"}},
	}
}

var _ driver.Login = (*Cloud189PC)(nil)
