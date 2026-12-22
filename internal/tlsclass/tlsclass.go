// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

// Package tlsclass says why a TLS handshake failed, as a security event.
package tlsclass

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/riclolsen/go-iecp5/secevent"
)

// Event is a classified TLS failure. TLS describes the certificate that was
// rejected, when that is what happened.
type Event struct {
	secevent.Event
	TLS *secevent.TLSPeer
}

// Protocol names the protocol carried over the TLS connection, so that a peer
// speaking it in the clear can be told from a scanner.
type Protocol struct {
	Name string
	// Starts reports whether b can be the first byte of a plaintext frame.
	Starts func(b byte) bool
}

// Classify maps a handshake failure to a security event. handshake tells
// whether err is known to come from a handshake: a dialling endpoint cannot
// tell an unrecognised failure from a refused connect, so none is raised.
func Classify(err error, handshake bool, proto Protocol) (Event, bool) {
	var out Event
	out.Err = err
	var cve *tls.CertificateVerificationError
	var rhe tls.RecordHeaderError
	msg := err.Error()
	switch {
	case errors.As(err, &cve):
		out.Kind, out.Action = secevent.KindTLSCertRejected, secevent.ActRejected
		out.Detail = "the peer's certificate was rejected: " + cve.Err.Error()
		if len(cve.UnverifiedCertificates) > 0 {
			out.TLS = peer(cve.UnverifiedCertificates[0])
		}
	case errors.As(err, &rhe):
		if proto.Starts(rhe.RecordHeader[0]) {
			out.Kind = secevent.KindTLSPlaintext
			out.Detail = "a peer is speaking plaintext " + proto.Name + " to the TLS port"
		} else {
			out.Kind = secevent.KindTLSNonTLSProbe
			out.Detail = fmt.Sprintf("non-TLS bytes on the TLS port (starting % x): a scanner or the wrong protocol", rhe.RecordHeader[:])
		}
		out.Action = secevent.ActRejected
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		out.Kind, out.Action = secevent.KindTLSHandshakeTO, secevent.ActDisconnected
		out.Detail = "the TLS handshake did not complete in time"
	case strings.Contains(msg, "client didn't provide a certificate"):
		out.Kind, out.Action = secevent.KindTLSNoClientCert, secevent.ActRejected
		out.Detail = "a client certificate is required and none was presented"
	case strings.Contains(msg, "remote error: tls: bad certificate"),
		strings.Contains(msg, "remote error: tls: unknown certificate authority"),
		strings.Contains(msg, "remote error: tls: certificate expired"),
		strings.Contains(msg, "remote error: tls: unknown certificate"),
		strings.Contains(msg, "remote error: tls: certificate required"):
		out.Kind, out.Action = secevent.KindTLSLocalCertReject, secevent.ActRejected
		out.Detail = "the peer rejected OUR certificate (" + msg + ")"
	default:
		if !handshake {
			return out, false
		}
		out.Kind, out.Action = secevent.KindTLSHandshakeFailed, secevent.ActRejected
		out.Detail = "TLS handshake failed"
	}
	return out, true
}

func peer(c *x509.Certificate) *secevent.TLSPeer {
	sum := sha256.Sum256(c.Raw)
	return &secevent.TLSPeer{Subject: c.Subject.String(), Issuer: c.Issuer.String(),
		SerialHex: c.SerialNumber.Text(16), NotAfter: c.NotAfter,
		FingerprintSHA256: hex.EncodeToString(sum[:])}
}
