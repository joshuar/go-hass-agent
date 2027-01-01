// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

//revive:disable:unused-receiver
package power

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/iancoleman/strcase"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

var _ workers.EntityWorker = (*laptopWorker)(nil)

var laptopPropList = []string{dockedProp, lidClosedProp, externalPowerProp}

const (
	dockedProp        = managerInterface + ".Docked"
	lidClosedProp     = managerInterface + ".LidClosed"
	externalPowerProp = managerInterface + ".OnExternalPower"

	laptopWorkerID     = "laptop_sensors"
	laptopWorkerDesc   = "Laptop sensors"
	laptopWorkerPrefID = sensorsPrefPrefix + "laptop"
)

type laptopWorker struct {
	*models.WorkerMetadata

	bus        *dbusx.Bus
	properties map[string]*dbusx.Property[bool]
	prefs      *workers.CommonWorkerPrefs
}

func NewLaptopWorker(ctx context.Context) (workers.EntityWorker, error) {
	worker := &laptopWorker{
		WorkerMetadata: models.SetWorkerMetadata(laptopWorkerID, laptopWorkerDesc),
	}

	var ok bool

	worker.bus, ok = linux.CtxGetSystemBus(ctx)
	if !ok {
		return worker, fmt.Errorf("get system bus: %w", linux.ErrNoSystemBus)
	}
	// The laptop sensors read properties from the systemd-logind Manager
	// interface on the system bus, so no user session is required. The agent
	// may start at boot before the user logs in; the sensors work regardless
	// and update as the properties change.
	worker.properties = make(map[string]*dbusx.Property[bool])
	for _, name := range laptopPropList {
		worker.properties[name] = dbusx.NewProperty[bool](worker.bus, loginBasePath, loginBaseInterface, name)
	}

	defaultPrefs := &workers.CommonWorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(laptopWorkerPrefID, defaultPrefs)
	if err != nil {
		return worker, fmt.Errorf("load preferences: %w", err)
	}

	return worker, nil
}

func newLaptopEvent(ctx context.Context, prop string, state bool) models.Entity {
	var (
		name, icon  string
		deviceClass models.SensorDeviceClass
	)

	switch prop {
	case dockedProp:
		name = "Docked State"

		if state {
			icon = "mdi:desktop-tower-monitor"
		} else {
			icon = "mdi:laptop"
		}

		deviceClass = models.BinaryClassConnectivity
	case lidClosedProp:
		name = "Lid Closed"

		if state {
			icon = "mdi:laptop"
		} else {
			icon = "mdi:laptop-off"
		}

		deviceClass = models.BinaryClassOpening
		state = !state // Invert state for BinarySensorDeviceClassOpening: On means open, Off means closed.
	case externalPowerProp:
		name = "External Power Connected"

		if state {
			icon = "mdi:power-plug"
		} else {
			icon = "mdi:battery"
		}

		deviceClass = models.BinaryClassPower
	}

	return models.NewSensor(ctx,
		models.WithName(name),
		models.WithID(strcase.ToSnake(name)),
		models.AsTypeBinarySensor(),
		models.WithDeviceClass(deviceClass),
		models.AsDiagnostic(),
		models.WithIcon(icon),
		models.WithState(state),
		models.WithDataSourceAttribute(linux.DataSrcDBus),
	)
}

func (w *laptopWorker) Start(ctx context.Context) (<-chan models.Entity, error) {
	// The laptop properties (Docked, LidClosed, OnExternalPower) are Manager
	// properties emitted on the logind base object path, so the watch targets
	// that path rather than a user session path.
	triggerCh, err := dbusx.NewWatch(
		dbusx.MatchPath(loginBasePath),
		dbusx.MatchInterface(managerInterface),
		dbusx.MatchMembers("PropertiesChanged"),
	).Start(ctx, w.bus)
	if err != nil {
		return nil, fmt.Errorf("watch laptop events: %w", err)
	}
	sensorCh := make(chan models.Entity)

	go func() {
		defer close(sensorCh)

		// emit sends a sensor update, giving up if the worker shuts down
		// before the consumer reads it.
		emit := func(s models.Entity) bool {
			select {
			case sensorCh <- s:
				return true
			case <-ctx.Done():
				return false
			}
		}

		// Send an initial update.
		sensors, err := w.generateSensors(ctx)
		if err != nil {
			slogctx.FromCtx(ctx).Debug("Could not retrieve laptop properties from D-Bus.", slog.Any("error", err))
		}

		for _, s := range sensors {
			if !emit(s) {
				return
			}
		}

		for {
			select {
			case <-ctx.Done():
				return
			case event := <-triggerCh:
				if props, err := dbusx.ParsePropertiesChanged(event.Content); err != nil {
					slogctx.FromCtx(ctx).Debug("Received unknown event from D-Bus.", slog.Any("error", err))
				} else {
					for prop, value := range props.Changed {
						if !slices.Contains(laptopPropList, prop) {
							continue
						}

						state, err := dbusx.VariantToValue[bool](value)
						if err != nil {
							slogctx.FromCtx(ctx).Warn("Could not parse laptop D-Bus property.", slog.Any("error", err))
							continue
						}

						if !emit(newLaptopEvent(ctx, prop, state)) {
							return
						}
					}
				}
			}
		}
	}()

	return sensorCh, nil
}

func (w *laptopWorker) generateSensors(ctx context.Context) ([]models.Entity, error) {
	var warnings error

	sensors := make([]models.Entity, 0, len(laptopPropList))

	// For each property, get its current state as a sensor.
	for name, prop := range w.properties {
		if state, err := prop.Get(); err != nil {
			warnings = errors.Join(warnings, fmt.Errorf("could not retrieve property from D-Bus: %w", err))
		} else {
			sensors = append(sensors, newLaptopEvent(ctx, name, state))
		}
	}

	return sensors, warnings
}

func (w *laptopWorker) IsDisabled() bool {
	return w.prefs.IsDisabled()
}
