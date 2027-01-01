// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/lxzan/gws"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/config"
)

const (
	pingInterval = time.Minute
	connDeadline = 2 * pingInterval

	// registerRetryInterval is how long to wait before asking again for the
	// push notification channel while Home Assistant is starting.
	registerRetryInterval = 10 * time.Second

	closeNormal = 1000

	hassConfigPrefix = "hass"
	regConfigPrefix  = "registration"
)

type webSocketRequest struct {
	Type           string `json:"type"`
	WebHookID      string `json:"webhook_id,omitempty"`
	AccessToken    string `json:"access_token,omitempty"`
	ID             uint64 `json:"id,omitempty"`
	SupportConfirm bool   `json:"support_confirm,omitempty"`
}

type hassConfig struct {
	Secret       string `toml:"secret"`
	WebHookID    string `toml:"webhook_id"   validate:"required"`
	WebsocketURL string `toml:"websocketurl" validate:"required"`
}

type regConfig struct {
	Token string `toml:"token" validate:"required"`
}

// Websocket represents a websocket connection to Home Assistant.
type Websocket struct {
	NotifyCh  chan WebsocketNotification
	logger    *slog.Logger
	socket    *gws.Conn
	token     string
	webhookID string
	url       string
	nextID    uint64
	// connClose is closed when the current connection ends, so that
	// per-connection goroutines don't outlive it (issue #1036).
	connClose chan struct{}
}

// NewWebsocket creates a new websocket object using the given websocket url,
// webhookid and token.
func NewWebsocket(ctx context.Context) (*Websocket, error) {
	var hassCfg hassConfig
	// Load the hass config.
	err := config.Load(hassConfigPrefix, &hassCfg)
	if err != nil {
		return nil, fmt.Errorf("unable to load hass config: %w", err)
	}
	var regCfg regConfig
	// Load the registration config.
	err = config.Load(regConfigPrefix, &regCfg)
	if err != nil {
		return nil, fmt.Errorf("unable to load registration config: %w", err)
	}

	return &Websocket{
		token:     regCfg.Token,
		webhookID: hassCfg.WebHookID,
		url:       hassCfg.WebsocketURL,
		logger:    slogctx.FromCtx(ctx).With(slog.String("connection", "websocket")),
	}, nil
}

func (c *Websocket) newAuthMsg() *webSocketRequest {
	return &webSocketRequest{
		Type:        "auth",
		AccessToken: c.token,
	}
}

func (c *Websocket) newRegistrationMsg() *webSocketRequest {
	return &webSocketRequest{
		Type:           "mobile_app/push_notification_channel",
		ID:             atomic.AddUint64(&c.nextID, 1),
		WebHookID:      c.webhookID,
		SupportConfirm: false,
	}
}

func (c *Websocket) newPingMsg() *webSocketRequest {
	return &webSocketRequest{
		Type: "ping",
		// An ID of its own: a registration can be waiting for its response.
		ID: atomic.AddUint64(&c.nextID, 1),
	}
}

//revive:disable:unused-receiver
func (c *Websocket) OnError(_ *gws.Conn, err error) {
	c.logger.Error("Error on websocket.", slog.Any("error", err))
}

func (c *Websocket) OnClose(_ *gws.Conn, err error) {
	if err != nil && err.Error() != "gws: close normal" {
		c.logger.Warn("Websocket connection closed with error.", slog.Any("error", err))
	}
}

func (c *Websocket) OnPong(_ *gws.Conn, _ []byte) {}

func (c *Websocket) OnOpen(_ *gws.Conn) {}

func (c *Websocket) OnPing(_ *gws.Conn, _ []byte) {}

func (c *Websocket) OnMessage(socket *gws.Conn, message *gws.Message) {
	defer message.Close()

	response := &websocketResponse{
		Success: true,
	}

	if err := json.Unmarshal(message.Bytes(), &response); err != nil {
		c.logger.Error("Failed to unmarshal response.",
			slog.Any("error", err),
			slog.Any("raw_response", message.Data.Bytes()))

		return
	}

	atomic.AddUint64(&c.nextID, 1)

	var reply *webSocketRequest

	switch response.Type {
	case "event":
		c.NotifyCh <- response.Notification
	case "result":
		if !response.Success {
			c.logger.Error("Received error on websocket.",
				slog.Any("error", response.Error))

			switch response.Error.Code {
			case "id_reuse":
				c.logger.Warn("Detected message ID reuse, attempting manual increment.")
				atomic.AddUint64(&c.nextID, 1)
			case "unknown_command":
				// Home Assistant accepts connections before it has loaded the
				// mobile_app integration, which provides this command.
				c.logger.Warn("Push notifications are not available yet, will try again.",
					slog.Duration("after", registerRetryInterval))
				time.AfterFunc(registerRetryInterval, func() { c.register(socket) })
			}
		}
	case "auth_required":
		c.logger.Debug("Requesting authorisation for websocket.")

		reply = c.newAuthMsg()
	case "auth_ok":
		c.logger.Debug("Registering app for push notifications.")

		reply = c.newRegistrationMsg()
	case "auth_invalid":
		// Home Assistant has rejected the access token. Reconnecting
		// won't help until the token is regenerated, so log one clear
		// error instead of leaving this to the unhandled default case
		// (issue #1036). Close the connection: Home Assistant will close
		// it anyway, and closing here means the agent's reconnect loop
		// sees the fast disconnect and backs off even if it doesn't.
		c.logger.Error("Home Assistant rejected the access token.")

		if err := socket.WriteClose(closeNormal, []byte("auth invalid")); err != nil {
			c.logger.Debug("Unable to close websocket after rejected access token.",
				slog.Any("error", err))
		}
	case "pong":
		b, err := json.Marshal(response)
		if err != nil {
			c.logger.Error("Unable to unmarshal pong response.", slog.Any("error", err))
		}

		c.OnPong(socket, b)
	default:
		c.logger.Warn("Unhandled websocket response type.", slog.String("type", response.Type))
	}

	if reply != nil {
		err := reply.send(socket)
		if err != nil {
			c.logger.Error("Unable to send websocket message.", slog.Any("error", err))
		}
	}
}

// register asks again for the push notification channel. If the connection has
// been closed, the next one registers by itself.
func (c *Websocket) register(socket *gws.Conn) {
	if err := c.newRegistrationMsg().send(socket); err != nil {
		c.logger.Debug("Unable to register for push notifications.", slog.Any("error", err))
	}
}

func (c *Websocket) keepAlive(conn *gws.Conn, connClose <-chan struct{}) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-connClose:
			return
		case <-ticker.C:
			if err := conn.SetDeadline(time.Now().Add(connDeadline)); err != nil {
				c.logger.Error("Could not set deadline on websocket.", slog.Any("error", err))

				return
			}

			msg := c.newPingMsg()

			if err := msg.send(conn); err != nil {
				c.logger.Error("Could not send ping message.", slog.Any("error", err))
			}
		}
	}
}

// Connect establishes a connection on the websocket. It implements an
// exponential backoff method for retries on the event of connection failures.
// Once a connection is established, it sets up the notification channel for
// receiving notifications from Home Assistant.
func (c *Websocket) Connect(ctx context.Context) (chan WebsocketNotification, error) {
	var (
		err    error
		socket *gws.Conn
	)

	retryFunc := func() error {
		var resp *http.Response
		socket, resp, err = gws.NewClient(c, &gws.ClientOption{Addr: c.url})
		if err != nil {
			return fmt.Errorf("could not establish connection: %w", err)
		}
		defer resp.Body.Close()

		return nil
	}

	err = backoff.Retry(retryFunc, backoff.WithContext(backoff.NewExponentialBackOff(), ctx))
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}

	connClose := make(chan struct{})

	c.socket = socket
	c.NotifyCh = make(chan WebsocketNotification)
	c.connClose = connClose

	// Close the socket if the agent shuts down. The goroutine must also
	// end when the connection itself closes, otherwise one goroutine
	// leaks per reconnect (issue #1036). The goroutines below use the
	// local connClose, never the field, so they can't race with the next
	// Connect reassigning it.
	go func() {
		select {
		case <-ctx.Done():
			err := socket.WriteClose(closeNormal, []byte(`normal close`))
			if err != nil {
				c.logger.Warn("Could not close socket cleanly.", slog.Any("error", err))
			}
		case <-connClose:
			// The connection has already ended; nothing to close.
		}
	}()

	go c.keepAlive(socket, connClose)

	return c.NotifyCh, nil
}

// Listen will listen for notifications from Home Assistant and pass these
// through the created channel, for the agent to consume. If the socket is
// closed, the channel is also closed.
func (c *Websocket) Listen() {
	c.logger.Debug("Listening on websocket.")
	c.socket.ReadLoop()
	// The connection has ended. Let the per-connection goroutines from
	// Connect finish, so reconnects don't leak goroutines (issue #1036),
	// then tell the agent by closing NotifyCh. connClose is closed first
	// so a subsequent Connect never races with this read. connClose is
	// nil only when Listen is used without Connect.
	if c.connClose != nil {
		close(c.connClose)
	}
	close(c.NotifyCh)
}

func (m *webSocketRequest) send(conn *gws.Conn) error {
	msg, err := json.Marshal(&m)
	if err != nil {
		return fmt.Errorf("failed to send: %w", err)
	}

	err = conn.WriteMessage(gws.OpcodeText, msg)
	if err != nil {
		return fmt.Errorf("failed to send: %w", err)
	}

	return nil
}

type websocketResponse struct {
	Result       any                   `json:"result,omitempty"`
	Error        APIError              `json:"error,omitempty"`
	Type         string                `json:"type"`
	HAVersion    string                `json:"ha_version,omitempty"`
	Notification WebsocketNotification `json:"event,omitempty"`
	ID           uint64                `json:"id,omitempty"`
	Success      bool                  `json:"success,omitempty"`
}

type WebsocketNotification struct {
	Data      any      `json:"data,omitempty"`
	Message   string   `json:"message"`
	Title     string   `json:"title,omitempty"`
	ConfirmID string   `json:"confirm_id,omitempty"`
	Target    []string `json:"target,omitempty"`
}

func (n *WebsocketNotification) GetTitle() string {
	return n.Title
}

func (n *WebsocketNotification) GetMessage() string {
	return n.Message
}

// GetSound returns the name of the sound requested in the data of the notification, if any.
func (n *WebsocketNotification) GetSound() string {
	data, ok := n.Data.(map[string]any)
	if !ok {
		return ""
	}

	sound, ok := data["sound"].(string)
	if !ok {
		return ""
	}

	return sound
}
