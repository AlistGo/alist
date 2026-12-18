package icloud_drive

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/alist-org/alist/v3/internal/stream"
)

// mockICloud emulates the Apple endpoints the driver talks to, including a real
// SRP-6a server so the client proof is actually verified.
type mockICloud struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	appleID  string // lowercase
	password string
	salt     []byte
	b        *big.Int
	B        *big.Int
	v        *big.Int
	lastA    *big.Int

	pushes, signIns, smsSent int
	webToken                 string // current valid X-APPLE-WEBAUTH-TOKEN
	items                    map[string]*driveItem
	children                 map[string][]string
	uploads                  map[string][]byte
	content                  map[string][]byte
	renameConflicts          int
	needsRepair              bool // accountLogin answers like an account with pending iCloud.com terms
}

const (
	goodCode   = "123456"
	trustToken = "TRUST-TOKEN"
)

func newMock(t *testing.T) *mockICloud {
	m := &mockICloud{
		t: t, appleID: "user@example.com", password: "s3cret", salt: []byte("0123456789abcdef"),
		items: map[string]*driveItem{}, children: map[string][]string{},
		uploads: map[string][]byte{}, content: map[string][]byte{},
	}
	m.add(rootDriveID, &driveItem{Drivewsid: rootDriveID, Type: "FOLDER", Name: "root", Etag: "r1"})
	m.add(rootDriveID, &driveItem{Drivewsid: "FOLDER::com.apple.CloudDocs::docs", Type: "FOLDER", Name: "Docs", Etag: "d1"})
	// "café.txt" stored in NFD, as iCloud does
	m.add(rootDriveID, &driveItem{Drivewsid: "FILE::com.apple.CloudDocs::cafe", Type: "FILE", Name: "café", Extension: "txt", Size: 4, Etag: "c1",
		DateModified: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)})
	m.add(rootDriveID, &driveItem{Drivewsid: "FILE::com.apple.CloudDocs::empty", Type: "FILE", Name: "empty", Size: 0, Etag: "e1"})
	m.content["cafe"] = []byte("data")
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	testEndpoints = &endpoints{base: m.srv.URL, setup: m.srv.URL + "/setup/ws/1", auth: m.srv.URL + "/appleauth/auth"}
	t.Cleanup(func() { m.srv.Close(); testEndpoints = nil })
	return m
}

func (m *mockICloud) add(parent string, it *driveItem) {
	m.items[it.Drivewsid] = it
	if it.Drivewsid != parent {
		it.ParentID = parent
		m.children[parent] = append(m.children[parent], it.Drivewsid)
	}
}

func (m *mockICloud) detach(id string) {
	p := m.items[id].ParentID
	kids := m.children[p]
	for i, k := range kids {
		if k == id {
			m.children[p] = append(kids[:i], kids[i+1:]...)
			break
		}
	}
}

func (m *mockICloud) accountJSON() map[string]any {
	return map[string]any{
		"dsInfo":               map[string]any{"hsaVersion": 2},
		"hsaChallengeRequired": false,
		"webservices": map[string]any{
			"drivews": map[string]any{"url": m.srv.URL + "/drive"},
			"docws":   map[string]any{"url": m.srv.URL + "/docs"},
		},
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockICloud) authed(r *http.Request) bool {
	c, err := r.Cookie("X-APPLE-WEBAUTH-TOKEN")
	return err == nil && m.webToken != "" && strings.Trim(c.Value, `"`) == "v=2:t="+m.webToken
}

func TestSplitSetCookieLine(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{"a=1; Path=/", []string{"a=1; Path=/"}},
		{"a=1; Expires=Thu, 01 Jan 2099 00:00:00 GMT; Path=/, b=2", []string{"a=1; Expires=Thu, 01 Jan 2099 00:00:00 GMT; Path=/", "b=2"}},
		{`a="x, y=z"; Path=/,b=2`, []string{`a="x, y=z"; Path=/`, "b=2"}},
		{"a=1,  , b=2,", []string{"a=1,", "b=2,"}},
	}
	for _, c := range cases {
		got := splitSetCookieLine(c.line)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("splitSetCookieLine(%q) = %q, want %q", c.line, got, c.want)
		}
	}
	h := http.Header{}
	h.Add("Set-Cookie", "a=1; Expires=Thu, 01 Jan 2099 00:00:00 GMT, b=\"q\"; HttpOnly")
	h.Add("Set-Cookie", "c=bad\x01value; Path=/")
	got := responseCookies(h)
	if len(got) != 3 || got[0].Name != "a" || got[1].Name != "b" || got[1].Value != "q" || got[2].Name != "c" {
		t.Fatalf("responseCookies = %v", got)
	}
}

func (m *mockICloud) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	p := r.URL.Path

	switch {
	// ---------- idmsa ----------
	case p == "/appleauth/auth/authorize/signin":
		w.Header().Set("scnt", "scnt-1")
		w.WriteHeader(200)
	case p == "/appleauth/auth/federate":
		w.Header().Set("X-Apple-ID-Session-Id", "sid-1")
		w.WriteHeader(200)
	case p == "/appleauth/auth/signin/init":
		if body["accountName"] != m.appleID {
			writeJSON(w, 400, map[string]any{})
			return
		}
		aRaw, _ := base64.StdEncoding.DecodeString(body["a"].(string))
		m.lastA = new(big.Int).SetBytes(aRaw)
		// verifier v = g^x, x = H(salt | H(":" | PBKDF2(SHA256(pw)))) -- computed independently of srp.go
		pw := sha256.Sum256([]byte(m.password))
		key, _ := pbkdf2.Key(sha256.New, string(pw[:]), m.salt, 1000, 32)
		inner := sha256.Sum256(append([]byte(":"), key...))
		x := sha256.Sum256(append(append([]byte{}, m.salt...), inner[:]...))
		m.v = new(big.Int).Exp(big.NewInt(2), new(big.Int).SetBytes(x[:]), tN)
		bb := make([]byte, 32)
		_, _ = rand.Read(bb)
		m.b = new(big.Int).SetBytes(bb)
		k := sha256.Sum256(append(tN.Bytes(), tPad(big.NewInt(2))...))
		m.B = new(big.Int).Add(new(big.Int).Mul(new(big.Int).SetBytes(k[:]), m.v), new(big.Int).Exp(big.NewInt(2), m.b, tN))
		m.B.Mod(m.B, tN)
		writeJSON(w, 200, map[string]any{
			"iteration": 1000, "salt": base64.StdEncoding.EncodeToString(m.salt), "protocol": "s2k",
			"b": base64.StdEncoding.EncodeToString(tPad(m.B)), "c": "chal",
		})
	case p == "/appleauth/auth/signin/complete":
		m.signIns++
		m1, _ := base64.StdEncoding.DecodeString(body["m1"].(string))
		if !m.checkM1(m1) {
			writeJSON(w, 401, map[string]any{})
			return
		}
		w.Header().Set("X-Apple-Session-Token", "sess-token")
		if tt, _ := body["trustTokens"].([]any); len(tt) == 1 && tt[0] == trustToken {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(409)
	case p == "/appleauth/auth" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"trustedPhoneNumbers": []any{map[string]any{"id": 7, "numberWithDialCode": "+1 (•••) •••-••12", "pushMode": "sms"}}})
	case p == "/appleauth/auth/verify/trusteddevice/securitycode" && r.Method == http.MethodPut:
		m.pushes++
		w.WriteHeader(202)
	case p == "/appleauth/auth/verify/trusteddevice/securitycode":
		code, _ := body["securityCode"].(map[string]any)
		if code["code"] != goodCode {
			writeJSON(w, 400, map[string]any{"service_errors": []any{"Incorrect verification code"}})
			return
		}
		w.WriteHeader(204)
	case p == "/appleauth/auth/verify/phone" && r.Method == http.MethodPut:
		if ph, _ := body["phoneNumber"].(map[string]any); ph["id"] != float64(7) || body["mode"] != "sms" {
			writeJSON(w, 400, map[string]any{})
			return
		}
		m.smsSent++
		w.WriteHeader(200)
	case p == "/appleauth/auth/verify/phone/securitycode":
		code, _ := body["securityCode"].(map[string]any)
		if code["code"] != goodCode {
			writeJSON(w, 400, map[string]any{})
			return
		}
		w.WriteHeader(204)
	case p == "/appleauth/auth/2sv/trust":
		w.Header().Set("X-Apple-TwoSV-Trust-Token", trustToken)
		w.Header().Set("X-Apple-Session-Token", "sess-trusted")
		w.WriteHeader(204)

	// ---------- setup ----------
	case p == "/setup/ws/1/accountLogin":
		if body["dsWebAuthToken"] == "" || body["dsWebAuthToken"] == nil {
			writeJSON(w, 421, map[string]any{})
			return
		}
		if m.needsRepair {
			w.Header().Add("Set-Cookie", "X-APPLE-WEBAUTH-HSA-LOGIN=\"v=2:t=x\"; Path=/")
			w.Header().Add("Set-Cookie", "X-APPLE-WEBAUTH-REPAIR=\"v=1:t=r\"; Path=/")
			writeJSON(w, 200, m.accountJSON())
			return
		}
		m.webToken = "web-" + time.Now().Format("150405.000000000")
		// Folded into one line, as the iCloud.com.cn gateway sends them.
		w.Header().Add("Set-Cookie", "X_APPLE_WEB_KB-1=\"v=1:t=kb\"; Expires=Thu, 01 Jan 2099 00:00:00 GMT; Path=/, "+
			"X-APPLE-WEBAUTH-TOKEN=\"v=2:t="+m.webToken+"\"; Domain=.icloud.com.cn; Path=/; Secure; HttpOnly, "+
			"X-APPLE-WEBAUTH-USER=\"v=1:s=0:d=1\"; Expires=Fri, 02 Jan 2099 00:00:00 GMT; Path=/")
		writeJSON(w, 200, m.accountJSON())
	case p == "/setup/ws/1/validate":
		if !m.authed(r) {
			writeJSON(w, 421, map[string]any{})
			return
		}
		writeJSON(w, 200, m.accountJSON())

	// ---------- drivews / docws ----------
	case !strings.HasPrefix(p, "/appleauth/") && !strings.HasPrefix(p, "/setup/") && !strings.HasPrefix(p, "/content/") && !m.authed(r):
		writeJSON(w, 421, map[string]any{"error": "auth"})
	case strings.HasPrefix(p, "/content/"):
		b, ok := m.content[strings.TrimPrefix(p, "/content/")]
		if !ok {
			http.Error(w, "Bad Request\nFile not found", 400)
			return
		}
		_, _ = w.Write(b)
	case p == "/drive/retrieveItemDetailsInFolders":
		var req []map[string]any
		_ = json.Unmarshal(raw, &req)
		id := req[0]["drivewsid"].(string)
		folder := *m.items[id]
		folder.Items = nil
		for _, k := range m.children[id] {
			folder.Items = append(folder.Items, m.items[k])
		}
		writeJSON(w, 200, []any{folder})
	case p == "/drive/createFolders":
		f := body["folders"].([]any)[0].(map[string]any)
		it := &driveItem{Drivewsid: "FOLDER::com.apple.CloudDocs::" + f["name"].(string), Type: "FOLDER", Name: f["name"].(string), Etag: "n1", Status: "OK"}
		m.add(body["destinationDrivewsId"].(string), it)
		writeJSON(w, 200, map[string]any{"folders": []any{it}})
	case p == "/drive/renameItems", p == "/drive/moveItems", p == "/drive/moveItemsToTrash":
		in := body["items"].([]any)[0].(map[string]any)
		it := m.items[in["drivewsid"].(string)]
		if in["etag"] != it.Etag {
			m.renameConflicts++
			writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"drivewsid": it.Drivewsid, "status": etagConfl, "etag": it.Etag}}})
			return
		}
		switch p {
		case "/drive/renameItems":
			name := in["name"].(string)
			it.Name, it.Extension = name, ""
			if i := strings.LastIndex(name, "."); i > 0 {
				it.Name, it.Extension = name[:i], name[i+1:]
			}
		case "/drive/moveItems":
			m.detach(it.Drivewsid)
			m.add(body["destinationDrivewsId"].(string), it)
		case "/drive/moveItemsToTrash":
			m.detach(it.Drivewsid)
			delete(m.items, it.Drivewsid)
		}
		it.Etag += "x"
		out := *it
		out.Status = statusOK
		writeJSON(w, 200, map[string]any{"items": []any{out}})
	case strings.HasPrefix(p, "/docs/ws/") && strings.HasSuffix(p, "/download/by_id"):
		// Like iCloud, a URL is handed out even for an empty file, whose
		// content then answers 400 "File not found".
		doc := r.URL.Query().Get("document_id")
		writeJSON(w, 200, map[string]any{"data_token": map[string]any{"url": m.srv.URL + "/content/" + doc}})
	case strings.HasPrefix(p, "/docs/ws/") && strings.HasSuffix(p, "/upload/web"):
		writeJSON(w, 200, []any{map[string]any{"url": m.srv.URL + "/upload/slot1", "document_id": "DOC1"}})
	case p == "/upload/slot1":
		if r.Header.Get("Content-Type") != "text/plain" {
			writeJSON(w, 400, map[string]any{})
			return
		}
		m.uploads["DOC1"] = raw
		writeJSON(w, 200, map[string]any{"singleFile": map[string]any{"receipt": "rcpt", "fileChecksum": "sig", "size": len(raw)}})
	case strings.HasPrefix(p, "/docs/ws/") && strings.HasSuffix(p, "/update/documents"):
		data := body["data"].(map[string]any)
		if data["receipt"] != "rcpt" || body["document_id"] != "DOC1" {
			writeJSON(w, 400, map[string]any{})
			return
		}
		parentDoc := body["path"].(map[string]any)["starting_document_id"].(string)
		name := body["path"].(map[string]any)["path"].(string)
		parent := "FOLDER::com.apple.CloudDocs::" + parentDoc
		it := &driveItem{Drivewsid: "FILE::com.apple.CloudDocs::DOC1", Type: "FILE", Name: strings.TrimSuffix(name, ".txt"), Extension: "txt", Size: int64(len(m.uploads["DOC1"])), Etag: "u1"}
		m.add(parent, it)
		m.content["DOC1"] = m.uploads["DOC1"]
		writeJSON(w, 200, map[string]any{"results": []any{map[string]any{"status": map[string]any{"status_code": 0}, "document": map[string]any{"document_id": "DOC1", "etag": "u1", "name": name, "type": "FILE"}}}})
	default:
		m.t.Errorf("unexpected request %s %s", r.Method, p)
		w.WriteHeader(404)
	}
}

// checkM1 recomputes the client proof on the server side.
func (m *mockICloud) checkM1(m1 []byte) bool {
	// the client's A is sent in signin/init; recover it from the last init request
	if m.lastA == nil {
		return false
	}
	A := m.lastA
	h := func(parts ...[]byte) []byte {
		s := sha256.New()
		for _, p := range parts {
			s.Write(p)
		}
		return s.Sum(nil)
	}
	u := new(big.Int).SetBytes(h(tPad(A), tPad(m.B)))
	avu := new(big.Int).Mul(A, new(big.Int).Exp(m.v, u, tN))
	avu.Mod(avu, tN)
	K := h(tPad(new(big.Int).Exp(avu, m.b, tN)))
	hg, hn := h(tPad(big.NewInt(2))), h(tN.Bytes())
	for i := range hg {
		hg[i] ^= hn[i]
	}
	want := h(hg, h([]byte(m.appleID)), m.salt, tPad(A), tPad(m.B), K)
	return string(want) == string(m1)
}

// Independent copy of the RFC 5054 2048-bit group for the mock server.
var tN, _ = new(big.Int).SetString("AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B855F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773BCA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73", 16)

func tPad(n *big.Int) []byte {
	out := make([]byte, 256)
	b := n.Bytes()
	copy(out[256-len(b):], b)
	return out
}

func newDriver(a Addition) *ICloudDrive {
	return &ICloudDrive{Addition: a}
}

func TestMain(m *testing.M) {
	base.HttpClient = &http.Client{}
	saveStorage = func(driver.Driver) {}
	m.Run()
}

func TestLoginWith2FAAndOperations(t *testing.T) {
	mock := newMock(t)
	ctx := context.Background()
	add := Addition{AppleID: "User@Example.com", Password: "s3cret"}
	add.RootFolderID = rootDriveID

	m := storagelogin.NewManager()
	tgt := storagelogin.Target{Owner: "dev", Driver: "iCloudDrive"}
	form := func(a Addition) []byte { b, _ := json.Marshal(a); return b }

	// wrong password: the flow ends with Apple's error
	bad := add
	bad.Password = "nope"
	if _, _, err := m.Start(ctx, tgt, &ICloudDrive{}, loginMethodAppleID, form(bad)); err == nil || !strings.Contains(err.Error(), "incorrect") {
		t.Fatalf("wrong password: got %v", err)
	}

	// a code is pushed to the trusted devices
	id, step, err := m.Start(ctx, tgt, &ICloudDrive{}, loginMethodAppleID, form(add))
	if err != nil || step.State != driver.LoginStateInput || step.Inputs[0].Name != "code" || mock.pushes != 1 {
		t.Fatalf("expected code step: %+v %v (pushes %d)", step, err, mock.pushes)
	}
	// a wrong code keeps the step
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": "000000"}); err == nil || step.State != driver.LoginStateInput {
		t.Fatalf("wrong code: %+v %v", step, err)
	}
	// switch to SMS
	if step, err = m.Step(ctx, id, tgt, map[string]string{"action": "sms"}); err != nil || mock.smsSent != 1 || !strings.Contains(step.Message, "SMS") {
		t.Fatalf("sms: %+v %v (sent %d)", step, err, mock.smsSent)
	}
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": goodCode}); err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("sms code: %+v %v", step, err)
	}
	m.Cancel(id, tgt)

	// right pushed code: the result holds the credentials to save
	id, _, _ = m.Start(ctx, tgt, &ICloudDrive{}, loginMethodAppleID, form(add))
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": " 123 456 "}); err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("pushed code: %+v %v", step, err)
	}
	result, err := m.Claim(id, tgt)
	if err != nil {
		t.Fatal(err)
	}
	saved := map[string]any{}
	_ = json.Unmarshal(form(add), &saved)
	for k, v := range result {
		saved[k] = v
	}
	raw, _ := json.Marshal(saved)
	var signedIn Addition
	_ = json.Unmarshal(raw, &signedIn)
	if signedIn.TrustToken != trustToken || !strings.Contains(signedIn.Cookies, "X-APPLE-WEBAUTH-TOKEN=") || signedIn.Region != "" {
		t.Fatalf("credentials not in result: %+v", result)
	}
	d := newDriver(signedIn)
	if err := d.Init(ctx); err != nil {
		t.Fatalf("init after sign-in: %v", err)
	}

	// without a trust token and cookies, Init asks to sign in on the page
	if err := newDriver(add).Init(ctx); !errors.Is(err, errSignInAgain) {
		t.Fatalf("init without sign-in: %v", err)
	}

	// restart: saved cookies are reused without signing in
	signIns := mock.signIns
	d = newDriver(d.Addition)
	if err := d.Init(ctx); err != nil {
		t.Fatalf("re-init with cookies: %v", err)
	}
	if mock.signIns != signIns {
		t.Fatalf("expected no SRP sign-in, got %d more", mock.signIns-signIns)
	}

	root := &model.Object{ID: rootDriveID, IsFolder: true}
	objs, err := d.List(ctx, root, model.ListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]model.Obj{}
	for _, o := range objs {
		names[o.GetName()] = o
	}
	cafe, okCafe := names["café.txt"]
	if !okCafe || !names["Docs"].IsDir() || cafe.GetSize() != 4 {
		t.Fatalf("unexpected listing: %v", names)
	}
	// AList leaves paths empty for root-ID drivers; the driver fills them in
	// so an empty file can be linked through the local proxy.
	if cafe.GetPath() != "/café.txt" || names["empty"].GetPath() != "/empty" {
		t.Fatalf("paths not set: %q %q", cafe.GetPath(), names["empty"].GetPath())
	}

	link, err := d.Link(ctx, cafe, model.LinkArgs{})
	if err != nil || !strings.HasSuffix(link.URL, "/content/cafe") {
		t.Fatalf("link: %v %v", link, err)
	}
	link, err = d.Link(ctx, names["empty"], model.LinkArgs{})
	if err != nil || link.MFile == nil {
		t.Fatalf("empty file link: %v %v", link, err)
	}

	dir, err := d.MakeDir(ctx, root, "New")
	if err != nil || !dir.IsDir() || dir.GetName() != "New" || dir.GetPath() != "/New" {
		t.Fatalf("mkdir: %v %v", dir, err)
	}

	up, err := d.Put(ctx, dir, &stream.FileStream{
		Ctx:    ctx,
		Obj:    &model.Object{Name: "b.txt", Size: 5, Modified: time.Now()},
		Reader: strings.NewReader("hello"),
	}, func(float64) {})
	if err != nil || up.GetPath() != "/New/b.txt" {
		t.Fatalf("put: %v %v", up, err)
	}
	if string(mock.content["DOC1"]) != "hello" || len(mock.children["FOLDER::com.apple.CloudDocs::New"]) != 1 {
		t.Fatalf("upload not committed")
	}

	// rename with a stale etag exercises the ETAG_CONFLICT retry
	stale := up.(*Object)
	stale.Etag = "stale"
	renamed, err := d.Rename(ctx, stale, "c.txt")
	if err != nil || renamed.GetName() != "c.txt" || renamed.GetPath() != "/New/c.txt" || mock.renameConflicts != 1 {
		t.Fatalf("rename: %v %v conflicts=%d", renamed, err, mock.renameConflicts)
	}

	moved, err := d.Move(ctx, renamed, root)
	if err != nil || mock.items[moved.GetID()].ParentID != rootDriveID || moved.GetPath() != "/c.txt" {
		t.Fatalf("move: %v %v", moved, err)
	}
	if err := d.Remove(ctx, moved); err != nil || mock.items[moved.GetID()] != nil {
		t.Fatalf("remove: %v", err)
	}

	// session expires: the driver re-signs in with the trust token, no 2FA needed
	mock.webToken = "expired"
	pushes := mock.pushes
	if _, err := d.List(ctx, root, model.ListArgs{}); err != nil {
		t.Fatalf("list after expiry: %v", err)
	}
	if mock.pushes != pushes || !strings.Contains(d.Cookies, mock.webToken) {
		t.Fatalf("reauth did not refresh cookies silently")
	}
}

func TestDriverRegistered(t *testing.T) {
	info, ok := op.GetDriverInfoMap()["iCloudDrive"]
	if !ok {
		t.Fatal("iCloudDrive driver not registered")
	}
	fields := map[string]driver.Item{}
	for _, it := range info.Additional {
		fields[it.Name] = it
	}
	for _, name := range []string{"root_folder_id", "apple_id", "password", "region", "trust_token", "cookies"} {
		if _, ok := fields[name]; !ok {
			t.Errorf("form field %q missing", name)
		}
	}
	if len(info.Login) != 1 || info.Login[0].Name != loginMethodAppleID {
		t.Errorf("login methods not registered: %+v", info.Login)
	}
	if fields["root_folder_id"].Default != rootDriveID || fields["region"].Type != "select" {
		t.Errorf("unexpected field defaults: %+v", fields)
	}
}

func TestAccountNeedsWebAction(t *testing.T) {
	mock := newMock(t)
	mock.needsRepair = true
	add := Addition{AppleID: "user@example.com", Password: "s3cret", TrustToken: trustToken}
	add.RootFolderID = rootDriveID
	err := newDriver(add).Init(context.Background())
	if err == nil || !strings.Contains(err.Error(), "accept") || strings.Contains(err.Error(), "requestPCS") {
		t.Fatalf("expected a pending-terms error, got %v", err)
	}
	if mock.pushes != 0 {
		t.Fatalf("no 2FA push expected with a valid trust token, got %d", mock.pushes)
	}

	// once the terms are accepted, saving again works without 2FA
	mock.needsRepair = false
	d := newDriver(add)
	if err := d.Init(context.Background()); err != nil || mock.pushes != 0 {
		t.Fatalf("after accepting terms: %v (pushes %d)", err, mock.pushes)
	}
}
