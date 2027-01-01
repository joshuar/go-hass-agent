// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

//revive:disable:unused-receiver
package power

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

const (
	screenLockedIcon      = "mdi:eye-lock"
	screenUnlockedIcon    = "mdi:eye-lock-open"
	screenLockUnknownIcon = "mdi:lock-alert"
)

var _ workers.EntityWorker = (*screenLockWorker)(nil)

func newScreenlockSensor(ctx context.Context, value bool) models.Entity {
	return models.NewSensor(
		ctx,
		models.WithName("Screen Lock"),
		models.WithID("screen_lock"),
		models.AsTypeBinarySensor(),
		models.WithDeviceClass(models.BinaryClassLock),
		models.WithIcon(screenLockIcon(value)),
		models.WithState(
			!value,
		), // For device class BinarySensorDeviceClassLock: On means open (unlocked), Off means closed (locked).
		models.WithDataSourceAttribute(linux.DataSrcDBus),
		models.AsRetryableRequest(true),
		models.AsBuffered(true),
	)
}

func screenLockIcon(value bool) string {
	switch value {
	case true:
		return screenLockedIcon
	default:
		return screenUnlockedIcon
	}
}

type screenLockWorker struct {
	*models.WorkerMetadata

	bus     *dbusx.Bus
	tracker *dbusx.SessionTracker
	prefs   *workers.CommonWorkerPrefs
}

func NewScreenLockWorker(ctx context.Context) (workers.EntityWorker, error) {
	worker := &screenLockWorker{
		WorkerMetadata: models.SetWorkerMetadata("screen_lock", "Screen lock"),
	}

	var ok bool

	worker.bus, ok = linux.CtxGetSystemBus(ctx)
	if !ok {
		return worker, fmt.Errorf("get system bus: %w", linux.ErrNoSystemBus)
	}

	// The session tracker keeps the user's graphical session path up to date
	// for the lifetime of the agent. The session may not be available when the
	// agent starts (e.g. it starts at boot before login) or may come and go
	// afterwards. When there is no session, the desktop is not accessible, so
	// the screen is reported as locked; when a session appears, the worker
	// attaches to it and reports the actual lock state.
	worker.tracker = linux.CtxGetSessionTracker(ctx)

	defaultPrefs := &workers.CommonWorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(sensorsPrefPrefix+"screen_lock", defaultPrefs)
	if err != nil {
		return worker, fmt.Errorf("load preferences: %w", err)
	}

	return worker, nil
}

func (w *screenLockWorker) Start(ctx context.Context) (<-chan models.Entity, error) {
	// Without a session tracker (which requires a system bus connection), we
	// can't determine or watch the session at all.
	if w.tracker == nil {
		return nil, fmt.Errorf("no session tracker: %w", linux.ErrNoSessionPath)
	}

	sensorCh := make(chan models.Entity)

	// wg tracks every goroutine that may send on sensorCh (session watchers
	// and asynchronous sends). sensorCh is only closed once all of them have
	// finished, so no send can ever occur on a closed channel. All wg.Add
	// calls happen synchronously in this goroutine or in goroutines it
	// directly spawns, so no Add can race with the Wait calls below.
	var wg sync.WaitGroup

	// send asynchronously emits a screen lock sensor with the given lock
	// state. Sending asynchronously keeps Start non-blocking: the consumer of
	// sensorCh only starts reading after Start returns.
	send := func(locked bool) {
		wg.Add(1)

		go func() {
			defer wg.Done()

			select {
			case sensorCh <- newScreenlockSensor(ctx, locked):
			case <-ctx.Done():
			}
		}()
	}

	// shutdown tears down the current session watch, waits for all senders to
	// finish, and closes the sensor channel exactly once.
	shutdown := func(cancelWatch func()) {
		if cancelWatch != nil {
			cancelWatch()
		}

		wg.Wait()
		close(sensorCh)
	}

	// A per-session cancel function so the watch for the previous session can
	// be torn down when the session changes.
	var cancelWatch func()

	// Start watching the current session, if there is one.
	if sessionPath, ok := w.tracker.Session(); ok {
		cancelWatch = w.watchSession(ctx, sessionPath, sensorCh, &wg)
	} else {
		// No graphical session: the desktop is not accessible, so report the
		// screen as locked. The session tracker below will notify us when a
		// session appears or changes.
		slogctx.FromCtx(ctx).Debug("No graphical session, screen lock will be reported as locked.")
		send(true)
	}

	go func() {
		changeCh, unsubscribe := w.tracker.Subscribe()
		defer unsubscribe()

		for {
			select {
			case <-ctx.Done():
				unsubscribe()
				shutdown(cancelWatch)

				return
			case change, ok := <-changeCh:
				if !ok {
					// The tracker shut down (agent shutdown); finish up.
					shutdown(cancelWatch)

					return
				}

				// Tear down the watch on the previous session, if any.
				if cancelWatch != nil {
					cancelWatch()
					cancelWatch = nil
				}

				if change.NewPath == "" {
					// The session went away: the desktop is no longer
					// accessible, so report the screen as locked.
					slogctx.FromCtx(ctx).Debug("User session ended, screen lock will be reported as locked.")
					send(true)

					continue
				}

				// A session appeared or changed: attach to it and report its
				// actual lock state.
				slogctx.FromCtx(ctx).Debug("User session available, watching for screen lock events.",
					slog.String("session", change.NewPath))
				cancelWatch = w.watchSession(ctx, change.NewPath, sensorCh, &wg)
			}
		}
	}()

	return sensorCh, nil
}

// watchSession watches the given session for screen lock changes and sends
// sensor updates over sensorCh. It returns a cancel function that stops the
// watch; the caller must call it when the session changes or the worker shuts
// down. It never closes sensorCh; the worker owns that channel's lifecycle.
func (w *screenLockWorker) watchSession(
	ctx context.Context,
	sessionPath string,
	sensorCh chan<- models.Entity,
	wg *sync.WaitGroup,
) context.CancelFunc {
	watchCtx, cancel := context.WithCancel(ctx)

	wg.Add(1)

	go func() {
		defer wg.Done()

		triggerCh, err := dbusx.NewWatch(
			dbusx.MatchPath(sessionPath),
			dbusx.MatchMembers(sessionLockSignal, sessionUnlockSignal, sessionLockedProp, "PropertiesChanged"),
		).Start(watchCtx, w.bus)
		if err != nil {
			slogctx.FromCtx(watchCtx).Warn("Could not watch screen lock for session.",
				slog.String("session", sessionPath),
				slog.Any("error", err))
			cancel()

			return
		}

		lockState, err := dbusx.NewProperty[bool](
			w.bus,
			sessionPath,
			loginBaseInterface,
			sessionInterface+"."+sessionLockedProp,
		).Get()
		if err != nil {
			// The session may have just gone away, in which case the session
			// tracker will notify us of the change. Log and give up on this
			// session rather than reporting a possibly wrong state.
			slogctx.FromCtx(watchCtx).Debug("Could not get screen lock state for session.",
				slog.String("session", sessionPath),
				slog.Any("error", err))
			cancel()

			return
		}

		// Send an initial update for this session.
		select {
		case sensorCh <- newScreenlockSensor(watchCtx, lockState):
		case <-watchCtx.Done():
			return
		}

		for {
			select {
			case <-watchCtx.Done():
				return
			case event := <-triggerCh:
				var (
					lockState bool
					changed   bool
					err       error
				)

				switch event.Signal {
				case dbusx.PropChangedSignal:
					changed, lockState, err = dbusx.HasPropertyChanged[bool](event.Content, sessionLockedProp)
					switch {
					case err != nil:
						slogctx.FromCtx(watchCtx).Debug("Could not parse received D-Bus signal.", slog.Any("error", err))
					case changed:
						select {
						case sensorCh <- newScreenlockSensor(watchCtx, lockState):
						case <-watchCtx.Done():
							return
						}
					}
				case sessionLockSignal:
					select {
					case sensorCh <- newScreenlockSensor(watchCtx, true):
					case <-watchCtx.Done():
						return
					}
				case sessionUnlockSignal:
					select {
					case sensorCh <- newScreenlockSensor(watchCtx, false):
					case <-watchCtx.Done():
						return
					}
				}
			}
		}
	}()

	return cancel
}

func (w *screenLockWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}
