// Copyright 2020 thinkgos (thinkgo@aliyun.com).  All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs104

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/clog"
	"github.com/riclolsen/go-iecp5/secevent"
)

// timeoutResolution is seconds according to companion standard 104,
// subclass 6.9, caption "Definition of time outs". However, then
// of a second make this system much more responsive i.c.w. S-frames.
const timeoutResolution = 100 * time.Millisecond

// Server the common server
type Server struct {
	config    Config
	params    asdu.Params
	handler   ServerHandlerInterface
	TLSConfig *tls.Config
	mux       sync.Mutex
	sessions  map[*SrvSession]struct{}
	listen    net.Listener
	// served is set once a listener has been served, closeRequested by a
	// Close that came before that; both are guarded by mux.
	served         bool
	closeRequested bool
	onConnection   func(asdu.Connect)
	connectionLost func(asdu.Connect)
	clog.Clog
	wg           sync.WaitGroup
	serverNumber int
	// configErr is why the last SetConfig fell back to DefaultConfig.
	configErr error
	// cyber delivers security events; see SetCyberEventSink.
	cyber secevent.Emitter
	// guard applies the security policy; nil until SetSecurityPolicy.
	guard *secevent.Guard
	// spontaneous data a lost session left unconfirmed, sent first by
	// the next session (SetRetainUnconfirmed); retainMax bounds it.
	retainMu   sync.Mutex
	retainMax  int
	retained   [][]byte
	retainNote func(string)
}

// SetRetainUnconfirmed makes the server keep the spontaneous ASDUs a lost
// session left unconfirmed (at most max, the oldest dropped first) and send
// them first on the next session that starts data transfer. For a
// server with one controlling station at a time (one redundancy group);
// max 0 turns it off. note, when not nil, is told what is kept.
func (sf *Server) SetRetainUnconfirmed(max int, note func(string)) {
	sf.retainMu.Lock()
	sf.retainMax, sf.retainNote = max, note
	if max <= 0 {
		sf.retained = nil
	}
	sf.retainMu.Unlock()
}

func (sf *Server) retainData(d [][]byte) {
	sf.retainMu.Lock()
	defer sf.retainMu.Unlock()
	if sf.retainMax <= 0 {
		return
	}
	sf.retained = append(sf.retained, d...)
	msg := fmt.Sprintf("connection lost: %d unconfirmed spontaneous ASDU(s) kept for the next connection", len(sf.retained))
	if over := len(sf.retained) - sf.retainMax; over > 0 {
		sf.retained = sf.retained[over:]
		msg += fmt.Sprintf(" (%d oldest dropped)", over)
	}
	if sf.retainNote != nil {
		sf.retainNote(msg)
	} else {
		sf.Warn("%s", msg)
	}
}

func (sf *Server) takeRetained() [][]byte {
	sf.retainMu.Lock()
	defer sf.retainMu.Unlock()
	r := sf.retained
	sf.retained = nil
	return r
}

// NewServer new a server, default config and default asdu.ParamsWide params
func NewServer(handler ServerHandlerInterface) *Server {
	sf := &Server{
		config:   DefaultConfig(),
		params:   *asdu.ParamsWide,
		handler:  handler,
		sessions: make(map[*SrvSession]struct{}),
		Clog:     clog.NewLogger("cs104 server => "),
	}
	sf.cyber.Protocol, sf.cyber.Role = "iec104", "server"
	return sf
}

// SetConfig sets the config. An invalid config is not used: DefaultConfig()
// is, and the reason is logged here and again when ListenAndServer starts.
func (sf *Server) SetConfig(cfg Config) *Server {
	if err := cfg.Valid(); err != nil {
		sf.config = DefaultConfig()
		sf.configErr = err
		sf.Error("invalid config, using the defaults instead: %v", err)
	} else {
		sf.config = cfg
		sf.configErr = nil
	}
	return sf
}

// SetParams set asdu params if params is valid it will use asdu.ParamsWide
func (sf *Server) SetParams(p *asdu.Params) *Server {
	if err := p.Valid(); err != nil {
		sf.params = *asdu.ParamsWide
	} else {
		sf.params = *p
	}
	return sf
}

// SetTLSConfig set tls config
func (sf *Server) SetTLSConfig(t *tls.Config) *Server {
	sf.TLSConfig = t
	return sf
}

// ListenAndServer run the server. It blocks until the listener fails or the
// server is closed, and returns the error that stopped it.
func (sf *Server) ListenAndServer(addr string) error {
	var listen net.Listener
	var err error

	if sf.TLSConfig != nil {
		listen, err = tls.Listen("tcp", addr, sf.TLSConfig)
	} else {
		listen, err = net.Listen("tcp", addr)
	}

	if err != nil {
		sf.Critical("server run failed, %v", err)
		return err
	}
	return sf.serve(listen)
}

// serve accepts connections from listen until it is closed.
func (sf *Server) serve(listen net.Listener) error {
	if sf.guard == nil {
		// Without a policy the peer is still identified, MAC included, and
		// changes are still noticed; nothing is limited or refused.
		sf.guard = secevent.NewGuard(secevent.Policy{}, &sf.cyber)
	}
	sf.mux.Lock()
	if sf.closeRequested {
		sf.closeRequested = false
		sf.mux.Unlock()
		_ = listen.Close()
		return net.ErrClosed
	}
	sf.served = true
	sf.listen = listen
	sf.mux.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = sf.Close()
		sf.Debug("server stop")
	}()
	sf.Debug("server run")
	if sf.configErr != nil {
		sf.Error("running with the default config, the one set was invalid: %v", sf.configErr)
	}
	if advice := sf.config.flowControlAdvice(); advice != "" {
		sf.Warn("%s", advice)
	}
	var backoff time.Duration
	for {
		conn, err := listen.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				sf.Critical("server run failed, %v", err)
				return err
			}
			// Anything else, such as running out of file descriptors, is not
			// a reason to stop serving: a peer able to exhaust descriptors
			// would otherwise switch the outstation off with it. Wait, as
			// net/http does, and keep accepting.
			if backoff == 0 {
				backoff = 5 * time.Millisecond
			} else if backoff *= 2; backoff > time.Second {
				backoff = time.Second
			}
			sf.Critical("accept failed, retrying in %v: %v", backoff, err)
			sf.cyber.Emit(secevent.Event{Kind: secevent.KindConnAcceptError, Err: err,
				Detail: fmt.Sprintf("accept failed, retrying in %v", backoff)})
			time.Sleep(backoff)
			continue
		}
		backoff = 0

		sf.wg.Add(1)
		go func() {
			defer sf.wg.Done()
			id := secevent.NextSessionID()
			peer := peerInfoFromConn(conn)
			g := sf.guard

			// Admission comes first and costs nothing: a peer that is not
			// expected, or is over a limit, is closed before the TLS
			// handshake or a single byte is read.
			if g != nil {
				var ok bool
				if peer, ok = g.Admit(peer, id); !ok {
					_ = conn.Close()
					return
				}
				defer g.Release(peer)
			}

			// The TLS handshake is done here, bounded by t₀, rather than
			// lazily inside the first read: a failed or stalled handshake is
			// then seen for what it is and cannot hold a session slot.
			if tc, ok := conn.(*tls.Conn); ok {
				_ = tc.SetDeadline(time.Now().Add(sf.config.ConnectTimeout0))
				if err := tc.HandshakeContext(ctx); err != nil {
					sf.Warn("TLS handshake with %v failed: %v", conn.RemoteAddr(), err)
					sf.reportTLSError(err, peer, id)
					_ = conn.Close()
					return
				}
				_ = tc.SetDeadline(time.Time{})
				peer.TLS = tlsPeerInfo(tc.ConnectionState())
				if g != nil {
					g.ObserveTLS(peer, id)
				}
			}
			sess := &SrvSession{
				config:   &sf.config,
				params:   &sf.params,
				handler:  sf.handler,
				conn:     conn,
				rcvASDU:  make(chan []byte, sf.config.RecvUnAckLimitW<<4),
				sendASDU: make(chan []byte, sf.config.SendUnAckLimitK<<4),
				rcvRaw:   make(chan []byte, sf.config.RecvUnAckLimitW<<5),
				sendRaw:  make(chan []byte, sf.config.SendUnAckLimitK<<5), // may not block!

				onConnection:   sf.onConnection,
				connectionLost: sf.connectionLost,
				Clog:           sf.Clog,
				serverNumber:   sf.serverNumber,
				cyber:          &sf.cyber,
				inbound:        true,
				guard:          g,
				presetID:       id,
				presetPeer:     &peer,
			}
			sf.retainMu.Lock()
			if sf.retainMax > 0 {
				sess.retain, sess.takeRetained = sf.retainData, sf.takeRetained
			}
			sf.retainMu.Unlock()
			sf.mux.Lock()
			sf.sessions[sess] = struct{}{}
			sf.mux.Unlock()
			sess.run(ctx)
			sf.mux.Lock()
			delete(sf.sessions, sess)
			sf.mux.Unlock()
		}()
	}
}

// Close stops the server and waits for its sessions to end. A Close that
// comes before the server has started makes the next ListenAndServer return
// at once with net.ErrClosed.
//
// Called from a handler or a connection callback, which runs on a session
// that Close would have to wait for, it returns without waiting.
func (sf *Server) Close() error {
	var err error

	sf.mux.Lock()
	if sf.listen != nil {
		err = sf.listen.Close()
		sf.listen = nil
	} else if !sf.served {
		sf.closeRequested = true
	}
	sf.mux.Unlock()

	finish := func() {
		sf.wg.Wait()
		sf.cyber.Close()
	}
	if onSessionGoroutine() {
		go finish()
	} else {
		finish()
	}
	return err
}

// onSessionGoroutine reports whether the caller is running on a goroutine of
// a server session.
func onSessionGoroutine() bool {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	for n == len(pcs) {
		pcs = make([]uintptr, 2*len(pcs))
		n = runtime.Callers(2, pcs)
	}
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*SrvSession).run") ||
			strings.HasSuffix(f.Function, ".(*SrvSession).handlerLoop") {
			return true
		}
		if !more {
			return false
		}
	}
}

// activeSessions returns the sessions whose master has data transfer started.
// A connected master that has not sent STARTDT, such as the standby side of a
// redundancy group, takes no part in a broadcast.
func (sf *Server) activeSessions() []*SrvSession {
	sf.mux.Lock()
	defer sf.mux.Unlock()
	sessions := make([]*SrvSession, 0, len(sf.sessions))
	for k := range sf.sessions {
		if k.dataActive.Load() {
			sessions = append(sessions, k)
		}
	}
	return sessions
}

// Send imp interface Connect
// Send broadcasts an ASDU to every master with data transfer started.
//
// It reports an error when a session could not accept the ASDU: a session's
// send buffer is finite and SrvSession.Send does not block, so a burst that
// outruns the link is refused rather than queued. Every session is still
// attempted, so one master that is not keeping up does not stop the others.
//
// Do not discard this error. An outstation that ignores it believes it
// answered an interrogation in full while the master has holes it cannot
// see, which is the hardest kind of fault to find from either end. Use
// SendWait when the ASDU must go out even if the link is momentarily behind.
//
// A retry re-sends to the sessions that did accept the ASDU. When duplicates
// matter, use SendWait, which retries only the sessions that refused it.
func (sf *Server) Send(a *asdu.ASDU) error {
	var total, failed int
	var firstErr error
	for _, k := range sf.activeSessions() {
		total++
		if err := k.Send(a.Clone()); err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	switch {
	case failed == 0:
		return nil
	case failed == total:
		return firstErr
	default:
		return fmt.Errorf("%d of %d sessions could not accept the ASDU: %w",
			failed, total, firstErr)
	}
}

// SendWait broadcasts an ASDU, waiting for room when a session's send buffer
// is full rather than losing the ASDU for that master.
//
// Each session is retried on its own, so a session that already accepted the
// ASDU never receives it twice. Waiting is usually what an outstation wants:
// the buffer drains as the master acknowledges, so a full buffer means the
// link is momentarily behind, not that the data is unwanted.
//
// It gives up on a session when ctx is done, and reports how many sessions
// never took it.
func (sf *Server) SendWait(ctx context.Context, a *asdu.ASDU) error {
	const retry = 2 * time.Millisecond

	sessions := sf.activeSessions()

	var failed int
	var firstErr error
	for _, sess := range sessions {
		// A master that stops data transfer while we wait is owed nothing.
		for sess.dataActive.Load() {
			err := sess.Send(a.Clone())
			if err == nil {
				break
			}
			if !errors.Is(err, ErrBufferFulled) {
				// A closed connection or a malformed ASDU will not be fixed
				// by waiting.
				failed++
				if firstErr == nil {
					firstErr = err
				}
				break
			}
			select {
			case <-ctx.Done():
				failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("send buffer full: %w", ctx.Err())
				}
			case <-time.After(retry):
				continue
			}
			break
		}
	}

	switch {
	case failed == 0:
		return nil
	case failed == len(sessions):
		return firstErr
	default:
		return fmt.Errorf("%d of %d sessions could not accept the ASDU: %w",
			failed, len(sessions), firstErr)
	}
}

// Params imp interface Connect
func (sf *Server) Params() *asdu.Params { return &sf.params }

// UnderlyingConn imp interface Connect
func (sf *Server) UnderlyingConn() net.Conn { return nil }

// SetInfoObjTimeZone set info object time zone
func (sf *Server) SetInfoObjTimeZone(zone *time.Location) {
	sf.params.InfoObjTimeZone = zone
}

// SetOnConnectionHandler set on connect handler
func (sf *Server) SetOnConnectionHandler(f func(asdu.Connect)) {
	sf.onConnection = f
}

// SetConnectionLostHandler set connect lost handler
func (sf *Server) SetConnectionLostHandler(f func(asdu.Connect)) {
	sf.connectionLost = f
}

// Get the number of sessions
func (sf *Server) GetSessionsLen() int {
	sf.mux.Lock()
	n := len(sf.sessions)
	sf.mux.Unlock()
	return n
}

func (sf *Server) SetServerNumber(n int) {
	sf.serverNumber = n
	sf.cyber.Endpoint = n
}
