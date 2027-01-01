// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package power

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/godbus/dbus/v5/introspect"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"

	mqtthass "github.com/joshuar/go-hass-anything/v12/pkg/hass"
	mqttapi "github.com/joshuar/go-hass-anything/v12/pkg/mqtt"
)

const (
	minBrightnessPc = 0
	maxBrightnessPc = 100

	backlightControlWorkerPrefID = controlsPrefPrefix + "backlight"
)

var ddcutilPath string

var findDDCUtil = sync.OnceValue(func() error {
	var err error
	ddcutilPath, err = exec.LookPath("ddcutil")
	if err != nil {
		return fmt.Errorf("find ddcutil executable: %w", err)
	}
	return nil
})

// brightnessControls holds the functions used to read and change the screen
// brightness.
type brightnessControls struct {
	getBrightness func(ctx context.Context, bus *dbusx.Bus) (int, error)
	setBrightness func(ctx context.Context, bus *dbusx.Bus, value int) error
	// dbus reports whether the controls require a D-Bus session bus
	// connection.
	dbus bool
}

type BacklightWorker struct {
	*models.WorkerMetadata

	tracker *dbusx.SessionBusTracker
	prefs   *workers.CommonWorkerPrefs

	Entity *mqtthass.NumberEntity[int]
	MsgCh  chan mqttapi.Msg

	// controls holds the active brightness control functions. It is set once
	// during setup (or asynchronously when a session bus becomes available),
	// and read by the state and command callbacks, so it is accessed via an
	// atomic pointer.
	controls atomic.Pointer[brightnessControls]

	desktop string
}

// NewBacklightControl creates an entity worker that can manipulate the screen backlight brightness.
func NewBacklightControl(ctx context.Context, device *mqtthass.Device) (*BacklightWorker, error) {
	defaultPrefs := &workers.CommonWorkerPrefs{}
	prefs, err := workers.LoadWorkerPreferences(backlightControlWorkerPrefID, defaultPrefs)
	if err != nil {
		return nil, fmt.Errorf("load preferences: %w", err)
	}

	if prefs.IsDisabled() {
		return nil, nil
	}

	desktop := os.Getenv("XDG_CURRENT_DESKTOP")
	switch {
	case strings.Contains(desktop, "GNOME"), strings.Contains(desktop, "KDE"):
	default:
		if err := findDDCUtil(); err != nil {
			return nil, fmt.Errorf("new backlight control: %w", linux.ErrUnsupportedDesktop)
		}
	}

	worker := &BacklightWorker{
		WorkerMetadata: models.SetWorkerMetadata("backlight", "Backlight (screen brightness)"),
		MsgCh:          make(chan mqttapi.Msg),
		desktop:        desktop,
		prefs:          prefs,
	}

	worker.tracker = linux.CtxGetSessionBusTracker(ctx)
	if worker.tracker == nil {
		return nil, linux.ErrNoSessionBus
	}

	switch {
	case strings.Contains(desktop, "KDE"):
		// KDE brightness controls are D-Bus based and require a session bus,
		// which may not be available when the agent starts (e.g. it starts at
		// boot before login) or may be lost later. Set the controls up once a
		// session bus connection is available, falling back to ddcutil if KDE
		// controls are not present, and monitor them for as long as the
		// connection lasts.
		go worker.setupDBusControls(ctx)
	default:
		// GNOME falls back to ddcutil, which does not need a session bus.
		if err := findDDCUtil(); err != nil {
			return nil, fmt.Errorf("new backlight control: %w", linux.ErrUnsupportedDesktop)
		}
		worker.controls.Store(&brightnessControls{
			getBrightness: getBrightnessDDCUtil,
			setBrightness: setBrightnessDDCUtil,
		})
		if err := worker.monitorBrightnessDDCUtil(ctx); err != nil {
			slogctx.FromCtx(ctx).Warn("Unable to monitor brightness.",
				slog.Any("error", err),
			)
		}
	}

	// Generate a number entity for the brightness control.
	worker.Entity = mqtthass.NewNumberEntity[int]().
		WithMin(minBrightnessPc).
		WithMax(maxBrightnessPc).
		WithStep(1).
		WithMode(mqtthass.NumberSlider).
		WithDetails(
			mqtthass.App(config.AppName+"_"+device.Name),
			mqtthass.Name("Screen brightness"),
			mqtthass.ID(device.Name+"_backlight"),
			mqtthass.DeviceInfo(device),
			mqtthass.Icon("mdi:brightness-percent"),
		).
		WithState(
			mqtthass.StateCallback(func(_ ...any) (json.RawMessage, error) {
				return worker.stateCallback(ctx)
			}),
			mqtthass.ValueTemplate("{{ value_json.value }}"),
			mqtthass.Units("%"),
		).
		WithCommand(
			mqtthass.CommandCallback(func(p *paho.Publish) {
				brightness, err := strconv.Atoi(string(p.Payload))
				if err != nil {
					slogctx.FromCtx(ctx).Warn("Could not parse screen brightness level.",
						slog.Any("error", err),
					)
					return
				}
				slogctx.FromCtx(ctx).Debug("Adjusting screen brightness.",
					slog.Int("brightness", brightness),
				)
				err = worker.controlCallback(ctx, brightness)
				if err != nil {
					slogctx.FromCtx(ctx).Warn("Could not adjust screen brightness.",
						slog.Any("error", err))
				}
			}),
		)

	// Publish the current display brightness.
	go worker.publishState(ctx)

	return worker, nil
}

// IsDisabled returns whether the backlight control worker has been disabled via preferences.
func (w *BacklightWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}

func (w *BacklightWorker) publishState(ctx context.Context) {
	msg, err := w.Entity.MarshalState()
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Unable to publish backlight state",
			slog.Any("error", err),
		)
	}
	if msg != nil {
		select {
		case <-ctx.Done():
		case w.MsgCh <- *msg:
		}
	}
}

// stateCallback is called when an MQTT message is published to get the current brightness.
func (w *BacklightWorker) stateCallback(ctx context.Context) (json.RawMessage, error) {
	controls := w.controls.Load()
	if controls == nil || controls.getBrightness == nil {
		return nil, errors.New("brightness controls not available")
	}

	bus, err := w.controlBus(ctx, controls)
	if err != nil {
		return nil, fmt.Errorf("get brightness: %w", err)
	}

	brightness, err := controls.getBrightness(ctx, bus)
	if err != nil {
		return nil, fmt.Errorf("get brightness: %w", err)
	}

	return json.RawMessage(`{ "value": ` + strconv.Itoa(brightness) + ` }`), nil
}

// controlCallback is called when an MQTT message is published to change the brightness.
func (w *BacklightWorker) controlCallback(ctx context.Context, value int) error {
	controls := w.controls.Load()
	if controls == nil || controls.setBrightness == nil {
		return errors.New("brightness controls not available")
	}

	bus, err := w.controlBus(ctx, controls)
	if err != nil {
		return fmt.Errorf("set brightness: %w", err)
	}

	if err := controls.setBrightness(ctx, bus, value); err != nil {
		return fmt.Errorf("set brightness: %w", err)
	}

	return nil
}

// controlBus returns the D-Bus session bus connection needed by the given
// brightness controls, or nil if they do not need one. The session bus may not
// be available when the agent starts (e.g. it starts at boot before login) or
// the connection may be lost later.
func (w *BacklightWorker) controlBus(ctx context.Context, controls *brightnessControls) (*dbusx.Bus, error) {
	if !controls.dbus {
		return nil, nil
	}

	bus, ok := linux.CtxGetSessionBus(ctx)
	if !ok {
		return nil, linux.ErrNoSessionBus
	}

	return bus, nil
}

// setupDBusControls sets up the KDE D-Bus brightness controls once a session
// bus connection is available, and monitors them for as long as the connection
// lasts. If the connection is lost, the setup is retried when a new connection
// is established, falling back to ddcutil if KDE controls are not present.
func (w *BacklightWorker) setupDBusControls(ctx context.Context) {
	w.tracker.Run(ctx, func(ctx context.Context, bus *dbusx.Bus) {
		if err := w.setupBrightnessControls(bus); err != nil {
			slogctx.FromCtx(ctx).Warn("Unable to set up brightness controls.",
				slog.Any("error", err),
			)

			return
		}

		w.watchBus(ctx, bus)
	})
}

// watchBus watches the given session bus for KDE brightness changes,
// publishing the state on each change. It blocks until the connection is lost
// or the context is canceled.
func (w *BacklightWorker) watchBus(ctx context.Context, bus *dbusx.Bus) {
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()

	triggerCh, err := dbusx.NewWatch(
		dbusx.MatchPath("/org/kde/Solid/PowerManagement/Actions/BrightnessControl"),
		dbusx.MatchInterface("org.kde.Solid.PowerManagement.Actions.BrightnessControl"),
		dbusx.MatchMembers("brightnessChanged"),
	).Start(watchCtx, bus)
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Could not watch brightness changes.",
			slog.Any("error", err),
		)

		return
	}

	slogctx.FromCtx(ctx).Debug("Monitoring screen brightness via KDE.")

	for {
		select {
		case <-watchCtx.Done():
			return
		case <-bus.Closed():
			slogctx.FromCtx(ctx).Debug("Session bus connection lost; stopped monitoring brightness.")

			return
		case <-triggerCh:
			w.publishState(ctx)
		}
	}
}

// setupBrightnessControls determines which brightness controls to use. If KDE
// D-Bus brightness controls are available, they are used; otherwise it falls
// back to ddcutil, which does not need a session bus connection.
func (w *BacklightWorker) setupBrightnessControls(bus *dbusx.Bus) error {
	if strings.Contains(w.desktop, "KDE") {
		introspection, err := dbusx.NewIntrospection(
			bus,
			"org.kde.Solid.PowerManagement",
			"/org/kde/Solid/PowerManagement/Actions/BrightnessControl",
		)
		if err != nil {
			return fmt.Errorf("introspect for KDE brightness controls: %w", err)
		}
		if slices.ContainsFunc(introspection.Interfaces, func(i introspect.Interface) bool {
			if i.Name == "org.kde.Solid.PowerManagement.Actions.BrightnessControl" {
				return slices.ContainsFunc(i.Methods, func(m introspect.Method) bool {
					return m.Name == "setBrightness"
				})
			}
			return false
		}) {
			w.controls.Store(&brightnessControls{
				getBrightness: getBrightnessKDE,
				setBrightness: setBrightnessKDE,
				dbus:          true,
			})

			return nil
		}
	}

	// TODO: find whatever documentation GNOME has on available D-Bus
	// brightness controls, and use them when available.
	if err := findDDCUtil(); err != nil {
		return fmt.Errorf("find ddcutil: %w", err)
	}
	w.controls.Store(&brightnessControls{
		getBrightness: getBrightnessDDCUtil,
		setBrightness: setBrightnessDDCUtil,
	})

	return nil
}

// setBrightnessKDE will use D-Bus to change the brightness on KDE desktops.
func setBrightnessKDE(ctx context.Context, bus *dbusx.Bus, value int) error {
	if err := dbusx.NewMethod(bus,
		"org.kde.Solid.PowerManagement",
		"/org/kde/Solid/PowerManagement/Actions/BrightnessControl",
		"org.kde.Solid.PowerManagement.Actions.BrightnessControl.setBrightness").
		Call(ctx, value*maxBrightnessPc); err != nil {
		return fmt.Errorf("set brightness from KDE: %w", err)
	}
	return nil
}

// getBrightnessKDE will fetch the current brightness using KDE D-Bus methods.
func getBrightnessKDE(_ context.Context, bus *dbusx.Bus) (int, error) {
	brightness, err := dbusx.GetData[int](bus,
		"/org/kde/Solid/PowerManagement/Actions/BrightnessControl",
		"org.kde.Solid.PowerManagement",
		"org.kde.Solid.PowerManagement.Actions.BrightnessControl.brightness")
	if err != nil {
		return 0, fmt.Errorf("get brightness from KDE: %w", err)
	}
	return brightness / maxBrightnessPc, nil
}

// setBrightnessDDCUtil will use the ddcutil program to set the brightness.
func setBrightnessDDCUtil(ctx context.Context, _ *dbusx.Bus, value int) error {
	if _, err := exec.CommandContext(ctx, ddcutilPath, "-t", "setvcp", "10", strconv.Itoa(value)).Output(); err != nil {
		return fmt.Errorf("ddcutil setvcp 10: %w", err)
	}
	return nil
}

// getBrightnessDDCUtil will use the ddcutil program to get the brightness.
func getBrightnessDDCUtil(ctx context.Context, _ *dbusx.Bus) (int, error) {
	output, err := exec.CommandContext(ctx, ddcutilPath, "-t", "getvcp", "10").Output()
	if err != nil {
		return 0, fmt.Errorf("ddcutil getvcp 10: %w", err)
	}

	values := strings.Split(string(output), " ")
	if len(values) < 3 { //nolint:mnd // valid ddcutil output should have 3 values.
		return 0, errors.New("invalid ddcutil output")
	}
	b, err := strconv.Atoi(values[3])
	if err != nil {
		return 0, fmt.Errorf("ddcutil getvcp 10: %w", err)
	}

	return b, nil
}

// monitorBrightnessDDCUtil will monitor brightness changes by polling with ddcutil on an interval. Not very efficient
// and not real time, but works on any system with ddcutil installed...
func (w *BacklightWorker) monitorBrightnessDDCUtil(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)

	go func() {
		for {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case <-ticker.C:
				w.publishState(ctx)
			}
		}
	}()

	slogctx.FromCtx(ctx).Debug("Monitoring screen brightness by polling with ddcutil, every minute.")
	return nil
}
