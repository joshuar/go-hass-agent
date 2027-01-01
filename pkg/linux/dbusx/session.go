// Copyright 2027 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package dbusx

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	slogctx "github.com/veqryn/slog-context"
)

// sessionChangeBufferSize is the size of the change channel buffer for each
// SessionTracker subscriber. Session transitions are rare events, so a small
// buffer is sufficient. Changes that cannot be delivered because a subscriber
// is too slow are dropped rather than blocking the tracker.
const sessionChangeBufferSize = 8

// sessionSettleTimeout is the delay before the initial session re-validation
// performed by NewSessionTracker. It allows any in-flight session signals to
// be processed before the session state is resolved a second time.
const sessionSettleTimeout = 250 * time.Millisecond

// SessionChange describes a change in the user's graphical D-Bus session. A
// change is emitted whenever the session path reported by systemd-logind for
// the user changes, including transitions to and from having no graphical
// session at all.
type SessionChange struct {
	// OldPath is the session path before the change. It is empty if there was
	// no graphical session.
	OldPath string
	// NewPath is the session path after the change. It is empty if there is no
	// graphical session.
	NewPath string
}

// SessionTracker manages the user's graphical session for the lifetime of the
// agent. The session path is resolved from systemd-logind on the system bus.
// It is resolved once initially, which may fail if the user has no graphical
// session yet (e.g. the agent starts at boot before login), and is then kept
// up to date by watching systemd-logind's session signals. Subscribers are
// notified whenever the session appears, changes, or goes away, so that
// session-based sensors and controls can attach to and detach from the correct
// session without the agent needing to restart.
type SessionTracker struct {
	bus     *Bus
	resolve func() (string, error)

	// refreshMu serializes re-resolutions so concurrent callers (the signal
	// watch and the settle check) cannot notify subscribers out of order.
	refreshMu sync.Mutex

	mu   sync.Mutex
	path string
	subs map[*subscription]struct{}
}

// subscription represents a single subscriber of a SessionTracker.
type subscription struct {
	ch     chan SessionChange
	closed bool
}

// NewSessionTracker creates a SessionTracker on the given bus. The initial
// session path is resolved immediately; if it cannot be determined (the user
// has no graphical session), the tracker starts in the "no session" state and
// will report a change when a session appears. The tracker watches
// systemd-logind for session additions and removals until the context is
// canceled (i.e. agent shutdown).
func NewSessionTracker(ctx context.Context, bus *Bus) *SessionTracker {
	tracker := &SessionTracker{
		bus:     bus,
		resolve: bus.GetSessionPath,
		subs:    make(map[*subscription]struct{}),
	}

	// Resolve the initial state. An error simply means there is no graphical
	// session right now; the signal watch below will notify us when that
	// changes.
	path, err := tracker.resolve()
	if err != nil && !errors.Is(err, ErrNoSessionPath) {
		slogctx.FromCtx(ctx).Debug("Could not determine initial session path.",
			slog.Any("error", err))
	}

	if err != nil {
		path = ""
	}

	tracker.path = path

	// Watch systemd-logind for session changes and refresh on each one.
	triggerCh, err := NewWatch(
		MatchPath(loginBasePath),
		MatchInterface(loginManagerInterface),
		MatchMembers("SessionNew", "SessionRemoved"),
	).Start(ctx, tracker.bus)
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Could not watch for session changes.",
			slog.Any("error", err))

		return tracker
	}

	go tracker.watch(ctx, triggerCh)

	// Close the race between the initial resolution above and the signal match
	// being established: a session may have appeared in that window, and its
	// signal may have been missed. Re-resolve once after a short settle delay.
	// The refresh only notifies subscribers when the path actually changed.
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(sessionSettleTimeout):
			tracker.refresh(ctx)
		}
	}()

	return tracker
}

// watch refreshes the session state in response to systemd-logind session
// signals until the context is canceled.
func (t *SessionTracker) watch(ctx context.Context, triggerCh <-chan Trigger) {
	for {
		select {
		case <-ctx.Done():
			t.closeSubs()

			return
		case _, ok := <-triggerCh:
			if !ok {
				t.closeSubs()

				return
			}
			// A session was added or removed. Re-resolve the session path.
			// Multiple signals in quick succession are harmless: the refresh
			// only notifies subscribers when the path actually changes.
			t.refresh(ctx)
		}
	}
}

// refresh re-resolves the session path and notifies subscribers if it has
// changed.
func (t *SessionTracker) refresh(ctx context.Context) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	path, err := t.resolve()
	if err != nil && !errors.Is(err, ErrNoSessionPath) {
		slogctx.FromCtx(ctx).Debug("Could not determine session path.",
			slog.Any("error", err))
	}

	if err != nil {
		path = ""
	}

	t.mu.Lock()
	old := t.path
	changed := old != path
	t.path = path
	subs := make([]*subscription, 0, len(t.subs))
	for sub := range t.subs {
		subs = append(subs, sub)
	}
	t.mu.Unlock()

	if !changed {
		return
	}

	slogctx.FromCtx(ctx).Debug("User session changed.",
		slog.String("oldPath", old),
		slog.String("newPath", path))

	change := SessionChange{OldPath: old, NewPath: path}

	for _, sub := range subs {
		// Never block the tracker on a slow subscriber; drop the change for
		// that subscriber instead.
		select {
		case sub.ch <- change:
		default:
			slogctx.FromCtx(ctx).Warn("Dropping session change for slow subscriber.")
		}
	}
}

// Session returns the user's current graphical session path and whether a
// session exists.
func (t *SessionTracker) Session() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.path, t.path != ""
}

// Subscribe returns a channel that receives a SessionChange each time the
// user's graphical session appears, changes, or goes away. The subscriber's
// current state is not sent; use Session to get the initial state. The
// returned cancel function unsubscribes and must be called when the
// subscriber is finished.
func (t *SessionTracker) Subscribe() (<-chan SessionChange, func()) {
	sub := &subscription{
		ch: make(chan SessionChange, sessionChangeBufferSize),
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
func (t *SessionTracker) closeSubs() {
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
