package wps

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// In-page sign-in (driver.Login): scan the QR code with the WPS app, confirm
// on the phone, and the flow returns the wps_sid Cookie to save.

const (
	loginMethodQR = "qr"
	// qrScanTTL bounds one QR code; WPS expires it on its side as well.
	qrScanTTL = 3 * time.Minute
	// qrStartTimeout bounds the request that fetches a new QR code.
	qrStartTimeout = 12 * time.Second
)

var (
	errLoginQRExpired  = errors.New("the WPS QR code expired, start the sign-in again")
	errLoginQRCanceled = errors.New("the sign-in was canceled in the WPS app, start the sign-in again")
)

func (d *Wps) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodQR}}
}

func (d *Wps) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	if method != loginMethodQR {
		return nil, storagelogin.ErrMethod
	}
	var a Addition
	if len(form) > 0 {
		if err := json.Unmarshal(form, &a); err != nil {
			return nil, errors.New("invalid storage settings")
		}
	}
	ua := strings.TrimSpace(a.CustomUA)
	if strings.ContainsAny(ua, "\r\n") {
		return nil, errors.New("the custom User-Agent must be a single line")
	}
	startCtx, stop := context.WithTimeout(ctx, qrStartTimeout)
	defer stop()
	q, png, err := StartQRLogin(startCtx, ua)
	if err != nil {
		return nil, err
	}
	return startQRFlow(q, png), nil
}

// qrFlow reports the QR code until the user scans it, then "scanned" until
// the sign-in is confirmed. The single upstream long poll runs in the
// background; Close cancels it.
type qrFlow struct {
	*storagelogin.Async
	png      []byte
	deadline time.Time
	scanned  atomic.Bool
}

func startQRFlow(q *QRLogin, png []byte) *qrFlow {
	f := &qrFlow{png: png, deadline: time.Now().Add(qrScanTTL)}
	f.Async = storagelogin.StartAsync(f.qrStep(), func(ctx context.Context) (driver.LoginStep, error) {
		ctx, cancel := context.WithDeadline(ctx, f.deadline)
		defer cancel()
		cookie, err := q.Wait(ctx, func() { f.scanned.Store(true) })
		switch {
		case err == nil:
			return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{"cookie": cookie}}, nil
		case errors.Is(err, ErrQRExpired), errors.Is(err, context.DeadlineExceeded):
			return driver.LoginStep{}, errLoginQRExpired
		case errors.Is(err, ErrQRCanceled):
			return driver.LoginStep{}, errLoginQRCanceled
		default:
			return driver.LoginStep{}, err
		}
	})
	return f
}

func (f *qrFlow) Step(ctx context.Context, input map[string]string) (driver.LoginStep, error) {
	step, err := f.Async.Step(ctx, input)
	if err != nil || step.State != driver.LoginStatePending {
		return step, err
	}
	if f.scanned.Load() {
		return f.withExpiry(driver.LoginStep{
			State:   driver.LoginStatePending,
			Prompt:  "scanned",
			Message: "Scanned. Confirm the sign-in on your phone.",
		}), nil
	}
	return f.withExpiry(f.qrStep()), nil
}

func (f *qrFlow) qrStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the WPS app.",
		Params:  map[string]string{"app": "WPS"},
		QRImage: f.png,
	}
}

func (f *qrFlow) withExpiry(step driver.LoginStep) driver.LoginStep {
	step.ExpiresIn = max(1, int(math.Ceil(time.Until(f.deadline).Seconds())))
	return step
}

var (
	_ driver.Login     = (*Wps)(nil)
	_ driver.LoginFlow = (*qrFlow)(nil)
)
