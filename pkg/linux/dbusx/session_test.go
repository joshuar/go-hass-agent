// Copyright 2027 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package dbusx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestTracker creates a SessionTracker without a bus or signal watch, with
// a stubbed session path resolver, for testing the change notification logic.
func newTestTracker(resolve func() (string, error)) *SessionTracker {
	return &SessionTracker{
		resolve: resolve,
		subs:    make(map[*subscription]struct{}),
	}
}

func TestSessionTrackerInitialNoSession(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(func() (string, error) { return "", ErrNoSessionPath })

	path, ok := tracker.Session()
	assert.False(t, ok)
	assert.Empty(t, path)
}

func TestSessionTrackerRefreshNotifiesOnChange(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var current string

	tracker := newTestTracker(func() (string, error) {
		if current == "" {
			return "", ErrNoSessionPath
		}

		return current, nil
	})

	changeCh, unsubscribe := tracker.Subscribe()
	defer unsubscribe()

	// A session appears.
	current = "/org/freedesktop/login1/session/_31"

	tracker.refresh(ctx)

	path, ok := tracker.Session()
	require.True(t, ok)
	assert.Equal(t, current, path)

	select {
	case change := <-changeCh:
		assert.Empty(t, change.OldPath)
		assert.Equal(t, current, change.NewPath)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for session change")
	}

	// Refreshing with an unchanged path does not notify.
	tracker.refresh(ctx)

	select {
	case change := <-changeCh:
		t.Fatalf("unexpected change notification: %+v", change)
	case <-time.After(100 * time.Millisecond):
		// Expected: no notification.
	}

	// The session changes to another session.
	current = "/org/freedesktop/login1/session/_32"

	tracker.refresh(ctx)

	select {
	case change := <-changeCh:
		assert.Equal(t, "/org/freedesktop/login1/session/_31", change.OldPath)
		assert.Equal(t, current, change.NewPath)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for session change")
	}

	// The session goes away.
	current = ""

	tracker.refresh(ctx)

	select {
	case change := <-changeCh:
		assert.Equal(t, "/org/freedesktop/login1/session/_32", change.OldPath)
		assert.Empty(t, change.NewPath)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for session change")
	}

	_, ok = tracker.Session()
	assert.False(t, ok)
}

func TestSessionTrackerRefreshUnexpectedError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fail := true

	tracker := newTestTracker(func() (string, error) {
		if fail {
			return "", errors.New("logind is having a bad day")
		}

		return "/org/freedesktop/login1/session/_31", nil
	})

	changeCh, unsubscribe := tracker.Subscribe()
	defer unsubscribe()

	// An unexpected error resolves to "no session".
	tracker.refresh(ctx)

	path, ok := tracker.Session()
	assert.False(t, ok)
	assert.Empty(t, path)

	// The session appears despite the earlier error.
	fail = false

	tracker.refresh(ctx)

	select {
	case change := <-changeCh:
		assert.Empty(t, change.OldPath)
		assert.Equal(t, "/org/freedesktop/login1/session/_31", change.NewPath)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for session change")
	}

	path, ok = tracker.Session()
	require.True(t, ok)
	assert.Equal(t, "/org/freedesktop/login1/session/_31", path)
}

func TestSessionTrackerUnsubscribeTwice(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(func() (string, error) { return "", ErrNoSessionPath })

	_, unsubscribe := tracker.Subscribe()

	unsubscribe()
	// Must not panic on a second call.
	unsubscribe()

	assert.Empty(t, tracker.subs)
}

func TestSessionTrackerCloseSubsThenUnsubscribe(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(func() (string, error) { return "", ErrNoSessionPath })

	changeCh, unsubscribe := tracker.Subscribe()

	// The tracker shuts down (agent shutdown) and closes subscriptions.
	tracker.closeSubs()

	// The channel must be closed so subscribers can drain it.
	assert.Eventually(t, func() bool {
		_, ok := <-changeCh

		return !ok
	}, time.Second, 10*time.Millisecond)

	// A late unsubscribe must not panic (no double close).
	assert.NotPanics(t, unsubscribe)

	assert.Empty(t, tracker.subs)
}

func TestSessionTrackerSlowSubscriberDoesNotBlock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	paths := []string{
		"/org/freedesktop/login1/session/_31",
		"/org/freedesktop/login1/session/_32",
		"/org/freedesktop/login1/session/_33",
	}

	var idx int

	tracker := newTestTracker(func() (string, error) {
		if idx >= len(paths) {
			return "", ErrNoSessionPath
		}

		path := paths[idx]
		idx++

		return path, nil
	})

	// A subscriber that never reads. The buffer is small; later changes must
	// be dropped rather than blocking the tracker.
	_, unsubscribe := tracker.Subscribe()
	defer unsubscribe()

	done := make(chan struct{})

	go func() {
		defer close(done)

		for range len(paths) {
			tracker.refresh(ctx)
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("tracker blocked on a slow subscriber")
	}

	// The tracker still reflects the latest state.
	path, ok := tracker.Session()
	require.True(t, ok)
	assert.Equal(t, paths[len(paths)-1], path)
}

func TestSessionTrackerMultipleSubscribers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	current := ""

	tracker := newTestTracker(func() (string, error) {
		if current == "" {
			return "", ErrNoSessionPath
		}

		return current, nil
	})

	ch1, unsub1 := tracker.Subscribe()
	defer unsub1()
	ch2, unsub2 := tracker.Subscribe()
	defer unsub2()

	current = "/org/freedesktop/login1/session/_31"

	tracker.refresh(ctx)

	for _, ch := range []<-chan SessionChange{ch1, ch2} {
		select {
		case change := <-ch:
			assert.Equal(t, current, change.NewPath)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for session change")
		}
	}
}
