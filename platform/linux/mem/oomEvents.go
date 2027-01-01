// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package mem

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

const (
	oomEventsWorkerID      = "oom_events"
	oomEventsWorkerDesc    = "OOM events detection"
	oomEventsPreferencesID = prefPrefix + "oom_events"
	oomDBusPath            = "/org/freedesktop/systemd1/unit"
	unitPathPrefix         = "/org/freedesktop/systemd1/unit"
	oomEventName           = "oom_event"
)

var _ workers.EntityWorker = (*OOMEventsWorker)(nil)

type OOMEventsWorker struct {
	*models.WorkerMetadata

	tracker *dbusx.SessionBusTracker
	prefs   *workers.CommonWorkerPrefs
}

func NewOOMEventsWorker(ctx context.Context) (workers.EntityWorker, error) {
	worker := &OOMEventsWorker{
		WorkerMetadata: models.SetWorkerMetadata(oomEventsWorkerID, oomEventsWorkerDesc),
	}

	// The session bus may not be available when the agent starts (e.g. it
	// starts at boot before login) or the connection may be lost later. Track
	// the session bus and (re)start the systemd unit watch whenever a session
	// bus connection is available.
	worker.tracker = linux.CtxGetSessionBusTracker(ctx)
	if worker.tracker == nil {
		return worker, fmt.Errorf("get session bus: %w", linux.ErrNoSessionBus)
	}

	defaultPrefs := &workers.CommonWorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(oomEventsPreferencesID, defaultPrefs)
	if err != nil {
		return worker, fmt.Errorf("load preferences: %w", err)
	}

	return worker, nil
}

func (w *OOMEventsWorker) Start(ctx context.Context) (<-chan models.Entity, error) {
	if w.tracker == nil {
		return nil, fmt.Errorf("get session bus: %w", linux.ErrNoSessionBus)
	}

	eventCh := make(chan models.Entity)

	go func() {
		defer close(eventCh)

		w.tracker.Run(ctx, func(ctx context.Context, bus *dbusx.Bus) {
			w.watchBus(ctx, bus, eventCh)
		})
	}()

	return eventCh, nil
}

// watchBus watches the given session bus for systemd unit property changes
// that indicate OOM kills, sending an event for each one to eventCh. It blocks
// until the connection is lost or the context is canceled.
func (w *OOMEventsWorker) watchBus(ctx context.Context, bus *dbusx.Bus, eventCh chan<- models.Entity) {
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()

	triggerCh, err := dbusx.NewWatch(
		dbusx.MatchPathNamespace(oomDBusPath),
		dbusx.MatchPropChanged(),
	).Start(watchCtx, bus)
	if err != nil {
		slogctx.FromCtx(ctx).Warn("Could not watch for OOM events.", slog.Any("error", err))

		return
	}

	for {
		select {
		case <-watchCtx.Done():
			return
		case <-bus.Closed():
			slogctx.FromCtx(ctx).Debug("Session bus connection lost; stopped watching for OOM events.")

			return
		case trigger, ok := <-triggerCh:
			if !ok {
				return
			}
			if entity, ok := w.parseOOMEvent(trigger); ok {
				select {
				case <-ctx.Done():
					return
				case eventCh <- entity:
				}
			}
		}
	}
}

// parseOOMEvent parses a systemd unit property change signal, returning an OOM
// event entity if the signal indicates an OOM kill.
func (w *OOMEventsWorker) parseOOMEvent(trigger dbusx.Trigger) (models.Entity, bool) {
	props, err := dbusx.ParsePropertiesChanged(trigger.Content)
	if err != nil {
		slog.Debug("Could not parse changed properties for unit.", slog.Any("error", err))

		return models.Entity{}, false
	}
	// Ignore events that don't indicate a result change.
	if _, found := props.Changed["Result"]; !found {
		return models.Entity{}, false
	}

	result, err := dbusx.VariantToValue[string](props.Changed["Result"])
	if err != nil {
		slog.Debug("Could not parse result.", slog.Any("error", err))

		return models.Entity{}, false
	}

	if result != "oom-kill" {
		return models.Entity{}, false
	}

	// Naming is defined in
	// https://systemd.io/DESKTOP_ENVIRONMENTS/. The strings seem
	// to be percent-encoded with % replaced by _.
	processStr, err := url.PathUnescape(strings.ReplaceAll(trigger.Path, "_", "%"))
	if err != nil {
		slog.Debug("Could not unescape process path string.", slog.Any("error", err))
	}

	// Trim the D-Bus unit path prefix.
	processStr = strings.TrimPrefix(processStr, unitPathPrefix+"/")
	// Trim any "app-" prefix.
	processStr = strings.TrimPrefix(processStr, "app-")
	// Trim the ".service" suffix.
	processStr = strings.TrimSuffix(processStr, ".service")
	// Ignore the <RANDOM> string that might be appended.
	processStr, _, _ = strings.Cut(processStr, "@")
	// Get the PID.
	pid, _ := dbusx.VariantToValue[int](props.Changed["MainPID"])
	if pid == 0 {
		return models.Entity{}, false
	}

	entity, err := models.NewEvent(
		oomEventName,
		map[string]any{
			"Process": processStr,
			"PID":     pid,
		},
	)
	if err != nil {
		slog.Warn("Could not create OOM event.", slog.Any("error", err))

		return models.Entity{}, false
	}

	return entity, true
}

func (w *OOMEventsWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}
