package micloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
)

const driveAPI = "/drive/v2/user/"

type Addition struct {
	driver.RootID
	Credentials
	UploadConcurrency int `json:"upload_concurrency" type:"number" default:"4" help:"Concurrent 4 MiB uploads (1–16). Xiaomi Cloud does not accept empty files."`
}

type MiCloud struct {
	refreshGuard
	model.Storage
	Addition

	mu     sync.RWMutex
	saveMu sync.Mutex
	active *driveSession
}

// Each operation captures one session. AList reuses the driver on edits, so a
// refreshed token may be used only if this very session is still mounted.
type driveSession struct {
	owner       *MiCloud
	client      *http.Client
	concurrency int
	lifetime    context.Context
	stop        context.CancelFunc
	done        chan struct{}
	renewMu     sync.Mutex
}

func (d *MiCloud) session() *driveSession {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.active
}

func (s *driveSession) credentials() (Credentials, error) {
	d := s.owner
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.active != s {
		return Credentials{}, context.Canceled
	}
	return d.Credentials, nil
}

// Bind outbound I/O to both the caller and the lifetime of this mount.
func (s *driveSession) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	detach := context.AfterFunc(s.lifetime, cancel)
	return ctx, func() {
		detach()
		cancel()
	}
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &MiCloud{} })
}

func (d *MiCloud) Config() driver.Config {
	return driver.Config{Name: "MiCloud", DefaultRoot: "0", LocalSort: true, NoOverwriteUpload: true, CheckStatus: true}
}

// The storage lifecycle logs drivers with %+v in debug mode.
func (d *MiCloud) String() string { return "MiCloud(" + d.MountPath + ")" }

func (d *MiCloud) GetAddition() driver.Additional {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.active == nil {
		// AList deserializes settings into the driver before Init.
		return &d.Addition
	}
	snapshot := d.Addition
	return &snapshot
}

func (d *MiCloud) Init(ctx context.Context) error {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	if d.session() != nil {
		return errors.New("MiCloud is already mounted")
	}
	a := d.Addition
	a.UserID = strings.TrimSpace(a.UserID)
	a.PassToken = strings.TrimSpace(a.PassToken)
	if a.UserID == "" || a.PassToken == "" {
		return errors.New("MiCloud: scan the QR code, sign in with SMS, or enter user_id and pass_token")
	}
	if a.RootFolderID == "" {
		a.RootFolderID = "0"
	}
	if a.UploadConcurrency <= 0 {
		a.UploadConcurrency = 4
	}
	a.UploadConcurrency = min(16, a.UploadConcurrency)
	s := &driveSession{owner: d, client: newClient(), concurrency: a.UploadConcurrency}
	// QR/SMS have already issued an STS session. Keep it when the drive
	// accepts it instead of immediately performing a second account login.
	c, err := s.openDrive(ctx, a.Credentials)
	if err != nil {
		return err
	}
	a.Credentials = c
	s.lifetime, s.stop = context.WithCancel(context.Background())
	s.done = make(chan struct{})
	d.mu.Lock()
	d.Addition, d.active = a, s
	d.mu.Unlock()
	// AList saves the returned Addition after Init.
	go s.keepAlive()
	return nil
}

func (s *driveSession) keepAlive() {
	defer close(s.done)
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-s.lifetime.Done():
			return
		case <-tick.C:
			_ = s.request(s.lifetime, "/status/lite/setting?type=AutoRenewal&inactiveTime=10", nil, nil)
		}
	}
}

func (d *MiCloud) Drop(context.Context) error {
	d.saveMu.Lock()
	d.mu.Lock()
	s := d.active
	d.active = nil
	d.Addition = Addition{}
	d.mu.Unlock()
	d.saveMu.Unlock()
	if s != nil {
		s.stop()
		<-s.done
	}
	return nil
}

func (s *driveSession) openDrive(ctx context.Context, c Credentials) (Credentials, error) {
	var reason error
	if c.ServiceToken != "" {
		validated, err := s.probe(ctx, c)
		if !errors.Is(err, errInvalidSession) {
			return validated, err
		}
		reason = err
	}
	c, err := s.authenticate(ctx, c, reason)
	if err != nil {
		return Credentials{}, err
	}
	validated, err := s.probe(ctx, c)
	if errors.Is(err, errInvalidSession) {
		return Credentials{}, errDriveDenied
	}
	return validated, err
}

func (s *driveSession) probe(ctx context.Context, c Credentials) (Credentials, error) {
	var sample struct {
		Records []struct{}
		HasMore *bool
	}
	next, err := s.do(ctx, c, probePath, nil, &sample)
	if err == nil && sample.Records == nil && sample.HasMore == nil {
		return Credentials{}, errInvalidResponse
	}
	return next, err
}

func (s *driveSession) authenticate(ctx context.Context, c Credentials, reason error) (Credentials, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	a := accountFlow{client: s.client, credentials: c}
	auth, err := a.start(ctx, reason)
	if err != nil {
		return Credentials{}, err
	}
	if *auth.Code == 70016 {
		return Credentials{}, errLoginRejected
	}
	return a.complete(ctx, auth)
}

// In-flight calls may all receive 401 for the same expired token. Refresh once,
// never replace newer credentials with the response of an older request.
func (s *driveSession) renew(ctx context.Context, old, fresh Credentials, reason error) error {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	c, err := s.credentials()
	if err != nil {
		return err
	}
	if c != old {
		return nil
	}
	release, err := s.owner.beginRefresh(ctx)
	if err != nil {
		return err
	}
	defer release()
	if reason != nil {
		c, err = s.authenticate(ctx, c, reason)
		if err != nil {
			return err
		}
	} else {
		c = fresh
	}
	d := s.owner
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	d.mu.Lock()
	if d.active != s {
		d.mu.Unlock()
		return context.Canceled
	}
	d.Credentials = c
	d.mu.Unlock()
	if d.ID != 0 {
		op.MustSaveDriverStorage(d)
	}
	return nil
}

var errConflict = errors.New("MiCloud: an item with this name already exists")

func apiError(code int) error {
	switch code {
	case 401:
		return errInvalidSession
	case 10002:
		return errors.New("MiCloud: invalid file name")
	case 10008, 10016:
		return errors.New("MiCloud: invalid request parameters")
	case 11002:
		return errs.ObjectNotFound
	case 11003:
		return errors.New("MiCloud: cannot copy into the same folder")
	case 11005:
		return errConflict
	case 11010:
		return errors.New("MiCloud: cannot move or copy a folder into itself or a descendant")
	case 50005:
		return errors.New("MiCloud: storage commit failed")
	default:
		return fmt.Errorf("MiCloud error %d", code)
	}
}

func (s *driveSession) request(ctx context.Context, path string, form url.Values, out any) error {
	if s == nil {
		return errInvalidSession
	}
	ctx, cancel := s.bind(ctx)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		c, err := s.credentials()
		if err != nil {
			return err
		}
		next, err := s.do(ctx, c, path, form, out)
		if s.lifetime.Err() != nil {
			return s.lifetime.Err()
		}
		if errors.Is(err, errInvalidSession) {
			if attempt != 0 {
				return errDriveDenied
			}
			if err := s.renew(ctx, c, Credentials{}, err); err != nil {
				return err
			}
			continue
		}
		if err == nil && next != c {
			return s.renew(ctx, c, next, nil)
		}
		return err
	}
	return errInvalidSession
}

func (s *driveSession) do(ctx context.Context, c Credentials, path string, form url.Values, out any) (Credentials, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var body io.Reader
	method := http.MethodGet
	if form != nil {
		form.Set("serviceToken", c.ServiceToken)
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, cloudURL+path, body)
	if err != nil {
		return Credentials{}, errInvalidResponse
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}
	c.applyCookies(req)
	resp, err := send(s.client, req)
	if err != nil {
		return Credentials{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return Credentials{}, parseChallenge(resp)
	}
	var envelope struct {
		Code *int
		R    *int
		Data json.RawMessage
	}
	if err = readJSON(resp, &envelope); err != nil {
		return Credentials{}, err
	}
	if envelope.Code == nil {
		envelope.Code = envelope.R
	}
	if envelope.Code == nil {
		return Credentials{}, errInvalidResponse
	}
	if *envelope.Code != 0 {
		return Credentials{}, apiError(*envelope.Code)
	}
	if out != nil && (string(envelope.Data) == "null" || json.Unmarshal(envelope.Data, out) != nil) {
		return Credentials{}, errInvalidResponse
	}
	if err := c.updateCookies(resp.Cookies()); err != nil || c.ServiceToken == "" {
		// The operation succeeded. A malformed cookie must never cause
		// request to replay a write as though the API had rejected it.
		return Credentials{}, errInvalidResponse
	}
	return c, nil
}
