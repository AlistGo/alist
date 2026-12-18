package _189_tv

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/go-resty/resty/v2"
)

// In-page sign-in (driver.Login): the TV app's QR code, which is also a
// sign-in link. The result is the access token Init exchanges for a session.

const (
	loginMethodQR = "qr"

	qrPollFailures = 3  // consecutive failed polls that end the sign-in
	qrMaxCodes     = 10 // QR codes the provider may reject before the sign-in ends
)

// qrPollInterval is a variable so tests can poll faster.
var qrPollInterval = 3 * time.Second

func (d *Cloud189TV) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodQR}}
}

func (d *Cloud189TV) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	if method != loginMethodQR {
		return nil, errors.New("unknown sign-in method")
	}
	nd := &Cloud189TV{client: base.RestyClient}
	link, err := nd.getQRCode(ctx)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithCancel(context.Background())
	f := &qrLogin{d: nd, link: link, codes: 1, cancel: cancel, done: make(chan struct{})}
	f.step = scanStep(link)
	go f.poll(pctx)
	return f, nil
}

// getQRCode asks for a new QR code. Its content is a sign-in link.
func (d *Cloud189TV) getQRCode(ctx context.Context) (string, error) {
	var result struct {
		UUID string `json:"uuid"`
	}
	if err := d.appRequest(ctx, "/family/manage/getQrCodeUUID.action", nil, &result); err != nil {
		return "", err
	}
	u, err := url.Parse(result.UUID)
	if err != nil || u.Scheme != "https" || !(u.Hostname() == "189.cn" || strings.HasSuffix(u.Hostname(), ".189.cn")) {
		return "", errors.New("189 TV returned an invalid sign-in link")
	}
	return result.UUID, nil
}

// qrToken returns the access token once the QR code was confirmed, "" while
// waiting.
func (d *Cloud189TV) qrToken(ctx context.Context, link string) (string, error) {
	var result struct {
		AccessToken string `json:"accessToken"`
	}
	err := d.appRequest(ctx, "/family/manage/qrcodeLoginResult.action", func(r *resty.Request) {
		r.SetQueryParam("uuid", link)
	}, &result)
	return result.AccessToken, err
}

func scanStep(link string) driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the Tianyi Cloud app.",
		Params:  map[string]string{"app": "Tianyi Cloud"},
		QRCode:  link,
		URL:     link,
	}
}

// qrLogin polls the QR code state in the background, so Step returns at once.
type qrLogin struct {
	d      *Cloud189TV
	link   string
	codes  int
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu   sync.Mutex
	step driver.LoginStep
	err  error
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
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(qrPollInterval):
		}
		token, err := f.d.qrToken(ctx, f.link)
		if ctx.Err() != nil {
			return
		}
		var apiErr *RespErr
		if errors.As(err, &apiErr) && apiErr.errorCode() == "QrCodeRollLoginFail" {
			// the provider dropped this QR code: show a new one
			if f.codes >= qrMaxCodes {
				f.set(driver.LoginStep{}, errors.New("the QR code expired, start the sign-in again"))
				return
			}
			f.codes++
			f.link, err = f.d.getQRCode(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				f.set(driver.LoginStep{}, err)
				return
			}
			f.set(scanStep(f.link), nil)
			continue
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
		if token != "" {
			f.set(driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{"access_token": token}}, nil)
			return
		}
	}
}

var _ driver.Login = (*Cloud189TV)(nil)
