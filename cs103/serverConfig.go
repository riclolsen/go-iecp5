// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"errors"
	"time"
)

// DefaultServerReconnectInterval is how long a Server waits before it tries
// again to open a TCP transport that failed.
const DefaultServerReconnectInterval = 5 * time.Second

// ServerConfig configures a Server.
type ServerConfig struct {
	// Transport selects how the FT1.2 frames are carried; Serial or TCP
	// configures the one selected.
	Transport TransportType
	Serial    SerialConfig
	TCP       TCPConfig

	// LinkAddress is the address of this device, 0 to 254. It is also the
	// common address of its ASDUs.
	LinkAddress byte

	// Identification is what the device reports after a reset. Fun should be
	// the main function type of the device; when zero FunGlobal is sent. Col
	// defaults to 2 (no generic services). Inf is set by the server.
	Identification IdentificationInfo

	// MaxQueueSize caps the events, and separately the measurands, waiting to
	// be polled. Default 100.
	MaxQueueSize int

	// ReconnectInterval is the wait before a failed TCP transport is opened
	// again. Default 5 s. A serial port is opened once.
	ReconnectInterval time.Duration
}

// DefaultServerConfig returns a configuration that still needs a transport.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		LinkAddress:       1,
		Identification:    IdentificationInfo{Fun: FunGlobal, Col: 2, ASCII: "GOIECP5"},
		MaxQueueSize:      DefaultMaxSendQueueSize,
		ReconnectInterval: DefaultServerReconnectInterval,
	}
}

// Valid applies defaults and checks the configuration.
func (c *ServerConfig) Valid() error {
	if c == nil {
		return errors.New("invalid nil config")
	}
	// The transport rules are those of the client.
	tr := Config{Transport: c.Transport, Serial: c.Serial, TCP: c.TCP}
	if err := tr.Valid(); err != nil {
		return err
	}
	c.TCP = tr.TCP
	if c.LinkAddress == GlobalCommonAddr {
		return errors.New("link address 255 is the broadcast address")
	}
	if c.Identification.Fun == 0 {
		c.Identification.Fun = FunGlobal
	}
	if c.Identification.Col == 0 {
		c.Identification.Col = 2
	}
	if _, err := NewIdentificationASDU(c.LinkAddress, CauseResetCU, c.Identification); err != nil {
		return err
	}
	if c.MaxQueueSize < 0 {
		return errors.New("MaxQueueSize must be positive")
	}
	if c.MaxQueueSize == 0 {
		c.MaxQueueSize = DefaultMaxSendQueueSize
	}
	if c.ReconnectInterval <= 0 {
		c.ReconnectInterval = DefaultServerReconnectInterval
	}
	return nil
}

func (c *ServerConfig) transportLabel() string {
	if c.Transport == TransportSerial {
		return c.Serial.Address
	}
	return c.TCP.Address
}
