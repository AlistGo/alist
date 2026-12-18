package storagelogin

import (
	"context"
	"sync"

	"github.com/alist-org/alist/v3/internal/driver"
)

// Async adapts a provider call that blocks until the user acts (QR code
// long polling, device approval) to a driver.LoginFlow: it reports Pending
// until wait returns, then wait's step or error.
type Async struct {
	Pending driver.LoginStep

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	step   driver.LoginStep
	err    error
}

// StartAsync runs wait in the background. pending is shown meanwhile.
func StartAsync(pending driver.LoginStep, wait func(ctx context.Context) (driver.LoginStep, error)) *Async {
	ctx, cancel := context.WithCancel(context.Background())
	a := &Async{Pending: pending, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		a.step, a.err = wait(ctx)
	}()
	return a
}

// Step ignores input: there is nothing to submit while waiting.
func (a *Async) Step(ctx context.Context, input map[string]string) (driver.LoginStep, error) {
	select {
	case <-a.done:
		return a.step, a.err
	default:
		return a.Pending, nil
	}
}

func (a *Async) Close() { a.once.Do(a.cancel) }

var _ driver.LoginFlow = (*Async)(nil)
