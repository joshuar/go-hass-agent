// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package power

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/eclipse/paho.golang/paho"
	mqtthass "github.com/joshuar/go-hass-anything/v12/pkg/hass"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
	"github.com/joshuar/go-hass-agent/validation"
)

const (
	screenLockControlsWorkerPrefID = controlsPrefPrefix + "screen_lock_controls"
)

type screenLockControlsWorker struct {
	prefs *workers.CommonWorkerPrefs
}

// screenControlCommand represents the D-Bus and MQTT Button Entity information
// for a screen lock control. This information is used to derive the appropriate
// D-Bus call and MQTT button entity config.
type screenControlCommand struct {
	bus    *dbusx.Bus `validate:"required"`
	name   string     `validate:"required"`
	id     string     `validate:"required"`
	icon   string     `validate:"required"`
	intr   string     `validate:"required"`
	path   string
	method string `validate:"required"`
	args   string

	// tracker, when set, marks the command as targeting the user's current
	// graphical session. The session path is resolved when the command is
	// executed, because the session may not be available when the controls
	// are created (e.g. the agent starts at boot before login) and may come
	// and go afterwards.
	tracker *dbusx.SessionTracker
}

// execute represents the D-Bus method call to execute the screen control.
func (c *screenControlCommand) execute(ctx context.Context) error {
	path := c.path
	if c.tracker != nil {
		sessionPath, ok := c.tracker.Session()
		if !ok {
			return fmt.Errorf("no graphical session available for control %s", c.name)
		}

		path = sessionPath
	}

	if path == "" {
		return fmt.Errorf("screen control command %s has no D-Bus path", c.name)
	}

	var err error
	if c.args != "" {
		err = dbusx.NewMethod(c.bus, c.intr, path, c.method).Call(ctx, c.args)
	} else {
		err = dbusx.NewMethod(c.bus, c.intr, path, c.method).Call(ctx)
	}
	if err != nil {
		return fmt.Errorf("failed to issuse screen control commands %s: %w", c.name, err)
	}

	return nil
}

// setupCommands will generate the appropriate screen control commands based on
// the desktop environment. Some environments can use systemd-logind which
// provides lock and unlock methods while others implement the older
// xscreensaver lock method. The logind commands resolve the user's session
// path at execution time via the session tracker, so the controls can be
// created even when no graphical session exists yet (e.g. the agent starts at
// boot before login) and keep working as sessions come and go.
func setupCommands(
	ctx context.Context,
	tracker *dbusx.SessionTracker,
	systemBus *dbusx.Bus,
	device *mqtthass.Device,
) ([]*screenControlCommand, error) {
	var commands []*screenControlCommand

	desktop := os.Getenv("XDG_CURRENT_DESKTOP")

	// Determine the user's current graphical session, if any.
	var sessionPath string
	if tracker != nil {
		sessionPath, _ = tracker.Session()
	} else {
		sessionPath, _ = systemBus.GetSessionPath()
	}

	// Use dbus Introspection to check if systemd-logind is available.
	useSystemdLogind := false
	if sessionPath != "" {
		if _, err := dbusx.NewIntrospection(systemBus, loginBaseInterface, sessionPath); err == nil {
			useSystemdLogind = true
		}
	} else if _, err := dbusx.NewIntrospection(systemBus, loginBaseInterface, loginBasePath); err == nil {
		// No graphical session yet, but systemd-logind is running. Offer the
		// logind controls anyway; they resolve the session path when executed
		// and report an error if no session is available at that time.
		useSystemdLogind = true
	}

	switch {
	case useSystemdLogind:
		// KDE and Gnome can use systemd-logind session lock/unlock on the
		// system bus.
		commands = append(commands,
			&screenControlCommand{
				name:    "Lock Session",
				id:      device.Name + "_lock_session",
				icon:    screenLockedIcon,
				intr:    loginBaseInterface,
				method:  sessionInterface + ".Lock",
				bus:     systemBus,
				tracker: tracker,
			},
			&screenControlCommand{
				name:    "Unlock Session",
				id:      device.Name + "_unlock_session",
				icon:    screenUnlockedIcon,
				intr:    loginBaseInterface,
				method:  sessionInterface + ".Unlock",
				bus:     systemBus,
				tracker: tracker,
			},
		)
	case strings.Contains(desktop, "XFCE"):
		// Xfce implements the screensaver methods on the session bus.
		sessionBus, ok := linux.CtxGetSessionBus(ctx)
		if !ok {
			return nil, linux.ErrNoSessionBus
		}
		commands = append(commands,
			&screenControlCommand{
				name:   "Activate Screensaver",
				id:     device.Name + "_activate_screensaver",
				icon:   screenLockedIcon,
				intr:   "org.xfce.ScreenSaver",
				path:   "/",
				method: "org.xfce.ScreenSaver.Lock",
				bus:    sessionBus,
			},
		)
	case strings.Contains(desktop, "Cinnamon"):
		// Cinnamon implements the screensaver methods on the session bus.
		sessionBus, ok := linux.CtxGetSessionBus(ctx)
		if !ok {
			return nil, linux.ErrNoSessionBus
		}
		commands = append(commands,
			&screenControlCommand{
				name:   "Activate Screensaver",
				id:     device.Name + "_activate_screensaver",
				icon:   screenLockedIcon,
				intr:   "org.cinnamon.ScreenSaver",
				path:   "/org/cinnamon/ScreenSaver",
				method: "org.cinnamon.ScreenSaver.Lock",
				bus:    sessionBus,
				args:   "Locked by " + config.AppName,
			},
		)
	default:
		return nil, linux.ErrUnsupportedDesktop
	}

	return commands, nil
}

// NewScreenLockControl is called by the OS controller of the agent to generate
// MQTT button entities for the screen lock controls.
func NewScreenLockControl(ctx context.Context, device *mqtthass.Device) ([]*mqtthass.ButtonEntity, error) {
	var err error

	worker := &screenLockControlsWorker{}

	defaultPrefs := &workers.CommonWorkerPrefs{}
	worker.prefs, err = workers.LoadWorkerPreferences(screenLockControlsWorkerPrefID, defaultPrefs)
	if err != nil {
		return nil, fmt.Errorf("load screen lock control preferences: %w", err)
	}

	if worker.prefs.IsDisabled() {
		return nil, nil
	}

	// Retrieve the D-Bus system bus. Needed by some controls. The session
	// bus is only retrieved by the controls that need it (XFCE and Cinnamon).
	systemBus, ok := linux.CtxGetSystemBus(ctx)
	if !ok {
		return nil, fmt.Errorf("get system bus: %w", linux.ErrNoSystemBus)
	}

	// The session tracker keeps the user's graphical session path up to date
	// for the lifetime of the agent, so the logind controls can resolve the
	// current session when they are executed rather than when they are
	// created. It may be nil (no system bus), though that is handled above.
	tracker := linux.CtxGetSessionTracker(ctx)

	// Decorate a logger for this controller.
	logger := slogctx.FromCtx(ctx).WithGroup("screensaver_control")

	commands, err := setupCommands(ctx, tracker, systemBus, device)
	if err != nil {
		return nil, fmt.Errorf("set up screen control commands: %w", err)
	}

	buttons := make([]*mqtthass.ButtonEntity, 0, len(commands))

	for _, command := range commands {
		buttons = append(buttons,
			mqtthass.NewButtonEntity().
				WithDetails(
					mqtthass.App(config.AppName+"_"+device.Name),
					mqtthass.Name(command.name),
					mqtthass.ID(command.id),
					mqtthass.DeviceInfo(device),
					mqtthass.Icon(command.icon),
				).
				WithCommand(
					mqtthass.CommandCallback(func(_ *paho.Publish) {
						if err := validation.ValidateStruct(command); err != nil {
							logger.Error("Screen control command is invalid.",
								slog.Any("error", err),
							)
						} else {
							if err := command.execute(ctx); err != nil {
								logger.Error("Could not execute screen control command.",
									slog.String("name", command.name),
									slog.String("path", command.path),
									slog.String("interface", command.intr),
									slog.String("method", command.method),
									slog.Any("error", err))
							}
						}
					}),
				),
		)
	}

	return buttons, nil
}
