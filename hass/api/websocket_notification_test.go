// Copyright 2026 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebsocketNotification_GetSound(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "sound", raw: `{"message":"hello","data":{"sound":"bell"}}`, want: "bell"},
		{name: "no data", raw: `{"message":"hello"}`, want: ""},
		{name: "other data", raw: `{"message":"hello","data":{"tag":"laundry"}}`, want: ""},
		{name: "not a name", raw: `{"message":"hello","data":{"sound":{"name":"bell"}}}`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var notification WebsocketNotification
			require.NoError(t, json.Unmarshal([]byte(tt.raw), &notification))
			assert.Equal(t, "hello", notification.GetMessage())
			assert.Equal(t, tt.want, notification.GetSound())
		})
	}
}
