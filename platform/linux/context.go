// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package linux

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/tklauser/go-sysconf"

	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/pkg/linux/pipewire"
)

type contextKey string

const (
	dbusSessionContextKey       contextKey = "sessionBus"
	dbusSystemContextKey        contextKey = "systemBus"
	clktckContextKey            contextKey = "clktck"
	boottimeContextKey          contextKey = "boottime"
	sessionPathContextKey       contextKey = "sessionPath"
	sessionTrackerContextKey    contextKey = "sessionTracker"
	sessionBusTrackerContextKey contextKey = "sessionBusTracker"
	desktopPortalContextKey     contextKey = "desktopPortal"
	pipewireContextKey          contextKey = "pipewire"
)

var (
	ErrInvalidCtx      = errors.New("invalid context")
	ErrNoSessionBus    = errors.New("no session bus connection in context")
	ErrNoSystemBus     = errors.New("no system bus connection in context")
	ErrNoDesktopPortal = errors.New("no desktop portal in context")
	ErrNoSessionPath   = errors.New("no session path in context")
)

var cfg Config

// Config contains general Linux system preferences. In most cases, these do not need to be set and the agent will
// auto-detect all values. On some systems, some values listed here will need to be explicitly set.
type Config struct {
	// Portal overrides the auto-detection of the appropriate desktop portal interface. It should only be set when the
	// auto-detection does not work. Value should be either `org.freedesktop.impl.portal.desktop.gtk` or
	// `org.freedesktop.impl.portal.desktop.kde`.
	Portal string `toml:"portal"`
}

func NewContext(ctx context.Context) context.Context {
	// Load the general Linux config values.
	if err := config.Load("linux", &cfg); err != nil {
		slog.Warn("Unable to load linux config from preferences.",
			slog.Any("error", err),
		)
	}
	// Add clock ticks value.
	if clktck, err := sysconf.Sysconf(sysconf.SC_CLK_TCK); err != nil {
		slog.Warn("Unable to add system clock ticks to context. Some sensors requring it may not be available",
			slog.Any("error", err),
		)
	} else {
		ctx = context.WithValue(ctx, clktckContextKey, clktck)
	}

	// Add boot time value.
	if boottime, err := getBootTime(); err != nil {
		slog.Warn("Unable to add boot time to context. Some sensors requring it may not be available",
			slog.Any("error", err),
		)
	} else {
		ctx = context.WithValue(ctx, boottimeContextKey, boottime)
	}

	// Add D-Bus system bus connection.
	if systemBus, err := dbusx.NewBus(ctx, dbusx.SystemBus); err != nil {
		slog.Warn("Unable to set up D-Bus system bus connection.", slog.Any("error", err))
	} else {
		ctx = context.WithValue(ctx, dbusSystemContextKey, systemBus)
		// Add a session tracker that keeps the user's graphical session path
		// up to date for the lifetime of the agent. The session may not exist
		// when the agent starts (e.g. it starts at boot before login) or may
		// come and go afterwards; the tracker watches systemd-logind and
		// notifies subscribers of changes.
		tracker := dbusx.NewSessionTracker(ctx, systemBus)
		ctx = context.WithValue(ctx, sessionTrackerContextKey, tracker)
		// Add the initial session path value. This is a snapshot of the state
		// at startup; consumers that need to react to session changes should
		// use the session tracker instead.
		if sessionPath, ok := tracker.Session(); ok {
			ctx = context.WithValue(ctx, sessionPathContextKey, sessionPath)
		} else {
			slog.Warn(
				"Unable to determine user session path from D-Bus. Some sensors requring it may not be available until a session appears.",
			)
		}
	}

	// Add the D-Bus session bus tracker. The session bus may not be available
	// when the agent starts (e.g. it starts at boot before any user logs in and
	// DBUS_SESSION_BUS_ADDRESS is not set), and the connection may be lost
	// later if the session bus daemon goes away. The tracker attempts the
	// initial connection, retries periodically until it succeeds, and watches
	// the connection for loss, notifying subscribers of changes. Consumers
	// that need the session bus should use CtxGetSessionBus (which returns the
	// live value) or subscribe to the tracker directly.
	sessionBusTracker := dbusx.NewSessionBusTracker(ctx)
	ctx = context.WithValue(ctx, sessionBusTrackerContextKey, sessionBusTracker)

	// Add the desktop portal holder. Portal detection is resolved
	// asynchronously, because auto-detection requires a session bus connection
	// which may not be available until a user logs in.
	portal := &portalHolder{}
	ctx = context.WithValue(ctx, desktopPortalContextKey, portal)
	go resolvePortal(ctx, sessionBusTracker, portal)

	if pipewire, err := pipewire.NewMonitor(ctx); err != nil {
		slog.Warn("Unable to set up pipewire monitor.",
			slog.Any("error", err),
		)
	} else {
		ctx = context.WithValue(ctx, pipewireContextKey, pipewire)
	}

	return ctx
}

func CtxGetClkTck(ctx context.Context) (int64, bool) {
	clktck, ok := ctx.Value(clktckContextKey).(int64)
	if !ok {
		return 0, false
	}

	return clktck, true
}

func CtxGetBoottime(ctx context.Context) (time.Time, bool) {
	boottime, ok := ctx.Value(boottimeContextKey).(time.Time)
	if !ok {
		return time.Now(), false
	}

	return boottime, true
}

// CtxGetDesktopPortal returns the detected desktop portal name and whether it
// has been resolved. Portal detection happens asynchronously after the context
// is created, because auto-detection requires a D-Bus session bus connection
// which may not be available until a user logs in. Consumers that need to
// react to the portal becoming available should poll or subscribe to the
// session bus tracker and re-check.
func CtxGetDesktopPortal(ctx context.Context) (string, bool) {
	holder, ok := ctx.Value(desktopPortalContextKey).(*portalHolder)
	if !ok {
		return "", false
	}

	portal := holder.get()

	return portal, portal != ""
}

func CtxGetSystemBus(ctx context.Context) (*dbusx.Bus, bool) {
	bus, ok := ctx.Value(dbusSystemContextKey).(*dbusx.Bus)
	if !ok {
		return bus, false
	}

	return bus, true
}

// CtxGetSessionBus returns the current D-Bus session bus connection and
// whether one is available. If a session bus tracker is present, it returns
// the live value from the tracker; otherwise it falls back to the session bus
// value resolved at startup. The session bus may not be available initially,
// or may come and go; consumers that need to react to those changes should
// subscribe to the session bus tracker instead of relying on this value.
func CtxGetSessionBus(ctx context.Context) (*dbusx.Bus, bool) {
	if tracker := CtxGetSessionBusTracker(ctx); tracker != nil {
		bus := tracker.Bus()

		return bus, bus != nil
	}

	bus, ok := ctx.Value(dbusSessionContextKey).(*dbusx.Bus)
	if !ok {
		return bus, false
	}

	return bus, bus != nil
}

// CtxGetSessionBusTracker returns the SessionBusTracker from the context,
// which tracks the D-Bus user session bus connection for the lifetime of the
// agent. The session bus may not be available initially, or the connection may
// be lost and re-established; consumers that need to react to those changes
// should subscribe to the tracker rather than relying on the current value.
func CtxGetSessionBusTracker(ctx context.Context) *dbusx.SessionBusTracker {
	tracker, ok := ctx.Value(sessionBusTrackerContextKey).(*dbusx.SessionBusTracker)
	if !ok {
		return nil
	}

	return tracker
}

// CtxGetSessionPath returns the user's current graphical session path and
// whether one exists. If a session tracker is present, it returns the live
// value from the tracker; otherwise it falls back to the session path value
// resolved at startup.
func CtxGetSessionPath(ctx context.Context) (string, bool) {
	if tracker := CtxGetSessionTracker(ctx); tracker != nil {
		return tracker.Session()
	}

	path, ok := ctx.Value(sessionPathContextKey).(string)
	if !ok {
		return path, false
	}

	return path, true
}

// CtxGetSessionTracker returns the SessionTracker from the context, which
// tracks the user's graphical session for the lifetime of the agent. The
// session may not be available initially, or may come and go; consumers that
// need to react to those changes should subscribe to the tracker rather than
// relying on the static session path value.
func CtxGetSessionTracker(ctx context.Context) *dbusx.SessionTracker {
	tracker, ok := ctx.Value(sessionTrackerContextKey).(*dbusx.SessionTracker)
	if !ok {
		return nil
	}

	return tracker
}

func CtxGetPipewireMonitor(ctx context.Context) (*pipewire.Monitor, bool) {
	monitor, ok := ctx.Value(pipewireContextKey).(*pipewire.Monitor)
	if !ok {
		return nil, false
	}

	return monitor, true
}
