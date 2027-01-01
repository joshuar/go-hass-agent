// Copyright 2027 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package dbusx

import (
	"context"
	"log/slog"
	"sync"
	"time"

	slogctx "github.com/veqryn/slog-context"
)

// sessionBusChangeBufferSize is the size of the change channel buffer for each
// SessionBusTracker subscriber. Session bus connection state transitions are
// rare events, so a small buffer is sufficient. Changes that cannot be
// delivered because a subscriber is too slow are dropped rather than blocking
// the tracker.
const sessionBusChangeBufferSize = 8

// sessionBusRetryInterval is how often the SessionBusTracker attempts to
// (re)establish the session bus connection while it is unavailable.
const sessionBusRetryInterval = 10 * time.Second

// SessionBusChange describes a change in the availability of the D-Bus user
// session bus. The session bus may not be available when the agent starts
// (e.g. it starts at boot before any user logs in and DBUS_SESSION_BUS_ADDRESS
// is not set), and the connection may be lost later if the session bus daemon
// goes away. A change is emitted whenever the connection appears or is lost.
type SessionBusChange struct {
	// Bus is the current session bus connection, or nil if the session bus is
	// not available.
	Bus *Bus
}

// SessionBusTracker manages the D-Bus user session bus connection for the
// lifetime of the agent. The connection is attempted once initially, which may
// fail if the session bus is not available yet (e.g. the agent starts at boot
// before login), and is then retried periodically until it succeeds. Once
// connected, the tracker watches the connection and notifies subscribers when
// it is lost, at which point it resumes retrying. Subscribers can therefore
// attach to and detach from the session bus without the agent needing to
// restart.
type SessionBusTracker struct {
	dial          func(ctx context.Context) (*Bus, error)
	closedFn      func(bus *Bus) <-chan struct{}
	retryInterval time.Duration

	// refreshMu serializes connect and disconnect transitions so concurrent
	// callers cannot notify subscribers out of order or connect twice.
	refreshMu sync.Mutex

	mu   sync.Mutex
	bus  *Bus
	subs map[*sessionBusSubscription]struct{}
}

// sessionBusSubscription represents a single subscriber of a
// SessionBusTracker.
type sessionBusSubscription struct {
	ch     chan SessionBusChange
	closed bool
}

// NewSessionBusTracker creates a SessionBusTracker for the D-Bus user session
// bus. The initial connection is attempted immediately; if it cannot be
// established, the tracker starts in the "no session bus" state and retries
// periodically. The tracker watches the connection for loss until the context
// is canceled (i.e. agent shutdown).
func NewSessionBusTracker(ctx context.Context) *SessionBusTracker {
	return newSessionBusTracker(ctx, func(ctx context.Context) (*Bus, error) {
		return NewBus(ctx, SessionBus)
	}, func(bus *Bus) <-chan struct{} { return bus.Closed() }, sessionBusRetryInterval)
}

// newSessionBusTracker creates a SessionBusTracker with an injectable dial
// function, closed-channel lookup and retry interval, for use in tests.
func newSessionBusTracker(ctx context.Context, dial func(ctx context.Context) (*Bus, error), closedFn func(bus *Bus) <-chan struct{}, retryInterval time.Duration) *SessionBusTracker {
	tracker := &SessionBusTracker{
		dial:          dial,
		closedFn:      closedFn,
		retryInterval: retryInterval,
		subs:          make(map[*sessionBusSubscription]struct{}),
	}

	// Attempt the initial connection. An error simply means the session bus is
	// not available right now; the management loop below will retry.
	tracker.refresh(ctx)

	go tracker.manage(ctx)

	return tracker
}

// manage runs the tracker lifecycle: while the session bus is unavailable it
// retries connecting at the retry interval; while it is available it watches
// the connection and handles loss by dropping it and resuming retries. It
// returns when the context is canceled.
func (t *SessionBusTracker) manage(ctx context.Context) {
	ticker := time.NewTicker(t.retryInterval)
	defer ticker.Stop()

	for {
		bus := t.Bus()
		if bus == nil {
			select {
			case <-ctx.Done():
				t.closeSubs()

				return
			case <-ticker.C:
				t.refresh(ctx)
			}

			continue
		}

		select {
		case <-ctx.Done():
			t.closeSubs()

			return
		case <-t.closedFn(bus):
			t.drop(ctx, bus)
		}
	}
}

// refresh attempts to establish the session bus connection if one is not
// already held, and notifies subscribers on success.
func (t *SessionBusTracker) refresh(ctx context.Context) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()

	t.mu.Lock()
	if t.bus != nil {
		t.mu.Unlock()

		return
	}
	t.mu.Unlock()

	bus, err := t.dial(ctx)
	if err != nil {
		slogctx.FromCtx(ctx).Debug("Could not connect to the D-Bus session bus.",
			slog.Any("error", err))

		return
	}

	t.mu.Lock()
	// Another transition may have completed while we were connecting. Only
	// adopt the new connection if the tracker is still without one.
	if t.bus != nil {
		t.mu.Unlock()
		_ = bus.Close()

		return
	}
	t.bus = bus
	subs := make([]*sessionBusSubscription, 0, len(t.subs))
	for sub := range t.subs {
		subs = append(subs, sub)
	}
	t.mu.Unlock()

	slogctx.FromCtx(ctx).Debug("Connected to the D-Bus session bus.")

	t.notify(subs, SessionBusChange{Bus: bus})
}

// drop removes the given session bus connection from the tracker if it is the
// current connection, and notifies subscribers that the session bus is no
// longer available.
func (t *SessionBusTracker) drop(ctx context.Context, lost *Bus) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()

	t.mu.Lock()
	// The tracker may have already moved on (e.g. via a subsequent drop or
	// close); only act if the lost connection is still the current one.
	if t.bus != lost {
		t.mu.Unlock()

		return
	}
	t.bus = nil
	subs := make([]*sessionBusSubscription, 0, len(t.subs))
	for sub := range t.subs {
		subs = append(subs, sub)
	}
	t.mu.Unlock()

	slogctx.FromCtx(ctx).Debug("Lost the D-Bus session bus connection.")

	t.notify(subs, SessionBusChange{Bus: nil})
}

// notify sends the given change to all subscribers, dropping it for any that
// are too slow rather than blocking.
func (t *SessionBusTracker) notify(subs []*sessionBusSubscription, change SessionBusChange) {
	for _, sub := range subs {
		// Never block the tracker on a slow subscriber; drop the change for
		// that subscriber instead.
		select {
		case sub.ch <- change:
		default:
			slog.Debug("Dropping session bus change for slow subscriber.")
		}
	}
}

// Bus returns the current session bus connection, or nil if the session bus is
// not available.
func (t *SessionBusTracker) Bus() *Bus {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.bus
}

// Run drives a consumer lifecycle against the session bus connection. It
// blocks until the context is canceled, calling run with the current session
// bus connection each time one is available. The run function should block
// until the connection is lost (e.g. by selecting on Bus.Closed) or the
// context is canceled. When run returns and the context is not done, Run waits
// for the connection to be (re-)established and calls run again. This allows
// consumers to attach to and detach from the session bus as it appears and
// disappears without the agent needing to restart.
func (t *SessionBusTracker) Run(ctx context.Context, run func(ctx context.Context, bus *Bus)) {
	changeCh, cancel := t.Subscribe()
	defer cancel()

	// The tracker notifies subscribers when the connection appears or is lost,
	// so the ticker is only a safety net in case a notification was dropped
	// for a slow subscriber.
	ticker := time.NewTicker(sessionBusRetryInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}

		if bus := t.Bus(); bus != nil {
			run(ctx, bus)

			if ctx.Err() != nil {
				return
			}
		}

		select {
		case <-ctx.Done():
			return
		case _, ok := <-changeCh:
			if !ok {
				return
			}
		case <-ticker.C:
		}
	}
}

// Subscribe returns a channel that receives a SessionBusChange each time the
// session bus connection appears or is lost. The subscriber's current state is
// not sent; use Bus to get the initial state. The returned cancel function
// unsubscribes and must be called when the subscriber is finished.
func (t *SessionBusTracker) Subscribe() (<-chan SessionBusChange, func()) {
	sub := &sessionBusSubscription{
		ch: make(chan SessionBusChange, sessionBusChangeBufferSize),
	}

	t.mu.Lock()
	t.subs[sub] = struct{}{}
	t.mu.Unlock()

	cancel := func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		// The subscription may already have been closed by the tracker on
		// shutdown; only close it once.
		if _, ok := t.subs[sub]; !ok {
			return
		}

		delete(t.subs, sub)
		sub.closed = true
		close(sub.ch)
	}

	return sub.ch, cancel
}

// closeSubs closes all subscriber channels. This is called when the tracker's
// context is canceled, i.e. agent shutdown.
func (t *SessionBusTracker) closeSubs() {
	t.mu.Lock()
	defer t.mu.Unlock()

	for sub := range t.subs {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		delete(t.subs, sub)
	}
}
