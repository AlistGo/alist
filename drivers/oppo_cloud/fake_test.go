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
	fakeState     = "AQgAAAGih_L8fakestate"
	fakeQID       = "HAT_fakeqid_shouming"
	fakeProcess   = "PT-fake"
	fakeAuthCode  = "authcode-fake"
	fakeTokenKey  = "tk-1"
	fakeSign      = "sign-fake"
	fakeFileBytes = "0123456789abcdefghij"
)

type fakeOPPO struct {
	t   *testing.T
	key *rsa.PrivateKey
	srv *httptest.Server

	mu            sync.Mutex
	qrStates      []string // answers to check-qrcode, the last one repeats
	checkCode     int      // error code of authn/check, 0 = success
	completionURL string
	challenge     string
	callback      string
	stateDevice   string
	renewToken    string // TOKENKEY to set on the next drive request
	listCalls     int
	deleted       []string
	downloadForm  url.Values
	downloadRange string
	expired       bool
	noState       bool // the state API fails
	staleSign     bool // hand out a download token the host refuses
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
	case strings.HasPrefix(r.URL.Path, "/identity/") || strings.HasPrefix(r.URL.Path, "/completion/"):
		f.heytap(w, r, body)
	case r.URL.Path == "/qrcode.jpg":
		img := image.NewGray(image.Rect(0, 0, 8, 8))
		img.Set(1, 1, color.White)
		w.Header().Set("Content-Type", "image/jpeg;charset=UTF-8")
		_ = jpeg.Encode(w, img, nil)
	case r.URL.Path == "/ucweb/token/v1/login":
		f.tokenLogin(w, body)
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
	case "/identity/v1/authn/check":
		if req["accountId"] != fakeQID || r.Header.Get("X-Validation-Method") != "scan" || req["sceneId"] != scanSceneID {
			reply(`{"code":100000,"error":{"message":"系统异常,请稍后重试"}}`)
			return
		}
		if f.checkCode != 0 {
			reply(fmt.Sprintf(`{"code":%d,"error":{"message":"need captcha"}}`, f.checkCode))
			return
		}
		reply(`{"data":{"processToken":"` + fakeProcess + `","countryCode":"CN"},"code":200,"error":null}`)
	case "/completion/v1/redirect-judge":
		if req["processToken"] != fakeProcess {
			reply(`{"code":300001,"error":{"message":"参数不全或不合法"}}`)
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
	if f.renewToken != "" {
		http.SetCookie(w, &http.Cookie{Name: tokenKey, Value: f.renewToken, Path: "/"})
		f.renewToken = ""
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/drive/pc/listByUpdate":
		f.listCalls++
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
