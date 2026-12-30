package quark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// In-page sign-in (driver.Login) for Quark: the storage page shows the web
// CAS QR code, the background poll waits for the scan to be confirmed and
// the issued Cookie is checked against the root folder before it is saved.
// UC has no QR sign-in and offers no method.

const loginMethodQR = "qr"

var errQRExpired = errors.New("the QR code expired, start the sign-in again")

func (d *QuarkOrUC) LoginMethods() []driver.LoginMethod {
	if d.config.Name != "Quark" {
		return nil
	}
	return []driver.LoginMethod{{Name: loginMethodQR}}
}

func (d *QuarkOrUC) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	if d.config.Name != "Quark" || method != loginMethodQR {
		return nil, errors.New("this storage does not support that sign-in method")
	}
	// Only the root folder is read: the Cookie must be able to list it.
	var settings struct {
		RootFolderID string `json:"root_folder_id"`
	}
	if len(form) != 0 && json.Unmarshal(form, &settings) != nil {
		return nil, errors.New("invalid storage settings")
	}
	newClient := d.qrClientFactory
	if newClient == nil {
		newClient = NewQRClient
	}
	client := newClient()
	qrURL, err := client.Start(ctx)
	if err != nil {
		return nil, err
	}
	interval := d.qrPollInterval
	if interval <= 0 {
		interval = QRPollDelay
	}
	expires := time.Now().Add(QRDuration)
	rootID := strings.TrimSpace(settings.RootFolderID)
	pending := driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the Quark app.",
		Params:  map[string]string{"app": "Quark"},
		QRCode:  qrURL,
	}
	async := storagelogin.StartAsync(pending, func(ctx context.Context) (driver.LoginStep, error) {
		ctx, cancel := context.WithDeadline(ctx, expires)
		defer cancel()
		return waitQuarkQR(ctx, client, rootID, interval)
	})
	return &quarkQRFlow{Async: async, expires: expires}, nil
}

// quarkQRFlow reports the time left on the QR code while it waits.
type quarkQRFlow struct {
	*storagelogin.Async
	expires time.Time
}

func (f *quarkQRFlow) Step(ctx context.Context, input map[string]string) (driver.LoginStep, error) {
	step, err := f.Async.Step(ctx, input)
	if step.State == driver.LoginStatePending {
		step.ExpiresIn = max(1, int(math.Ceil(time.Until(f.expires).Seconds())))
	}
	return step, err
}

// waitQuarkQR polls the CAS status until the scan is confirmed, then checks
// the issued Cookie against the root folder.
func waitQuarkQR(ctx context.Context, client *QRClient, rootID string, interval time.Duration) (driver.LoginStep, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return driver.LoginStep{}, qrWaitError(ctx)
		case <-ticker.C:
		}
		status, cookieStr, err := client.Poll(ctx)
		if ctx.Err() != nil {
			return driver.LoginStep{}, qrWaitError(ctx)
		}
		if err != nil {
			if status == "waiting" { // temporary: try again
				continue
			}
			return driver.LoginStep{}, err
		}
		switch status {
		case "waiting":
			continue
		case "expired":
			return driver.LoginStep{}, errQRExpired
		case "authorized":
			if err := client.CheckMount(ctx, cookieStr, rootID); err != nil {
				if ctx.Err() != nil {
					return driver.LoginStep{}, qrWaitError(ctx)
				}
				return driver.LoginStep{}, err
			}
			return driver.LoginStep{
				State:  driver.LoginStateDone,
				Result: map[string]any{"cookie": cookieStr},
			}, nil
		default:
			return driver.LoginStep{}, fmt.Errorf("unexpected Quark sign-in status %q", status)
		}
	}
}

func qrWaitError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errQRExpired
	}
	return ctx.Err()
}

var _ driver.Login = (*QuarkOrUC)(nil)
