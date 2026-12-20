package oppo_cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// useTestKeys swaps the page public keys for a key the fakes can decrypt
// with and points the hosts at nothing until a fake is started.
func useTestKeys(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := base64.StdEncoding.EncodeToString(der)
	oldH, oldC := heytapPublicKey, cloudPublicKey
	heytapPublicKey, cloudPublicKey = pub, pub
	t.Cleanup(func() { heytapPublicKey, cloudPublicKey = oldH, oldC })
	return key
}

// openCloudRequest reads a cloud.oppo.com envelope like the server does.
func openCloudRequest(key *rsa.PrivateKey, body []byte) ([]byte, *cloudEnvelope, error) {
	parts := strings.Split(string(body), ".")
	if len(parts) != 3 {
		return nil, nil, errors.New("not an envelope")
	}
	var kv [2][]byte
	for i := 0; i < 2; i++ {
		c, err := base64.StdEncoding.DecodeString(parts[i])
		if err != nil {
			return nil, nil, err
		}
		b64, err := rsa.DecryptPKCS1v15(nil, key, c)
		if err != nil {
			return nil, nil, err
		}
		if kv[i], err = base64.StdEncoding.DecodeString(string(b64)); err != nil {
			return nil, nil, err
		}
	}
	e := &cloudEnvelope{key: kv[0], iv: kv[1]}
	plain, err := e.open([]byte(parts[2]))
	return plain, e, err
}

// openHeytapRequest reads an id.heytap.com envelope like the server does.
func openHeytapRequest(key *rsa.PrivateKey, body []byte) ([]byte, *heytapEnvelope, error) {
	var s string
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, nil, err
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil, nil, errors.New("not an envelope")
	}
	var kv [2][]byte
	for i := 0; i < 2; i++ {
		c, err := base64.StdEncoding.DecodeString(parts[i])
		if err != nil {
			return nil, nil, err
		}
		if kv[i], err = rsa.DecryptOAEP(sha1.New(), nil, key, c, nil); err != nil {
			return nil, nil, err
		}
	}
	e := &heytapEnvelope{key: kv[0], iv: kv[1]}
	plain, err := e.open([]byte(parts[2]))
	return plain, e, err
}

const (
	fakeState        = "AQgAAAGih_L8fakestate"
	fakeQID          = "HAT_fakeqid_shouming"
	fakeProcess      = "PT-fake"
	fakeAuthCode     = "authcode-fake"
	fakeTokenKey     = "tk-1"
	fakeSign         = "sign-fake"
	fakeFileBytes    = "0123456789abcdefghij"
	fakeCloudTicket  = "cloud-grant-ticket"
	fakeCloudProcess = "PT-cloud"
	fakeCloudTrusted = "cloud-trusted-ticket"
)

type fakeOPPO struct {
	t   *testing.T
	key *rsa.PrivateKey
	srv *httptest.Server

	mu                  sync.Mutex
	qrStates            []string // answers to check-qrcode, the last one repeats
	checkCode           int      // error code of authn/check, 0 = success
	smsNeedCaptcha      bool     // phone check/send ask for a captcha until captchaCode is set
	smsSendCaptcha      bool     // send-verification-code asks for a captcha
	smsCode             string   // accepted SMS code
	smsSent             bool
	smsValidateErr      int  // if set, validate answers with this HeyTap code
	smsNeedIdentify     bool // validate asks for identify-engine after the SMS code
	identifyIFrame      bool // list fails so the flow falls back to the identify-engine page
	identifyNeedCaptcha bool // identify-engine check asks for a captcha until captchaCode is set
	identifyChecked     bool
	cloudChecked        bool
	untrustedDevice     bool // login succeeds, but the drive stays locked until CLOUD_CHECK
	deviceTrusted       bool
	wantTicket          string
	completionURL       string
	challenge           string
	callback            string
	stateDevice         string
	renewToken          string // TOKENKEY to set on the next drive request
	listCalls           int
	listPages           []string // optional scripted responses after Init
	deleted             []string
	downloadForm        url.Values
	downloadRange       string
	expired             bool
	noState             bool // the state API fails
	staleSign           bool // hand out a download token the host refuses
}

func newFakeOPPO(t *testing.T) *fakeOPPO {
	f := &fakeOPPO{t: t, key: useTestKeys(t), qrStates: []string{qrInitial, qrScanned, qrConfirmed}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	oldR, oldC, oldH, oldS, oldI := restBase, cloudWebBase, heytapBase, downloadScheme, qrPollInterval
	restBase, cloudWebBase, heytapBase, downloadScheme, qrPollInterval = f.srv.URL, f.srv.URL, f.srv.URL, "http:", 5*time.Millisecond
	t.Cleanup(func() {
		restBase, cloudWebBase, heytapBase, downloadScheme, qrPollInterval = oldR, oldC, oldH, oldS, oldI
	})
	return f
}

func (f *fakeOPPO) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.URL.Path == "/ucweb/login/v1/state":
		f.state(w, body)
	case strings.HasPrefix(r.URL.Path, "/identity/") || strings.HasPrefix(r.URL.Path, "/completion/") || strings.HasPrefix(r.URL.Path, "/api/"):
		f.heytap(w, r, body)
	case r.URL.Path == "/qrcode.jpg":
		img := image.NewGray(image.Rect(0, 0, 8, 8))
		img.Set(1, 1, color.White)
		w.Header().Set("Content-Type", "image/jpeg;charset=UTF-8")
		_ = jpeg.Encode(w, img, nil)
	case r.URL.Path == "/ucweb/token/v1/login":
		f.tokenLogin(w, body)
	case r.URL.Path == "/ucweb/token/v1/status":
		f.deviceStatus(w)
	case r.URL.Path == "/ucweb/verification/ticket/v1/grant" || r.URL.Path == "/ucweb/verification/ticket/v1/validate":
		f.cloudTicket(w, r, body)
	case strings.HasPrefix(r.URL.Path, "/drive/") || strings.HasPrefix(r.URL.Path, "/albumpc/"):
		f.rest(w, r, body)
	case r.URL.Path == "/dl/media/v1/drive/single/download":
		f.downloadForm, _ = url.ParseQuery(string(body))
		f.downloadRange = r.Header.Get("Range")
		if f.downloadForm.Get("sign") != fakeSign {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":403,"errmsg":"sign invalid"}`)
			return
		}
		// the server ignores Range: the driver skips the start itself
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, fakeFileBytes)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeOPPO) state(w http.ResponseWriter, body []byte) {
	if f.noState {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	plain, env, err := openCloudRequest(f.key, body)
	if err != nil {
		f.t.Errorf("state envelope: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req struct {
		DeviceFingerprint string `json:"deviceFingerprint"`
		Brand             string `json:"brand"`
	}
	_ = json.Unmarshal(plain, &req)
	if req.Brand != brand || len(req.DeviceFingerprint) != 32 {
		f.t.Errorf("state request %s", plain)
	}
	f.stateDevice = req.DeviceFingerprint
	fmt.Fprint(w, strings.TrimPrefix(env.seal([]byte(`{"code":200,"data":"`+fakeState+`","errmsg":"SUCCESS"}`)), env.header))
}

func (f *fakeOPPO) heytap(w http.ResponseWriter, r *http.Request, body []byte) {
	plain, env, err := openHeytapRequest(f.key, body)
	if err != nil {
		f.t.Errorf("%s envelope: %v", r.URL.Path, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reply := func(s string) { fmt.Fprint(w, base64.StdEncoding.EncodeToString(env.ctr([]byte(s)))) }
	if r.Header.Get("X-Sign") != heytapSign(plain, r.Header.Get("X-RequestTime")) ||
		r.Header.Get("X-Sign-Key") != heytapSignKey || r.Header.Get("X-Biz-AppKey") != cloudBizAppKey {
		reply(`{"code":402,"error":{"message":"illegal signature"}}`)
		return
	}
	var req map[string]any
	_ = json.Unmarshal(plain, &req)
	switch r.URL.Path {
	case "/identity/v1/authn/scan-code/generate-qrcode":
		if req["appId"] != qrAppID {
			reply(`{"code":100001,"error":{"message":"bad appId"}}`)
			return
		}
		reply(`{"data":{"qid":"` + fakeQID + `","qrcodeUrl":"` + f.srv.URL + `/qrcode.jpg"},"code":200,"error":null}`)
	case "/identity/v1/authn/scan-code/check-qrcode":
		if req["qid"] != fakeQID {
			reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
			return
		}
		st := f.qrStates[0]
		if len(f.qrStates) > 1 {
			f.qrStates = f.qrStates[1:]
		}
		if st == "expired" {
			reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
			return
		}
		reply(`{"data":{"qrCodeStatus":"` + st + `","accountName":null,"avatarUrl":null},"code":200,"error":null}`)
	case "/identity/web/v1/config/login":
		reply(`{"data":{},"code":200,"error":null}`)
	case "/identity/v1/authn/check":
		method := r.Header.Get("X-Validation-Method")
		if method == "phone" {
			phone, _ := req["accountId"].(string)
			if phone == "" || req["sceneId"] != smsSceneID || r.Header.Get("X-Validation-Type") != "verificationCode" {
				reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
				return
			}
			captcha, _ := req["captchaCode"].(string)
			if f.smsNeedCaptcha && captcha == "" {
				reply(`{"code":101001,"error":{"message":"need captcha"}}`)
				return
			}
			if captcha == "bad" {
				reply(`{"code":101003,"error":{"message":"图形码校验失败"}}`)
				return
			}
			reply(`{"data":{"processToken":"` + fakeProcess + `","countryCode":"CN"},"code":200,"error":null}`)
			return
		}
		if req["accountId"] != fakeQID || method != "scan" || req["sceneId"] != scanSceneID {
			reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
			return
		}
		if f.checkCode != 0 {
			reply(fmt.Sprintf(`{"code":%d,"error":{"message":"need captcha"}}`, f.checkCode))
			return
		}
		reply(`{"data":{"processToken":"` + fakeProcess + `","countryCode":"CN"},"code":200,"error":null}`)
	case "/identity/web/v1/authn/send-verification-code":
		if req["processToken"] != fakeProcess || req["captchaType"] != "SMS" {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		captcha, _ := req["captchaCode"].(string)
		if f.smsSendCaptcha && captcha == "" {
			reply(`{"code":101001,"error":{"message":"need captcha"}}`)
			return
		}
		f.smsSent = true
		reply(`{"data":{},"code":200,"error":null}`)
	case "/identity/v1/authn/validate":
		if req["processToken"] != fakeProcess {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		param, _ := req["validateParam"].(map[string]any)
		code, _ := param["verificationCode"].(string)
		want := f.smsCode
		if want == "" {
			want = "123456"
		}
		if f.smsValidateErr != 0 {
			reply(fmt.Sprintf(`{"code":%d,"error":{"message":"您长时间未操作，请重新验证"}}`, f.smsValidateErr))
			return
		}
		if code != want {
			reply(`{"code":101005,"error":{"message":"验证码错误"}}`)
			return
		}
		if f.smsNeedIdentify {
			reply(`{"data":{"ticket":"sms-ticket","verificationUrl":"https://id.heytap.com/identify-engine-web"},"code":200,"error":null}`)
			return
		}
		reply(`{"data":{"ticket":"sms-ticket"},"code":200,"error":null}`)
	case "/api/verification/check":
		ticket, _ := req["ticket"].(string)
		cloud := ticket == fakeCloudTicket
		if cloud {
			if req["processToken"] != "" && req["processToken"] != fakeCloudProcess {
				reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
				return
			}
		} else if req["processToken"] != fakeProcess {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		captcha, _ := req["captchaCode"].(string)
		if f.identifyNeedCaptcha && captcha == "" {
			reply(`{"code":200047,"error":{"message":"need captcha"}}`)
			return
		}
		if captcha == "bad" {
			reply(`{"code":200048,"error":{"message":"captcha failed"}}`)
			return
		}
		if cloud {
			f.cloudChecked = true
			reply(`{"data":{"processToken":"` + fakeCloudProcess + `"},"code":200,"error":null}`)
			return
		}
		f.identifyChecked = true
		reply(`{"data":{"processToken":"` + fakeProcess + `"},"code":200,"error":null}`)
	case "/api/verification/list":
		if req["processToken"] == fakeCloudProcess && f.cloudChecked {
			reply(`{"data":{"processToken":"` + fakeCloudProcess + `","totalRound":1,"verificationId":"vid-cloud","verMethodList":[{"verMethod":"PASSWORD","order":1}],"pass":false,"tokenExpired":false},"code":200,"error":null}`)
			return
		}
		if req["processToken"] != fakeProcess || !f.identifyChecked {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		if f.identifyIFrame {
			reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
			return
		}
		reply(`{"data":{"processToken":"` + fakeProcess + `","totalRound":1,"verificationId":"vid-fake","verMethodList":[{"verMethod":"PASSWORD","order":1}],"pass":false,"tokenExpired":false},"code":200,"error":null}`)
	case "/api/verification/validate-data":
		cloud := req["processToken"] == fakeCloudProcess
		if !cloud && req["processToken"] != fakeProcess {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		method, _ := req["verMethod"].(string)
		data, _ := req["validateData"].(string)
		ticket := "identify-ticket"
		if cloud {
			ticket = fakeCloudTrusted
		}
		if method == "PASS" && data == "" {
			reply(`{"data":{"ticket":"` + ticket + `"},"code":200,"error":null}`)
			return
		}
		if method != "PASSWORD" || data != "secret-fake" {
			reply(`{"code":101005,"error":{"message":"密码错误"}}`)
			return
		}
		reply(`{"data":{"ticket":"` + ticket + `"},"code":200,"error":null}`)
	case "/completion/v1/redirect-judge":
		if req["processToken"] != fakeProcess {
			reply(`{"code":300001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		if f.wantTicket != "" && req["ticket"] != f.wantTicket {
			reply(`{"code":300001,"error":{"message":"ticket invalid"}}`)
			return
		}
		reply(`{"data":{"completionUrl":"` + f.completionURL + `","loginInterceptGuide":false},"code":200,"error":null}`)
	case "/identity/web/v1/authn/login":
		if req["processToken"] != fakeProcess {
			reply(`{"code":100001,"error":{"message":"参数不全或不合法"}}`)
			return
		}
		f.challenge, _ = req["codeChallenge"].(string)
		f.callback, _ = req["callback"].(string)
		reply(`{"data":{"code":"` + fakeAuthCode + `","countryCode":"CN","callback":"` + f.callback + `"},"code":200,"error":null}`)
	default:
		reply(`{"code":404,"error":{"message":"no such API"}}`)
	}
}

func (f *fakeOPPO) deviceOK(v any) bool {
	s, _ := v.(string)
	return len(s) == 32 && (f.stateDevice == "" || s == f.stateDevice)
}

func (f *fakeOPPO) stateOK(v any) bool {
	if f.noState {
		return v == nil
	}
	return v == fakeState
}

func (f *fakeOPPO) tokenLogin(w http.ResponseWriter, body []byte) {
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	verifier, _ := req["codeVerifier"].(string)
	sum := sha256.Sum256([]byte(verifier))
	if req["code"] != fakeAuthCode || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge ||
		!f.stateOK(req["state"]) || !f.deviceOK(req["deviceFingerprint"]) || req["brand"] != brand {
		fmt.Fprint(w, `{"code":500,"errmsg":"code check failed"}`)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: tokenKey, Value: fakeTokenKey, Path: "/"})
	http.SetCookie(w, &http.Cookie{Name: "OCLOUD_V2", Value: "v2", Path: "/"})
	fmt.Fprint(w, `{"code":200,"data":{"userId":"u"},"errmsg":"SUCCESS"}`)
}

func (f *fakeOPPO) deviceStatus(w http.ResponseWriter) {
	trusted := !f.untrustedDevice || f.deviceTrusted
	fmt.Fprintf(w, `{"code":200,"errmsg":"SUCCESS","data":{"valid":true,"trustedDevice":%v}}`, trusted)
}

func (f *fakeOPPO) cloudTicket(w http.ResponseWriter, r *http.Request, body []byte) {
	plain, env, err := openCloudRequest(f.key, body)
	if err != nil {
		f.t.Errorf("cloud ticket envelope: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req map[string]any
	_ = json.Unmarshal(plain, &req)
	if req["sceneId"] != cloudCheckScene {
		fmt.Fprint(w, strings.TrimPrefix(env.seal([]byte(`{"code":400,"errmsg":"bad scene","data":null}`)), env.header))
		return
	}
	switch r.URL.Path {
	case "/ucweb/verification/ticket/v1/grant":
		fmt.Fprint(w, strings.TrimPrefix(env.seal([]byte(`{"code":200,"errmsg":"SUCCESS","data":"`+fakeCloudTicket+`"}`)), env.header))
	case "/ucweb/verification/ticket/v1/validate":
		if req["ticket"] != fakeCloudTrusted && req["ticket"] != "identify-ticket" {
			fmt.Fprint(w, strings.TrimPrefix(env.seal([]byte(`{"code":400,"errmsg":"bad ticket","data":null}`)), env.header))
			return
		}
		f.deviceTrusted = true
		fmt.Fprint(w, strings.TrimPrefix(env.seal([]byte(`{"code":200,"errmsg":"SUCCESS","data":{}}`)), env.header))
	}
}

var fakeTree = map[string][]string{
	// parentId -> pages of listByUpdate answers (data objects)
	"-1": {
		`{"final":false,"page":{"lastId":101,"nextInquiryIsDir":true,"updatedTime":1700000000000},"itemList":[
			{"globalId":101,"fileId":"","parentId":-1,"name":"Docs","size":0,"itemIsDir":true,"updateTime":1700000000000,"fileType":0}]}`,
		`{"final":true,"page":{"lastId":202,"nextInquiryIsDir":false,"updatedTime":1700000001000},"itemList":[
			{"globalId":101,"fileId":"","parentId":-1,"name":"Docs","size":0,"itemIsDir":true,"updateTime":1700000000000,"fileType":0},
			{"globalId":"202","fileId":"f202","parentId":"-1","name":"a.txt","size":"20","itemIsDir":false,"updateTime":1700000001000,"fileType":3}]}`,
	},
	"101": {`{"final":true,"page":{"lastId":0,"nextInquiryIsDir":false,"updatedTime":0},"itemList":[]}`},
}

func (f *fakeOPPO) rest(w http.ResponseWriter, r *http.Request, body []byte) {
	form, _ := url.ParseQuery(string(body))
	c, err := r.Cookie(tokenKey)
	if f.expired || err != nil || form.Get(tokenKey) != c.Value || form.Get("ctoken") != ctoken(c.Value) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if f.untrustedDevice && !f.deviceTrusted {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":401,"errmsg":"session illegal"}`)
		return
	}
	if f.renewToken != "" {
		http.SetCookie(w, &http.Cookie{Name: tokenKey, Value: f.renewToken, Path: "/"})
		f.renewToken = ""
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/drive/pc/listByUpdate":
		f.listCalls++
		if f.listPages != nil {
			if len(f.listPages) == 0 {
				http.Error(w, "unexpected page request", http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"code":200,"errmsg":"success","data":%s}`, f.listPages[0])
			f.listPages = f.listPages[1:]
			return
		}
		pages := fakeTree[form.Get("parentId")]
		i := 0
		if form.Get("lastId") != "0" {
			i = 1
			if form.Get("lastId") != "101" || form.Get("inquiryIsDir") != "true" || form.Get("updatedTime") != "1700000000000" {
				fmt.Fprint(w, `{"code":500,"errmsg":"bad cursor"}`)
				return
			}
		}
		if len(pages) == 0 {
			fmt.Fprint(w, `{"code":500,"errmsg":"no such folder"}`)
			return
		}
		fmt.Fprintf(w, `{"code":200,"errmsg":"success","data":%s}`, pages[i])
	case "/drive/pc/delete":
		f.deleted = append(f.deleted, form.Get("delList"))
		fmt.Fprint(w, `{"code":200,"errmsg":"success","data":null}`)
	case "/albumpc/v1/sign":
		token := fakeSign
		if f.staleSign {
			token = "stale"
		}
		fmt.Fprint(w, `{"errorCode":0,"token":"`+token+`"}`)
	case "/albumpc/v1/getRoute":
		host := strings.TrimPrefix(f.srv.URL, "http:")
		fmt.Fprint(w, `{"errorCode":0,"route":{"address":["http:`+host+`/dl"],"bucket":"bucket-1"}}`)
	default:
		http.NotFound(w, r)
	}
}
