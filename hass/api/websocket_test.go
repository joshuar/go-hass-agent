// Copyright 2026 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lxzan/gws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startingHA answers like a Home Assistant that has not loaded the mobile_app
// integration yet: it refuses the first requests for push notifications.
type startingHA struct {
	gws.BuiltinEventHandler
	refusals int
}

func (h *startingHA) OnOpen(socket *gws.Conn) {
	_ = socket.WriteString(`{"type":"auth_required"}`)
}

func (h *startingHA) OnMessage(socket *gws.Conn, message *gws.Message) {
	defer message.Close()

	var request webSocketRequest
	if err := json.Unmarshal(message.Bytes(), &request); err != nil {
		return
	}

	switch request.Type {
	case "auth":
		_ = socket.WriteString(`{"type":"auth_ok"}`)
	case "mobile_app/push_notification_channel":
		if h.refusals > 0 {
			h.refusals--
			_ = socket.WriteString(fmt.Sprintf(`{"id":%d,"type":"result","success":false,`+
				`"error":{"code":"unknown_command","message":"Unknown command."}}`, request.ID))

			return
		}

		_ = socket.WriteString(fmt.Sprintf(`{"id":%d,"type":"result","success":true}`, request.ID))
		_ = socket.WriteString(fmt.Sprintf(`{"id":%d,"type":"event","event":{"message":"hello"}}`, request.ID))
	}
}

func TestWebsocket_RegistersOnceHomeAssistantHasStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer func() {
			client.Close()
			server.Close()
			// The keepalive ends at its first ping after the connection closes.
			time.Sleep(pingInterval)
		}()

		go func() {
			reader := bufio.NewReader(server)

			request, err := http.ReadRequest(reader)
			if err != nil {
				return
			}

			socket, err := gws.NewUpgrader(&startingHA{refusals: 2}, nil).UpgradeFromConn(server, reader, request)
			if err != nil {
				return
			}

			socket.ReadLoop()
		}()

		ws := &Websocket{
			NotifyCh: make(chan WebsocketNotification),
			logger:   slog.New(slog.DiscardHandler),
		}

		socket, _, err := gws.NewClientFromConn(ws, &gws.ClientOption{Addr: "ws://homeassistant"}, client)
		require.NoError(t, err)

		ws.socket = socket

		go ws.Listen()

		select {
		case notification := <-ws.NotifyCh:
			assert.Equal(t, "hello", notification.Message)
		case <-time.After(50 * time.Second):
			t.Fatal("no notification received after Home Assistant started")
		}
	})
}

func TestWebsocket_RequestsDoNotReuseIDs(t *testing.T) {
	ws := &Websocket{}

	first := ws.newRegistrationMsg().ID
	ping := ws.newPingMsg().ID
	retry := ws.newRegistrationMsg().ID

	assert.Greater(t, ping, first)
	assert.Greater(t, retry, ping)
}
