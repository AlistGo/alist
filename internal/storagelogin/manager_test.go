package storagelogin

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
)

// fakeLogin: start -> input code -> pending once -> done.
type fakeLogin struct{ closed atomic.Int32 }

func (f *fakeLogin) LoginMethods() []driver.LoginMethod {
	return []driver.LoginMethod{{Name: "code", Fields: []string{"user"}}}
}

func (f *fakeLogin) StartLogin(ctx context.Context, method string, form json.RawMessage) (driver.LoginFlow, error) {
	var v struct{ User string }
	_ = json.Unmarshal(form, &v)
	if v.User == "" {
		return nil, errors.New("user is required")
	}
	return &fakeFlow{l: f, user: v.User}, nil
}

type fakeFlow struct {
	l       *fakeLogin
	user    string
	stage   int
	closeMu atomic.Bool
}

func (f *fakeFlow) Step(ctx context.Context, in map[string]string) (driver.LoginStep, error) {
	codeStep := driver.LoginStep{State: driver.LoginStateInput, Prompt: "enter_code", QRCode: "otpauth://x",
		Inputs: []driver.LoginInput{{Name: "code", Length: 6}}}
	switch f.stage {
	case 0:
		if in == nil {
			return codeStep, nil
		}
		if in["code"] == "fatal" {
			return driver.LoginStep{}, errors.New("account locked")
		}
		if in["code"] != "123456" {
			return codeStep, errors.New("wrong code")
		}
		f.stage = 1
		return driver.LoginStep{State: driver.LoginStatePending, Prompt: "approve"}, nil
	default:
		return driver.LoginStep{State: driver.LoginStateDone, Result: map[string]any{"token": "T-" + f.user}}, nil
	}
}

func (f *fakeFlow) Close() {
	if f.closeMu.CompareAndSwap(false, true) {
		f.l.closed.Add(1)
	}
}

func TestManagerFlow(t *testing.T) {
	m := NewManager()
	ctx := context.Background()
	l := &fakeLogin{}
	tgt := Target{Owner: "dev1", Driver: "Fake", StorageID: 0}

	if _, _, err := m.Start(ctx, tgt, l, "qr", []byte(`{"user":"u"}`)); !errors.Is(err, ErrMethod) {
		t.Fatalf("unknown method: %v", err)
	}
	if _, _, err := m.Start(ctx, tgt, l, "code", []byte(`{}`)); err == nil || err.Error() != "user is required" {
		t.Fatalf("start error not passed through: %v", err)
	}

	id, step, err := m.Start(ctx, tgt, l, "code", []byte(`{"user":"u"}`))
	if err != nil || step.State != driver.LoginStateInput || len(step.QRImage) == 0 || step.ExpiresIn <= 0 {
		t.Fatalf("first step: %+v %v", step, err)
	}
	// other device, driver or storage cannot continue or use it
	for _, other := range []Target{{Owner: "dev2", Driver: "Fake"}, {Owner: "dev1", Driver: "Other"}, {Owner: "dev1", Driver: "Fake", StorageID: 7}} {
		if _, err := m.Step(ctx, id, other, nil); !errors.Is(err, ErrNoSession) {
			t.Fatalf("step by %+v: %v", other, err)
		}
	}
	if _, err := m.Claim(id, tgt); !errors.Is(err, ErrNotDone) {
		t.Fatalf("claim before done: %v", err)
	}
	// wrong code keeps the step
	step, err = m.Step(ctx, id, tgt, map[string]string{"code": "000000"})
	if err == nil || step.State != driver.LoginStateInput {
		t.Fatalf("wrong code: %+v %v", step, err)
	}
	if step, err = m.Step(ctx, id, tgt, map[string]string{"code": "123456"}); err != nil || step.State != driver.LoginStatePending {
		t.Fatalf("right code: %+v %v", step, err)
	}
	if step, err = m.Step(ctx, id, tgt, nil); err != nil || step.State != driver.LoginStateDone || step.Result["token"] != "T-u" {
		t.Fatalf("done: %+v %v", step, err)
	}
	if l.closed.Load() != 1 {
		t.Fatalf("flow not closed when done")
	}
	if b, _ := json.Marshal(step); string(b) == "" || json.Valid(b) && contains(string(b), "T-u") {
		t.Fatalf("result leaked into JSON: %s", b)
	}
	// polling after done keeps reporting done
	if step, _ = m.Step(ctx, id, tgt, nil); step.State != driver.LoginStateDone {
		t.Fatalf("poll after done: %+v", step)
	}
	if _, err := m.Claim(id, Target{Owner: "dev1", Driver: "Fake", StorageID: 3}); !errors.Is(err, ErrWrongTarget) {
		t.Fatalf("claim for another storage: %v", err)
	}
	res, err := m.Claim(id, tgt)
	if err != nil || res["token"] != "T-u" {
		t.Fatalf("claim: %v %v", res, err)
	}
	if _, err := m.Claim(id, tgt); !errors.Is(err, ErrNotDone) {
		t.Fatalf("double claim: %v", err)
	}
	m.Cancel(id, tgt) // ignored while saving
	m.Finish(id, false)
	if _, err := m.Claim(id, tgt); err != nil {
		t.Fatalf("claim after failed save: %v", err)
	}
	m.Finish(id, true)
	if _, err := m.Claim(id, tgt); !errors.Is(err, ErrNotDone) {
		t.Fatalf("claim after save: %v", err)
	}
}

func TestManagerFatalCancelAndLimits(t *testing.T) {
	m := NewManager()
	m.MaxSessions = 1
	ctx := context.Background()
	l := &fakeLogin{}
	tgt := Target{Owner: "d", Driver: "Fake"}

	id, _, err := m.Start(ctx, tgt, l, "code", []byte(`{"user":"u"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Start(ctx, tgt, l, "code", []byte(`{"user":"u"}`)); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("limit: %v", err)
	}
	// a fatal error ends the session
	if step, err := m.Step(ctx, id, tgt, map[string]string{"code": "fatal"}); err == nil || step.State != "" {
		t.Fatalf("fatal: %+v %v", step, err)
	}
	if _, err := m.Step(ctx, id, tgt, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after fatal: %v", err)
	}
	id, _, _ = m.Start(ctx, tgt, l, "code", []byte(`{"user":"u"}`))
	m.Cancel(id, tgt)
	if _, err := m.Step(ctx, id, tgt, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after cancel: %v", err)
	}
	if l.closed.Load() != 2 {
		t.Fatalf("flows closed: %d", l.closed.Load())
	}

	// expiry
	m.TTL = 50 * time.Millisecond
	id, _, _ = m.Start(ctx, tgt, l, "code", []byte(`{"user":"u"}`))
	time.Sleep(120 * time.Millisecond)
	if _, err := m.Step(ctx, id, tgt, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after expiry: %v", err)
	}
	if l.closed.Load() != 3 {
		t.Fatalf("expired flow not closed")
	}
}

func TestAsync(t *testing.T) {
	release := make(chan struct{})
	a := StartAsync(driver.LoginStep{State: driver.LoginStatePending, Prompt: "scan"}, func(ctx context.Context) (driver.LoginStep, error) {
		select {
		case <-release:
			return driver.LoginStep{State: driver.LoginStateDone}, nil
		case <-ctx.Done():
			return driver.LoginStep{}, ctx.Err()
		}
	})
	if s, _ := a.Step(context.Background(), nil); s.Prompt != "scan" {
		t.Fatalf("pending: %+v", s)
	}
	close(release)
	<-a.done
	if s, err := a.Step(context.Background(), nil); s.State != driver.LoginStateDone || err != nil {
		t.Fatalf("done: %+v %v", s, err)
	}
	a.Close()
	a.Close()

	b := StartAsync(driver.LoginStep{State: driver.LoginStatePending}, func(ctx context.Context) (driver.LoginStep, error) {
		<-ctx.Done()
		return driver.LoginStep{}, ctx.Err()
	})
	b.Close()
	<-b.done
	if _, err := b.Step(context.Background(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed async: %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
