package micloud

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/skip2/go-qrcode"
	"github.com/stretchr/testify/require"
)

type mockTransport func(*http.Request) *http.Response

func (f mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	return f(req), nil
}

func response(status int, json string, cookies ...string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Set-Cookie": cookies},
		Body: io.NopCloser(strings.NewReader(json))}
}

const mockChallenge = `{"R":401,"D":"https://account.xiaomi.com/pass/serviceLogin?sid=i.mi.com&callback=https%3A%2F%2Fi.mi.com%2Fsts%3Fsign%3Ddrive&checkSafePhone=true"}`

func fakeLogin(t *testing.T, next mockTransport) {
	t.Helper()
	prev := base.HttpClient
	t.Cleanup(func() { base.HttpClient = prev })
	base.HttpClient = &http.Client{Transport: mockTransport(func(r *http.Request) *http.Response {
		require.Equal(t, "https", r.URL.Scheme)
		switch r.URL.Host + r.URL.Path {
		case "i.mi.com" + driveAPI + "folders/children":
			if r.URL.RequestURI() == probePath {
				if r.Header.Get("Cookie") == "" {
					return response(401, mockChallenge)
				}
				return response(200, `{"code":0,"data":{"records":[]}}`)
			}
		case "account.xiaomi.com/pass/serviceLogin":
			require.Equal(t, "true", r.URL.Query().Get("_json"))
			require.Equal(t, "true", r.URL.Query().Get("checkSafePhone"))
			if _, err := r.Cookie("passToken"); err != nil {
				return response(200, `&&&START&&&{"code":70016,"sid":"i.mi.com","callback":"test","_sign":"signed+url","qs":"query","serviceParam":"{}"}`)
			}
		}
		return next(r)
	})}
}

func TestQRLogin(t *testing.T) {
	const login = "https://c3.account.xiaomi.com/longPolling/login?ticket=opaque"
	var deviceID, fingerprint string
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Host + r.URL.Path {
		case "account.xiaomi.com/longPolling/loginUrl":
			q := r.URL.Query()
			require.Equal(t, "signed+url", q.Get("_sign"))
			require.Equal(t, "query", q.Get("qs"))
			cookie, err := r.Cookie("deviceId")
			require.NoError(t, err)
			deviceID = cookie.Value
			fingerprint = q.Get("deviceFingerprint")
			require.Len(t, fingerprint, 32)
			return response(200, fmt.Sprintf(`&&&START&&&{"code":0,"loginUrl":%q,"lp":"https://c3.lp.account.xiaomi.com/lp/s?k=opaque"}`, login))
		case "c3.lp.account.xiaomi.com/lp/s":
			require.Equal(t, accountURL, r.Header.Get("Origin"))
			require.Equal(t, "opaque", r.URL.Query().Get("k"))
			cookie, err := r.Cookie("deviceId")
			require.NoError(t, err)
			require.Equal(t, deviceID, cookie.Value)
			return response(200, `&&&START&&&{"code":0,"securityStatus":0,"userId":123456789012345678,"passToken":"secret","location":"https://i.mi.com/sts?ticket=token"}`)
		case "i.mi.com/sts":
			require.Empty(t, r.Header.Get("Cookie"))
			resp := response(302, "", "serviceToken=service", "userId=123456789012345678")
			resp.Header.Set("Location", cloudURL+"/")
			return resp
		default:
			t.Fatalf("unplanned request to %s", r.URL)
			return nil
		}
	})
	q, img, err := StartQRLogin(t.Context())
	require.NoError(t, err)
	expected, err := qrcode.Encode(login, qrcode.Medium, 320)
	require.NoError(t, err)
	require.True(t, bytes.Equal(img, expected))
	creds, err := q.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, Credentials{UserID: "123456789012345678", PassToken: "secret", ServiceToken: "service", DeviceID: deviceID, DeviceFingerprint: fingerprint}, creds)
}

func TestQRRejectsUntrustedOrUnconfirmed(t *testing.T) {
	for _, tc := range []struct {
		data string
		want error
	}{
		{`{"code":70031}`, ErrQRExpired},
		{`{"code":0,"securityStatus":1,"location":"https://i.mi.com/sts"}`, errVerification},
		{`{"code":70016,"securityStatus":0,"location":"https://i.mi.com/sts"}`, errInvalidSession},
		{`{"code":0,"securityStatus":0,"passToken":"secret","userId":1,"location":"https://i.mi.com.invalid/sts"}`, errInvalidSession},
	} {
		q := &QRLogin{accountFlow: accountFlow{client: &http.Client{Transport: mockTransport(func(r *http.Request) *http.Response {
			require.Equal(t, "ak.lp.account.xiaomi.com", r.URL.Host)
			return response(200, tc.data)
		})}}, pollURL: "https://ak.lp.account.xiaomi.com/lp/s?k=opaque"}
		_, err := q.Wait(t.Context())
		require.ErrorIs(t, err, tc.want)
	}
}

func TestSMSLogin(t *testing.T) {
	const phone = "13800000000"
	sends := 0
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/pass/sendServiceLoginTicket":
			sends++
			require.NotEmpty(t, r.PostFormValue("user"))
			require.NotEqual(t, phone, r.PostFormValue("user"))
			require.True(t, strings.HasSuffix(r.Header.Get("eui"), ".dXNlcg=="))
			return response(200, `{"code":0,"data":{"vCodeLen":6,"wt":59}}`)
		case "/pass/phoneInfo":
			require.Empty(t, r.Header.Get("eui"))
			require.Equal(t, phone, r.PostFormValue("user"))
			require.Equal(t, "012345", r.PostFormValue("ticket"))
			return response(200, `{"code":0,"data":{"status":2}}`)
		case "/pass/serviceLoginTicketAuth":
			require.Equal(t, "signed+url", r.PostFormValue("_sign"))
			require.Equal(t, "012345", r.PostFormValue("ticket"))
			require.Empty(t, r.PostFormValue("policyName"))
			return response(200, `{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts"}`, "passToken=long", "userId=42")
		case "/sts":
			return response(302, "", "serviceToken=short")
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return nil
	})
	_, err := StartSMSLogin(t.Context(), "123")
	require.Error(t, err)
	s, err := StartSMSLogin(t.Context(), phone)
	require.NoError(t, err)
	require.Equal(t, 59, s.Cooldown)
	require.Equal(t, 6, s.CodeLength)
	c, err := s.Verify(t.Context(), "012345")
	require.NoError(t, err)
	require.Equal(t, "42", c.UserID)
	require.Equal(t, "long", c.PassToken)
	require.Equal(t, "short", c.ServiceToken)
	_, err = s.Verify(t.Context(), "012345")
	require.ErrorIs(t, err, errSMS)
	require.Equal(t, 1, sends)
}

func TestSMSStopsOnChallenge(t *testing.T) {
	fakeLogin(t, func(r *http.Request) *http.Response {
		require.Equal(t, "/pass/sendServiceLoginTicket", r.URL.Path)
		return response(200, `{"code":87001,"captchaUrl":"/captcha"}`)
	})
	_, err := StartSMSLogin(t.Context(), "13800000000")
	require.ErrorIs(t, err, errVerification)
}

func TestSessionRestoreRenewAndDrop(t *testing.T) {
	authCalls := 0
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/pass/serviceLogin":
			authCalls++
			require.Contains(t, r.Header.Get("Cookie"), "passToken=long")
			require.Contains(t, r.Header.Get("Cookie"), "userId=42")
			return response(200, `{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts"}`)
		case "/sts":
			return response(302, "", fmt.Sprintf("serviceToken=s%d", authCalls))
		case "/status/lite/setting":
			return response(200, `{"code":0}`, "serviceToken=renewed")
		case driveAPI + "folders/create":
			token, err := r.Cookie("serviceToken")
			require.NoError(t, err)
			require.Equal(t, token.Value, r.PostFormValue("serviceToken"))
			if token.Value == "renewed" {
				return response(401, "")
			}
			require.Equal(t, "s2", token.Value)
			return response(200, `{"code":0,"data":{"type":"folder","name":"sample","id":"99"}}`)
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return nil
	})
	ctx := t.Context()
	d := &MiCloud{}
	d.UserID, d.PassToken = "42", "long"
	require.NoError(t, d.Init(ctx))
	defer d.Drop(context.Background())
	done := d.session().done
	require.Equal(t, "s1", d.ServiceToken)
	require.NoError(t, d.session().request(ctx, "/status/lite/setting", nil, nil))
	require.Equal(t, "renewed", d.ServiceToken)
	_, err := d.MakeDir(ctx, &model.Object{ID: "0", IsFolder: true}, "sample")
	require.NoError(t, err)
	require.Equal(t, "s2", d.ServiceToken)
	require.NoError(t, d.session().renew(ctx, Credentials{ServiceToken: "renewed"}, Credentials{}, errInvalidSession))
	require.Equal(t, 2, authCalls)
	require.NoError(t, d.Drop(ctx))
	require.Empty(t, d.Credentials)
	select {
	case <-done:
	default:
		t.Fatal("keepalive still running")
	}
	require.Error(t, d.Init(ctx))
}

func TestInitUsesSTSBeforeRestoring(t *testing.T) {
	prev := base.HttpClient
	t.Cleanup(func() { base.HttpClient = prev })
	calls := 0
	base.HttpClient = &http.Client{Transport: mockTransport(func(r *http.Request) *http.Response {
		calls++
		require.Equal(t, cloudURL+probePath, r.URL.String())
		for k, want := range map[string]string{"userId": "42", "serviceToken": "service", "i.mi.com_slh": "slh", "i.mi.com_ph": "ph", "i.mi.com_istrudev": "device", "i.mi.com_isvalid_servicetoken": "issued"} {
			c, err := r.Cookie(k)
			require.NoError(t, err)
			require.Equal(t, want, c.Value)
		}
		require.NotContains(t, r.Header.Get("Cookie"), "passToken")
		return response(200, `{"code":0,"data":{"records":[]}}`)
	})}
	d := new(MiCloud)
	d.RootFolderID = "88"
	d.Credentials = Credentials{UserID: "42", PassToken: "account-only", ServiceToken: "service", ServiceSLH: "slh", ServicePH: "ph", TrustedDevice: "device", ValidatedService: "issued"}
	require.NoError(t, d.Init(t.Context()))
	defer d.Drop(context.Background())
	require.Equal(t, 1, calls)
	require.Equal(t, "88", d.RootFolderID)
	require.Equal(t, "account-only", d.PassToken)
}

func TestInitFollowsDriveChallengeOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   error
		probes int
	}{
		{"authorized", nil, 2},
		{"rejected", errLoginRejected, 1},
		{"additional-verification", errVerification, 1},
		{"still-denied", errDriveDenied, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes, logins := 0, 0
			prev := base.HttpClient
			t.Cleanup(func() { base.HttpClient = prev })
			base.HttpClient = &http.Client{Transport: mockTransport(func(r *http.Request) *http.Response {
				switch r.URL.Host + r.URL.Path {
				case "i.mi.com" + driveAPI + "folders/children":
					probes++
					require.NotContains(t, r.Header.Get("Cookie"), "passToken")
					if probes == 1 {
						require.Contains(t, r.Header.Get("Cookie"), "serviceToken=expired")
						return response(401, mockChallenge)
					}
					require.Contains(t, r.Header.Get("Cookie"), "serviceToken=new")
					require.Contains(t, r.Header.Get("Cookie"), "i.mi.com_slh=new-slh")
					require.NotContains(t, r.Header.Get("Cookie"), "i.mi.com_ph")
					if tc.want == errDriveDenied {
						return response(401, mockChallenge)
					}
					return response(200, `{"code":0,"data":{"records":[]}}`)
				case "account.xiaomi.com/pass/serviceLogin":
					logins++
					require.Equal(t, "true", r.URL.Query().Get("checkSafePhone"))
					require.Equal(t, cloudURL+"/sts?sign=drive", r.URL.Query().Get("callback"))
					require.Contains(t, r.Header.Get("Cookie"), "passToken=long")
					require.NotContains(t, r.Header.Get("Cookie"), "expired")
					switch tc.want {
					case errLoginRejected:
						return response(200, `{"code":70016,"securityStatus":0,"location":"https://account.xiaomi.com/login"}`)
					case errVerification:
						return response(200, `{"code":0,"securityStatus":1,"notificationUrl":"https://account.xiaomi.com/verification"}`)
					}
					return response(200, `{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts","userId":42}`)
				case "i.mi.com/sts":
					return response(302, "", "serviceToken=new", "userId=42", "i.mi.com_slh=new-slh", "arbitrary=ignored")
				default:
					t.Fatalf("unexpected endpoint %s", r.URL.Path)
				}
				return nil
			})}
			d := new(MiCloud)
			d.Credentials = Credentials{UserID: "42", PassToken: "long", ServiceToken: "expired", ServicePH: "old"}
			d.RootFolderID = "85"
			initial := d.Addition
			err := d.Init(t.Context())
			defer d.Drop(context.Background())
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, 1, logins)
			require.Equal(t, tc.probes, probes)
			if err != nil {
				require.Equal(t, initial, d.Addition)
				require.Nil(t, d.session())
				return
			}
			require.Equal(t, "new", d.ServiceToken)
		})
	}
}

func TestRejectUntrustedDriveChallenge(t *testing.T) {
	for _, pair := range [][2]string{
		{"account.xiaomi.com", "account.xiaomi.com.example"},
		{"https://", "http://"},
		{"/pass/serviceLogin", "/other"},
		{"sid=i.mi.com", "sid=other"},
		{"sid=i.mi.com", "sid=i.mi.com&sid=second"},
		{"%2Fi.mi.com%2F", "%2Fi.mi.com.example%2F"},
		{"%2Fsts", "%2Fother"},
	} {
		err := parseChallenge(response(401, strings.Replace(mockChallenge, pair[0], pair[1], 1)))
		require.ErrorIs(t, err, errInvalidResponse)
		require.NotContains(t, err.Error(), "sign")
	}
}
