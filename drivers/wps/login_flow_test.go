package wps

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/stretchr/testify/require"
)

// block waits for the test to release a long poll, or for the flow to stop it.
func block(r *http.Request, release <-chan struct{}) bool {
	select {
	case <-release:
		return true
	case <-r.Context().Done():
		return false
	}
}

func TestQRLoginFlow(t *testing.T) {
	scan, confirm := make(chan struct{}), make(chan struct{})
	polls := 0
	mockQR(t, func(r *http.Request) *http.Response {
		require.Equal(t, "WPS-Test", r.UserAgent())
		switch r.Method + " " + r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
		case "GET " + qrEndpoint:
			return driveResponse(200, `{"result":"ok","loginid":"QR123"}`)
		case "GET " + qrEndpoint + "/login":
			polls++
			if polls == 1 {
				if !block(r, scan) {
					return driveResponse(200, `{"state":"pending"}`)
				}
				return driveResponse(200, `{"state":"scan"}`)
			}
			require.Equal(t, "confirm", r.URL.Query().Get("state"))
			if !block(r, confirm) {
				return driveResponse(200, `{"state":"pending"}`)
			}
			return driveResponse(200, `{"state":"logined","authcode":"code"}`)
		case "POST " + wpsAccount + "/api/session/exchange/login":
			resp := driveResponse(200, `{"result":"ok"}`)
			resp.Header.Add("Set-Cookie", "wps_sid=approved; Secure; HttpOnly; Path=/")
			return resp
		case "GET " + loginURL:
			require.Equal(t, "wps_sid=approved", r.Header.Get("Cookie"))
			return driveResponse(200, `{"userid":123}`)
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return driveResponse(404, `{}`)
	})

	d := &Wps{}
	methods := d.LoginMethods()
	require.Len(t, methods, 1)
	require.Equal(t, "qr", methods[0].Name)

	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "WPS"}
	form, _ := json.Marshal(map[string]any{"cookie": "", "custom_ua": " WPS-Test "})
	id, step, err := m.Start(t.Context(), tgt, d, "qr", form)
	require.NoError(t, err)
	require.Equal(t, driver.LoginStatePending, step.State)
	require.Equal(t, "scan_qr", step.Prompt)
	require.Equal(t, map[string]string{"app": "WPS"}, step.Params)
	require.NotEmpty(t, step.QRImage)
	require.Greater(t, step.ExpiresIn, 0)
	require.LessOrEqual(t, step.ExpiresIn, int(qrScanTTL/time.Second))

	// A poll never waits for the user.
	start := time.Now()
	step, err = m.Step(t.Context(), id, tgt, nil)
	require.NoError(t, err)
	require.Equal(t, "scan_qr", step.Prompt)
	require.Less(t, time.Since(start), time.Second)

	close(scan)
	require.Eventually(t, func() bool {
		step, err = m.Step(t.Context(), id, tgt, nil)
		return err == nil && step.Prompt == "scanned"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, driver.LoginStatePending, step.State)
	require.Empty(t, step.QRImage)

	close(confirm)
	require.Eventually(t, func() bool {
		step, err = m.Step(t.Context(), id, tgt, nil)
		return err == nil && step.State == driver.LoginStateDone
	}, 5*time.Second, 10*time.Millisecond)

	result, err := m.Claim(id, tgt)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"cookie": "wps_sid=approved"}, result)
	m.Finish(id, true)
}

func TestQRLoginFlowCloseStopsWatcher(t *testing.T) {
	stopped := make(chan struct{})
	mockQR(t, func(r *http.Request) *http.Response {
		if r.URL.Path == "/api/v3/login_qrcode" {
			return driveResponse(200, `{"loginid":"QR123"}`)
		}
		<-r.Context().Done()
		close(stopped)
		return driveResponse(200, `{"state":"pending"}`)
	})
	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "WPS", StorageID: 7}
	id, step, err := m.Start(t.Context(), tgt, &Wps{}, "qr", []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, "scan_qr", step.Prompt)

	m.Cancel(id, tgt)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the QR watcher")
	}
	_, err = m.Step(t.Context(), id, tgt, nil)
	require.ErrorIs(t, err, storagelogin.ErrNoSession)
}

func TestQRLoginFlowFailure(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error
	}{
		{`{"result":"QRCodeExpired"}`, errLoginQRExpired},
		{`{"state":"cancelled"}`, errLoginQRCanceled},
		{`{"state":"logined"}`, errQRGrant},
	} {
		t.Run(tc.body, func(t *testing.T) {
			mockQR(t, func(r *http.Request) *http.Response {
				if r.URL.Path == "/api/v3/login_qrcode" {
					return driveResponse(200, `{"loginid":"QR123"}`)
				}
				return driveResponse(200, tc.body)
			})
			flow, err := (&Wps{}).StartLogin(t.Context(), "qr", nil)
			require.NoError(t, err)
			defer flow.Close()
			var step driver.LoginStep
			require.Eventually(t, func() bool {
				step, err = flow.Step(t.Context(), nil)
				return err != nil
			}, 5*time.Second, 10*time.Millisecond)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, step.State, "the error must end the flow")
		})
	}
}

func TestQRLoginStartErrors(t *testing.T) {
	mockQR(t, func(*http.Request) *http.Response {
		return driveResponse(200, `{"loginid":"../wrong"}`)
	})
	d := &Wps{}
	_, err := d.StartLogin(t.Context(), "sms", nil)
	require.ErrorIs(t, err, storagelogin.ErrMethod)
	_, err = d.StartLogin(t.Context(), "qr", []byte(`not JSON`))
	require.ErrorContains(t, err, "invalid storage settings")
	_, err = d.StartLogin(t.Context(), "qr", []byte(`{"custom_ua":"a\r\nX-Injected: 1"}`))
	require.ErrorContains(t, err, "single line")
	_, err = d.StartLogin(t.Context(), "qr", []byte(`{}`))
	require.ErrorIs(t, err, errQRResponse)
}

// Init never starts a sign-in: without a Cookie it tells the admin where to sign in.
func TestInitWithoutCookie(t *testing.T) {
	mockQR(t, func(r *http.Request) *http.Response {
		t.Errorf("unexpected request %s", r.URL)
		return driveResponse(500, `{}`)
	})
	err := (&Wps{}).Init(t.Context())
	require.ErrorContains(t, err, "sign in with the WPS QR code on the storage page")
}
