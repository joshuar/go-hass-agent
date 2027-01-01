// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package api

import (
	"encoding/json"
	"testing"
)

func FuzzWebsocketResponse(f *testing.F) {
	f.Add([]byte(`{"type":"auth_required"}`))
	f.Add([]byte(`{"type":"event","event":{"message":"hello","title":"greeting","data":{"sound":"chime"}}}`))
	f.Add([]byte(`{"type":"result","success":false,"error":{"code":"unknown_command","message":"nope"}}`))
	f.Add([]byte(`{"type":"pong"}`))
	f.Add([]byte(`{"type":"event","event":{"data":[1,2,3]},"id":18446744073709551615}`))
	f.Add([]byte(``))

	f.Fuzz(func(t *testing.T, data []byte) {
		response := &websocketResponse{Success: true}
		if err := json.Unmarshal(data, &response); err != nil {
			// Malformed messages are rejected with an error, which is fine.
			return
		}

		// The notification accessors must never panic, whatever the message
		// data contained.
		_ = response.Notification.GetTitle()
		_ = response.Notification.GetMessage()
		_ = response.Notification.GetSound()
	})
}
