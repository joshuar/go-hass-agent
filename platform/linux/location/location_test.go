// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package location

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/joshuar/go-hass-agent/models"
)

func TestLocationOptions(t *testing.T) {
	tests := []struct {
		name     string
		speed    float64
		altitude float64
		want     []int // speed, altitude
	}{
		{name: "known speed and altitude", speed: 3, altitude: 120, want: []int{3, 120}},
		{name: "unknown speed and altitude", speed: -1, altitude: -math.MaxFloat64, want: []int{0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entity, err := models.NewLocation(t.Context(), locationOptions(1.5, 2.5, 25, tt.speed, tt.altitude)...)
			require.NoError(t, err)

			location, err := entity.AsLocation()
			require.NoError(t, err)

			assert.Equal(t, tt.want, []int{location.Speed, location.Altitude})
			assert.True(t, location.Valid())
		})
	}
}
