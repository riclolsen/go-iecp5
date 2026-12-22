// Copyright 2020 thinkgos (thinkgo@aliyun.com).  All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs104

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/clog"
	"github.com/riclolsen/go-iecp5/secevent"
)

// ServerSpecial server special interface
type ServerSpecial interface {
	asdu.Connect

	IsConnected() bool
	IsClosed() bool
	Start() error
	Close() error

	SetOnConnectHandler(f func(c asdu.Connect))
	SetConnectionLostHandler(f func(c asdu.Connect))

	LogMode(enable bool)
	SetLogProvider(p clog.LogProvider)
}

type serverSpec struct {
	SrvSession
	option      ClientOption
	closeCancel context.CancelFunc
	cyber       secevent.Emitter
}

// NewServerSpecial new special server
func NewServerSpecial(handler ServerHandlerInterface, o *ClientOption) ServerSpecial {
	sf := &serverSpec{
		SrvSession: SrvSession{
			config:  &o.config,
			params:  &o.params,
			handler: handler,

			rcvASDU:  make(chan []byte, 1024),
			sendASDU: make(chan []byte, 1024),
			rcvRaw:   make(chan []byte, 1024),
			sendRaw:  make(chan []byte, 1024), // may not block!

			Clog: clog.NewLogger("cs104 serverSpec => "),
		},
		option: *o,
	}
	sf.cyber.Protocol, sf.cyber.Role = "iec104", "server-special"
	sf.SrvSession.cyber = &sf.cyber
	sf.SrvSession.guard = guardFor(o.policy, &sf.cyber)
	return sf
}

// SetOnConnectHandler set on connect handler
func (sf *serverSpec) SetOnConnectHandler(f func(conn asdu.Connect)) {
	sf.onConnection = f
}

// SetConnectionLostHandler set connection lost handler
func (sf *serverSpec) SetConnectionLostHandler(f func(c asdu.Connect)) {
	sf.connectionLost = f
}

// Start start the server,and return quickly,if it nil,the server will disconnected background,other failed
func (sf *serverSpec) Start() error {
	if sf.option.server == nil {
		return errors.New("empty remote server")
	}

	sf.rwMux.Lock()
	if !atomic.CompareAndSwapUint32(&sf.status, initial, disconnected) {
		sf.rwMux.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	sf.closeCancel = cancel
	sf.rwMux.Unlock()
	go sf.running(ctx)
	return nil
}

func (sf *serverSpec) running(ctx context.Context) {
	defer sf.setConnectStatus(initial)
	defer sf.cyber.Close()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		sf.Debug("connecting server %+v", sf.option.server)
		conn, err := openConnection(sf.option.server, sf.option.TLSConfig, sf.config.ConnectTimeout0)
		if err != nil {
			sf.Error("connect failed, %v", err)
			sf.emit(secevent.Event{Kind: secevent.KindConnDialFailed, Err: err,
				Peer:   secevent.PeerInfo{Network: "tcp"},
				Detail: fmt.Sprintf("could not connect to %v", sf.option.server)})
			reportDialError(sf.emit, err)
			if !sf.option.autoReconnect {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(sf.option.reconnectInterval):
			}
			continue
		}
		sf.Debug("connect success")
		sf.conn = conn
		sf.run(ctx)
		sf.Debug("disconnected server %+v", sf.option.server)
		if !sf.option.autoReconnect {
			return
		}
		select {
		case <-ctx.Done():
			return
		// Jitter retries, but let shutdown interrupt the delay.
		case <-time.After(time.Millisecond * time.Duration(500+rand.Intn(500))):
		}
	}
}

func (sf *serverSpec) IsClosed() bool {
	return sf.connectStatus() == initial
}

func (sf *serverSpec) Close() error {
	if sf.connectStatus() == initial {
		sf.cyber.Close()
	}
	sf.rwMux.Lock()
	if sf.closeCancel != nil {
		sf.closeCancel()
	}
	sf.rwMux.Unlock()
	return nil
}
