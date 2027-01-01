// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package desktop

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/godbus/dbus/v5"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

var _ workers.EntityWorker = (*appsWorker)(nil)

const (
	appStateDBusMethod    = "org.freedesktop.impl.portal.Background.GetAppState"
	appStateDBusPath      = "/org/freedesktop/portal/desktop"
	appStateDBusInterface = "org.freedesktop.impl.portal.Background"

	activeAppsIcon = "mdi:application"
	activeAppsName = "Active App"
	activeAppsID   = "active_app"

	portalWaitInterval = 5 * time.Second

	runningAppsIcon  = "mdi:apps"
	runningAppsUnits = "apps"
	runningAppsName  = "Running Apps"
	runningAppsID    = "running_apps"
)

type appsWorker struct {
	*models.WorkerMetadata

	tracker          *dbusx.SessionBusTracker
	runningApp       string
	totalRunningApps int
	prefs            *WorkerPrefs
}

// NewAppStateWorker creates a worker for tracking application states (i.e., number of running and current active apps).
func NewAppStateWorker(ctx context.Context) (workers.EntityWorker, error) {
	worker := &appsWorker{
		WorkerMetadata: models.SetWorkerMetadata("running_apps", "Running apps"),
	}

	// The session bus and the desktop portal may not be available when the
	// agent starts (e.g. it starts at boot before login, and portal
	// auto-detection requires a session bus), so both are waited for in Start
	// rather than required here.
	worker.tracker = linux.CtxGetSessionBusTracker(ctx)
	if worker.tracker == nil {
		return worker, linux.ErrNoSessionBus
	}

	defaultPrefs := &WorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(prefPrefix+"app_sensors", defaultPrefs)
	if err != nil {
		return worker, fmt.Errorf("load preferences: %w", err)
	}

	return worker, nil
}

func (w *appsWorker) Start(ctx context.Context) (<-chan models.Entity, error) {
	if w.tracker == nil {
		return nil, linux.ErrNoSessionBus
	}

	sensorCh := make(chan models.Entity)

	go func() {
		defer close(sensorCh)

		// Watch for app state changes for as long as a session bus connection
		// is available, restarting whenever the connection is re-established.
		w.tracker.Run(ctx, func(ctx context.Context, bus *dbusx.Bus) {
			w.watchBus(ctx, bus, sensorCh)
		})
	}()

	return sensorCh, nil
}

// watchBus watches the given session bus for running applications changes,
// sending sensor updates to sensorCh. It blocks until the connection is lost
// or the context is canceled.
func (w *appsWorker) watchBus(ctx context.Context, bus *dbusx.Bus, sensorCh chan<- models.Entity) {
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()

	// The portal destination may not be resolved yet, because portal
	// auto-detection requires a session bus and happens asynchronously. Wait
	// for it to become available.
	portal, ok := w.waitPortal(watchCtx, bus)
	if !ok {
		return
	}

	triggerCh, err := dbusx.NewWatch(
		dbusx.MatchPath(appStateDBusPath),
		dbusx.MatchInterface(appStateDBusInterface),
		dbusx.MatchMembers("RunningApplicationsChanged"),
	).Start(watchCtx, bus)
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Could not watch app states.", slog.Any("error", err))

		return
	}

	// Send an initial update.
	w.sendSensors(watchCtx, bus, portal, sensorCh)

	// Listen for and process updates from D-Bus.
	for {
		select {
		case <-watchCtx.Done():
			return
		case <-bus.Closed():
			slogctx.FromCtx(ctx).Debug("Session bus connection lost; stopped watching app states.")

			return
		case _, ok := <-triggerCh:
			if !ok {
				return
			}
			w.sendSensors(watchCtx, bus, portal, sensorCh)
		}
	}
}

// waitPortal waits for the desktop portal to be resolved, returning its name.
// It returns false if the context is canceled or the bus connection is lost
// first.
func (w *appsWorker) waitPortal(ctx context.Context, bus *dbusx.Bus) (string, bool) {
	ticker := time.NewTicker(portalWaitInterval)
	defer ticker.Stop()

	for {
		if portal, ok := linux.CtxGetDesktopPortal(ctx); ok {
			return portal, true
		}

		select {
		case <-ctx.Done():
			return "", false
		case <-bus.Closed():
			return "", false
		case <-ticker.C:
		}
	}
}

// sendSensors generates the app sensors and sends them to sensorCh.
func (w *appsWorker) sendSensors(ctx context.Context, bus *dbusx.Bus, portal string, sensorCh chan<- models.Entity) {
	appSensors, err := w.generateSensors(ctx, bus, portal)
	if err != nil {
		slogctx.FromCtx(ctx).Debug("Failed to update app sensors.", slog.Any("error", err))

		return
	}

	for _, s := range appSensors {
		select {
		case <-ctx.Done():
			return
		case sensorCh <- s:
		}
	}
}

func (w *appsWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}

func (w *appsWorker) generateSensors(ctx context.Context, bus *dbusx.Bus, portal string) ([]models.Entity, error) {
	var (
		sensors     []models.Entity
		runningApps []string
	)

	var apps map[string]dbus.Variant
	apps, err := dbusx.GetData[map[string]dbus.Variant](bus, appStateDBusPath, portal, appStateDBusMethod)
	if err != nil {
		return nil, fmt.Errorf("could not retrieve app states from D-Bus: %w", err)
	}

	for name, variant := range apps {
		// Convert the state to something we understand.
		state, err := dbusx.VariantToValue[uint32](variant)
		if err != nil {
			continue
		}
		// If the state is greater than 0, this app is running.
		if state > 0 {
			runningApps = append(runningApps, name)
		}
		// If the state is 2 this app is running and the currently active app.
		if state == 2 && w.runningApp != name {
			w.runningApp = name
			sensors = append(sensors, models.NewSensor(ctx,
				models.WithName(activeAppsName),
				models.WithID(activeAppsID),
				models.AsTypeSensor(),
				models.WithIcon(activeAppsIcon),
				models.WithState(name),
				models.WithDataSourceAttribute(linux.DataSrcDBus),
			))
		}
	}

	// Update the running apps sensor.
	if w.totalRunningApps != len(runningApps) {
		w.totalRunningApps = len(runningApps)
		sensors = append(sensors, models.NewSensor(ctx,
			models.WithName(runningAppsName),
			models.WithID(runningAppsID),
			models.WithUnits(runningAppsUnits),
			models.WithStateClass(models.StateMeasurement),
			models.WithIcon(runningAppsIcon),
			models.WithState(w.totalRunningApps),
			models.WithDataSourceAttribute(linux.DataSrcDBus),
			models.WithAttribute("apps", runningApps),
		))
	}

	return sensors, nil
}
