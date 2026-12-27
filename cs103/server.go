// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riclolsen/go-iecp5/clog"
	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/secevent"
)

// handlerQueueSize is how many requests may wait for the handlers. When it is
// full the device answers NACK and the master repeats the request.
const handlerQueueSize = 50

// queued is an encoded ASDU waiting to be polled.
type queued struct {
	raw      []byte
	typ      TypeID
	fun, inf byte
}

// request is an ASDU from the master waiting for a handler.
type request struct {
	a       *ASDU
	noReply bool   // broadcast: every device got it, none may answer
	giGen   uint64 // the interrogation this request started
}

// Server is an IEC 60870-5-103 secondary station: a protection device. It
// speaks only when polled. Data sent with the Send methods is buffered, events
// as class 1 and cyclic measurands as class 2, until the master asks for it.
type Server struct {
	config  ServerConfig
	handler ServerHandlerInterface
	cyber   serverCyber
	clog.Clog

	// Lifecycle.
	mu      sync.Mutex
	cancel  context.CancelFunc
	port    io.ReadWriteCloser
	running bool

	connected  atomic.Bool
	linkActive atomic.Bool

	// Output buffers. Interrogation replies wait apart from events, so that
	// events overtake them and a new interrogation can discard them.
	dataMu sync.Mutex
	class1 []queued
	gi     []queued
	class2 []queued
	giGen  uint64

	// Link state, owned by linkLoop.
	fcbExpected bool
	lastResp    []byte // answer to the last frame with FCV=1, for repetitions
}

// NewServer creates a device. It fails when cfg is not valid.
func NewServer(handler ServerHandlerInterface, cfg ServerConfig) (*Server, error) {
	if handler == nil {
		return nil, errors.New("cs103: a server needs a handler")
	}
	if err := cfg.Valid(); err != nil {
		return nil, err
	}
	sf := &Server{
		config:  cfg,
		handler: handler,
		Clog:    clog.NewLogger(fmt.Sprintf("cs103 server [%s] => ", cfg.transportLabel())),
	}
	sf.cyber.em.Protocol, sf.cyber.em.Role = "iec103", "server"
	return sf, nil
}

// SetLogMode enables or disables logging output. It is off by default.
func (sf *Server) SetLogMode(enable bool) { sf.LogMode(enable) }

// Start opens the transport and serves the master in the background.
func (sf *Server) Start() error {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if sf.running {
		return errors.New("cs103: server already started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	sf.running, sf.cancel = true, cancel
	go sf.run(ctx)
	return nil
}

// Close stops the server. It does not wait for running handlers, so it may be
// called from one.
func (sf *Server) Close() error {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if sf.cancel == nil {
		if !sf.running {
			sf.cyber.em.Close()
		}
		return errors.New("cs103: server not running")
	}
	sf.cancel()
	sf.cancel = nil
	return nil
}

// IsConnected reports whether the transport is open.
func (sf *Server) IsConnected() bool { return sf.connected.Load() }

// IsLinkActive reports whether the master has reset the link on the current
// connection.
func (sf *Server) IsLinkActive() bool { return sf.linkActive.Load() }

// Port returns the current transport, or nil when disconnected.
func (sf *Server) Port() io.ReadWriteCloser {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.port
}

func (sf *Server) run(ctx context.Context) {
	tr := cs101.NewTransporter(sf.config.Transport, sf.config.Serial, sf.config.TCP)
	tr.SetBusyHandler(sf.reportBusy)
	tr.SetHandshakeErrorHandler(sf.reportHandshake)
	defer func() {
		_ = tr.Close()
		sf.cyber.em.Close()
		sf.mu.Lock()
		if sf.cancel != nil {
			sf.cancel()
			sf.cancel = nil
		}
		sf.running = false
		sf.mu.Unlock()
	}()

	for ctx.Err() == nil {
		conn, desc, err := tr.Open(ctx)
		if err == nil {
			sf.Debug("%s connected", desc)
			sf.serveConn(ctx, conn)
		} else if ctx.Err() == nil {
			sf.Error("Failed to open transport: %v", err)
		}
		if sf.config.Transport == TransportSerial {
			return // a serial port is opened once
		}
		if err != nil || sf.config.Transport == TransportTCPClient {
			select {
			case <-time.After(sf.config.ReconnectInterval):
			case <-ctx.Done():
			}
		}
	}
}

// serveConn runs one connection until it ends.
func (sf *Server) serveConn(ctx context.Context, conn io.ReadWriteCloser) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sf.mu.Lock()
	sf.port = conn
	sf.mu.Unlock()
	sf.cyber.sessionID.Store(secevent.NextSessionID())
	sf.fcbExpected, sf.lastResp = true, nil
	sf.supersedeGI() // an interrogation belongs to the connection that asked
	sf.linkActive.Store(false)
	sf.connected.Store(true)

	frames := make(chan *cs101.Frame, 20)
	requests := make(chan request, handlerQueueSize)
	var wg sync.WaitGroup
	for _, loop := range []func(){
		func() { sf.recvLoop(ctx, conn, frames) },
		func() { sf.linkLoop(ctx, conn, frames, requests) },
		func() { sf.handlerLoop(ctx, requests) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			loop()
		}()
	}

	<-ctx.Done()
	sf.connected.Store(false)
	sf.linkActive.Store(false)
	_ = conn.Close() // ends a blocked read or write
	wg.Wait()
	sf.mu.Lock()
	sf.port = nil
	sf.mu.Unlock()
	sf.Debug("Connection closed")
}

// recvLoop reads frames until the transport fails.
func (sf *Server) recvLoop(ctx context.Context, conn io.Reader, frames chan<- *cs101.Frame) {
	for ctx.Err() == nil {
		frame, err := cs101.ParseFrame(conn, linkAddrSize, &ctx)
		switch {
		case err == nil:
			select {
			case frames <- frame:
			case <-ctx.Done():
			}
		case errors.Is(err, cs101.ErrChecksumMismatch), errors.Is(err, cs101.ErrInvalidStartChar),
			errors.Is(err, cs101.ErrLengthMismatch), errors.Is(err, cs101.ErrInvalidEndChar),
			errors.Is(err, cs101.ErrFrameTooShort), errors.Is(err, cs101.ErrFrameLenExceeded):
			sf.Warn("Frame rejected: %v", err)
			sf.emit(secevent.Event{Kind: secevent.KindProtoCS101Frame, Action: secevent.ActIgnored,
				Detail: "link frame rejected: " + err.Error(), Err: err})
		default:
			if ctx.Err() == nil {
				sf.Debug("Transport read ended: %v", err)
			}
			return
		}
	}
}

// linkLoop answers the master. It is the only writer of the transport, and it
// never waits for a handler.
func (sf *Server) linkLoop(ctx context.Context, conn io.Writer, frames <-chan *cs101.Frame, requests chan<- request) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-frames:
			resp := sf.handleFrame(frame, requests)
			if resp == nil {
				continue
			}
			sf.Debug("TX [% X]", resp)
			if _, err := conn.Write(resp); err != nil {
				if ctx.Err() == nil {
					sf.Error("Failed to write frame: %v", err)
				}
				return
			}
		}
	}
}

// handleFrame processes one frame and returns the octets to answer with, or
// nil when the frame gets no answer.
func (sf *Server) handleFrame(frame *cs101.Frame, requests chan<- request) []byte {
	if frame.Start == cs101.SingleCharAck {
		return nil // another device answering on a shared line
	}
	ctrl := frame.GetControlField()
	addr := byte(frame.GetLinkAddress())
	sf.Debug("RX control %02X address %d [% X]", frame.Control, addr, frame.ASDU)
	broadcast := addr == GlobalCommonAddr
	if addr != sf.config.LinkAddress && !broadcast {
		sf.emit(sf.linkEvent(secevent.KindLinkForeignAddress, secevent.ActIgnored,
			fmt.Sprintf("frame for link address %d, this station is %d", addr, sf.config.LinkAddress), frame))
		return nil
	}
	if !ctrl.PRM {
		sf.emit(sf.linkEvent(secevent.KindLinkWrongPRM, secevent.ActIgnored,
			"frame from a secondary station arrived at a secondary station", frame))
		return nil
	}
	if broadcast {
		// All devices would answer at once, so only SEND/NO REPLY is taken.
		if ctrl.Fun != cs101.PrimFcUserDataNoConf {
			sf.emit(sf.linkEvent(secevent.KindLinkBroadcastReply, secevent.ActIgnored,
				fmt.Sprintf("broadcast frame with function %d asks for a reply", ctrl.Fun), frame))
			return nil
		}
		sf.dispatch(frame, true, requests)
		return nil
	}

	if !ctrl.FCV {
		switch ctrl.Fun {
		case cs101.PrimFcResetLink:
			return sf.reset(frame, CauseResetCU)
		case PrimFcResetFCB:
			return sf.reset(frame, CauseResetFCB)
		case cs101.PrimFcReqStatus:
			return sf.fixed(cs101.SecFcRespStatus, sf.class1Pending())
		case cs101.PrimFcUserDataNoConf:
			sf.dispatch(frame, false, requests)
			return nil
		case cs101.PrimFcUserDataConf, cs101.PrimFcReqData1, cs101.PrimFcReqData2:
			// Without a valid FCB a repetition cannot be told from a new
			// frame, and data would be lost or a command run twice.
			sf.emit(sf.linkEvent(secevent.KindProtoCS101FCV, secevent.ActIgnored,
				fmt.Sprintf("function %d with FCV=0", ctrl.Fun), frame))
			return nil
		}
		return sf.notImplemented(ctrl, frame)
	}

	// The FCB means nothing before the first reset. Silence makes the master
	// give up and reset the link, where an answer could keep it from doing so.
	if !sf.linkActive.Load() {
		sf.Debug("Ignoring function %d, the link has not been reset yet", ctrl.Fun)
		return nil
	}

	// The FCB alternates over all frames with FCV=1. One that does not is the
	// repetition of a frame whose answer got lost: answer the same again. With
	// nothing answered since the reset it cannot be a repetition.
	if ctrl.FCB != sf.fcbExpected && sf.lastResp != nil {
		sf.Debug("Repeated frame, sending the last answer again")
		sf.emit(sf.linkEvent(secevent.KindSeqFCBRepeat, secevent.ActObserved,
			fmt.Sprintf("FCB %v, expected %v: repeated or replayed frame", ctrl.FCB, sf.fcbExpected), frame))
		return sf.lastResp
	}

	var resp []byte
	switch ctrl.Fun {
	case cs101.PrimFcUserDataConf:
		if len(requests) == cap(requests) {
			// The FCB stays, so the repetition is taken as a new frame.
			sf.Warn("Handlers are busy, answering NACK")
			return sf.fixed(cs101.SecFcConfNACK, sf.class1Pending())
		}
		sf.dispatch(frame, false, requests)
		resp = sf.fixed(cs101.SecFcConfACK, sf.class1Pending())
	case cs101.PrimFcReqData1:
		resp = sf.pollResponse(1)
	case cs101.PrimFcReqData2:
		resp = sf.pollResponse(2)
	default:
		resp = sf.notImplemented(ctrl, frame)
	}
	sf.fcbExpected, sf.lastResp = !ctrl.FCB, resp
	return resp
}

// reset handles both resets. The reset of the communication unit also discards
// what waits to be polled.
func (sf *Server) reset(frame *cs101.Frame, cause Cause) []byte {
	sf.Debug("Link reset by the master: %s", cause)
	sf.emit(sf.linkEvent(secevent.KindCtrlLinkReset, secevent.ActObserved, "the primary reset the link: "+cause.String(), frame))
	if cause == CauseResetCU {
		sf.dataMu.Lock()
		sf.class1, sf.class2 = nil, nil
		sf.dataMu.Unlock()
		sf.supersedeGI()
	}
	sf.fcbExpected, sf.lastResp = true, nil
	if err := sf.SendIdentification(cause); err != nil {
		sf.Warn("No identification queued: %v", err)
	}
	sf.linkActive.Store(true)
	return sf.fixed(cs101.SecFcConfACK, sf.class1Pending())
}

func (sf *Server) notImplemented(ctrl cs101.ControlField, frame *cs101.Frame) []byte {
	sf.emit(sf.linkEvent(secevent.KindProtoCS101Function, secevent.ActRejected,
		fmt.Sprintf("link function %d is not supported", ctrl.Fun), frame))
	return sf.fixed(cs101.SecFcRespLinkNI, false)
}

// fixed encodes a fixed length answer.
func (sf *Server) fixed(fun byte, acd bool) []byte {
	return sf.encode(cs101.NewFixedFrame(secControl(fun, acd), []byte{sf.config.LinkAddress}))
}

func (sf *Server) encode(f *cs101.Frame) []byte {
	raw, err := f.MarshalBinary(linkAddrSize)
	if err != nil { // queued ASDUs are checked when they are sent
		sf.Error("Failed to encode frame: %v", err)
		return nil
	}
	return raw
}

func secControl(fun byte, acd bool) byte {
	c := fun & cs101.CtrlFuncMask
	if acd {
		c |= cs101.CtrlACD
	}
	return c
}

// pollResponse answers a class 1 or class 2 poll. A class 2 poll does not get
// class 1 data: ACD tells the master to ask for it.
func (sf *Server) pollResponse(class int) []byte {
	sf.dataMu.Lock()
	queues := []*[]queued{&sf.class1, &sf.gi}
	if class == 2 {
		queues = []*[]queued{&sf.class2}
	}
	var raw []byte
	for _, q := range queues {
		if len(*q) > 0 {
			raw = (*q)[0].raw
			*q = (*q)[1:]
			break
		}
	}
	acd := len(sf.class1)+len(sf.gi) > 0
	sf.dataMu.Unlock()
	if raw == nil {
		return sf.fixed(cs101.SecFcUserDataNoRep, acd)
	}
	return sf.encode(cs101.NewDataFrame(secControl(cs101.SecFcUserDataConf, acd), []byte{sf.config.LinkAddress}, raw))
}

func (sf *Server) class1Pending() bool {
	sf.dataMu.Lock()
	defer sf.dataMu.Unlock()
	return len(sf.class1)+len(sf.gi) > 0
}

// supersedeGI drops the interrogation in progress and returns the number of
// the next one.
func (sf *Server) supersedeGI() uint64 {
	sf.dataMu.Lock()
	defer sf.dataMu.Unlock()
	sf.gi = nil
	sf.giGen++
	return sf.giGen
}

// dispatch decodes user data and passes it to the handlers.
func (sf *Server) dispatch(frame *cs101.Frame, broadcast bool, requests chan<- request) {
	a := new(ASDU)
	if err := a.UnmarshalBinary(frame.ASDU); err != nil {
		sf.badASDU(frame.ASDU, err)
		return
	}
	if a.CommonAddr != sf.config.LinkAddress && a.CommonAddr != GlobalCommonAddr {
		sf.Warn("Ignoring %s: this device is %d", a, sf.config.LinkAddress)
		sf.emit(sf.asduEvent(secevent.KindAccessUnknownCA, secevent.ActIgnored, "ASDU for another common address", a))
		return
	}
	if broadcast && a.Type != TypTimeSync {
		sf.Warn("Ignoring broadcast %s: only time synchronization may be broadcast", a)
		sf.emit(sf.asduEvent(secevent.KindAccessBroadcastMisuse, secevent.ActIgnored, "broadcast of "+a.Type.String(), a))
		return
	}
	req := request{a: a, noReply: broadcast}
	if a.Type == TypGeneralInterrogation {
		req.giGen = sf.supersedeGI()
	}
	select {
	case requests <- req:
	default: // only unconfirmed data gets here with the queue full
		sf.Warn("Handlers are busy, dropping unconfirmed %s", a)
	}
}

func (sf *Server) badASDU(raw []byte, err error) {
	sf.Warn("Failed to decode ASDU: %v", err)
	sf.emit(secevent.Event{Kind: secevent.KindProtoASDUInvalid, Action: secevent.ActIgnored,
		Detail: "ASDU rejected by the decoder: " + err.Error(), Err: err, Raw: raw})
}

// handlerLoop runs the handlers, one request at a time.
func (sf *Server) handlerLoop(ctx context.Context, requests <-chan request) {
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-requests:
			sf.Debug("Processing %s", req.a)
			if err := sf.safely(func() error { return sf.handler.ASDUHandlerAll(sf, req.a) }); err != nil {
				sf.Warn("Error in ASDUHandlerAll: %v", err)
			}
			if err := sf.handle(req); err != nil {
				sf.Warn("Error handling %s: %v", req.a, err)
			}
		}
	}
}

// safely turns a panic of a handler into an error.
func (sf *Server) safely(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic recovered in handler: %v", r)
			sf.Always("%v\n%s", err, debug.Stack())
		}
	}()
	return f()
}

func (sf *Server) handle(req request) error {
	a := req.a
	switch a.Type {
	case TypTimeSync:
		t, err := a.GetTimeSync()
		if err != nil {
			sf.badASDU(nil, err)
			return nil
		}
		sf.emit(sf.asduEvent(secevent.KindCtrlClockSync, secevent.ActObserved, "clock synchronisation to "+t.Format(time.RFC3339Nano), a))
		if t.IsZero() {
			return errors.New("the time is marked invalid")
		}
		if err := sf.safely(func() error { return sf.handler.TimeSyncHandler(sf, t) }); err != nil || req.noReply {
			return err
		}
		r := NewASDU(TypTimeSync, vsqOne(), CauseTimeSync, sf.config.LinkAddress)
		return sf.reply(r.AppendBytes(a.InfoObj...))

	case TypGeneralInterrogation:
		scn, err := a.GetGeneralInterrogation()
		if err != nil {
			sf.badASDU(nil, err)
			return nil
		}
		sf.emit(sf.asduEvent(secevent.KindCtrlInterrogation, secevent.ActObserved, fmt.Sprintf("general interrogation, SCN %d", scn), a))
		var infos []TimeTaggedInfo
		if err := sf.safely(func() (err error) {
			infos, err = sf.handler.InterrogationHandler(sf, scn)
			return err
		}); err != nil {
			// There is no negative answer; ending it would tell the master
			// that it has the complete state.
			return err
		}
		return sf.queueGI(req.giGen, scn, infos)

	case TypGeneralCommand:
		cmd, err := a.GetGeneralCommand()
		if err != nil {
			sf.badASDU(nil, err)
			return nil
		}
		if cmd.Dco != DCOOn && cmd.Dco != DCOOff {
			err = fmt.Errorf("invalid double command %d", cmd.Dco)
		} else {
			err = sf.safely(func() error { return sf.handler.CommandHandler(sf, cmd) })
		}
		kind, act, cause := secevent.KindCmdReceived, secevent.ActObserved, CauseCommandAckPos
		if err != nil {
			kind, act, cause = secevent.KindCmdRejected, secevent.ActRejected, CauseCommandAckNeg
		}
		e := sf.asduEvent(kind, act, fmt.Sprintf("general command FUN=%d INF=%d", cmd.Fun, cmd.Inf), a)
		e.Value, e.Err = cmd.Dco.String(), err
		sf.emit(e)
		// DCO and DPI use the same values for off and on.
		return errors.Join(err, sf.reply(NewTimeTaggedASDU(sf.config.LinkAddress, cause,
			TimeTaggedInfo{Fun: cmd.Fun, Inf: cmd.Inf, Dpi: DPI(cmd.Dco), Time: time.Now(), Sin: cmd.Rii})))

	default:
		return sf.safely(func() error { return sf.handler.ASDUHandler(sf, a) })
	}
}

// queueGI buffers the answer to an interrogation, unless a newer one, a reset
// or a new connection has made it obsolete.
func (sf *Server) queueGI(gen uint64, scn byte, infos []TimeTaggedInfo) error {
	out := make([]queued, 0, len(infos)+1)
	for _, info := range infos {
		q, err := encodeASDU(NewTimeTaggedASDU(sf.config.LinkAddress, CauseGI, info))
		if err != nil {
			return err
		}
		out = append(out, q)
	}
	q, err := encodeASDU(NewGITerminationASDU(sf.config.LinkAddress, scn))
	if err != nil {
		return err
	}
	sf.dataMu.Lock()
	defer sf.dataMu.Unlock()
	if gen == sf.giGen {
		sf.gi = append(out, q)
	}
	return nil
}

func encodeASDU(a *ASDU) (queued, error) {
	raw, err := a.MarshalBinary()
	return queued{raw: raw, typ: a.Type, fun: a.Fun(), inf: a.Inf()}, err
}

// reply buffers an answer of the server itself. It may use twice the space of
// events, so that events do not crowd out answers.
func (sf *Server) reply(a *ASDU) error { return sf.enqueue1(a, 2*sf.config.MaxQueueSize) }

func (sf *Server) enqueue1(a *ASDU, limit int) error {
	q, err := encodeASDU(a)
	if err != nil {
		return err
	}
	sf.dataMu.Lock()
	defer sf.dataMu.Unlock()
	if len(sf.class1) >= limit {
		return ErrSendQueueFull
	}
	sf.class1 = append(sf.class1, q)
	return nil
}

// sendBulk buffers an ASDU of a long transmission. It uses at most half of the
// buffer, so that events still find room.
func (sf *Server) sendBulk(a *ASDU) error {
	if !sf.IsConnected() {
		return ErrUseClosedConnection
	}
	return sf.enqueue1(a, max(1, sf.config.MaxQueueSize/2))
}

// Send buffers an ASDU until the master polls for it: as class 2 when its
// cause is CauseCyclic, as class 1 otherwise. A class 2 ASDU replaces one of
// the same type, FUN and INF that is still waiting, so the master always gets
// the latest values.
//
// Masters start with a reset of the communication unit, which empties the
// buffers: what was not polled before it is lost, and the master learns the
// current state from its general interrogation.
func (sf *Server) Send(a *ASDU) error {
	if !sf.IsConnected() {
		return ErrUseClosedConnection
	}
	if a.Coa != CauseCyclic {
		return sf.enqueue1(a, sf.config.MaxQueueSize)
	}
	q, err := encodeASDU(a)
	if err != nil {
		return err
	}
	sf.dataMu.Lock()
	defer sf.dataMu.Unlock()
	for i, old := range sf.class2 {
		if old.typ == q.typ && old.fun == q.fun && old.inf == q.inf {
			sf.class2[i] = q
			return nil
		}
	}
	if len(sf.class2) >= sf.config.MaxQueueSize {
		return ErrSendQueueFull
	}
	sf.class2 = append(sf.class2, q)
	return nil
}

// SendEvent sends a state change as ASDU 1. The cause is usually
// CauseSpontaneous, or CauseRemoteOperation or CauseLocalOperation for a
// change caused by a command. A zero Time is sent as invalid.
func (sf *Server) SendEvent(cause Cause, info TimeTaggedInfo) error {
	return sf.Send(NewTimeTaggedASDU(sf.config.LinkAddress, cause, info))
}

// SendFaultEvent sends an event of a fault as ASDU 2, which adds the fault
// number and the time since the fault started.
func (sf *Server) SendFaultEvent(info TimeTaggedInfo) error {
	return sf.Send(NewTimeTaggedRelASDU(sf.config.LinkAddress, CauseSpontaneous, info))
}

// SendMeasurands sends cyclic measurands as ASDU 3 (typ TypMeasurandsI, up to
// 4 values) or ASDU 9 (typ TypMeasurandsII, up to 9 values).
func (sf *Server) SendMeasurands(typ TypeID, info MeasurandsInfo) error {
	a, err := NewMeasurandsASDU(typ, sf.config.LinkAddress, CauseCyclic, info)
	if err != nil {
		return err
	}
	return sf.Send(a)
}

// SendFaultLocation sends a fault location as ASDU 4.
func (sf *Server) SendFaultLocation(info TimeTaggedMeasurandsInfo) error {
	return sf.Send(NewTimeTaggedMeasurandsASDU(sf.config.LinkAddress, CauseSpontaneous, info))
}

// SendIdentification sends the identification message, ASDU 5. The server does
// so by itself after a reset; a device that has just started may send it with
// CauseStartRestart or CausePowerOn.
func (sf *Server) SendIdentification(cause Cause) error {
	info := sf.config.Identification
	switch cause {
	case CauseResetFCB:
		info.Inf = InfResetFCB
	case CauseResetCU:
		info.Inf = InfResetCU
	case CauseStartRestart:
		info.Inf = InfStartRestart
	case CausePowerOn:
		info.Inf = InfPowerOn
	default:
		return fmt.Errorf("cs103: %s is not a cause of an identification message", cause)
	}
	a, err := NewIdentificationASDU(sf.config.LinkAddress, cause, info)
	if err != nil {
		return err
	}
	return sf.reply(a)
}
