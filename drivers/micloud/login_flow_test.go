package micloud

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/stretchr/testify/require"
)

var loginTarget = storagelogin.Target{Owner: "device", Driver: "MiCloud", StorageID: 7}

func resetSMSLimit(t *testing.T) {
	t.Helper()
	smsSends.Lock()
	clear(smsSends.until)
	smsSends.Unlock()
}

func TestLoginRegistered(t *testing.T) {
	info, ok := op.GetDriverInfoMap()["MiCloud"]
	require.True(t, ok)
	require.Equal(t, []driver.LoginMethod{{Name: loginMethodQR}, {Name: loginMethodSMS}}, info.Login)
}

func TestQRLoginFlow(t *testing.T) {
	release := make(chan struct{})
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Host + r.URL.Path {
		case "account.xiaomi.com/longPolling/loginUrl":
			return response(200, `&&&START&&&{"code":0,"loginUrl":"https://account.xiaomi.com/longPolling/login?ticket=t","lp":"https://lp.account.xiaomi.com/lp/s?k=k"}`)
		case "lp.account.xiaomi.com/lp/s":
			<-release
			return response(200, `{"code":0,"securityStatus":0,"userId":42,"passToken":"long","location":"https://i.mi.com/sts"}`)
		case "i.mi.com/sts":
			return response(302, "", "serviceToken=short", "userId=42", "i.mi.com_slh=slh")
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil
	})
	m := storagelogin.NewManager()
	ctx := context.Background()
	id, step, err := m.Start(ctx, loginTarget, &MiCloud{}, loginMethodQR, []byte(`{"user_id":"42","pass_token":"old"}`))
	require.NoError(t, err)
	require.Equal(t, driver.LoginStatePending, step.State)
	require.Equal(t, "scan_qr", step.Prompt)
	require.Equal(t, "Xiaomi", step.Params["app"])
	require.NotEmpty(t, step.QRImage)

	// polls return at once while the long poll waits for the phone
	start := time.Now()
	step, err = m.Step(ctx, id, loginTarget, nil)
	require.NoError(t, err)
	require.Equal(t, driver.LoginStatePending, step.State)
	require.Less(t, time.Since(start), time.Second)

	close(release)
	require.Eventually(t, func() bool {
		step, err = m.Step(ctx, id, loginTarget, nil)
		return err != nil || step.State == driver.LoginStateDone
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, err)
	result, err := m.Claim(id, loginTarget)
	require.NoError(t, err)
	raw, _ := json.Marshal(result)
	var c Credentials
	require.NoError(t, json.Unmarshal(raw, &c))
	require.Equal(t, "42", c.UserID)
	require.Equal(t, "long", c.PassToken)
	require.Equal(t, "short", c.ServiceToken)
	require.Equal(t, "slh", c.ServiceSLH)
	require.NotEmpty(t, c.DeviceID)
	require.NotEmpty(t, c.DeviceFingerprint)
	// empty cookies are listed too, so a save replaces the old ones
	require.Contains(t, result, "service_ph")
	require.Len(t, result, 9)
}

func TestQRLoginFlowExpiresAndCloses(t *testing.T) {
	var waiting, stopped atomic.Bool
	expire := make(chan struct{})
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/longPolling/loginUrl":
			return response(200, `{"code":0,"loginUrl":"https://account.xiaomi.com/longPolling/login","lp":"https://lp.account.xiaomi.com/lp/s"}`)
		case "/lp/s":
			waiting.Store(true)
			select {
			case <-expire:
				return response(200, `{"code":70031}`)
			case <-r.Context().Done():
				stopped.Store(true)
				return response(200, `{}`)
			}
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil
	})
	m := storagelogin.NewManager()
	ctx := context.Background()

	id, _, err := m.Start(ctx, loginTarget, &MiCloud{}, loginMethodQR, nil)
	require.NoError(t, err)
	require.Eventually(t, waiting.Load, 5*time.Second, 10*time.Millisecond)
	m.Cancel(id, loginTarget)
	require.Eventually(t, stopped.Load, 5*time.Second, 10*time.Millisecond)

	id, _, err = m.Start(ctx, loginTarget, &MiCloud{}, loginMethodQR, nil)
	require.NoError(t, err)
	close(expire)
	var step driver.LoginStep
	require.Eventually(t, func() bool {
		step, err = m.Step(ctx, id, loginTarget, nil)
		return err != nil
	}, 5*time.Second, 10*time.Millisecond)
	require.ErrorIs(t, err, ErrQRExpired)
	require.Empty(t, step.State)
}

func TestSMSLoginFlow(t *testing.T) {
	resetSMSLimit(t)
	const phone = "13800001111"
	var sends, checks, auths int
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/pass/sendServiceLoginTicket":
			sends++
			// like Xiaomi, the code belongs to the session that sent it
			return response(200, `{"code":0,"data":{"vCodeLen":6,"wt":30}}`, "ick=sms-session; Path=/; Domain=account.xiaomi.com")
		case "/pass/phoneInfo":
			checks++
			if c, err := r.Cookie("ick"); err != nil || c.Value != "sms-session" {
				return response(200, `{"code":10031,"desc":"not allowed"}`)
			}
			if c := r.Header.Get("Cookie"); strings.Count(c, "deviceId=") != 1 {
				t.Errorf("deviceId sent %d times", strings.Count(c, "deviceId="))
			}
			require.Equal(t, phone, r.PostFormValue("user"))
			if r.PostFormValue("ticket") != "246810" {
				return response(200, `{"code":0,"data":{"status":1}}`)
			}
			return response(200, `{"code":0,"data":{"status":2}}`)
		case "/pass/serviceLoginTicketAuth":
			auths++
			require.Equal(t, "246810", r.PostFormValue("ticket"))
			return response(200, `{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts"}`, "passToken=long", "userId=42")
		case "/sts":
			return response(302, "", "serviceToken=short")
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil
	})
	m := storagelogin.NewManager()
	ctx := context.Background()

	id, step, err := m.Start(ctx, loginTarget, &MiCloud{}, loginMethodSMS, []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, driver.LoginStateInput, step.State)
	require.Equal(t, "enter_phone", step.Prompt)
	require.Equal(t, "phone", step.Inputs[0].Name)

	// a bad number keeps the step and sends nothing
	step, err = m.Step(ctx, id, loginTarget, map[string]string{"phone": "12345"})
	require.ErrorIs(t, err, errPhone)
	require.Equal(t, "enter_phone", step.Prompt)

	step, err = m.Step(ctx, id, loginTarget, map[string]string{"phone": "+86 138-0000-1111"})
	require.NoError(t, err)
	require.Equal(t, 1, sends)
	require.Equal(t, driver.LoginStateInput, step.State)
	require.Equal(t, "enter_sms_code", step.Prompt)
	require.Equal(t, map[string]string{"phone": "138****1111"}, step.Params)
	require.Equal(t, []driver.LoginInput{{Name: "code", Length: 6}}, step.Inputs)
	require.Equal(t, []string{"resend"}, step.Actions)
	require.NotContains(t, step.Message, phone)

	// polling does not send again
	step, err = m.Step(ctx, id, loginTarget, nil)
	require.NoError(t, err)
	require.Equal(t, "enter_sms_code", step.Prompt)

	// a resend within the wait is refused, here and from a new flow
	step, err = m.Step(ctx, id, loginTarget, map[string]string{"action": "resend"})
	require.ErrorContains(t, err, "wait")
	require.Equal(t, "enter_sms_code", step.Prompt)
	other, _, err := m.Start(ctx, loginTarget, &MiCloud{}, loginMethodSMS, nil)
	require.NoError(t, err)
	_, err = m.Step(ctx, other, loginTarget, map[string]string{"phone": phone})
	require.ErrorContains(t, err, "wait")
	m.Cancel(other, loginTarget)
	require.Equal(t, 1, sends)

	// a malformed code is not sent to Xiaomi, a wrong code keeps the step
	step, err = m.Step(ctx, id, loginTarget, map[string]string{"code": "12"})
	require.ErrorContains(t, err, "6-digit")
	require.Equal(t, driver.LoginStateInput, step.State)
	step, err = m.Step(ctx, id, loginTarget, map[string]string{"code": "111111"})
	require.ErrorIs(t, err, errSMS)
	require.Equal(t, "enter_sms_code", step.Prompt)
	require.Equal(t, 1, checks)

	step, err = m.Step(ctx, id, loginTarget, map[string]string{"code": "246 810"})
	require.NoError(t, err)
	require.Equal(t, driver.LoginStateDone, step.State)
	require.Equal(t, 1, auths)
	result, err := m.Claim(id, loginTarget)
	require.NoError(t, err)
	require.Equal(t, "42", result["user_id"])
	require.Equal(t, "long", result["pass_token"])
	require.Equal(t, "short", result["service_token"])
	require.Equal(t, "", result["service_slh"])
	require.NotEmpty(t, result["device_id"])

	// after the wait a code can be sent again
	smsSends.Lock()
	for k := range smsSends.until {
		smsSends.until[k] = time.Now()
	}
	smsSends.Unlock()
	id, _, err = m.Start(ctx, loginTarget, &MiCloud{}, loginMethodSMS, nil)
	require.NoError(t, err)
	_, err = m.Step(ctx, id, loginTarget, map[string]string{"phone": phone})
	require.NoError(t, err)
	require.Equal(t, 2, sends)
}

func TestSMSLoginFlowLimitsRetries(t *testing.T) {
	resetSMSLimit(t)
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/pass/sendServiceLoginTicket":
			return response(200, `{"code":0,"data":{"vCodeLen":6}}`)
		case "/pass/phoneInfo":
			return response(200, `{"code":0,"data":{"status":1}}`)
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil
	})
	f := newSMSFlow()
	defer f.Close()
	ctx := t.Context()
	_, err := f.Step(ctx, map[string]string{"phone": "13900002222"})
	require.NoError(t, err)
	for range smsMaxAttempts {
		_, err = f.Step(ctx, map[string]string{"code": "000000"})
		require.ErrorIs(t, err, errSMS)
	}
	step, err := f.Step(ctx, map[string]string{"code": "000000"})
	require.ErrorIs(t, err, errCodeRetries)
	require.Equal(t, driver.LoginStateInput, step.State)

	// a closed flow makes no more requests
	f.Close()
	resetSMSLimit(t)
	step, err = f.Step(ctx, map[string]string{"action": "resend"})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, step.State)
}

func TestInitNeedsSignIn(t *testing.T) {
	err := new(MiCloud).Init(t.Context())
	require.ErrorIs(t, err, errNotSignedIn)
	require.Contains(t, err.Error(), "edit the storage")
}
