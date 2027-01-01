// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package power

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/eclipse/paho.golang/paho"
	slogctx "github.com/veqryn/slog-context"

	mqtthass "github.com/joshuar/go-hass-anything/v12/pkg/hass"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

const (
	powerControlPreferencesID = controlsPrefPrefix + "power_controls"
)

type powerControlWorker struct {
	*models.WorkerMetadata

	prefs *workers.CommonWorkerPrefs
}

func NewPowerControl(ctx context.Context, device *mqtthass.Device) ([]*mqtthass.ButtonEntity, error) {
	var err error

	worker := &powerControlWorker{
		WorkerMetadata: models.SetWorkerMetadata("power_controls", "Power controls"),
	}

	defaultPrefs := &workers.CommonWorkerPrefs{}
	worker.prefs, err = workers.LoadWorkerPreferences(powerControlPreferencesID, defaultPrefs)
	if err != nil {
		return nil, fmt.Errorf("load preferences: %w", err)
	}

	if worker.prefs.IsDisabled() {
		return nil, nil
	}

	bus, ok := linux.CtxGetSystemBus(ctx)
	if !ok {
		return nil, fmt.Errorf("get system bus: %w", linux.ErrNoSystemBus)
	}

	// Note: the power commands all target the systemd-logind Manager methods
	// on the logind base object path, so no user session is required. The
	// agent may start at boot before the user logs in; the controls work
	// regardless.

	commands := generatePowerCommands(ctx, bus, device.Name)
	entities := make([]*mqtthass.ButtonEntity, 0, len(commands))

	for _, command := range commands {
		entities = append(entities,
			mqtthass.NewButtonEntity().
				WithDetails(
					mqtthass.App(config.AppName+"_"+device.Name),
					mqtthass.Name(command.name),
					mqtthass.ID(command.id),
					mqtthass.DeviceInfo(device),
					mqtthass.Icon(command.icon),
				).
				WithCommand(mqtthass.CommandCallback(command.callBack)),
		)
	}

	return entities, nil
}

// powerCommand represents a power command in the agent.
type powerCommand struct {
	callBack func(p *paho.Publish)
	name     string
	id       string
	method   string
	icon     string
}

// generateCommands generates a list of power commands that are available on the
// device running the agent.
func generatePowerCommands(ctx context.Context, bus *dbusx.Bus, device string) []powerCommand {
	systemCommands := []powerCommand{
		{
			name:   "Reboot",
			id:     device + "_reboot",
			method: "Reboot",
			icon:   "mdi:restart",
		},
		{
			name:   "Suspend",
			id:     device + "_suspend",
			method: "Suspend",
			icon:   "mdi:power-sleep",
		},
		{
			name:   "Hibernate",
			id:     device + "_hibernate",
			method: "Hibernate",
			icon:   "mdi:power-sleep",
		},
		{
			name:   "Power Off",
			id:     device + "_poweroff",
			method: "PowerOff",
			icon:   "mdi:power",
		},
	}

	availableCommands := make([]powerCommand, 0, len(systemCommands))

	// Add available system power commands.
	for _, config := range systemCommands {
		// Check if this power method is available on the system.
		available, err := dbusx.GetData[string](
			bus,
			loginBasePath,
			loginBaseInterface,
			managerInterface+".Can"+config.method,
		)
		switch {
		case available == "yes":
			config.callBack = generatePowerControlCallback(
				ctx,
				bus,
				config.name,
				loginBasePath,
				managerInterface+"."+config.method,
			)
			availableCommands = append(availableCommands, config)
		case err != nil:
			slogctx.Debug(ctx, "Cannot expose power command.",
				slog.String("command", config.method),
				slog.Any("error", err),
			)
		}
	}

	return availableCommands
}

// generatePowerControlCallback creates an MQTT callback function that can
// execute the appropriate D-Bus call to issue a power command on the device.
func generatePowerControlCallback(
	ctx context.Context,
	bus *dbusx.Bus,
	name, path, method string,
) func(p *paho.Publish) {
	return func(_ *paho.Publish) {
		if err := dbusx.NewMethod(bus, loginBaseInterface, path, method).Call(ctx, true); err != nil {
			slogctx.FromCtx(ctx).With(slog.String("controller", "power")).
				Warn("Could not issue power control.",
					slog.String("control", name),
					slog.Any("error", err))
		}
	}
}
