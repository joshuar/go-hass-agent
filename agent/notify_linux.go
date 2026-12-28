// Copyright 2026 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package agent

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"time"

	"github.com/esiqveland/notify"
	"github.com/godbus/dbus/v5"

	"github.com/joshuar/go-hass-agent/config"
	"github.com/joshuar/go-hass-agent/hass/api"
)

const (
	notificationTimeout = 5 * time.Second
	hintDesktopEntry    = "desktop-entry"
	vendorKDE           = "KDE"
)

// desktopEntries are the names, without extension, under which packages install the desktop file of the agent.
var desktopEntries = []string{config.AppID, "start-" + config.AppID}

// displayNotification shows a notification from Home Assistant on the desktop.
func displayNotification(notification *api.WebsocketNotification) error {
	conn, err := dbus.SessionBus()
	if err != nil {
		return fmt.Errorf("unable to connect to session bus: %w", err)
	}

	// Without this information, the notification can still be displayed.
	server, _ := notify.GetServerInformation(conn)

	request, err := newDesktopNotification(notification, server.Vendor)
	if err != nil {
		return err
	}

	if _, err = notify.SendNotification(conn, request); err != nil {
		return fmt.Errorf("unable to display notification: %w", err)
	}

	return nil
}

// newDesktopNotification converts a notification from Home Assistant to a desktop notification for the notification
// server of the given vendor.
func newDesktopNotification(notification *api.WebsocketNotification, vendor string) (notify.Notification, error) {
	request := notify.Notification{
		AppName:       config.AppName,
		Summary:       notification.GetTitle(),
		Body:          notification.GetMessage(),
		ExpireTimeout: notificationTimeout,
	}
	request.SetUrgency(notify.UrgencyNormal)

	img, err := decodeIcon(icon)
	if err != nil {
		return request, err
	}

	request.AddHint(notify.HintImageDataRGBA(img))

	// Without this hint, KDE Plasma does not know the application and by default does not keep the notification in its
	// history. Other desktops do not get it: on GNOME, a click on the notification would start the agent a second time.
	if vendor == vendorKDE {
		if entry := findDesktopEntry(); entry != "" {
			request.AddHint(notify.Hint{ID: hintDesktopEntry, Variant: dbus.MakeVariant(entry)})
		}
	}

	if sound := notification.GetSound(); sound != "" {
		request.AddHint(notify.HintSoundWithName(sound))
	}

	return request, nil
}

// findDesktopEntry returns the name, without extension, of the installed desktop file of the agent. It returns an empty
// string if there is none, for example when only the binary has been installed.
func findDesktopEntry() string {
	for _, dir := range dataDirs() {
		if !filepath.IsAbs(dir) {
			continue
		}

		for _, entry := range desktopEntries {
			if _, err := os.Stat(filepath.Join(dir, "applications", entry+".desktop")); err == nil {
				return entry
			}
		}
	}

	return ""
}

// dataDirs returns the directories to search for data files, as defined by the XDG Base Directory Specification.
func dataDirs() []string {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dataHome = filepath.Join(home, ".local", "share")
		}
	}

	dirs := os.Getenv("XDG_DATA_DIRS")
	if dirs == "" {
		dirs = "/usr/local/share:/usr/share"
	}

	return append([]string{dataHome}, filepath.SplitList(dirs)...)
}

// decodeIcon returns the icon in the format of the image-data hint, which has no premultiplied alpha channel.
func decodeIcon(data []byte) (*image.RGBA, error) {
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unable to decode icon: %w", err)
	}

	img := image.NewNRGBA(src.Bounds())
	draw.Draw(img, img.Bounds(), src, src.Bounds().Min, draw.Src)

	return &image.RGBA{Pix: img.Pix, Stride: img.Stride, Rect: img.Rect}, nil
}
