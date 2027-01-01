// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/knadh/koanf/parsers/toml/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fuzzConfig mirrors a component config that is loaded through Load, with
// string fields and duration fields like the server config.
type fuzzConfig struct {
	Host         string        `toml:"host"`
	Port         string        `toml:"port"`
	CertFile     string        `toml:"cert"`
	KeyFile      string        `toml:"key"`
	ReadTimeout  time.Duration `toml:"read_timeout"`
	WriteTimeout time.Duration `toml:"write_timeout"`
	IdleTimeout  time.Duration `toml:"idle_timeout"`
}

func FuzzTOMLConfig(f *testing.F) {
	f.Add([]byte("host = \"localhost\"\nport = \"8123\"\nread_timeout = \"5s\"\n"))
	f.Add([]byte("[server]\nhost = \"example.com\"\nport = \"443\"\nwrite_timeout = 30\n"))
	f.Add([]byte(""))
	f.Add([]byte("this is not valid TOML ["))

	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), configFileName)
		require.NoError(t, os.WriteFile(path, data, 0o600))

		// Use a local koanf instance rather than the package-level config
		// store, so fuzzing workers can run in parallel without races.
		k := koanf.New(".")
		if err := k.Load(file.Provider(path), toml.Parser()); err != nil {
			// Not every input is valid TOML; load failures are not bugs.
			return
		}

		cfg := &fuzzConfig{}
		if err := k.UnmarshalWithConf("", cfg, koanf.UnmarshalConf{Tag: "toml"}); err != nil {
			// Values that don't fit the config shape are reported as errors.
			return
		}

		// Invariants: unmarshalling never panics, and the loaded keys can be
		// walked and read without panicking.
		assert.IsType(t, &fuzzConfig{}, cfg)
		for _, key := range k.Keys() {
			_ = k.Get(key)
			_ = k.Strings(key)
		}
	})
}
