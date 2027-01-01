// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package desktop

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/mandykoh/prism/srgb"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

var _ workers.EntityWorker = (*settingsWorker)(nil)

const (
	portalInterface         = "org.freedesktop.portal"
	desktopPortalPath       = "/org/freedesktop/portal/desktop"
	desktopPortalInterface  = portalInterface + ".Desktop"
	settingsPortalInterface = portalInterface + ".Settings"
	settingsChangedSignal   = "SettingChanged"
	colorSchemeProp         = "color-scheme"
	accentColorProp         = "accent-color"

	unknownValue = "Unknown"
)

const (
	darkTheme  desktopColorScheme = 1
	lightTheme desktopColorScheme = 2
)

type desktopColorScheme uint32

type settingsWorker struct {
	*models.WorkerMetadata

	tracker *dbusx.SessionBusTracker
	prefs   *WorkerPrefs
}

func (w *settingsWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}

func (w *settingsWorker) Start(ctx context.Context) (<-chan models.Entity, error) {
	if w.tracker == nil {
		return nil, linux.ErrNoSessionBus
	}

	sensorCh := make(chan models.Entity)

	go func() {
		defer close(sensorCh)

		// Watch for desktop settings changes for as long as a session bus
		// connection is available, restarting whenever the connection is
		// re-established.
		w.tracker.Run(ctx, func(ctx context.Context, bus *dbusx.Bus) {
			w.watchBus(ctx, bus, sensorCh)
		})
	}()

	return sensorCh, nil
}

// watchBus watches the given session bus for desktop settings changes,
// sending sensor updates to sensorCh. It blocks until the connection is lost
// or the context is canceled.
func (w *settingsWorker) watchBus(ctx context.Context, bus *dbusx.Bus, sensorCh chan<- models.Entity) {
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()

	triggerCh, err := dbusx.NewWatch(
		dbusx.MatchPath(desktopPortalPath),
		dbusx.MatchInterface(settingsPortalInterface),
		dbusx.MatchMembers(settingsChangedSignal),
	).Start(watchCtx, bus)
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Could not watch desktop settings.", slog.Any("error", err))

		return
	}

	// Send an initial update.
	for _, s := range w.generateSensors(watchCtx, bus) {
		select {
		case <-watchCtx.Done():
			return
		case sensorCh <- s:
		}
	}

	for {
		select {
		case <-watchCtx.Done():
			return
		case <-bus.Closed():
			slogctx.FromCtx(ctx).Debug("Session bus connection lost; stopped watching desktop settings.")

			return
		case event, ok := <-triggerCh:
			if !ok {
				return
			}
			if !strings.Contains(event.Signal, settingsChangedSignal) {
				continue
			}
			switch prop, value := extractProp(event.Content); prop {
			case colorSchemeProp:
				scheme, icon := parseColorScheme(value)
				select {
				case <-watchCtx.Done():
					return
				case sensorCh <- newColorSchemeSensor(ctx, scheme, icon):
				}
			case accentColorProp:
				select {
				case <-watchCtx.Done():
					return
				case sensorCh <- newAccentColorSensor(ctx, parseAccentColor(value)):
				}
			}
		}
	}
}

func (w *settingsWorker) generateSensors(ctx context.Context, bus *dbusx.Bus) []models.Entity {
	sensors := make([]models.Entity, 0, 2) //nolint:mnd // only two sensors for now.

	// Accent Color Sensor.
	if value, err := w.getProp(bus, accentColorProp); err != nil {
		slogctx.FromCtx(ctx).Warn("Could not retrieve accent color property", slog.Any("error", err))
	} else {
		sensors = append(sensors, newAccentColorSensor(ctx, parseAccentColor(value)))
	}

	// Color Theme Sensor.
	if value, err := w.getProp(bus, colorSchemeProp); err != nil {
		slogctx.FromCtx(ctx).Warn("Could not retrieve color scheme property", slog.Any("error", err))
	} else {
		scheme, icon := parseColorScheme(value)
		sensors = append(sensors, newColorSchemeSensor(ctx, scheme, icon))
	}

	return sensors
}

func (w *settingsWorker) getProp(bus *dbusx.Bus, prop string) (dbus.Variant, error) {
	value, err := dbusx.GetData[dbus.Variant](bus,
		desktopPortalPath,
		desktopPortalInterface,
		settingsPortalInterface+".Read",
		"org.freedesktop.appearance",
		prop)
	if err != nil {
		return dbus.Variant{}, fmt.Errorf("could not retrieve desktop property %s from D-Bus: %w", prop, err)
	}

	return value, nil
}

// NewDesktopWorker creates a worker to track desktop settings changes.
func NewDesktopWorker(ctx context.Context) (workers.EntityWorker, error) {
	worker := &settingsWorker{
		WorkerMetadata: models.SetWorkerMetadata("desktop_settings", "Desktop settings"),
	}

	// The session bus may not be available when the agent starts (e.g. it
	// starts at boot before login) or the connection may be lost later, so it
	// is waited for in Start rather than required here.
	worker.tracker = linux.CtxGetSessionBusTracker(ctx)
	if worker.tracker == nil {
		return worker, linux.ErrNoSessionBus
	}

	defaultPrefs := &WorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(prefPrefix+"desktop_settings_sensors", defaultPrefs)
	if err != nil {
		return worker, fmt.Errorf("load preferences: %w", err)
	}

	return worker, nil
}

func parseColorScheme(value dbus.Variant) (string, string) {
	scheme, err := dbusx.VariantToValue[desktopColorScheme](value)
	if err != nil {
		return unknownValue, "mdi:theme-light-dark"
	}

	switch scheme {
	case darkTheme:
		return "dark", "mdi:weather-night"
	case lightTheme:
		return "light", "mdi:weather-sunny"
	default:
		return unknownValue, "mdi:theme-light-dark"
	}
}

func parseAccentColor(value dbus.Variant) string {
	values, err := dbusx.VariantToValue[[]any](value)
	if err != nil {
		return "Unknown"
	}

	rgb := make([]uint8, 3) //nolint:mnd // rgb is three values.

	for color, v := range values {
		val, ok := v.(float64)
		if !ok {
			continue
		}

		rgb[color] = srgb.To8Bit(float32(val))
	}

	return fmt.Sprintf("#%02x%02x%02x", rgb[0], rgb[1], rgb[2])
}

func extractProp(event []any) (string, dbus.Variant) {
	var ok bool

	prop, ok := event[1].(string)
	if !ok {
		return "", dbus.Variant{}
	}

	value, ok := event[2].(dbus.Variant)
	if !ok {
		return "", dbus.Variant{}
	}

	return prop, value
}

func newColorSchemeSensor(ctx context.Context, scheme, icon string) models.Entity {
	return models.NewSensor(ctx,
		models.WithName("Desktop Color Scheme"),
		models.WithID("desktop_color_scheme"),
		models.AsDiagnostic(),
		models.WithIcon(icon),
		models.WithState(scheme),
		models.WithDataSourceAttribute(linux.DataSrcDBus),
	)
}

func newAccentColorSensor(ctx context.Context, value string) models.Entity {
	return models.NewSensor(ctx,
		models.WithName("Desktop Accent Color"),
		models.WithID("desktop_accent_color"),
		models.AsDiagnostic(),
		models.WithIcon("mdi:palette"),
		models.WithState(value),
		models.WithDataSourceAttribute(linux.DataSrcDBus),
	)
}
