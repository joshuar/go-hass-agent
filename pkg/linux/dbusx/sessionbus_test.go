// Copyright 2027 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package dbusx

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// testRetryInterval is used by the tests so retry behaviour does not need to
// wait for the production retry interval.
const testRetryInterval = 10 * time.Millisecond

// stubBusState holds the state for a stubbed session bus tracker.
type stubBusState struct {
	mu sync.Mutex

	// failDials, when greater than zero, makes the next dial calls fail.
	failDials int
	// dialErr is returned by failing dial calls.
	dialErr error
	// closedChans maps each stub bus to a channel that is closed to simulate
	// the bus connection being lost.
	closedChans map[*Bus]chan struct{}
}

// closedChanFor returns (creating if necessary) the channel for the given
// stub bus. Closing it simulates the connection being lost.
func (s *stubBusState) closedChanFor(bus *Bus) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closedChans == nil {
		s.closedChans = make(map[*Bus]chan struct{})
	}

	ch, ok := s.closedChans[bus]
	if !ok {
		ch = make(chan struct{})
		s.closedChans[bus] = ch
	}

	return ch
}

// newStubTracker creates a SessionBusTracker wired to stub dial and closed
// functions. The returned state can be used to control dial failures and to
// simulate connection loss by closing a bus's channel via closedChanFor.
func newStubTracker(ctx context.Context, s *stubBusState) *SessionBusTracker {
	return newSessionBusTracker(ctx, func(ctx context.Context) (*Bus, error) {
		s.mu.Lock()
		defer s.mu.Unlock()

		if s.failDials > 0 {
			s.failDials--
			err := s.dialErr
			if err == nil {
				err = errors.New("stub dial failure")
			}

			return nil, err
		}

		return &Bus{}, nil
	}, func(bus *Bus) <-chan struct{} { return s.closedChanFor(bus) }, testRetryInterval)
}

func TestSessionBusTrackerInitialConnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tracker := newStubTracker(ctx, &stubBusState{})

	if tracker.Bus() == nil {
		t.Error("expected session bus to be available after successful initial connect")
	}
}

func TestSessionBusTrackerInitiallyUnavailable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tracker := newStubTracker(ctx, &stubBusState{failDials: 1, dialErr: errors.New("no session bus")})

	if tracker.Bus() != nil {
		t.Error("expected no session bus when initial connect fails")
	}

	// The management loop should retry and eventually connect.
	deadline := time.After(2 * time.Second)
	for tracker.Bus() == nil {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for session bus to become available")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestSessionBusTrackerNotifiesOnConnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tracker := newStubTracker(ctx, &stubBusState{failDials: 1})

	changeCh, cancelSub := tracker.Subscribe()
	defer cancelSub()

	select {
	case change := <-changeCh:
		if change.Bus == nil {
			t.Error("expected change with non-nil bus after connect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session bus connect notification")
	}
}

func TestSessionBusTrackerLostNotifiesNil(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &stubBusState{}
	tracker := newStubTracker(ctx, s)

	bus := tracker.Bus()
	if bus == nil {
		t.Fatal("expected session bus to be available initially")
	}

	changeCh, cancelSub := tracker.Subscribe()
	defer cancelSub()

	// Simulate connection loss.
	s.mu.Lock()
	ch := s.closedChans[bus]
	s.mu.Unlock()
	if ch == nil {
		ch = s.closedChanFor(bus)
	}
	close(ch)

	select {
	case change := <-changeCh:
		if change.Bus != nil {
			t.Error("expected change with nil bus after connection loss")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session bus loss notification")
	}

	// The tracker should retry and reconnect.
	deadline := time.After(2 * time.Second)
	for tracker.Bus() == nil {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for session bus to reconnect")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestSessionBusTrackerSubscribeCancelIdempotent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tracker := newStubTracker(ctx, &stubBusState{})

	_, cancelSub := tracker.Subscribe()

	cancelSub()
	// A second cancel must not panic (the subscription is already gone).
	cancelSub()
}

func TestSessionBusTrackerCloseSubs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tracker := newStubTracker(ctx, &stubBusState{})

	changeCh, cancelSub := tracker.Subscribe()

	tracker.closeSubs()

	// The subscriber channel should be closed.
	select {
	case _, ok := <-changeCh:
		if ok {
			t.Error("expected subscriber channel to be closed")
		}
	default:
		t.Error("expected subscriber channel to be closed")
	}

	// Cancelling a subscription that was closed by closeSubs must not panic.
	cancelSub()
}

func TestSessionBusTrackerMultipleSubscribers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &stubBusState{}
	tracker := newStubTracker(ctx, s)

	bus := tracker.Bus()

	const numSubs = 5
	chans := make([]<-chan SessionBusChange, 0, numSubs)
	cancels := make([]func(), 0, numSubs)
	for range numSubs {
		ch, cancelSub := tracker.Subscribe()
		chans = append(chans, ch)
		cancels = append(cancels, cancelSub)
	}
	defer func() {
		for _, cancelSub := range cancels {
			cancelSub()
		}
	}()

	// Lose the connection; every subscriber should see the change.
	s.mu.Lock()
	ch := s.closedChans[bus]
	s.mu.Unlock()
	if ch == nil {
		ch = s.closedChanFor(bus)
	}
	close(ch)

	for i, ch := range chans {
		select {
		case change := <-ch:
			if change.Bus != nil {
				t.Errorf("subscriber %d: expected change with nil bus", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d: timed out waiting for loss notification", i)
		}
	}
}

func TestSessionBusTrackerRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &stubBusState{}
	tracker := newStubTracker(ctx, s)

	var mu sync.Mutex
	var seen []*Bus
	runCalled := make(chan struct{}, 8)
	done := make(chan struct{})

	go func() {
		defer close(done)
		tracker.Run(ctx, func(_ context.Context, bus *Bus) {
			mu.Lock()
			seen = append(seen, bus)
			mu.Unlock()
			select {
			case runCalled <- struct{}{}:
			default:
			}
			// Block until the connection is lost (simulated by the test) or
			// the context is canceled.
			select {
			case <-s.closedChanFor(bus):
			case <-ctx.Done():
			}
		})
	}()

	// First connection should be picked up immediately.
	select {
	case <-runCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Run to start with the initial connection")
	}

	// Lose the connection; Run should pick up a new one after reconnecting.
	mu.Lock()
	first := seen[0]
	mu.Unlock()
	close(s.closedChanFor(first))

	select {
	case <-runCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Run to restart after reconnection")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Run to return after context cancellation")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Errorf("expected Run to be called at least twice, got %d calls", len(seen))
	}
}

func TestSessionBusTrackerSlowSubscriberDropped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &stubBusState{}
	tracker := newStubTracker(ctx, s)

	// A subscriber that never reads should not block the tracker. Its changes
	// are dropped once its buffer fills.
	_, cancelSub := tracker.Subscribe()
	defer cancelSub()

	// Generate more changes than the buffer size by repeatedly losing and
	// re-establishing the connection. This must complete without blocking.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range sessionBusChangeBufferSize * 2 {
			bus := tracker.Bus()
			if bus == nil {
				time.Sleep(time.Millisecond)

				continue
			}
			ch := s.closedChanFor(bus)
			close(ch)
			time.Sleep(time.Millisecond)
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("slow subscriber blocked the tracker")
	}
}
