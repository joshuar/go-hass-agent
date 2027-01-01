// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package linux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
)

const (
	UptimeFile = "/proc/uptime"
)

var (
	ErrDesktopPortalMissing = errors.New("no portal present")
	ErrUptimeInvalid        = errors.New("invalid uptime")
)

// portalRetryInterval is how often desktop portal detection is retried while
// the information needed for it (a D-Bus session bus connection) is not
// available.
const portalRetryInterval = 10 * time.Second

// portalHolder holds the detected desktop portal name. It is resolved
// asynchronously after the context is created, because auto-detection requires
// a D-Bus session bus connection which may not be available until a user logs
// in. Consumers read the current value via CtxGetDesktopPortal; an empty value
// means the portal has not been resolved yet.
type portalHolder struct {
	mu     sync.Mutex
	portal string
}

func (p *portalHolder) get() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.portal
}

func (p *portalHolder) set(portal string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.portal = portal
}

// resolvePortal resolves the desktop portal name and stores it in the holder.
// Detection based on the config or the XDG_CURRENT_DESKTOP environment
// variable works without a session bus, but auto-detection requires one. When
// the session bus is unavailable, detection is retried periodically until the
// context is canceled (i.e. agent shutdown).
func resolvePortal(ctx context.Context, tracker *dbusx.SessionBusTracker, holder *portalHolder) {
	for {
		if ctx.Err() != nil {
			return
		}

		var bus *dbusx.Bus
		if tracker != nil {
			bus = tracker.Bus()
		}

		if portal, err := findPortal(ctx, bus); err == nil && portal != "" {
			slog.Debug("Resolved desktop portal.", slog.String("portal", portal))
			holder.set(portal)

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(portalRetryInterval):
		}
	}
}

// findPortal is a helper function to work out which portal interface should be
// used for getting information on running apps. The bus is used for
// auto-detection when neither the config nor the XDG_CURRENT_DESKTOP
// environment variable provides the answer; it may be nil, in which case
// auto-detection fails with ErrDesktopPortalMissing.
func findPortal(ctx context.Context, bus *dbusx.Bus) (string, error) {
	// Use portal specified in config.
	if cfg.Portal != "" {
		return cfg.Portal, nil
	}

	switch desktop := os.Getenv("XDG_CURRENT_DESKTOP"); {
	case strings.Contains(desktop, "KDE"):
		return "org.freedesktop.impl.portal.desktop.kde", nil
	case strings.Contains(desktop, "GNOME"):
		return "org.freedesktop.impl.portal.desktop.gtk", nil
	default:
		// Query D-Bus to find the portal.
		if bus == nil {
			return "", ErrDesktopPortalMissing
		}
		names, err := dbusx.NewData[[]string](
			bus,
			"org.freedesktop.DBus",
			"/",
			"org.freedesktop.DBus.ListNames",
		).Fetch(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrDesktopPortalMissing, err)
		}
		if slices.Contains(names, "org.freedesktop.impl.portal.desktop.gtk") {
			return "org.freedesktop.impl.portal.desktop.gtk", nil
		}
		if slices.Contains(names, "org.freedesktop.impl.portal.desktop.kde") {
			return "org.freedesktop.impl.portal.desktop.kde", nil
		}
	}
	return "", ErrDesktopPortalMissing
}

func getBootTime() (time.Time, error) {
	data, err := os.Open(UptimeFile)
	if err != nil {
		return time.Now(), fmt.Errorf("unable to read uptime: %w", err)
	}
	defer data.Close()

	line := bufio.NewScanner(data)
	line.Split(bufio.ScanWords)

	if !line.Scan() {
		return time.Now(), ErrUptimeInvalid
	}

	uptimeValue, err := strconv.ParseFloat(line.Text(), 64)
	if err != nil {
		return time.Now(), ErrUptimeInvalid
	}

	uptime := time.Duration(uptimeValue * 1000000000)

	return time.Now().Add(-1 * uptime), nil
}
