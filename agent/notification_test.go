// Copyright 2027 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshuar/go-hass-agent/hass/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWebsocket is a websocketConnector that records when each connection
// starts and ends. lifetimeFor decides, per connection number, how long the
// connection stays open before the notification channel is closed; zero
// means it closes immediately.
type fakeWebsocket struct {
	mu          sync.Mutex
	attempts    []time.Time
	ends        []time.Time
	lifetimeFor func(n int) time.Duration
}

func (f *fakeWebsocket) Connect(_ context.Context) (chan api.WebsocketNotification, error) {
	f.mu.Lock()
	n := len(f.attempts)
	f.attempts = append(f.attempts, time.Now())
	f.mu.Unlock()

	lifetime := time.Duration(0)
	if f.lifetimeFor != nil {
		lifetime = f.lifetimeFor(n)
	}

	ch := make(chan api.WebsocketNotification)

	finish := func() {
		f.mu.Lock()
		f.ends = append(f.ends, time.Now())
		f.mu.Unlock()

		close(ch)
	}

	if lifetime > 0 {
		time.AfterFunc(lifetime, finish)
	} else {
		finish()
	}

	return ch, nil
}

func (f *fakeWebsocket) Listen() {}

func (f *fakeWebsocket) connectTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]time.Time(nil), f.attempts...)
}

func (f *fakeWebsocket) endTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]time.Time(nil), f.ends...)
}

// waitFor waits until the fake has recorded the given number of connection
// starts and ends, or fails the test.
func waitFor(t *testing.T, ws *fakeWebsocket, attempts, ends int) {
	t.Helper()

	require.Eventually(t, func() bool {
		return len(ws.connectTimes()) >= attempts && len(ws.endTimes()) >= ends
	}, 60*time.Second, 5*time.Millisecond,
		"worker didn't reach %d connects / %d ends", attempts, ends)
}

// TestRunNotificationWorker_BacksOffOnFastDisconnect verifies that a
// connection which dies immediately doesn't cause the worker to reconnect
// in a tight loop (issue #1036): each successive reconnect waits longer,
// with at least the minimum delay of the exponential backoff sequence.
func TestRunNotificationWorker_BacksOffOnFastDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ws := &fakeWebsocket{}
	done := make(chan struct{})

	go func() {
		(&Agent{}).runNotificationWorker(ctx, ws)
		close(done)
	}()

	waitFor(t, ws, 3, 3)

	times := ws.connectTimes()
	// The backoff starts at 500ms with 50% randomisation, so the first gap
	// is at least 250ms and the second at least 375ms; the bounds below add
	// margin for scheduling jitter on a loaded machine.
	assert.GreaterOrEqual(t, times[1].Sub(times[0]), 200*time.Millisecond,
		"reconnected without backing off")
	assert.GreaterOrEqual(t, times[2].Sub(times[1]), 300*time.Millisecond,
		"backoff didn't grow")

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker didn't stop after context cancellation")
	}
}

// TestRunNotificationWorker_ResetsBackoffAfterHealthyConnection verifies
// that a connection which lasts long enough to count as healthy resets the
// backoff: after it, the next fast disconnect waits only the initial
// interval again, not an accumulated one.
func TestRunNotificationWorker_ResetsBackoffAfterHealthyConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Four fast disconnects to grow the backoff, then a connection
		// that stays open long enough to count as healthy, then another
		// fast disconnect whose reconnect delay shows whether the backoff
		// was reset.
		const fastDisconnects = 4

		ws := &fakeWebsocket{
			lifetimeFor: func(n int) time.Duration {
				if n == fastDisconnects {
					return minConnectionLifetime + time.Second
				}

				return 0
			},
		}

		done := make(chan struct{})

		go func() {
			(&Agent{}).runNotificationWorker(ctx, ws)
			close(done)
		}()

		// Connections 0-3 fail fast; connection 4 (the healthy one) stays
		// open; connection 5 fails fast again; the delay before connection
		// 6 shows whether the backoff was reset.
		waitFor(t, ws, fastDisconnects+3, fastDisconnects+2)

		times := ws.connectTimes()
		ends := ws.endTimes()

		healthyStart := times[fastDisconnects]
		healthyEnd := ends[fastDisconnects]

		// The healthy connection must have lasted long enough to count.
		assert.GreaterOrEqual(t, healthyEnd.Sub(healthyStart), minConnectionLifetime)

		// The backoff delay after connection 5 had grown to the 5th
		// interval (500ms * 1.5^4 ≈ 2.5s, so ≥1.25s even with
		// randomisation). A reset means the delay is just the initial
		// interval: 500ms ± 50%, i.e. ≤750ms. The two ranges don't
		// overlap, so this assertion tells the cases apart.
		gapAfterFastDisconnect := times[fastDisconnects+2].Sub(times[fastDisconnects+1])
		assert.LessOrEqual(t, gapAfterFastDisconnect, 750*time.Millisecond,
			"backoff wasn't reset by the healthy connection")

		cancel()
		<-done
	})
}
