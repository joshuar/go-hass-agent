// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: MIT

// Package dbusx provides additional helper methods for dealing with D-Bus in Go.
//
//go:generate go tool stringer -type=dbusType -output busType_strings.go
package dbusx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/user"

	"github.com/godbus/dbus/v5"
	slogctx "github.com/veqryn/slog-context"

	"github.com/joshuar/go-hass-agent/logging"
)

const (
	// SessionBus represents the session bus connection.
	SessionBus dbusType = iota // session
	// SystemBus represents the system bus connection.
	SystemBus // system

	// PropInterface is the canonical properties interface.
	PropInterface = "org.freedesktop.DBus.Properties"
	// PropChangedSignal is the canonical "PropertiesChanged" signal.
	PropChangedSignal = PropInterface + ".PropertiesChanged"

	loginBasePath         = "/org/freedesktop/login1"
	loginBaseInterface    = "org.freedesktop.login1"
	loginManagerInterface = loginBaseInterface + ".Manager"
	listSessionsMethod    = loginManagerInterface + ".ListSessions"
	listUsersMethod       = loginManagerInterface + ".ListUsers"
)

var (
	ErrNoBus          = errors.New("no D-Bus connection")
	ErrNoBusCtx       = errors.New("no D-Bus connection in context")
	ErrNotPropChanged = errors.New("signal contents do not appear to represent changed properties")
	ErrParseInterface = errors.New("could not parse interface name")
	ErrParseNewProps  = errors.New("could not parse changed properties")
	ErrParseOldProps  = errors.New("could not parse invalidated properties")
	ErrNotValChanged  = errors.New("signal contents do not appear to represent a value change")
	ErrParseNewVal    = errors.New("could not parse new value")
	ErrParseOldVal    = errors.New("could not parse old value")
	ErrNoSessionPath  = errors.New("could not determine session path")
	ErrInvalidPath    = errors.New("invalid D-Bus path")
	ErrUnknownBus     = errors.New("unknown bus")
)

type dbusType int

// Values represents a property value that changed. It contains the new and old
// values.
type Values[T any] struct {
	New T
	Old T
}

// Bus represents a particular D-Bus connection to either the system or session
// bus.
type Bus struct {
	conn     *dbus.Conn
	traceLog func(msg string, args ...any)
	busType  dbusType
	logger   *slog.Logger
}

// NewBus creates a D-Bus connection to the requested bus. If a connection
// cannot be established, an error is returned.
func NewBus(ctx context.Context, busType dbusType) (*Bus, error) {
	var (
		conn *dbus.Conn
		err  error
	)

	// Connect to the requested bus.
	switch busType {
	case SessionBus:
		conn, err = dbus.ConnectSessionBus(dbus.WithContext(ctx))
	case SystemBus:
		conn, err = dbus.ConnectSystemBus(dbus.WithContext(ctx))
	default:
		return nil, ErrUnknownBus
	}
	// If the connection fails, we bails.
	if err != nil {
		return nil, fmt.Errorf("could not connect to bus: %w", err)
	}

	logger := slogctx.FromCtx(ctx).
		WithGroup("dbus").
		With(
			slog.String("bus", busType.String()),
		)

	// Set up our bus object.
	bus := &Bus{
		conn:    conn,
		busType: busType,
		logger:  logger,
		traceLog: func(msg string, args ...any) {
			logger.Log(ctx, logging.LevelTrace, msg, args...)
		},
	}

	// Start a goroutine to close the connection when the context is canceled
	// (i.e. agent shutdown).
	go func() {
		defer conn.Close() //nolint:errcheck
		<-ctx.Done()
	}()

	return bus, nil
}

// Closed returns a channel that is closed when the bus connection is closed,
// whether by cancellation of the context passed to NewBus, by an explicit
// call to Close, or because the connection was lost (e.g. the D-Bus daemon
// went away). Consumers that watch a bus can select on this channel to detect
// connection loss.
func (b *Bus) Closed() <-chan struct{} {
	return b.conn.Context().Done()
}

// Close closes the underlying D-Bus connection. It is safe to call multiple
// times.
func (b *Bus) Close() error {
	return b.conn.Close()
}

// GetSessionPath retrieves the user's session path from D-Bus. This is used by
// various sensors to retrieve other data.
func (b *Bus) GetSessionPath() (string, error) {
	var userPath dbus.ObjectPath
	// Get the user running the agent.
	usr, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("unable to determine user: %w", err)
	}
	// Fetch all logged-in users from D-Bus.
	users, err := GetData[[][]any](b, loginBasePath, loginBaseInterface, listUsersMethod)
	if err != nil {
		return "", fmt.Errorf("unable to retrieve session path: %w", err)
	}
	// Find the systemd-logind D-Bus user path for the user.
	for _, s := range users {
		if thisUser, ok := s[1].(string); ok && thisUser == usr.Username {
			if p, ok := s[2].(dbus.ObjectPath); ok {
				userPath = p
				b.logger.Debug("Retrieved user path.", slog.String("path", string(userPath)))
			}
		}
	}
	// If we didn't find a path, bail.
	if string(userPath) == "" {
		return "", ErrNoSessionPath
	}
	// Fetch the desktop session for the user, which will contain the correct
	// systemd-logind D-Bus session path for the user.
	displayDetails, err := NewProperty[[]any](b, string(userPath),
		loginBaseInterface,
		loginBaseInterface+".User.Display").Get()
	if err != nil {
		return "", fmt.Errorf("unable to retrieve session path: %w", err)
	}
	// Use the display session, but only if it is actually a graphical session.
	// When the user has no graphical session, systemd-logind reports whichever
	// other session the user has as the display session - an SSH login, for
	// example. The sensors that rely on this path (screen lock, backlight,
	// power controls) are meaningless for such a session, so ignore it and look
	// for a graphical session instead.
	if sessionPath, ok := displayDetails[1].(dbus.ObjectPath); ok && b.sessionIsGraphical(string(sessionPath)) {
		b.logger.Debug("Retrieved session path.", slog.String("path", string(sessionPath)))
		return string(sessionPath), nil
	}
	// Search the user's remaining sessions for a graphical one.
	sessions, err := NewProperty[[][]any](b, string(userPath),
		loginBaseInterface,
		loginBaseInterface+".User.Sessions").Get()
	if err != nil {
		return "", fmt.Errorf("unable to retrieve session path: %w", err)
	}

	for _, session := range sessions {
		if sessionPath, ok := session[1].(dbus.ObjectPath); ok && b.sessionIsGraphical(string(sessionPath)) {
			b.logger.Debug("Retrieved session path.", slog.String("path", string(sessionPath)))
			return string(sessionPath), nil
		}
	}
	// The user has no graphical session.
	return "", ErrNoSessionPath
}

// sessionIsGraphical reports whether the systemd-logind session at the given
// path is a graphical session.
func (b *Bus) sessionIsGraphical(sessionPath string) bool {
	if sessionPath == "" || sessionPath == "/" {
		return false
	}

	sessionType, err := NewProperty[string](b, sessionPath,
		loginBaseInterface,
		loginBaseInterface+".Session.Type").Get()
	if err != nil {
		b.logger.Debug("Could not determine session type.",
			slog.String("path", sessionPath),
			slog.Any("error", err))

		return false
	}

	return isGraphicalSessionType(sessionType)
}

// isGraphicalSessionType reports whether the given systemd-logind session type
// denotes a graphical session.
func isGraphicalSessionType(sessionType string) bool {
	switch sessionType {
	case "wayland", "x11", "mir":
		return true
	default:
		return false
	}
}

// ListNames lists all interfaces exposed on the bus.
func (b *Bus) ListNames() ([]string, error) {
	var names []string
	err := b.conn.BusObject().Call("org.freedesktop.DBus.ListNames", 0).Store(&names)
	if err != nil {
		return nil, fmt.Errorf("unable to retrieve names from bus: %w", err)
	}
	return names, nil
}

func (b *Bus) getObject(intr, path string) dbus.BusObject {
	return b.conn.Object(intr, dbus.ObjectPath(path))
}

// GetData fetches data using the given method from D-Bus, as the provided type.
// If there is an error or the result cannot be stored in the given type, it
// will return an non-nil error. To execute a method, see Call. To get the value
// of a property, see GetProp.
func GetData[D any](bus *Bus, path, dest, method string, args ...any) (D, error) {
	var (
		data D
		err  error
	)

	bus.traceLog("Getting data.", slog.String("path", path), slog.String("dest", dest), slog.String("method", method))

	obj := bus.getObject(dest, path)

	if args != nil {
		err = obj.Call(method, 0, args...).Store(&data)
	} else {
		err = obj.Call(method, 0).Store(&data)
	}

	if err != nil {
		return data, fmt.Errorf("%s: unable to get data %s from %s: %w", bus.busType.String(), method, dest, err)
	}

	return data, nil
}

// ParseValueChange treats the given signal body as matching a value change of a
// property from an old value to a new value. It will parse the signal body into
// a Value object with old/new values of the given type. If there was a problem
// parsing the signal body, an error will be returned with details of the
// problem.
//
//nolint:mnd
func ParseValueChange[T any](valueChanged []any) (*Values[T], error) {
	values := &Values[T]{}

	var ok bool

	if len(valueChanged) != 2 {
		return nil, ErrNotValChanged
	}

	values.New, ok = valueChanged[0].(T)
	if !ok {
		return nil, ErrParseNewVal
	}

	values.Old, ok = valueChanged[1].(T)
	if !ok {
		return nil, ErrParseOldVal
	}

	return values, nil
}

// VariantToValue converts a dbus.Variant value into the specified Go type. If
// the value is nil or it cannot be converted, then the return value will be the
// default value of the specified type.
func VariantToValue[S any](variant dbus.Variant) (S, error) {
	var value S

	err := variant.Store(&value)
	if err != nil {
		return value, fmt.Errorf("unable to convert D-Bus variant %v to type %T: %w", variant, value, err)
	}

	return value, nil
}
