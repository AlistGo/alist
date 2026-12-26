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

func startSMS(t *testing.T) driver.LoginFlow {
	t.Helper()
	smsSends.Lock()
	smsSends.until = map[string]time.Time{}
	smsSends.Unlock()
	flow, err := (&OPPOCloud{}).StartLogin(context.Background(), loginMethodSMS, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	return flow
}

func TestSMSLogin(t *testing.T) {
	f := newFakeOPPO(t)
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), nil)
	if err != nil || step.Prompt != "enter_phone" {
		t.Fatalf("first step %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"phone": "13000000000"})
	if err != nil || step.Prompt != "enter_sms_code" || !f.smsSent {
		t.Fatalf("after phone %+v, %v, sent=%v", step, err, f.smsSent)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "000000"})
	if err == nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("wrong code %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
	cookie, _ := step.Result["cookie"].(string)
	if !strings.Contains(cookie, tokenKey+"="+fakeTokenKey) {
		t.Errorf("cookie result %q", cookie)
	}
}

func TestSMSLoginCaptcha(t *testing.T) {
	f := newFakeOPPO(t)
	f.smsNeedCaptcha = true
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13100000000"})
	if err != nil || step.Prompt != "solve_widget_captcha" || step.Captcha == nil || step.Captcha.Mode != "heytap" {
		t.Fatalf("captcha step %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"captcha": `{"success":true}`})
	if err != nil || step.Prompt != "enter_sms_code" || !f.smsSent {
		t.Fatalf("after captcha %+v, %v, sent=%v", step, err, f.smsSent)
	}
}

func TestSMSLoginIdentify(t *testing.T) {
	f := newFakeOPPO(t)
	f.smsNeedIdentify = true
	f.wantTicket = "identify-ticket"
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13300000000"})
	if err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("after phone %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err != nil || step.Prompt != "enter_account_password" || len(step.Inputs) != 1 || step.Inputs[0].Name != "password" || !step.Inputs[0].Secret {
		t.Fatalf("password step %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "wrong"})
	if err == nil || step.Prompt != "enter_account_password" {
		t.Fatalf("wrong password %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "secret-fake"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
}

func TestSMSLoginIdentifyCaptcha(t *testing.T) {
	f := newFakeOPPO(t)
	f.smsNeedIdentify = true
	f.identifyNeedCaptcha = true
	f.wantTicket = "identify-ticket"
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13500000000"})
	if err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("after phone %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err != nil || step.Prompt != "solve_widget_captcha" || step.Captcha == nil {
		t.Fatalf("identify captcha %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"captcha": "bad"})
	if err == nil || step.Prompt != "solve_widget_captcha" {
		t.Fatalf("bad identify captcha %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"captcha": `{"success":true}`})
	if err != nil || step.Prompt != "enter_account_password" {
		t.Fatalf("after identify captcha %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "secret-fake"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
}

func TestSMSLoginIdentifyIFrame(t *testing.T) {
	f := newFakeOPPO(t)
	f.smsNeedIdentify = true
	f.identifyIFrame = true
	f.wantTicket = "identify-ticket"
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13400000000"})
	if err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("after phone %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err != nil || step.Prompt != "verify_identify" || step.Captcha == nil || step.Captcha.Mode != "identify" {
		t.Fatalf("identify step %+v, %v", step, err)
	}
	if !strings.Contains(step.Captcha.Script, "https://id.heytap.com/identify-engine-web?") ||
		!strings.Contains(step.Captcha.Script, "processToken="+fakeProcess) ||
		!strings.Contains(step.Captcha.Script, "sceneId="+smsSceneID) {
		t.Fatalf("identify url %q", step.Captcha.Script)
	}
	step, err = flow.Step(context.Background(), map[string]string{"ticket": "identify-ticket"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
}

func TestSMSLoginExpired(t *testing.T) {
	f := newFakeOPPO(t)
	f.smsValidateErr = 200047
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13200000000"})
	if err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("after phone %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err == nil || step.Prompt != "enter_phone" || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired validate %+v, %v", step, err)
	}
	if !strings.Contains(err.Error(), "200047") || !strings.Contains(err.Error(), "/identity/v1/authn/validate") {
		t.Fatalf("expired error should name the HeyTap step: %v", err)
	}
}

func TestSMSLoginUntrustedDevice(t *testing.T) {
	f := newFakeOPPO(t)
	f.untrustedDevice = true
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13600000000"})
	if err != nil || step.Prompt != "enter_sms_code" {
		t.Fatalf("after phone %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"code": "123456"})
	if err != nil || step.Prompt != "trust_device_password" || len(step.Inputs) != 1 || !step.Inputs[0].Secret {
		t.Fatalf("trust password %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "wrong"})
	if err == nil || step.Prompt != "trust_device_password" {
		t.Fatalf("wrong password %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "secret-fake"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
	cookie, _ := step.Result["cookie"].(string)
	d := &OPPOCloud{Addition: Addition{Cookie: cookie}}
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("Init after trusting the device: %v", err)
	}
}

func TestResumeUntrustedLogin(t *testing.T) {
	f := newFakeOPPO(t)
	f.untrustedDevice = true
	form := `{"cookie":"` + tokenKey + `=` + fakeTokenKey + `; OCLOUD_V2=v2","device_id":"0123456789abcdef0123456789abcdef"}`
	flow, err := (&OPPOCloud{}).StartLogin(context.Background(), loginMethodSMS, []byte(form))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	step, err := flow.Step(context.Background(), nil)
	if err != nil || step.Prompt != "trust_device_password" {
		t.Fatalf("resume step %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"password": "secret-fake"})
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("final step %+v, %v", step, err)
	}
	if step.Result["device_id"] != "0123456789abcdef0123456789abcdef" {
		t.Errorf("device id %v", step.Result["device_id"])
	}
}
