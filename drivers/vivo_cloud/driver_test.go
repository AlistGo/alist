package vivo_cloud

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
)

// fakeVivo answers like passport.vivo.com.cn, webcloud.vivo.com.cn and
// clouddisk-api.vivo.com.cn did when the web app was inspected: encrypted
// sign-in requests and "enc:" answers, {"code","msg","data"} envelopes,
// cursor paging, task IDs polled with progress.do.
type fakeVivo struct {
	t    *testing.T
	priv *rsa.PrivateKey
	srv  *httptest.Server

	mu             sync.Mutex
	stateCodes     []int
	confirmCodes   []int
	params         map[string]url.Values
	bodies         map[string][]map[string]any
	queries        map[string][]url.Values
	listPages      []listPage
	progress       map[string][]string
	parts          map[string][]byte
	authorized     bool
	ticketSeen     bool
	expired        bool
	smsNeedCaptcha bool
	smsSent        bool
	smsCode        string
	// userDomain is what userInfo.do answers as domain; empty means the server URL.
	userDomain string
}

func newFakeVivo(t *testing.T) *fakeVivo {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeVivo{
		t: t, priv: priv,
		params:   map[string]url.Values{},
		bodies:   map[string][]map[string]any{},
		queries:  map[string][]url.Values{},
		progress: map[string][]string{},
		parts:    map[string][]byte{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	oldKey, oldP, oldW, oldD, oldPoll := passportPublicKey, passportBase, webcloudBase, diskBase, qrPollInterval
	passportPublicKey = base64.StdEncoding.EncodeToString(der)
	passportBase, webcloudBase, diskBase = f.srv.URL, f.srv.URL, f.srv.URL
	qrPollInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		passportPublicKey, passportBase, webcloudBase, diskBase, qrPollInterval = oldKey, oldP, oldW, oldD, oldPoll
	})
	return f
}

func aesCBC(key []byte, data []byte, encrypt bool) []byte {
	block, _ := aes.NewCipher(key)
	out := make([]byte, len(data))
	if encrypt {
		cipher.NewCBCEncrypter(block, []byte("16-Bytes--String")).CryptBlocks(out, data)
	} else {
		cipher.NewCBCDecrypter(block, []byte("16-Bytes--String")).CryptBlocks(out, data)
	}
	return out
}

// passport decrypts a sign-in request and answers it encrypted.
func (f *fakeVivo) passport(w http.ResponseWriter, r *http.Request, answer func(p url.Values) (string, []*http.Cookie)) {
	if err := r.ParseForm(); err != nil || r.PostForm.Get("encVer") != "1_1_2" {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	encKey, _ := base64.StdEncoding.DecodeString(r.PostForm.Get("encKey"))
	key, err := rsa.DecryptPKCS1v15(nil, f.priv, encKey)
	if err != nil || len(key) != 16 {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	data, err := hex.DecodeString(r.PostForm.Get("encData"))
	if err != nil || len(data)%16 != 0 {
		http.Error(w, "bad data", http.StatusBadRequest)
		return
	}
	plain := aesCBC(key, data, false)
	plain = plain[:len(plain)-int(plain[len(plain)-1])]
	p, err := url.ParseQuery(string(plain))
	if err != nil || p.Get("timeStamp") == "" || p.Get("nounce") == "" || p.Get("deviceType") != "pc" {
		http.Error(w, "bad params", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.params[r.URL.Path] = p
	f.mu.Unlock()
	body, cookies := answer(p)
	for _, c := range cookies {
		http.SetCookie(w, c)
	}
	pad := 16 - len(body)%16
	padded := append([]byte(body), bytes.Repeat([]byte{byte(pad)}, pad)...)
	fmt.Fprint(w, "enc:"+hex.EncodeToString(aesCBC(key, padded, true)))
}

func (f *fakeVivo) next(codes *[]int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*codes) == 0 {
		return 0
	}
	c := (*codes)[0]
	if len(*codes) > 1 {
		*codes = (*codes)[1:]
	}
	return c
}

func reply(w http.ResponseWriter, code int, data any) {
	b, _ := json.Marshal(map[string]any{"code": code, "msg": "msg", "data": data})
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.Write(b)
}

func (f *fakeVivo) signedIn(r *http.Request) bool {
	c, err := r.Cookie("vivo_account_cookie_iqoo_authtoken")
	return err == nil && c.Value == "tok" && !f.expired
}

func (f *fakeVivo) serve(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; p {
	case "/v5/smsLogin/p1":
		f.passport(w, r, func(p url.Values) (string, []*http.Cookie) {
			if p.Get("phone") == "" || p.Get("sliderVersionType") != "2" {
				return `{"code":10001,"msg":"bad sms request"}`, nil
			}
			if f.smsNeedCaptcha && p.Get("ticket") == "" {
				cfg := `{"sdkUrl":"https://captcha.vivo.com.cn/dx-captcha/sdk/dingxiang-sdk.js","sdkParams":{"appId":"ce70c898d40b32b3221b282eb5e70083"}}`
				body, _ := json.Marshal(map[string]any{"code": smsCaptchaCode, "msg": "need captcha", "data": map[string]any{"url": cfg, "randomNum": "rnd1"}})
				return string(body), nil
			}
			if p.Get("ticket") == "bad" {
				return `{"code":10110,"msg":"need captcha","data":{"url":"{\"sdkUrl\":\"https://captcha.vivo.com.cn/dx-captcha/sdk/dingxiang-sdk.js\",\"sdkParams\":{}}"}}`, nil
			}
			f.smsSent = true
			return `{"code":0,"msg":"成功","data":{}}`, nil
		})
	case "/v5/smsLogin/p2":
		f.passport(w, r, func(p url.Values) (string, []*http.Cookie) {
			want := f.smsCode
			if want == "" {
				want = "123456"
			}
			if p.Get("code") != want || p.Get("bizCode") != "BC0063" {
				return `{"code":10112,"msg":"验证码错误"}`, nil
			}
			body := fmt.Sprintf(`{"code":0,"msg":"成功","data":{"multiDomain":[{"reqPath":%q,"ticket":"t1"}]}}`, f.srv.URL+"/sso/setcookie")
			return body, []*http.Cookie{{Name: "vivo_account_cookie_iqoo_authtoken", Value: "tok", Path: "/"}}
		})
	case "/pass/QRCode/login/generateQRCode":
		f.passport(w, r, func(url.Values) (string, []*http.Cookie) {
			return `{"code":0,"msg":"成功","data":{"scanCodeNum":"VIVO_ACCOUNT:abc"}}`,
				[]*http.Cookie{{Name: "vivo_account_cookie_iqoo_deviceid", Value: "dev", Path: "/"}}
		})
	case "/pass/QRCode/login/checkQRCodeState":
		f.passport(w, r, func(url.Values) (string, []*http.Cookie) {
			switch c := f.next(&f.stateCodes); c {
			case 0:
				return `{"code":0,"msg":"成功","data":{"nickName":"n","avatar":""}}`, nil
			default:
				return fmt.Sprintf(`{"code":%d,"msg":"二维码未被扫描"}`, c), nil
			}
		})
	case "/pass/QRCode/login/checkUserConfirm":
		f.passport(w, r, func(url.Values) (string, []*http.Cookie) {
			if c := f.next(&f.confirmCodes); c != 0 {
				return fmt.Sprintf(`{"code":%d,"msg":"等待确认"}`, c), nil
			}
			body := fmt.Sprintf(`{"code":0,"msg":"成功","data":{"multiDomain":[{"reqPath":%q,"ticket":"t1"},{"reqPath":"https://example.com/steal","ticket":"t2"}]}}`, f.srv.URL+"/sso/setcookie")
			return body, []*http.Cookie{{Name: "vivo_account_cookie_iqoo_authtoken", Value: "tok", Path: "/"}}
		})
	case "/sso/setcookie":
		if r.FormValue("ticket") == "t1" {
			f.mu.Lock()
			f.ticketSeen = true
			f.mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "vivo_yun_csrftoken", Value: "csrf1", Path: "/"})
		}
		reply(w, 0, nil)
	case "/v3/web/login/authorize":
		if r.URL.Query().Get("client_id") == passportClientID {
			f.mu.Lock()
			f.authorized = true
			f.mu.Unlock()
		}
		http.Redirect(w, r, "https://pc.vivo.com.cn/suite?origin=cloudWeb&code=x", http.StatusFound)
	case "/queryaccount":
		if f.signedIn(r) {
			reply(w, 0, map[string]any{"name": "n"})
		} else {
			reply(w, codeNotSignedIn, nil)
		}
	default:
		f.disk(w, r)
	}
}

// disk answers the vivo Cloud drive API.
func (f *fakeVivo) disk(w http.ResponseWriter, r *http.Request) {
	if !f.signedIn(r) {
		reply(w, codeNotSignedIn, nil)
		return
	}
	if r.Header.Get("x-yun-csrftoken") != "csrf1" {
		reply(w, 20002, nil)
		return
	}
	q := r.URL.Query()
	var body map[string]any
	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
	}
	f.mu.Lock()
	f.queries[r.URL.Path] = append(f.queries[r.URL.Path], q)
	if body != nil {
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], body)
	}
	f.mu.Unlock()
	switch r.URL.Path {
	case "/api/webdisk/user/userInfo.do":
		// vivo extends the session with a new cookie now and then
		http.SetCookie(w, &http.Cookie{Name: "vivo_yun_session", Value: "s2", Path: "/"})
		f.mu.Lock()
		domain := f.userDomain
		f.mu.Unlock()
		if domain == "" {
			domain = f.srv.URL
		}
		reply(w, 0, map[string]any{"domain": domain, "totalSpace": 5368709120})
	case "/api/webdisk/meta/getCfg.do":
		reply(w, 0, map[string]any{"partSize": 5})
	case "/api/webdisk/user/getStsToken.do":
		token := map[string]string{"1": "list-token", "2": "dl-token"}[q.Get("tokenType")]
		reply(w, 0, map[string]any{"stsToken": token, "stsRemaining": 3600000})
	case "/api/webdisk/meta/metaListByDir.do":
		if q.Get("stsToken") != "list-token" {
			reply(w, 20003, nil)
			return
		}
		if f.listPages != nil {
			if len(f.listPages) == 0 {
				http.Error(w, "unexpected page request", http.StatusBadRequest)
				return
			}
			reply(w, 0, f.listPages[0])
			f.listPages = f.listPages[1:]
			return
		}
		if q.Get("preMetaId") == "" {
			reply(w, 0, map[string]any{
				"metaList": []any{map[string]any{
					"metaId": "d1", "fileName": "Docs &amp; Notes", "dir": true, "totalSize": 0,
					"modifiedTime": 1700000000000, "version": 3, "metaType": 0, "absolutePath": "/Docs &amp; Notes",
				}},
				"hasMore": true, "preName": "Docs & Notes", "preIsDir": true,
			})
			return
		}
		reply(w, 0, map[string]any{
			"metaList": []any{map[string]any{
				"metaId": "f1", "fileName": "a.txt", "dir": false, "totalSize": "12",
				"modifiedTime": 1700000001000, "version": "7", "metaType": 99, "domain": f.srv.URL,
			}},
			"hasMore": false,
		})
	case "/api/webdisk/meta/createFolder.do":
		reply(w, 0, map[string]any{"metaId": "n1", "fileName": body["name"], "absolutePath": "/New"})
	case "/api/webdisk/meta/metaRename.do":
		reply(w, 0, "task-r")
	case "/api/webdisk/meta/metaMove.do":
		reply(w, 0, "task-m")
	case "/api/webdisk/meta/moveToTrash.do":
		reply(w, 0, 123)
	case "/api/webdisk/meta/progress.do":
		id := q.Get("taskId")
		f.mu.Lock()
		f.progress[id] = append(f.progress[id], id)
		polls := len(f.progress[id])
		f.mu.Unlock()
		switch {
		case id == "task-r" && polls == 1:
			reply(w, 0, map[string]any{"finish": false, "suggestWaitMill": 10})
		case id == "task-r":
			reply(w, 0, map[string]any{"finish": true, "error": false, "failCnt": 0,
				"data": map[string]any{"fileName": "b.txt", "version": 8, "modifiedTime": 1700000002000}})
		case id == "123":
			reply(w, 0, map[string]any{"finish": true, "error": true, "failCnt": 1})
		default:
			reply(w, 0, map[string]any{"finish": true, "error": false, "failCnt": 0})
		}
	case "/api/webdisk/upload/pre.do":
		switch body["name"] {
		case "dup.txt":
			reply(w, 0, map[string]any{"metaId": "u0", "name": "dup.txt", "needUpload": false})
		case "small.txt":
			reply(w, 0, map[string]any{"uploadUrl": f.srv.URL, "metaId": "u2", "name": "small.txt", "needUpload": true, "needAsPart": false})
		case "full.txt":
			reply(w, 23000, map[string]any{"remainSpace": 0})
		default:
			reply(w, 0, map[string]any{"uploadUrl": f.srv.URL, "metaId": "u1", "name": body["name"], "needUpload": true, "needAsPart": true})
		}
	case "/api/file/webdisk/upload.do", "/api/file/webdisk/rangeUpload.do":
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "no file", http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		sum := md5.Sum(data)
		if r.Header.Get("x-yun-stsToken") != "list-token" || r.Header.Get("x-yun-checksum") != hex.EncodeToString(sum[:]) ||
			r.Header.Get("x-yun-checksumVersion") != "2" {
			reply(w, 29001, nil)
			return
		}
		f.mu.Lock()
		f.parts[r.Header.Get("x-yun-metaid")+"/"+r.Header.Get("x-yun-partidx")] = data
		f.mu.Unlock()
		if r.Header.Get("x-yun-partidx") == "1" {
			reply(w, uploadConfirm, nil)
			return
		}
		reply(w, 0, nil)
	case "/api/webdisk/upload/confirm.do", "/api/webdisk/upload/confirmRange.do", "/api/webdisk/upload/abort.do":
		reply(w, 0, nil)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeVivo) driver(t *testing.T, cookie string) (*VivoCloud, *int) {
	t.Helper()
	saves := 0
	d := &VivoCloud{Addition: Addition{Cookie: cookie}}
	d.save = func() { saves++ }
	return d, &saves
}

const goodCookie = "vivo_account_cookie_iqoo_authtoken=tok; vivo_yun_csrftoken=csrf1"

func runFlow(t *testing.T, flow driver.LoginFlow) ([]string, driver.LoginStep, error) {
	t.Helper()
	var prompts []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		step, err := flow.Step(context.Background(), nil)
		if err != nil || step.State == driver.LoginStateDone {
			return prompts, step, err
		}
		if len(prompts) == 0 || prompts[len(prompts)-1] != step.Prompt {
			prompts = append(prompts, step.Prompt)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the sign-in did not finish")
	return nil, driver.LoginStep{}, nil
}

func TestQRLogin(t *testing.T) {
	f := newFakeVivo(t)
	f.stateCodes = []int{qrWaitScan, qrWaitScan, 0}
	f.confirmCodes = []int{qrWaitConfirm, qrWaitConfirm, 0}
	d := &VivoCloud{}
	if m := d.LoginMethods(); len(m) != 2 || m[0].Name != loginMethodQR || m[1].Name != loginMethodSMS {
		t.Fatalf("methods = %+v", m)
	}
	flow, err := d.StartLogin(context.Background(), loginMethodQR, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	first, _ := flow.Step(context.Background(), nil)
	if first.Prompt != "scan_qr" || first.QRCode != "VIVO_ACCOUNT:abc" || first.State != driver.LoginStatePending {
		t.Fatalf("first step = %+v", first)
	}
	prompts, step, err := runFlow(t, flow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(prompts, ","), "scanned") {
		t.Errorf("prompts = %v, want the scanned step", prompts)
	}
	cookie, _ := step.Result["cookie"].(string)
	for _, want := range []string{"vivo_account_cookie_iqoo_deviceid=dev", "vivo_account_cookie_iqoo_authtoken=tok", "vivo_yun_csrftoken=csrf1"} {
		if !strings.Contains(cookie, want) {
			t.Errorf("cookie %q lacks %q", cookie, want)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ticketSeen || !f.authorized {
		t.Errorf("ticket handed over = %v, authorized = %v", f.ticketSeen, f.authorized)
	}
	confirm := f.params["/pass/QRCode/login/checkUserConfirm"]
	if confirm.Get("scanCodeNum") != "VIVO_ACCOUNT:abc" || confirm.Get("clientId") != passportClientID || confirm.Get("rememberMe") != "true" {
		t.Errorf("confirm params = %v", confirm)
	}
}

func TestQRLoginExpired(t *testing.T) {
	f := newFakeVivo(t)
	f.stateCodes = []int{qrWaitScan, qrExpired}
	flow, err := (&VivoCloud{}).StartLogin(context.Background(), loginMethodQR, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	if _, _, err := runFlow(t, flow); !errors.Is(err, errQRExpired) {
		t.Fatalf("err = %v, want expired", err)
	}
}

func TestQRLoginRenewsCode(t *testing.T) {
	f := newFakeVivo(t)
	f.stateCodes = []int{0, qrWaitScan, 0}
	f.confirmCodes = []int{qrRenew, 0}
	flow, err := (&VivoCloud{}).StartLogin(context.Background(), loginMethodQR, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	prompts, step, err := runFlow(t, flow)
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("step = %+v, err = %v", step, err)
	}
	if strings.Count(strings.Join(prompts, ","), "scan_qr") < 2 {
		t.Errorf("prompts = %v, want the QR code shown again", prompts)
	}
}

func TestStartLoginUnknownMethod(t *testing.T) {
	if _, err := (&VivoCloud{}).StartLogin(context.Background(), "password", nil); err == nil {
		t.Fatal("want an error for an unknown method")
	}
}

func startSMS(t *testing.T) driver.LoginFlow {
	t.Helper()
	smsSends.Lock()
	smsSends.until = map[string]time.Time{}
	smsSends.Unlock()
	flow, err := (&VivoCloud{}).StartLogin(context.Background(), loginMethodSMS, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	return flow
}

func TestSMSLogin(t *testing.T) {
	f := newFakeVivo(t)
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
	if !strings.Contains(cookie, "vivo_account_cookie_iqoo_authtoken=tok") {
		t.Errorf("cookie result %q", cookie)
	}
}

func TestSMSLoginCaptcha(t *testing.T) {
	f := newFakeVivo(t)
	f.smsNeedCaptcha = true
	flow := startSMS(t)
	step, err := flow.Step(context.Background(), map[string]string{"phone": "13100000000"})
	if err != nil || step.Prompt != "solve_widget_captcha" || step.Captcha == nil || step.Captcha.Mode != "vivo" {
		t.Fatalf("captcha step %+v, %v", step, err)
	}
	step, err = flow.Step(context.Background(), map[string]string{"ticket": "tok-1", "const_id": "cid"})
	if err != nil || step.Prompt != "enter_sms_code" || !f.smsSent {
		t.Fatalf("after captcha %+v, %v, sent=%v", step, err, f.smsSent)
	}
	f.mu.Lock()
	p1 := f.params["/v5/smsLogin/p1"]
	f.mu.Unlock()
	if p1.Get("ticket") != "tok-1" || p1.Get("constID") != "cid" || p1.Get("randomNum") != "rnd1" {
		t.Errorf("p1 after captcha = %v", p1)
	}
}

func TestInitNeedsSignIn(t *testing.T) {
	f := newFakeVivo(t)
	d, _ := f.driver(t, "")
	if err := d.Init(context.Background()); !errors.Is(err, errNotSignedIn) {
		t.Fatalf("err = %v", err)
	}
	d, _ = f.driver(t, "vivo_account_cookie_iqoo_authtoken=old; vivo_yun_csrftoken=csrf1")
	if err := d.Init(context.Background()); !errors.Is(err, errExpired) {
		t.Fatalf("err = %v, want expired", err)
	}
}

func TestInitKeepsNewCookies(t *testing.T) {
	f := newFakeVivo(t)
	d, saves := f.driver(t, goodCookie)
	if err := d.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *saves == 0 || !strings.Contains(d.GetAddition().(*Addition).Cookie, "vivo_yun_session=s2") {
		t.Fatalf("saves = %d, cookie = %q", *saves, d.Cookie)
	}
	if d.RootFolderID != rootID || d.partSize != 5 {
		t.Fatalf("root = %q, part size = %d", d.RootFolderID, d.partSize)
	}
}

func initDriver(t *testing.T, f *fakeVivo) *VivoCloud {
	t.Helper()
	d, _ := f.driver(t, goodCookie)
	if err := d.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestListPagination(t *testing.T) {
	first := listPage{
		MetaList: []meta{{MetaID: "a", FileName: "a.txt"}},
		HasMore:  true, PreModifiedTime: "10",
	}
	overlap := first
	overlap.PreModifiedTime = "20"
	last := listPage{MetaList: []meta{{MetaID: "b", FileName: "b.txt"}}}
	for _, tc := range []struct {
		name    string
		pages   []listPage
		wantErr bool
	}{
		{"overlap advances", []listPage{first, overlap, last}, false},
		{"empty nonfinal", []listPage{first, {HasMore: true}}, true},
		{"repeated", []listPage{first, first}, true},
		{"cycle", []listPage{first, overlap, first}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeVivo(t)
			f.listPages = tc.pages
			d := initDriver(t, f)
			got, err := d.List(context.Background(), &model.Object{ID: rootID, IsFolder: true}, model.ListArgs{})
			if tc.wantErr {
				if err == nil || got != nil {
					t.Fatalf("expected an error without partial results, got %v, %v", got, err)
				}
			} else if err != nil || len(got) != 2 || got[0].GetID() != "a" || got[1].GetID() != "b" {
				t.Fatalf("expected both files once in order, got %v, %v", got, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if calls := len(f.queries["/api/webdisk/meta/metaListByDir.do"]); calls != len(tc.pages) {
				t.Fatalf("requested %d pages, want %d", calls, len(tc.pages))
			}
		})
	}
}

func TestListAndLink(t *testing.T) {
	f := newFakeVivo(t)
	d := initDriver(t, f)
	root := &model.Object{ID: rootID, IsFolder: true}
	objs, err := d.List(context.Background(), root, model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 {
		t.Fatalf("got %d objects", len(objs))
	}
	dir, file := objs[0].(*object), objs[1].(*object)
	if !dir.IsDir() || dir.Name != "Docs & Notes" || dir.version != "3" {
		t.Errorf("dir = %+v", dir)
	}
	if file.IsDir() || file.Name != "a.txt" || file.Size != 12 || file.version != "7" || !file.Modified.Equal(time.UnixMilli(1700000001000)) {
		t.Errorf("file = %+v", file)
	}
	f.mu.Lock()
	pages := f.queries["/api/webdisk/meta/metaListByDir.do"]
	f.mu.Unlock()
	if len(pages) != 2 || pages[0].Get("category") != "all" || pages[0].Get("dirId") != "" {
		t.Fatalf("pages = %v", pages)
	}
	second := pages[1]
	if second.Get("preName") != "Docs%20%26%20Notes" || second.Get("preIsDir") != "true" || second.Get("preMetaId") != "d1" ||
		second.Get("preModifiedTime") != "1700000000000" {
		t.Errorf("second page query = %v", second)
	}

	link, err := d.Link(context.Background(), file, model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link.URL)
	if u.Path != "/api/file/webdisk/download.do" || u.Query().Get("stsToken") != "dl-token" || u.Query().Get("metaId") != "f1" {
		t.Errorf("link = %s", link.URL)
	}
	if link.Header.Get("Cookie") != "" {
		t.Error("the link must not carry the account cookies")
	}
	if _, err := d.Link(context.Background(), dir, model.LinkArgs{}); err == nil {
		t.Error("want an error for a folder link")
	}
}

// vivo answers userInfo.domain = "DUMMY" for some set-up accounts; the web app
// treats any non-empty value as set up and takes hosts from the files.
func TestInitAcceptsPlaceholderDomain(t *testing.T) {
	f := newFakeVivo(t)
	f.userDomain = "DUMMY"
	d := initDriver(t, f)
	objs, err := d.List(context.Background(), &model.Object{ID: rootID, IsFolder: true}, model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	link, err := d.Link(context.Background(), objs[1], model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link.URL, f.srv.URL+"/api/file/webdisk/download.do?") {
		t.Errorf("link = %s", link.URL)
	}
	f.mu.Lock()
	inits := len(f.queries["/api/webdisk/user/initUser.do"])
	f.mu.Unlock()
	if inits != 0 {
		t.Error("a placeholder domain must not set the drive up again")
	}
}

func TestOperations(t *testing.T) {
	f := newFakeVivo(t)
	d := initDriver(t, f)
	ctx := context.Background()
	root := &model.Object{ID: rootID, IsFolder: true}
	file := &object{Object: model.Object{ID: "f1", Name: "a.txt", Size: 12}, version: "7"}

	dir, err := d.MakeDir(ctx, root, "New")
	if err != nil || dir.GetID() != "n1" || !dir.IsDir() || dir.GetName() != "New" {
		t.Fatalf("mkdir = %+v, %v", dir, err)
	}
	renamed, err := d.Rename(ctx, file, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.GetName() != "b.txt" || renamed.(*object).version != "8" {
		t.Errorf("renamed = %+v", renamed)
	}
	if err := d.Move(ctx, file, dir); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, file); err == nil {
		t.Error("want the failed delete task reported")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.bodies["/api/webdisk/meta/createFolder.do"][0]; b["parentPathMetaId"] != rootID || b["forbidDuplicate"] != true {
		t.Errorf("mkdir body = %v", b)
	}
	if b := f.bodies["/api/webdisk/meta/metaRename.do"][0]; b["metaId"] != "f1" || b["version"] != "7" || b["dir"] != false {
		t.Errorf("rename body = %v", b)
	}
	if len(f.progress["task-r"]) != 2 {
		t.Errorf("rename polls = %d", len(f.progress["task-r"]))
	}
	move := f.bodies["/api/webdisk/meta/metaMove.do"][0]
	list, _ := move["sourceMetaIdList"].([]any)
	if move["destDirectoryMetaId"] != "n1" || len(list) != 1 || list[0].(map[string]any)["operate"] != float64(1) {
		t.Errorf("move body = %v", move)
	}
	trash, _ := f.bodies["/api/webdisk/meta/moveToTrash.do"][0]["data"].([]any)
	if len(trash) != 1 || trash[0].(map[string]any)["removeStatus"] != float64(4) || trash[0].(map[string]any)["version"] != "7" {
		t.Errorf("trash body = %v", trash)
	}
}

func source(name string, data []byte) *stream.FileStream {
	return &stream.FileStream{Obj: &model.Object{Name: name, Size: int64(len(data))}, Reader: model.NewNopMFile(bytes.NewReader(data))}
}

func md5Hex(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

func TestUploadInParts(t *testing.T) {
	f := newFakeVivo(t)
	d := initDriver(t, f)
	data := []byte("hello vivo!!") // 12 bytes, parts of 5
	obj, err := d.Put(context.Background(), &model.Object{ID: "d1", IsFolder: true}, source("big.bin", data), func(float64) {})
	if err != nil {
		t.Fatal(err)
	}
	if obj.GetID() != "u1" || obj.GetSize() != 12 {
		t.Errorf("obj = %+v", obj)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, want := range []string{"hello", " vivo", "!!"} {
		if got := string(f.parts[fmt.Sprintf("u1/%d", i)]); got != want {
			t.Errorf("part %d = %q, want %q", i, got, want)
		}
	}
	pre := f.bodies["/api/webdisk/upload/pre.do"][0]
	if pre["parentDirMetaId"] != "d1" || pre["checkSum"] != md5Hex(data) || pre["fileSize"] != float64(12) {
		t.Errorf("pre body = %v", pre)
	}
	confirm := f.bodies["/api/webdisk/upload/confirm.do"]
	if len(confirm) != 1 || confirm[0]["partIdx"] != "1" || confirm[0]["mode"] != float64(2) || confirm[0]["checkSum"] != md5Hex([]byte(" vivo")) {
		t.Errorf("confirm = %v", confirm)
	}
	all := f.bodies["/api/webdisk/upload/confirmRange.do"]
	if len(all) != 1 || all[0]["fileCheckSum"] != md5Hex(data) || len(all[0]["checkSumList"].([]any)) != 3 {
		t.Errorf("confirmRange = %v", all)
	}
}

func TestUploadWholeAndInstant(t *testing.T) {
	f := newFakeVivo(t)
	d := initDriver(t, f)
	ctx := context.Background()
	root := &model.Object{ID: rootID, IsFolder: true}
	if _, err := d.Put(ctx, root, source("small.txt", []byte("tiny")), func(float64) {}); err != nil {
		t.Fatal(err)
	}
	if obj, err := d.Put(ctx, root, source("dup.txt", []byte("again")), func(float64) {}); err != nil || obj.GetID() != "u0" {
		t.Fatalf("instant upload = %+v, %v", obj, err)
	}
	var apiErr *apiError
	if _, err := d.Put(ctx, root, source("full.txt", []byte("x")), func(float64) {}); !errors.As(err, &apiErr) || apiErr.code != 23000 {
		t.Fatalf("err = %v, want no space", err)
	}
	if _, err := d.Put(ctx, root, source("empty.txt", nil), func(float64) {}); !errors.Is(err, errEmptyFile) {
		t.Fatalf("err = %v, want empty file", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if string(f.parts["u2/"]) != "tiny" {
		t.Errorf("uploaded = %q", f.parts["u2/"])
	}
	if b := f.bodies["/api/webdisk/upload/pre.do"][0]; b["parentDirMetaId"] != rootID {
		t.Errorf("pre body = %v", b)
	}
}

func TestExpiredSessionDuringUse(t *testing.T) {
	f := newFakeVivo(t)
	d := initDriver(t, f)
	f.mu.Lock()
	f.expired = true
	f.mu.Unlock()
	d.mu.Lock()
	d.tokens = map[int]stsToken{}
	d.mu.Unlock()
	_, err := d.List(context.Background(), &model.Object{ID: rootID, IsFolder: true}, model.ListArgs{})
	if !errors.Is(err, errExpired) {
		t.Fatalf("err = %v, want expired", err)
	}
}

func TestTrustedURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://clouddisk-cn09.vivo.com.cn": true,
		"https://passport.vivo.com":          true,
		"http://clouddisk-cn09.vivo.com.cn":  false,
		"https://vivo.com.cn.example.com":    false,
		"https://example.com/vivo.com.cn":    false,
	} {
		u, _ := url.Parse(raw)
		if got := trustedURL(u); got != want {
			t.Errorf("trustedURL(%s) = %v", raw, got)
		}
	}
}

func TestPassportCipherRoundTrip(t *testing.T) {
	c, err := newPassportCipher()
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"", "a=1", strings.Repeat("x", 16), "scanCodeNum=VIVO_ACCOUNT%3Aabc"} {
		got, err := c.decrypt(c.encrypt(plain))
		if err != nil || string(got) != plain {
			t.Errorf("round trip %q = %q, %v", plain, got, err)
		}
	}
	if encodeURIComponent("a b&c!'()*~") != "a%20b%26c!'()*~" {
		t.Errorf("encodeURIComponent = %s", encodeURIComponent("a b&c!'()*~"))
	}
}
