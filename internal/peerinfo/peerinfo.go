// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

// Package peerinfo describes the other end of a connection for security
// events.
package peerinfo

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"net"
	"net/netip"

	"github.com/riclolsen/go-iecp5/secevent"
)

// stater is a connection that remembers its TLS state once the handshake is
// done, for transports whose handshake runs lazily on the first read.
type stater interface {
	TLSState() (tls.ConnectionState, bool)
}

// Of describes the peer of a transport: its addresses and, over TLS, the
// certificate it presented. Anything that is not a network connection is a
// serial line.
func Of(transport any) secevent.PeerInfo {
	conn, ok := transport.(net.Conn)
	if !ok {
		return secevent.PeerInfo{Network: "serial"}
	}
	p := secevent.PeerInfo{Network: "tcp", RemoteAddr: addr(conn.RemoteAddr()), LocalAddr: addr(conn.LocalAddr())}
	switch c := conn.(type) {
	case stater:
		if cs, ok := c.TLSState(); ok {
			p.TLS = TLS(cs)
		}
	case *tls.Conn:
		// Blocks while a handshake is running, so only hand a tls.Conn in
		// once its handshake is done.
		if cs := c.ConnectionState(); cs.HandshakeComplete {
			p.TLS = TLS(cs)
		}
	}
	return p
}

func addr(a net.Addr) netip.AddrPort {
	if a == nil {
		return netip.AddrPort{}
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

// TLS summarizes the state of a TLS connection.
func TLS(cs tls.ConnectionState) *secevent.TLSPeer {
	t := &secevent.TLSPeer{
		Version: cs.Version, CipherSuite: cs.CipherSuite, ServerName: cs.ServerName,
		Verified: len(cs.VerifiedChains) > 0,
	}
	if len(cs.PeerCertificates) > 0 {
		c := cs.PeerCertificates[0]
		sum := sha256.Sum256(c.Raw)
		t.Subject, t.Issuer = c.Subject.String(), c.Issuer.String()
		t.SerialHex = c.SerialNumber.Text(16)
		t.NotAfter = c.NotAfter
		t.FingerprintSHA256 = hex.EncodeToString(sum[:])
	}
	return t
}
