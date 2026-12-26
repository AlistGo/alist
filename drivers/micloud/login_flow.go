package micloud

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/storagelogin"
)

// In-page sign-in (driver.Login): scan a QR code with the Xiaomi app, or
// enter a mainland China mobile number and the code Xiaomi sends to it. The
// result is the account and cloud session credentials to save.

const (
	loginMethodQR  = "qr"
	loginMethodSMS = "sms"

	// loginStartTimeout bounds fetching a QR code or sending a code.
	loginStartTimeout = 20 * time.Second
	// smsVerifyTimeout bounds checking a code and signing in with it.
	smsVerifyTimeout = 25 * time.Second
	// smsMaxAttempts is how often a wrong code may be retyped before a new
	// code is needed.
	smsMaxAttempts = 5
	// smsMinInterval and smsMaxInterval bound the wait between two codes
	// sent to one number. Xiaomi tells how long to wait; never less.
	smsMinInterval = 60 * time.Second
	smsMaxInterval = time.Hour
)

var (
	errNotSignedIn = errors.New("MiCloud is not signed in: edit the storage and sign in with a QR code or SMS on the storage page")
	errPhone       = errors.New("enter an 11-digit mainland China mobile number")
	errCodeUsed    = errors.New("this code can no longer be used: request a new code")
	errCodeRetries = errors.New("too many wrong codes: request a new code")
)

func (d *MiCloud) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: loginMethodQR}, {Name: loginMethodSMS}}
}

// StartLogin needs nothing from the form: a sign-in always starts a new
// Xiaomi session with a new device ID.
func (d *MiCloud) StartLogin(ctx context.Context, method string, _ json.RawMessage) (driver.LoginFlow, error) {
	switch method {
	case loginMethodQR:
		ctx, cancel := context.WithTimeout(ctx, loginStartTimeout)
		defer cancel()
		q, png, err := StartQRLogin(ctx)
		if err != nil {
			return nil, err
		}
		return startQRFlow(q, png), nil
	case loginMethodSMS:
		return newSMSFlow(), nil
	}
	return nil, storagelogin.ErrMethod
}

// credentialResult lists every credential field, empty ones included, so
// that saving never keeps a cookie from an older sign-in next to new ones.
// The keys are the json names of Credentials.
func credentialResult(c Credentials) map[string]any {
	return map[string]any{
		"user_id":            c.UserID,
		"pass_token":         c.PassToken,
		"service_token":      c.ServiceToken,
		"service_slh":        c.ServiceSLH,
		"service_ph":         c.ServicePH,
		"trusted_device":     c.TrustedDevice,
		"validated_service":  c.ValidatedService,
		"device_id":          c.DeviceID,
		"device_fingerprint": c.DeviceFingerprint,
	}
}

func doneStep(c Credentials) driver.LoginStep {
	return driver.LoginStep{State: driver.LoginStateDone, Result: credentialResult(c)}
}

// startQRFlow shows the QR code while the Xiaomi long poll runs in the
// background. Close cancels the poll.
func startQRFlow(q *QRLogin, png []byte) *storagelogin.Async {
	pending := driver.LoginStep{
		State:   driver.LoginStatePending,
		Prompt:  "scan_qr",
		Message: "Scan the QR code with the Xiaomi app.",
		Params:  map[string]string{"app": "Xiaomi"},
		QRImage: png,
	}
	return storagelogin.StartAsync(pending, func(ctx context.Context) (driver.LoginStep, error) {
		c, err := q.Wait(ctx)
		if err != nil {
			return driver.LoginStep{}, err
		}
		return doneStep(c), nil
	})
}

// smsFlow asks for the mobile number, sends a code to it and signs in with
// the code. Steps are serialized by the framework; Close may run meanwhile.
type smsFlow struct {
	lifetime context.Context
	stop     context.CancelFunc
	phone    string
	sms      *SMSLogin // nil until a code was sent
	attempts int
}

func newSMSFlow() *smsFlow {
	ctx, stop := context.WithCancel(context.Background())
	return &smsFlow{lifetime: ctx, stop: stop}
}

func (f *smsFlow) Close() { f.stop() }

func (f *smsFlow) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	if err := f.lifetime.Err(); err != nil {
		return driver.LoginStep{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(f.lifetime, cancel)()
	if f.sms == nil {
		if in == nil {
			return phoneStep(), nil
		}
		phone := normalizePhone(in["phone"])
		if !mainlandNumber.MatchString(phone) {
			return phoneStep(), errPhone
		}
		if err := f.send(ctx, phone); err != nil {
			return phoneStep(), err
		}
		return f.codeStep(), nil
	}
	if in == nil {
		return f.codeStep(), nil
	}
	switch in["action"] {
	case "":
	case "resend":
		return f.codeStep(), f.send(ctx, f.phone)
	default:
		return f.codeStep(), errors.New("unknown action")
	}
	code := strings.ReplaceAll(strings.TrimSpace(in["code"]), " ", "")
	c, err := f.verify(ctx, code)
	if err != nil {
		return f.codeStep(), err
	}
	return doneStep(c), nil
}

func (f *smsFlow) send(ctx context.Context, phone string) error {
	if wait := reserveSMS(phone, time.Now()); wait > 0 {
		return fmt.Errorf("wait %d seconds before requesting another code", int(math.Ceil(wait.Seconds())))
	}
	ctx, cancel := context.WithTimeout(ctx, loginStartTimeout)
	defer cancel()
	s, err := StartSMSLogin(ctx, phone)
	if err != nil {
		return err
	}
	holdSMS(phone, time.Now(), time.Duration(s.Cooldown)*time.Second)
	f.phone, f.sms, f.attempts = phone, s, 0
	return nil
}

// verify lets the user retype a code Xiaomi's check rejected. The sign-in
// with a checked code is one-shot, like SMSLogin.Verify.
func (f *smsFlow) verify(ctx context.Context, code string) (Credentials, error) {
	s := f.sms
	if !s.validCode(code) {
		return Credentials{}, fmt.Errorf("enter the %d-digit code from the SMS", s.CodeLength)
	}
	if s.used.Load() {
		return Credentials{}, errCodeUsed
	}
	if f.attempts >= smsMaxAttempts {
		return Credentials{}, errCodeRetries
	}
	f.attempts++
	ctx, cancel := context.WithTimeout(ctx, smsVerifyTimeout)
	defer cancel()
	if err := s.checkCode(ctx, code); err != nil {
		return Credentials{}, err
	}
	if s.used.Swap(true) {
		return Credentials{}, errCodeUsed
	}
	return s.signIn(ctx, code)
}

func phoneStep() driver.LoginStep {
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_phone",
		Message: "Enter the mobile number of the Xiaomi account. A verification code will be sent to it by SMS.",
		Inputs:  []driver.LoginInput{{Name: "phone", Length: 11}},
	}
}

func (f *smsFlow) codeStep() driver.LoginStep {
	masked := maskPhone(f.phone)
	return driver.LoginStep{
		State:   driver.LoginStateInput,
		Prompt:  "enter_sms_code",
		Message: "Enter the code sent by SMS to " + masked + ".",
		Params:  map[string]string{"phone": masked},
		Inputs:  []driver.LoginInput{{Name: "code", Length: f.sms.CodeLength}},
		Actions: []string{"resend"},
	}
}

// normalizePhone accepts a number typed with spaces, dashes or +86.
func normalizePhone(s string) string {
	s = strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
	if len(s) == 14 && strings.HasPrefix(s, "+86") {
		s = s[3:]
	}
	return s
}

func maskPhone(phone string) string {
	if len(phone) != 11 {
		return phone
	}
	return phone[:3] + "****" + phone[7:]
}

// smsSends holds, per mobile number, when the next code may be sent. The
// framework no longer limits codes per admin or address, so this keeps a
// flow from sending codes in a loop. Only a salted digest of each number is
// kept, and only until its wait ends.
var smsSends = struct {
	sync.Mutex
	salt  string
	until map[[32]byte]time.Time
}{salt: rand.Text(), until: map[[32]byte]time.Time{}}

func smsKey(phone string) [32]byte {
	return sha256.Sum256([]byte(smsSends.salt + "phone:" + phone))
}

// reserveSMS returns how long to wait before a code may be sent to phone.
// When it may be sent now, the number is held for smsMinInterval, so that
// a failed send also counts.
func reserveSMS(phone string, now time.Time) time.Duration {
	key := smsKey(phone)
	smsSends.Lock()
	defer smsSends.Unlock()
	for k, until := range smsSends.until {
		if !until.After(now) {
			delete(smsSends.until, k)
		}
	}
	if until, ok := smsSends.until[key]; ok {
		return until.Sub(now)
	}
	smsSends.until[key] = now.Add(smsMinInterval)
	return 0
}

// holdSMS holds phone for the wait Xiaomi asked for after a sent code.
func holdSMS(phone string, now time.Time, wait time.Duration) {
	wait = min(max(wait, smsMinInterval), smsMaxInterval)
	smsSends.Lock()
	smsSends.until[smsKey(phone)] = now.Add(wait)
	smsSends.Unlock()
}

var (
	_ driver.Login     = (*MiCloud)(nil)
	_ driver.LoginFlow = (*smsFlow)(nil)
)
