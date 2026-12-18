package _189_tv_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/alist-org/alist/v3/drivers/189_tv"
	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/storagelogin"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/utils"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// These scenarios cover the external protocol failures that can break a mount:
// a QR sign-in poll that waits on the provider, a rejected QR code that is not
// replaced, polling that outlives a canceled sign-in; requiring a family for a
// personal account; wrong app/session signatures; truncated pagination; numeric
// IDs or TV dates losing information; swallowed HTTP-200 errors; simultaneous
// session renewal; cancellation; failed batch tasks; and upload/commit mismatch.
const loginURL = "https://cloud.189.cn/t/fixture"

// qrPollIntervalForTests is the QR poll interval export_test.go sets.
const qrPollIntervalForTests = 20 * time.Millisecond

type cloudTV struct {
	t               *testing.T
	mu              sync.Mutex
	authorized      bool
	qrRequests      int
	qrPollFailure   bool // reject the next QR poll
	qrRejectAll     bool // reject every QR poll
	qrPolls         int
	merges          int
	exchangedToken  string
	familyRequests  int
	rejectedSession string
	listError       string
	batchStatus     int
	batchFailed     int
	listStarted     chan struct{}
	uploaded        []byte
	uploadChunks    [][]byte
	partialUpload   bool
	rapidExists     bool
	uploadMD5       string
	uploadName      string
	uploadSize      string
	committed       bool
}

func (s *cloudTV) json(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		s.t.Errorf("encode provider response: %v", err)
	}
}

func (s *cloudTV) checkSignature(r *http.Request, app bool) {
	s.t.Helper()
	if got := r.URL.Query().Get("clientType"); got != "FAMILY_TV" {
		s.t.Errorf("clientType=%q", got)
	}
	var key, input, signature string
	if app {
		key = "fe5734c74c2f96a38157f420b32dc995"
		input = fmt.Sprintf("AppKey=600100885&Operate=%s&RequestURI=%s&Timestamp=%s", r.Method, r.URL.Path, r.Header.Get("Timestamp"))
		signature = r.Header.Get("AppSignature")
		if r.Header.Get("AppKey") != "600100885" || r.Header.Get("Timestamp") == "" {
			s.t.Error("app authentication headers missing")
		}
	} else {
		key = "personal-secret"
		if strings.HasPrefix(r.Header.Get("SessionKey"), "family-") {
			key = "family-secret"
		}
		input = fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", r.Header.Get("SessionKey"), r.Method, r.URL.Path, r.Header.Get("Date"))
		signature = r.Header.Get("Signature")
		if r.Header.Get("SessionKey") == "" || r.Header.Get("Date") == "" {
			s.t.Error("session authentication headers missing")
		}
	}
	mac := hmac.New(sha1.New, []byte(key))
	_, _ = mac.Write([]byte(input))
	if !strings.EqualFold(signature, hex.EncodeToString(mac.Sum(nil))) {
		s.t.Errorf("invalid signature for %s", r.URL.Path)
	}
}

func (s *cloudTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/download" {
		if r.URL.Query().Get("b") != "2" {
			s.t.Error("download URL entities were not decoded")
		}
		w.Header().Set("Location", "https://cdn.example.test/final.mp4")
		w.WriteHeader(http.StatusFound)
		return
	}
	app := strings.HasPrefix(r.URL.Path, "/family/manage/") && !strings.HasSuffix(r.URL.Path, "getFamilyList.action")
	s.checkSignature(r, app)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/family/manage/getQrCodeUUID.action":
		s.qrRequests++
		s.json(w, map[string]any{"uuid": s.loginURL()})
	case "/family/manage/qrcodeLoginResult.action":
		if r.URL.Query().Get("uuid") != s.loginURL() {
			s.t.Error("QR poll did not use the current UUID")
		}
		s.qrPolls++
		if s.qrPollFailure || s.qrRejectAll {
			s.qrPollFailure = false
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"res_code":"QrCodeRollLoginFail","res_message":"qrCodeRollLogin() - QrCodeRollLoginFail"}`)
			return
		}
		token := ""
		if s.authorized {
			token = "tv-token"
		}
		s.json(w, map[string]any{"accessToken": token})
	case "/family/manage/loginFamilyMerge.action":
		s.exchangedToken = r.URL.Query().Get("e189AccessToken")
		if s.exchangedToken != "tv-token" && s.exchangedToken != "tv-token-2" {
			s.t.Error("session exchange did not use access token")
		}
		s.merges++
		s.json(w, map[string]any{
			"sessionKey": fmt.Sprintf("session-%d", s.merges), "sessionSecret": "personal-secret",
			"familySessionKey": fmt.Sprintf("family-%d", s.merges), "familySessionSecret": "family-secret",
			"loginName": "fixture-user",
		})
	case "/family/manage/getFamilyList.action":
		s.familyRequests++
		if !strings.HasPrefix(r.Header.Get("SessionKey"), "family-") {
			s.t.Error("family discovery used personal session")
		}
		s.json(w, map[string]any{"familyInfoResp": []any{map[string]any{"familyId": 42, "remarkName": "fixture-user"}}})
	case "/listFiles.action", "/family/file/listFiles.action":
		if s.listStarted != nil {
			select {
			case s.listStarted <- struct{}{}:
			default:
			}
			s.mu.Unlock()
			<-r.Context().Done()
			s.mu.Lock()
			return
		}
		if r.Header.Get("SessionKey") == s.rejectedSession {
			s.json(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "expired"})
			return
		}
		if s.listError != "" {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(s.listError, "<") {
				w.Header().Set("Content-Type", "application/xml")
			}
			_, _ = io.WriteString(w, s.listError)
			return
		}
		family := strings.HasPrefix(r.URL.Path, "/family/")
		if family && (r.URL.Query().Get("familyId") != "42" || !strings.HasPrefix(r.Header.Get("SessionKey"), "family-")) {
			s.t.Error("family listing lacks family ID/session")
		}
		if !family && strings.HasPrefix(r.Header.Get("SessionKey"), "family-") {
			s.t.Error("personal listing used family session")
		}
		var files []any
		var folders []any
		if r.URL.Query().Get("pageNum") == "1" {
			folders = []any{map[string]any{"id": 99, "name": "Photos", "lastOpTime": "2026-08-11 22:37:18", "createDate": "2026-08-11 22:37:18"}}
			for i := 0; i < 129; i++ {
				files = append(files, map[string]any{"id": fmt.Sprint(1000 + i), "name": fmt.Sprintf("video-%03d.mp4", i), "size": 12, "md5": "d41d8cd98f00b204e9800998ecf8427e", "lastOpTime": "Aug 11, 2026, 10:37:18\u202fPM +08", "createDate": "Aug 11, 2026, 10:37:18 PM +08"})
			}
		} else if r.URL.Query().Get("pageNum") == "2" {
			files = []any{map[string]any{"id": int64(900719925474099312), "name": "last.mp4", "size": 25, "lastOpTime": "2026-08-11 22:37:18", "createDate": "2026-08-11 22:37:18"}}
		} else {
			s.t.Errorf("unexpected page %q", r.URL.Query().Get("pageNum"))
		}
		s.json(w, map[string]any{"fileListAO": map[string]any{"count": len(files) + len(folders), "fileList": files, "folderList": folders}})
	case "/getFileDownloadUrl.action", "/family/file/getFileDownloadUrl.action":
		if r.URL.Query().Get("fileId") != "1000" {
			s.t.Errorf("download fileId=%q", r.URL.Query().Get("fileId"))
		}
		s.json(w, map[string]any{"fileDownloadUrl": "http://download.189.cn/download?a=1&amp;b=2"})
	case "/createFolder.action", "/family/file/createFolder.action":
		s.json(w, map[string]any{"id": "new-folder", "name": "Created", "lastOpTime": "2026-08-11 22:37:18", "createDate": "2026-08-11 22:37:18"})
	case "/renameFile.action", "/family/file/renameFile.action":
		s.json(w, map[string]any{"id": "1000", "name": "renamed.mp4", "size": 12, "lastOpTime": "2026-08-11 22:37:18", "createDate": "2026-08-11 22:37:18"})
	case "/batch/createBatchTask.action":
		_ = r.ParseForm()
		if r.FormValue("taskInfos") == "" || r.FormValue("type") == "" {
			s.t.Error("batch operation missing file/type")
		}
		s.json(w, map[string]any{"taskId": "batch-1"})
	case "/batch/checkBatchTask.action":
		s.json(w, map[string]any{"taskStatus": s.batchStatus, "failedCount": s.batchFailed})
	case "/createUploadFile.action", "/family/file/createFamilyFile.action":
		_ = r.ParseForm()
		s.uploadMD5, s.uploadName, s.uploadSize = r.FormValue("md5"), r.FormValue("fileName"), r.FormValue("size")
		if strings.HasPrefix(r.URL.Path, "/family/") {
			s.uploadMD5, s.uploadSize = r.FormValue("fileMd5"), r.FormValue("fileSize")
		}
		exists := 0
		if s.rapidExists {
			exists = 1
		}
		s.json(w, map[string]any{"uploadFileId": 123, "fileUploadUrl": "https://upload.189.cn/upload", "fileCommitUrl": "https://upload.189.cn/commit", "fileDataExists": exists})
	case "/upload":
		chunk, err := io.ReadAll(r.Body)
		if err != nil {
			s.t.Errorf("read upload: %v", err)
		}
		s.uploadChunks = append(s.uploadChunks, chunk)
		if s.partialUpload && len(s.uploadChunks) == 1 {
			s.uploaded = append(s.uploaded, chunk[:3]...)
			s.json(w, map[string]any{"code": "InputStreamReadError", "message": "resume from saved offset"})
			return
		}
		s.uploaded = append(s.uploaded, chunk...)
		s.json(w, map[string]any{})
	case "/getUploadFileStatus.action", "/family/file/getFamilyFileStatus.action":
		s.json(w, map[string]any{"uploadFileId": 123, "dataSize": len(s.uploaded), "fileCommitUrl": "https://upload.189.cn/commit"})
	case "/commit":
		s.committed = true
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, "<file><id>uploaded</id><name>%s</name><size>%s</size><md5>%s</md5><createDate>2026-08-11 22:37:18</createDate></file>", s.uploadName, s.uploadSize, s.uploadMD5)
	case "/getUserInfo.action", "/keepUserSession.action":
		s.json(w, map[string]any{})
	default:
		s.t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *cloudTV) loginURL() string {
	if s.qrRequests > 1 {
		return fmt.Sprintf("%s?challenge=%d", loginURL, s.qrRequests)
	}
	return loginURL
}

type localTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (tr localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	copy := r.Clone(r.Context())
	copy.URL.Scheme, copy.URL.Host = tr.target.Scheme, tr.target.Host
	copy.Host = r.URL.Host
	return tr.base.RoundTrip(copy)
}

func setup(t *testing.T) *cloudTV {
	t.Helper()
	previousConf := conf.Conf
	conf.Conf = conf.DefaultConfig()
	gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "state.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(gdb)
	t.Cleanup(func() {
		db.Close()
		conf.Conf = previousConf
	})
	s := &cloudTV{t: t, batchStatus: 4}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	oldResty, oldHTTP, oldNoRedirect := base.RestyClient, base.HttpClient, base.NoRedirectClient
	base.InitClient()
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	tr := localTransport{target: endpoint, base: transport}
	base.RestyClient.SetTransport(tr).SetRetryCount(0)
	base.NoRedirectClient.SetTransport(tr).SetRetryCount(0)
	base.HttpClient.Transport = tr
	t.Cleanup(func() {
		base.RestyClient, base.HttpClient, base.NoRedirectClient = oldResty, oldHTTP, oldNoRedirect
	})
	return s
}

func create(t *testing.T, addition string) (uint, driver.Driver, error) {
	t.Helper()
	mount := "/" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "189CloudTV", MountPath: mount, Addition: addition})
	if id != 0 {
		t.Cleanup(func() {
			if err := op.DeleteStorageById(context.Background(), id); err != nil {
				t.Errorf("delete storage: %v", err)
			}
		})
	}
	d, getErr := op.GetStorageByMountPath(mount)
	if getErr != nil {
		t.Fatal(getErr)
	}
	return id, d, err
}

func savedAddition(t *testing.T, id uint) map[string]any {
	t.Helper()
	storage, err := db.GetStorageById(id)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(storage.Addition), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

// startLogin begins the QR sign-in the way the storage page does.
func startLogin(t *testing.T) (*storagelogin.Manager, string, storagelogin.Target, driver.LoginStep) {
	t.Helper()
	newDriver, err := op.GetDriver("189CloudTV")
	if err != nil {
		t.Fatal(err)
	}
	l, ok := newDriver().(driver.Login)
	if !ok || len(l.LoginMethods()) != 1 || l.LoginMethods()[0].Name != "qr" || len(l.LoginMethods()[0].Fields) != 0 {
		t.Fatal("189 TV does not offer the QR sign-in")
	}
	m := storagelogin.NewManager()
	target := storagelogin.Target{Owner: "admin", Driver: "189CloudTV"}
	id, step, err := m.Start(context.Background(), target, l, "qr", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Cancel(id, target) })
	return m, id, target, step
}

// waitStep polls the sign-in until done reports true.
func waitStep(t *testing.T, m *storagelogin.Manager, id string, target storagelogin.Target, done func(driver.LoginStep, error) bool) (driver.LoginStep, error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		started := time.Now()
		step, err := m.Step(context.Background(), id, target, nil)
		if time.Since(started) > time.Second {
			t.Fatal("a poll waited for the provider")
		}
		if done(step, err) {
			return step, err
		}
		if time.Now().After(deadline) {
			t.Fatalf("sign-in stuck at %+v (%v)", step, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *cloudTV) counts() (qr, polls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qrRequests, s.qrPolls
}

func TestQRLoginOnStoragePage(t *testing.T) {
	s := setup(t)
	id, d, err := create(t, `{}`)
	if err == nil || !strings.Contains(err.Error(), "sign in with the QR code on the storage page") {
		t.Fatalf("unauthenticated mount: %v", err)
	}
	if status := d.GetStorage().Status; strings.Contains(status, "data:image") || strings.Contains(status, "<") || strings.Contains(status, loginURL) {
		t.Fatalf("storage status shows a sign-in: %q", status)
	}
	if qr, _ := s.counts(); qr != 0 {
		t.Fatal("Init started a QR sign-in")
	}

	m, loginID, target, step := startLogin(t)
	if step.State != driver.LoginStatePending || step.Prompt != "scan_qr" || step.Params["app"] != "Tianyi Cloud" ||
		step.URL != loginURL || step.QRCode != loginURL || !bytes.HasPrefix(step.QRImage, []byte("\x89PNG")) {
		t.Fatalf("unexpected first step %+v", step)
	}
	// unconfirmed polls keep the QR code
	step, err = waitStep(t, m, loginID, target, func(driver.LoginStep, error) bool { _, polls := s.counts(); return polls >= 2 })
	if err != nil || step.State != driver.LoginStatePending || step.Prompt != "scan_qr" {
		t.Fatalf("unconfirmed sign-in: %+v %v", step, err)
	}
	s.mu.Lock()
	s.authorized = true
	s.mu.Unlock()
	step, err = waitStep(t, m, loginID, target, func(step driver.LoginStep, err error) bool { return err != nil || step.State == driver.LoginStateDone })
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("confirmed sign-in: %+v %v", step, err)
	}
	result, err := m.Claim(loginID, target)
	if err != nil || len(result) != 1 || result["access_token"] != "tv-token" {
		t.Fatalf("sign-in result %v %v", result, err)
	}

	// saving the storage merges the result into the Addition
	storage, err := db.GetStorageById(id)
	if err != nil {
		t.Fatal(err)
	}
	fields := savedAddition(t, id)
	for k, v := range result {
		fields[k] = v
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	storage.Addition = string(raw)
	if err := op.UpdateStorage(context.Background(), *storage); err != nil {
		t.Fatal(err)
	}
	m.Finish(loginID, true)
	saved := savedAddition(t, id)
	if saved["access_token"] != "tv-token" {
		t.Fatal("authorized access token was not persisted")
	}
	if _, ok := saved["login_uuid"]; ok {
		t.Fatal("the old QR sign-in state is still saved")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qrRequests != 1 || s.merges != 1 || s.familyRequests != 0 {
		t.Fatalf("login lifecycle: qr=%d exchange=%d family=%d", s.qrRequests, s.merges, s.familyRequests)
	}
}

func TestRejectedQRChallengeIsReplaced(t *testing.T) {
	s := setup(t)
	s.mu.Lock()
	s.qrPollFailure = true
	s.mu.Unlock()
	m, loginID, target, _ := startLogin(t)
	step, err := waitStep(t, m, loginID, target, func(step driver.LoginStep, err error) bool {
		return err != nil || step.URL != loginURL
	})
	if err != nil || step.State != driver.LoginStatePending || step.URL != loginURL+"?challenge=2" || step.QRCode != step.URL {
		t.Fatalf("rejected QR challenge was not replaced: %+v %v", step, err)
	}
	s.mu.Lock()
	s.authorized = true
	s.mu.Unlock()
	step, err = waitStep(t, m, loginID, target, func(step driver.LoginStep, err error) bool { return err != nil || step.State == driver.LoginStateDone })
	if err != nil || step.State != driver.LoginStateDone {
		t.Fatalf("replacement QR challenge could not complete login: %+v %v", step, err)
	}
	if result, _ := m.Claim(loginID, target); result["access_token"] != "tv-token" {
		t.Fatal("replacement QR login did not return the token")
	}

	// a provider that keeps rejecting QR codes ends the sign-in
	s.mu.Lock()
	s.qrRejectAll, s.authorized, s.qrRequests = true, false, 0
	s.mu.Unlock()
	m, loginID, target, _ = startLogin(t)
	step, err = waitStep(t, m, loginID, target, func(_ driver.LoginStep, err error) bool { return err != nil })
	if step.State != "" || !strings.Contains(err.Error(), "QR code expired") {
		t.Fatalf("endless QR rejections: %+v %v", step, err)
	}
	if qr, _ := s.counts(); qr != 10 {
		t.Fatalf("requested %d QR codes", qr)
	}
}

func TestQRLoginCancelStopsPolling(t *testing.T) {
	s := setup(t)
	m, loginID, target, _ := startLogin(t)
	waitStep(t, m, loginID, target, func(driver.LoginStep, error) bool { _, polls := s.counts(); return polls >= 1 })
	m.Cancel(loginID, target)
	_, polls := s.counts()
	time.Sleep(10 * qrPollIntervalForTests)
	if _, after := s.counts(); after != polls {
		t.Fatalf("polling continued after cancel: %d -> %d", polls, after)
	}
	if _, err := m.Step(context.Background(), loginID, target, nil); !errors.Is(err, storagelogin.ErrNoSession) {
		t.Fatalf("canceled sign-in still answers: %v", err)
	}
}

func TestUpdatingAccessTokenExchangesNewSession(t *testing.T) {
	s := setup(t)
	id, _, err := create(t, `{"access_token":"tv-token"}`)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := db.GetStorageById(id)
	if err != nil {
		t.Fatal(err)
	}
	storage.Addition = `{"access_token":"tv-token-2"}`
	if err := op.UpdateStorage(context.Background(), *storage); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.merges != 2 || s.exchangedToken != "tv-token-2" {
		t.Fatalf("updated token did not replace the old session: exchanges=%d token=%q", s.merges, s.exchangedToken)
	}
}

func TestBrowseAndWritePersonalAndFamily(t *testing.T) {
	for _, cloud := range []string{"personal", "family"} {
		t.Run(cloud, func(t *testing.T) {
			s := setup(t)
			id, d, err := create(t, fmt.Sprintf(`{"access_token":"tv-token","type":%q,"order_by":"filename","order_direction":"asc"}`, cloud))
			if err != nil {
				t.Fatal(err)
			}
			rootID := "-11"
			if cloud == "family" {
				rootID = ""
				if savedAddition(t, id)["family_id"] != "42" || !d.Config().NoOverwriteUpload {
					t.Fatal("family identity/overwrite policy not configured")
				}
			}
			root := &model.Object{ID: rootID, Name: "root", IsFolder: true}
			objects, err := d.List(context.Background(), root, model.ListArgs{})
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 131 || objects[0].GetName() != "Photos" || !objects[0].IsDir() || objects[130].GetID() != "900719925474099312" {
				t.Fatalf("pagination/ID conversion failed: %d objects", len(objects))
			}
			file := objects[1]
			if file.GetName() != "video-000.mp4" || file.GetSize() != 12 || file.ModTime().Format(time.RFC3339) != "2026-08-11T22:37:18+08:00" {
				t.Fatal("TV file metadata was not preserved")
			}
			link, err := d.Link(context.Background(), file, model.LinkArgs{})
			if err != nil {
				t.Fatal(err)
			}
			if link.URL != "https://cdn.example.test/final.mp4" {
				t.Fatalf("resolved download URL: %q", link.URL)
			}
			folder, err := d.(driver.MkdirResult).MakeDir(context.Background(), root, "Created")
			if err != nil || folder.GetID() != "new-folder" || folder.GetName() != "Created" {
				t.Fatalf("mkdir: object=%v error=%v", folder, err)
			}
			renamed, err := d.(driver.RenameResult).Rename(context.Background(), file, "renamed.mp4")
			if err != nil || renamed.GetName() != "renamed.mp4" {
				t.Fatalf("rename: object=%v error=%v", renamed, err)
			}
			if _, err := d.(driver.MoveResult).Move(context.Background(), file, folder); err != nil {
				t.Fatal(err)
			}
			if err := d.(driver.Copy).Copy(context.Background(), file, folder); err != nil {
				t.Fatal(err)
			}
			if err := d.(driver.Remove).Remove(context.Background(), file); err != nil {
				t.Fatal(err)
			}
			payload := "hello TV"
			input := &stream.FileStream{Ctx: context.Background(), Obj: &model.Object{Name: "upload.txt", Size: int64(len(payload))}, Reader: model.NewNopMFile(strings.NewReader(payload))}
			defer input.Close()
			uploaded, err := d.(driver.PutResult).Put(context.Background(), root, input, func(float64) {})
			if err != nil || uploaded.GetName() != "upload.txt" || uploaded.GetID() != "uploaded" {
				t.Fatalf("upload: object=%v error=%v", uploaded, err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			digest := md5.Sum([]byte(payload))
			if string(s.uploaded) != payload || s.uploadMD5 != hex.EncodeToString(digest[:]) || !s.committed {
				t.Fatal("uploaded bytes, checksum, and commit disagree")
			}
			manifest := map[string]any{"cloud": cloud, "object_count": len(objects), "first_folder": objects[0].GetName(), "last_file_id": objects[130].GetID(), "download": link.URL, "uploaded": uploaded.GetName()}
			body, err := json.MarshalIndent(manifest, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			artifact := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(artifact, body, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Logf("scenario manifest: %s\n%s", artifact, body)
		})
	}
}

func TestHTTP200BusinessErrorsAreReturned(t *testing.T) {
	for name, body := range map[string]string{
		"numeric": `{"res_code":17,"res_message":"denied"}`,
		"string":  `{"res_code":"17","res_message":"denied"}`,
		"xml":     `<error><code>PermissionDenied</code><message>denied</message></error>`,
		"code":    `{"code":"PermissionDenied","message":"denied"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			_, d, err := create(t, `{"access_token":"tv-token"}`)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.listError = body
			s.mu.Unlock()
			if _, err := d.List(context.Background(), &model.Object{ID: "-11"}, model.ListArgs{}); err == nil {
				t.Fatal("provider failure was returned as a successful empty directory")
			}
		})
	}
}

func TestConcurrentRequestsShareOneSessionRenewal(t *testing.T) {
	s := setup(t)
	_, d, err := create(t, `{"access_token":"tv-token"}`)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.rejectedSession = "session-1"
	s.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.List(context.Background(), &model.Object{ID: "-11"}, model.ListArgs{}); err != nil {
				t.Errorf("list after renewal: %v", err)
			}
		}()
	}
	wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.merges != 2 {
		t.Fatalf("session exchanged %d times, want initial exchange and one renewal", s.merges)
	}
}

func TestListCancellationReachesProvider(t *testing.T) {
	s := setup(t)
	_, d, err := create(t, `{"access_token":"tv-token"}`)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.listStarted = make(chan struct{}, 1)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := d.List(ctx, &model.Object{ID: "-11"}, model.ListArgs{})
		result <- err
	}()
	select {
	case <-s.listStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not receive list request")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("list ignored cancellation")
	}
}

func TestBatchFailureAndCancellation(t *testing.T) {
	for _, mode := range []string{"failed", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			s := setup(t)
			_, d, err := create(t, `{"access_token":"tv-token"}`)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			if mode == "failed" {
				s.batchFailed = 1
			} else {
				s.batchStatus = 3
			}
			s.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err = d.(driver.Copy).Copy(ctx, &model.Object{ID: "1000", Name: "a.txt"}, &model.Object{ID: "99", Name: "folder", IsFolder: true})
			if err == nil {
				t.Fatal("unsuccessful batch operation reported success")
			}
			if mode == "canceled" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("batch cancellation: %v", err)
			}
		})
	}
}

type readProbe struct{ calls int }

func (r *readProbe) Read([]byte) (int, error) {
	r.calls++
	return 0, io.ErrUnexpectedEOF
}

func TestRapidUploadUsesKnownContentWithoutReadingSource(t *testing.T) {
	s := setup(t)
	s.rapidExists = true
	_, d, err := create(t, `{"access_token":"tv-token","rapid_upload":true}`)
	if err != nil {
		t.Fatal(err)
	}
	source := &readProbe{}
	digest := md5.Sum([]byte("hello TV"))
	input := &stream.FileStream{
		Ctx: context.Background(), Reader: source,
		Obj: &model.Object{Name: "rapid.txt", Size: 8, HashInfo: utils.NewHashInfo(utils.MD5, hex.EncodeToString(digest[:]))},
	}
	defer input.Close()
	obj, err := d.(driver.PutResult).Put(context.Background(), &model.Object{ID: "-11"}, input, func(float64) {})
	if err != nil || obj.GetName() != "rapid.txt" {
		t.Fatalf("rapid upload: object=%v error=%v", obj, err)
	}
	if source.calls != 0 {
		t.Fatal("rapid upload read the source even though the provider already had its data")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.uploadChunks) != 0 || !s.committed {
		t.Fatal("rapid upload did not directly commit existing content")
	}
}

func TestUploadResumesAtProviderOffset(t *testing.T) {
	s := setup(t)
	s.partialUpload = true
	_, d, err := create(t, `{"access_token":"tv-token"}`)
	if err != nil {
		t.Fatal(err)
	}
	const payload = "hello TV"
	input := &stream.FileStream{
		Ctx: context.Background(), Reader: model.NewNopMFile(strings.NewReader(payload)),
		Obj: &model.Object{Name: "resumed.txt", Size: int64(len(payload))},
	}
	defer input.Close()
	obj, err := d.(driver.PutResult).Put(context.Background(), &model.Object{ID: "-11"}, input, func(float64) {})
	if err != nil || obj.GetName() != "resumed.txt" {
		t.Fatalf("resumed upload: object=%v error=%v", obj, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.uploadChunks) != 2 || string(s.uploadChunks[1]) != payload[3:] || string(s.uploaded) != payload || !s.committed {
		t.Fatal("resume did not send exactly the bytes after the provider's saved offset")
	}
}
