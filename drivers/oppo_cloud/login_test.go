package oppo_cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
)

// waitFor polls the flow until it leaves the pending states.
func waitFor(t *testing.T, flow driver.LoginFlow, seen map[string]bool) (driver.LoginStep, error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		step, err := flow.Step(context.Background(), nil)
		if err != nil || step.State != driver.LoginStatePending {
			return step, err
		}
		if seen != nil {
			seen[step.Prompt] = true
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("sign-in did not finish")
	return driver.LoginStep{}, nil
}

func startQR(t *testing.T, form string) driver.LoginFlow {
	t.Helper()
	d := &OPPOCloud{}
	flow, err := d.StartLogin(context.Background(), loginMethodQR, json.RawMessage(form))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	return flow
}

func TestQRLogin(t *testing.T) {
	f := newFakeOPPO(t)
	flow := startQR(t, `{"device_id":"0123456789abcdef0123456789abcdef"}`)

	first, err := flow.Step(context.Background(), nil)
	if err != nil || first.Prompt != "scan_qr" || first.Params["app"] == "" {
		t.Fatalf("first step %+v, %v", first, err)
	}
	if _, err := png.Decode(bytes.NewReader(first.QRImage)); err != nil {
		t.Fatalf("QR image is not a PNG: %v", err)
	}

	seen := map[string]bool{}
	step, err := waitFor(t, flow, seen)
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
	if !seen["scanned"] {
		t.Errorf("the scanned step was not shown: %v", seen)
	}
	cookie, _ := step.Result["cookie"].(string)
	if !strings.Contains(cookie, tokenKey+"="+fakeTokenKey) || !strings.Contains(cookie, "OCLOUD_V2=v2") {
		t.Errorf("cookie result %q", cookie)
	}
	if step.Result["device_id"] != "0123456789abcdef0123456789abcdef" {
		t.Errorf("device id %v", step.Result["device_id"])
	}
	if f.callback != cloudCallback+"?state="+fakeState {
		t.Errorf("callback %q", f.callback)
	}

	// the saved session works for the drive
	d := &OPPOCloud{Addition: Addition{Cookie: cookie}}
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("Init with the new session: %v", err)
	}
}

func TestQRLoginWithoutState(t *testing.T) {
	f := newFakeOPPO(t)
	f.noState = true
	step, err := waitFor(t, startQR(t, ""), nil)
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
	if f.callback != cloudCallback {
		t.Errorf("callback %q", f.callback)
	}
}

func TestQRLoginCaptcha(t *testing.T) {
	f := newFakeOPPO(t)
	f.checkCode = 101001
	_, err := waitFor(t, startQR(t, ""), nil)
	if err == nil || !strings.Contains(err.Error(), "captcha") {
		t.Fatalf("want a captcha error, got %v", err)
	}
}

func TestQRLoginNeedsCompletion(t *testing.T) {
	f := newFakeOPPO(t)
	f.completionURL = "https://id.heytap.com/completion"
	_, err := waitFor(t, startQR(t, ""), nil)
	if err == nil || !strings.Contains(err.Error(), "cloud.oppo.com") {
		t.Fatalf("want a completion error, got %v", err)
	}
}

func TestQRLoginCanceled(t *testing.T) {
	f := newFakeOPPO(t)
	f.qrStates = []string{qrScanned, qrCanceledLogin}
	_, err := waitFor(t, startQR(t, ""), nil)
	if err != errQRExpired {
		t.Fatalf("want the expired error, got %v", err)
	}
}

func TestQRLoginExpiredQRCode(t *testing.T) {
	f := newFakeOPPO(t)
	// the server stops knowing the QR code: answers with an error code
	f.qrStates = []string{"expired"}
	flow := startQR(t, "")
	step, err := waitFor(t, flow, nil)
	if err != errQRExpired {
		t.Fatalf("want the expired error, got %+v, %v", step, err)
	}
}

func TestUnknownMethod(t *testing.T) {
	if _, err := (&OPPOCloud{}).StartLogin(context.Background(), "password", nil); err == nil {
		t.Fatal("want an error")
	}
}
