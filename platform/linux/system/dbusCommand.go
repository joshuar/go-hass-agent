// Copyright (c) 2024 Joshua Rich <joshua.rich@gmail.com>
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package system

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/eclipse/paho.golang/paho"
	slogctx "github.com/veqryn/slog-context"

	mqtthass "github.com/joshuar/go-hass-anything/v12/pkg/hass"
	mqttapi "github.com/joshuar/go-hass-anything/v12/pkg/mqtt"

	"github.com/joshuar/go-hass-agent/agent/workers"
	"github.com/joshuar/go-hass-agent/models"
	"github.com/joshuar/go-hass-agent/pkg/linux/dbusx"
	"github.com/joshuar/go-hass-agent/platform/linux"
)

const (
	dbusCmdPreferencesID = controlsPrefPrefix + "dbus_commands"
)

type dbusCommandMsg struct {
	Bus            string `json:"bus"`
	Destination    string `json:"destination"`
	Path           string `json:"path"`
	Method         string `json:"method"`
	Args           []any  `json:"args"`
	UseSessionPath bool   `json:"use_session_path"`
}

type dbusCmdWorker struct {
	*models.WorkerMetadata

	prefs *workers.CommonWorkerPrefs
}

func NewDBusCommandSubscription(ctx context.Context, device *mqtthass.Device) (*mqttapi.Subscription, error) {
	worker := &dbusCmdWorker{
		WorkerMetadata: models.SetWorkerMetadata("dbus_commands", "Custom D-Bus Commands"),
	}

	defaultPrefs := &workers.CommonWorkerPrefs{}
	var err error
	worker.prefs, err = workers.LoadWorkerPreferences(dbusCmdPreferencesID, defaultPrefs)
	if err != nil {
		return nil, fmt.Errorf("load preferences: %w", err)
	}

	//nolint:nilnil
	if worker.prefs.IsDisabled() {
		return nil, nil
	}

	systemBus, ok := linux.CtxGetSystemBus(ctx)
	if !ok {
		return nil, fmt.Errorf("get system bus: %w", err)
	}

	// The session bus may not be available when the agent starts (e.g. it
	// starts at boot before login) or the connection may be lost later, so it
	// is resolved at dispatch time rather than requiring it here.
	buses := map[string]func() (*dbusx.Bus, error){
		"system": func() (*dbusx.Bus, error) { return systemBus, nil },
		"session": func() (*dbusx.Bus, error) {
			bus, ok := linux.CtxGetSessionBus(ctx)
			if !ok {
				return nil, linux.ErrNoSessionBus
			}

			return bus, nil
		},
	}

	return &mqttapi.Subscription{
			Callback: func(packet *paho.Publish) {
				var (
					dbusMsg dbusCommandMsg
					err     error
				)

				logger := slogctx.FromCtx(ctx)

				// Unmarshal the request.
				if err = json.Unmarshal(packet.Payload, &dbusMsg); err != nil {
					logger.Error("Could not unmarshal D-Bus MQTT message.", slog.Any("error", err))

					return
				}
				// Check which bus type was requested and resolve it.
				getBus, busOk := buses[dbusMsg.Bus]
				if !busOk {
					logger.Error("Unsupported D-Bus type.")

					return
				}
				bus, err := getBus()
				if err != nil {
					logger.Error("Could not get requested D-Bus connection.", slog.Any("error", err))

					return
				}
				// Fetch the session path if requested. The session tracker
				// provides the live session path; the system bus is used as a
				// fallback.
				if dbusMsg.UseSessionPath {
					if tracker := linux.CtxGetSessionTracker(ctx); tracker != nil {
						if sessionPath, ok := tracker.Session(); ok {
							dbusMsg.Path = sessionPath
						}
					}
					if dbusMsg.Path == "" {
						dbusMsg.Path, err = systemBus.GetSessionPath()
						if err != nil {
							logger.Error("Could not determine session path.", slog.Any("error", err))

							return
						}
					}
				}

				logger.With(
					slog.String("bus", dbusMsg.Bus),
					slog.String("destination", dbusMsg.Destination),
					slog.String("path", dbusMsg.Path),
					slog.String("method", dbusMsg.Method),
				).Info("Dispatching D-Bus command.")

				// Call the method.
				if err = dbusx.NewMethod(bus, dbusMsg.Destination, dbusMsg.Path, dbusMsg.Method).
					Call(ctx, dbusMsg.Args...); err != nil {
					logger.Warn("Error dispatching D-Bus command.", slog.Any("error", err))
				}
			},
			Topic: "gohassagent/" + device.Name + "/dbuscommand",
		},
		nil
}
