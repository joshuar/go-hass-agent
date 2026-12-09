//go:build unix

// Copyright 2026 Josh Bazar, Anvil Point Security
// SPDX-License-Identifier: MIT

package logging

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenLogFilePermissions(t *testing.T) {
	t.Parallel()

	file, err := openLogFile(filepath.Join(t.TempDir(), "go-hass-agent.log"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	info, err := file.Stat()
	require.NoError(t, err)
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Errorf("new log permissions = %04o, want no group or other permissions", mode)
	}
}
