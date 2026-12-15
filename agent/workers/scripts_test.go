// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package workers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewScript_PathWithSpaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Application Support", "scripts")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	path := filepath.Join(dir, "test script")
	body := "#!/bin/sh\n" +
		`echo '{"schedule":"@every 5s","sensors":[{"sensor_name":"test","sensor_state":1}]}'` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o755)) // #nosec: G306

	script, err := newScript(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, "@every 5s", script.Schedule())
}
