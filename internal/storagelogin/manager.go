// Package storagelogin runs the interactive sign-in flows of drivers that
// implement driver.Login for the storage page.
//
// A session belongs to one admin device, driver and storage (ID 0 is a new
// storage). Credentials a flow produces never leave the server: the page
// saves the storage with the session ID and the result is merged into the
// Addition there.
package storagelogin

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/skip2/go-qrcode"
)

const (
	defaultTTL         = 5 * time.Minute
	defaultMaxSessions = 32
)

var (
	ErrTooManySessions = errors.New("too many sign-in sessions, try again later")
	ErrNoSession       = errors.New("the sign-in session expired, start again")
	ErrNotDone         = errors.New("the sign-in is not finished or has expired, sign in again")
	ErrWrongTarget     = errors.New("this sign-in session belongs to another storage")
	ErrMethod          = errors.New("this storage does not support that sign-in method")
)

type session struct {
	id, owner, driver string
	storageID         uint
	flow              driver.LoginFlow
	stepMu            sync.Mutex // serializes flow.Step
	expires           time.Time
	timer             *time.Timer
	result            map[string]any // set once done
	saving            bool
}

type Manager struct {
	mu          sync.Mutex
	sessions    map[string]*session
	TTL         time.Duration
	MaxSessions int
}

func NewManager() *Manager {
	return &Manager{sessions: map[string]*session{}, TTL: defaultTTL, MaxSessions: defaultMaxSessions}
}

// Default is the manager used by the storage handlers.
var Default = NewManager()

// Target names who may continue and use a session.
type Target struct {
	Owner     string // admin device key
	Driver    string
	StorageID uint
}

// Start begins a flow and returns its session ID with the first step.
func (m *Manager) Start(ctx context.Context, t Target, l driver.Login, method string, form []byte) (string, driver.LoginStep, error) {
	if !hasMethod(l, method) {
		return "", driver.LoginStep{}, ErrMethod
	}
	m.mu.Lock()
	if len(m.sessions) >= m.MaxSessions {
		m.mu.Unlock()
		return "", driver.LoginStep{}, ErrTooManySessions
	}
	m.mu.Unlock()

	flow, err := l.StartLogin(ctx, method, form)
	if err != nil {
		return "", driver.LoginStep{}, err
	}
	s := &session{id: rand.Text(), owner: t.Owner, driver: t.Driver, storageID: t.StorageID, flow: flow}
	m.mu.Lock()
	if len(m.sessions) >= m.MaxSessions {
		m.mu.Unlock()
		flow.Close()
		return "", driver.LoginStep{}, ErrTooManySessions
	}
	s.expires = time.Now().Add(m.TTL)
	m.sessions[s.id] = s
	s.timer = time.AfterFunc(m.TTL, func() { m.expire(s) })
	m.mu.Unlock()

	step, err := m.step(ctx, s, nil)
	if err != nil && step.State == "" {
		return "", step, err
	}
	return s.id, step, err
}

// Step polls (nil input) or submits input to the session's current step.
func (m *Manager) Step(ctx context.Context, id string, t Target, input map[string]string) (driver.LoginStep, error) {
	s := m.get(id, t)
	if s == nil {
		return driver.LoginStep{}, ErrNoSession
	}
	return m.step(ctx, s, input)
}

func (m *Manager) step(ctx context.Context, s *session, input map[string]string) (driver.LoginStep, error) {
	s.stepMu.Lock()
	defer s.stepMu.Unlock()
	m.mu.Lock()
	result, alive := s.result, m.sessions[s.id] == s
	m.mu.Unlock()
	if !alive {
		return driver.LoginStep{}, ErrNoSession
	}
	if result != nil { // already done: keep answering until saved
		return m.decorate(s, driver.LoginStep{State: driver.LoginStateDone}), nil
	}
	step, err := s.flow.Step(ctx, input)
	if err != nil && step.State == "" {
		m.remove(s)
		return step, err
	}
	if step.State == driver.LoginStateDone {
		if step.Result == nil {
			step.Result = map[string]any{}
		}
		m.mu.Lock()
		s.result = step.Result
		// give the page time to save
		s.expires = time.Now().Add(m.TTL)
		s.timer.Reset(m.TTL)
		m.mu.Unlock()
		s.flow.Close()
	}
	return m.decorate(s, step), err
}

func (m *Manager) decorate(s *session, step driver.LoginStep) driver.LoginStep {
	if step.QRCode != "" && len(step.QRImage) == 0 {
		if png, err := qrcode.Encode(step.QRCode, qrcode.Medium, 256); err == nil {
			step.QRImage = png
		}
	}
	m.mu.Lock()
	ttl := int(math.Ceil(time.Until(s.expires).Seconds()))
	m.mu.Unlock()
	if step.ExpiresIn <= 0 || step.ExpiresIn > ttl {
		step.ExpiresIn = ttl
	}
	return step
}

// Cancel ends a session unless it is being saved.
func (m *Manager) Cancel(id string, t Target) {
	if s := m.get(id, t); s != nil {
		m.mu.Lock()
		saving := s.saving
		m.mu.Unlock()
		if !saving {
			m.remove(s)
		}
	}
}

// Claim returns the result of a finished session for saving the storage and
// marks it as being saved. Call Finish after the save.
func (m *Manager) Claim(id string, t Target) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || s.owner != t.Owner || !time.Now().Before(s.expires) {
		return nil, ErrNotDone
	}
	if s.driver != t.Driver || s.storageID != t.StorageID {
		return nil, ErrWrongTarget
	}
	if s.result == nil || s.saving {
		return nil, ErrNotDone
	}
	s.saving = true
	return s.result, nil
}

// Finish ends a claimed session once its result is saved, or releases it
// for another try when the save failed before anything was stored.
func (m *Manager) Finish(id string, saved bool) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || !s.saving {
		m.mu.Unlock()
		return
	}
	s.saving = false
	m.mu.Unlock()
	if saved {
		m.remove(s)
	}
}

func (m *Manager) get(id string, t Target) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || s.owner != t.Owner || s.driver != t.Driver || s.storageID != t.StorageID || !time.Now().Before(s.expires) {
		return nil
	}
	return s
}

func (m *Manager) expire(s *session) {
	m.mu.Lock()
	keep := time.Now().Before(s.expires) || s.saving
	m.mu.Unlock()
	if !keep {
		m.remove(s)
	}
}

func (m *Manager) remove(s *session) {
	m.mu.Lock()
	if m.sessions[s.id] != s {
		m.mu.Unlock()
		return
	}
	delete(m.sessions, s.id)
	s.timer.Stop()
	m.mu.Unlock()
	s.flow.Close()
}

func hasMethod(l driver.Login, method string) bool {
	for _, lm := range l.LoginMethods() {
		if lm.Name == method {
			return true
		}
	}
	return false
}
