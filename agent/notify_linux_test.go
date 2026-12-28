// Copyright 2026 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/joshuar/go-hass-agent/hass/api"
)

// installDesktopFiles points the XDG data directories to temporary ones, with the given desktop files in the system
// directory.
func installDesktopFiles(t *testing.T, names ...string) {
	t.Helper()

	dataDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_DATA_DIRS", t.TempDir()+":"+dataDir)

	applications := filepath.Join(dataDir, "applications")
	require.NoError(t, os.Mkdir(applications, 0o750))

	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(applications, name), nil, 0o600))
	}
}

func Test_findDesktopEntry(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  string
	}{
		{name: "deb, rpm, archlinux", files: []string{"start-go-hass-agent.desktop"}, want: "start-go-hass-agent"},
		{name: "named after the application", files: []string{"go-hass-agent.desktop"}, want: "go-hass-agent"},
		{name: "not installed", files: []string{"other.desktop"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installDesktopFiles(t, tt.files...)
			assert.Equal(t, tt.want, findDesktopEntry())
		})
	}
}

func Test_newDesktopNotification(t *testing.T) {
	notification := &api.WebsocketNotification{Title: "Laundry", Message: "The washing machine is done."}

	t.Run("on KDE", func(t *testing.T) {
		installDesktopFiles(t, "start-go-hass-agent.desktop")

		got, err := newDesktopNotification(notification, "KDE")
		require.NoError(t, err)
		assert.Equal(t, "Go Hass Agent", got.AppName)
		assert.Equal(t, "Laundry", got.Summary)
		assert.Equal(t, "The washing machine is done.", got.Body)
		assert.Equal(t, dbus.MakeVariant("start-go-hass-agent"), got.Hints["desktop-entry"])
		assert.Contains(t, got.Hints, "image-data")
	})

	t.Run("on KDE without desktop file", func(t *testing.T) {
		installDesktopFiles(t)

		got, err := newDesktopNotification(notification, "KDE")
		require.NoError(t, err)
		assert.NotContains(t, got.Hints, "desktop-entry")
	})

	t.Run("on another desktop", func(t *testing.T) {
		installDesktopFiles(t, "start-go-hass-agent.desktop")

		got, err := newDesktopNotification(notification, "GNOME")
		require.NoError(t, err)
		assert.Equal(t, "Laundry", got.Summary)
		assert.NotContains(t, got.Hints, "desktop-entry")
	})

	t.Run("with sound", func(t *testing.T) {
		installDesktopFiles(t)

		got, err := newDesktopNotification(&api.WebsocketNotification{Data: map[string]any{"sound": "bell"}}, "GNOME")
		require.NoError(t, err)
		assert.Equal(t, dbus.MakeVariant("bell"), got.Hints["sound-name"])
	})

	t.Run("without sound", func(t *testing.T) {
		installDesktopFiles(t)

		got, err := newDesktopNotification(notification, "KDE")
		require.NoError(t, err)
		assert.NotContains(t, got.Hints, "sound-name")
	})
}
