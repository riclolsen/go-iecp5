// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/internal/peerinfo"
	"github.com/riclolsen/go-iecp5/secevent"
)

// serverCyber is the security state of a Server.
type serverCyber struct {
	sessionID atomic.Uint64
	em        secevent.Emitter
}

// SetCyberEventSink sets where the server delivers security events; nil turns
// them off. Events cover connections turned away, failed TLS handshakes, link
// frames no conforming master sends, and the commands received.
func (sf *Server) SetCyberEventSink(s secevent.Sink) *Server {
	sf.cyber.em.SetSink(s)
	return sf
}

// SetCyberDispatcher shares one secevent.Dispatcher between endpoints.
func (sf *Server) SetCyberDispatcher(d *secevent.Dispatcher) *Server {
	sf.cyber.em.SetDispatcher(d)
	return sf
}

// SecurityStats returns the security event counters.
func (sf *Server) SecurityStats() secevent.Stats { return sf.cyber.em.Stats() }

// PeerInfo describes what is known of the other end.
func (sf *Server) PeerInfo() secevent.PeerInfo { return peerinfo.Of(sf.Port()) }

// ReportCyberEvent raises a security event for this server.
func (sf *Server) ReportCyberEvent(e secevent.Event) { sf.emit(e) }

func (sf *Server) emit(e secevent.Event) {
	if !sf.cyber.em.Enabled() {
		return
	}
	if e.Peer.Network == "" {
		e.Peer = sf.PeerInfo()
	}
	if e.SessionID == 0 {
		e.SessionID = sf.cyber.sessionID.Load()
	}
	if !e.Peer.LocalAddr.IsValid() {
		e.Local = fmt.Sprintf("link %d", sf.config.LinkAddress)
	}
	sf.cyber.em.Emit(e)
}

func (sf *Server) linkEvent(kind secevent.Kind, act secevent.Action, detail string, f *cs101.Frame) secevent.Event {
	return secevent.Event{Kind: kind, Action: act, Detail: detail,
		Fields: secevent.FieldLinkAddr, LinkAddr: uint16(f.GetLinkAddress())}
}

// asduEvent describes a received ASDU. The type is left to the detail, because
// the event's type field names the types of IEC 101 and 104.
func (sf *Server) asduEvent(kind secevent.Kind, act secevent.Action, detail string, a *ASDU) secevent.Event {
	return secevent.Event{Kind: kind, Action: act, Detail: detail,
		Fields: secevent.FieldCommonAddr, CommonAddr: asdu.CommonAddr(a.CommonAddr)}
}

func (sf *Server) reportBusy(a net.Addr) {
	e := secevent.Event{Kind: secevent.KindConnRejectedBusy, Action: secevent.ActRejected,
		Detail: "connection refused: another connection is being served"}
	e.Peer.Network = "tcp"
	if ap, err := netip.ParseAddrPort(a.String()); err == nil {
		e.Peer.RemoteAddr = ap
	}
	sf.emit(e)
}

func (sf *Server) reportHandshake(a net.Addr, err error) {
	sf.Warn("TLS handshake with %s failed: %v", a, err)
	sf.emit(cs101.HandshakeEvent("IEC 103", a, err))
}
