// Copyright 2026 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package agent

import (
	"fmt"

	"github.com/gen2brain/beeep"

	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/hass/api"
)

// displayNotification shows a notification from Home Assistant on the desktop.
func displayNotification(notification *api.WebsocketNotification) error {
	beeep.AppName = config.AppName

	if err := beeep.Notify(notification.GetTitle(), notification.GetMessage(), icon); err != nil {
		return fmt.Errorf("unable to display notification: %w", err)
	}

	return nil
}
