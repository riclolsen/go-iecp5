package cs103

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/secevent"
)

// device is a server handler whose reactions a test can replace.
type device struct {
	gi    func(scn byte) ([]TimeTaggedInfo, error)
	cmd   func(c *Server, cmd GeneralCommandInfo) error
	sync  chan time.Time
	other chan *ASDU
}

func newDevice() *device {
	return &device{
		gi: func(byte) ([]TimeTaggedInfo, error) {
			return []TimeTaggedInfo{
				{Fun: FunOvercurrentProtection, Inf: InfProtectionActive, Dpi: DPIOn, Time: time.Now()},
				{Fun: FunOvercurrentProtection, Inf: InfAutoRecloserActive, Dpi: DPIOff, Time: time.Now()},
			}, nil
		},
		cmd:   func(*Server, GeneralCommandInfo) error { return nil },
		sync:  make(chan time.Time, 100),
		other: make(chan *ASDU, 100),
	}
}

func (d *device) InterrogationHandler(_ *Server, scn byte) ([]TimeTaggedInfo, error) {
	return d.gi(scn)
}
func (d *device) CommandHandler(c *Server, cmd GeneralCommandInfo) error { return d.cmd(c, cmd) }
func (d *device) TimeSyncHandler(_ *Server, t time.Time) error           { d.sync <- t; return nil }
func (d *device) ASDUHandler(_ *Server, a *ASDU) error                   { d.other <- a; return nil }
func (d *device) ASDUHandlerAll(*Server, *ASDU) error                    { return nil }

func testServer(t testing.TB, d *device) *Server {
	t.Helper()
	cfg := DefaultServerConfig()
	cfg.Transport = TransportTCPServer
	cfg.TCP.Address = "unused"
	cfg.LinkAddress = 3
	cfg.Identification = IdentificationInfo{Fun: FunOvercurrentProtection, ASCII: "RELAY", Extra: []byte{1, 2, 3, 4}}
	srv, err := NewServer(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func recv[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// selfSigned returns the TLS configurations of a server and of a client that
// trusts it.
func selfSigned(t *testing.T) (srv, cli *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}},
		&tls.Config{RootCAs: pool}
}

// startTCP starts a server and a client that dials it.
func startTCP(t *testing.T, d *device, h ClientHandlerInterface, srvTLS, cliTLS *tls.Config) (*Server, *Client) {
	t.Helper()
	srv := testServer(t, d)
	srv.config.TCP = TCPConfig{Address: freeAddr(t), TLSConfig: srvTLS, ConnectTimeout: 5 * time.Second}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	cfg := testConfig()
	cfg.Transport = TransportTCPClient
	cfg.TCP = TCPConfig{Address: srv.config.TCP.Address, TLSConfig: cliTLS, ConnectTimeout: 5 * time.Second}
	opt := NewOption()
	if err := opt.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(true).SetReconnectInterval(50 * time.Millisecond)
	cli := NewClient(h, opt)
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return srv, cli
}

func TestClientAndServer(t *testing.T) {
	for _, transport := range []string{"line", "tcp", "tls"} {
		t.Run(transport, func(t *testing.T) {
			d, h := newDevice(), newRecHandler()
			d.cmd = func(c *Server, cmd GeneralCommandInfo) error {
				if cmd.Inf == InfLEDReset {
					return errors.New("not now")
				}
				return c.SendEvent(CauseRemoteOperation, TimeTaggedInfo{Fun: cmd.Fun, Inf: cmd.Inf, Dpi: DPI(cmd.Dco), Time: time.Now()})
			}
			var srv *Server
			var cli *Client
			switch transport {
			case "line":
				a, b := pipeLine()
				srv = testServer(t, d)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { srv.serveConn(ctx, b); close(done) }()
				t.Cleanup(func() { cancel(); <-done })
				var stop context.CancelFunc
				cli, stop = startClient(t, h, testConfig(), a)
				t.Cleanup(stop)
			case "tcp":
				srv, cli = startTCP(t, d, h, nil, nil)
			case "tls":
				s, c := selfSigned(t)
				srv, cli = startTCP(t, d, h, s, c)
			}

			// Start-up: identification, time synchronization, interrogation.
			if id := recv(t, "identification", h.ident); id.ASCII != "RELAY" || id.Fun != 160 || id.Inf != InfResetCU ||
				id.Col != 2 || !bytes.Equal(id.Extra, []byte{1, 2, 3, 4}) {
				t.Errorf("identification %+v", id)
			}
			if at := recv(t, "time synchronization", d.sync); time.Since(at).Abs() > time.Minute {
				t.Errorf("time %v", at)
			}
			for _, want := range []byte{InfProtectionActive, InfAutoRecloserActive} {
				if ev := recv(t, "interrogation reply", h.events); ev.Inf != want {
					t.Errorf("interrogation reply %+v, want INF %d", ev, want)
				}
			}
			recv(t, "end of interrogation", h.giTerm)
			if !srv.IsLinkActive() {
				t.Error("link not active")
			}

			// Spontaneous data.
			at := time.Now().UTC().Truncate(time.Millisecond)
			fault := TimeTaggedInfo{Fun: 160, Inf: InfGeneralTrip, Dpi: DPIOn, RelativeTime: 40, FaultNumber: 7, Time: at}
			if err := srv.SendFaultEvent(fault); err != nil {
				t.Fatal(err)
			}
			if got := recv(t, "fault event", h.events); got != fault {
				t.Errorf("fault event %+v, want %+v", got, fault)
			}
			if err := srv.SendMeasurands(TypMeasurandsII, MeasurandsInfo{Fun: 160, Inf: InfMeasurandIL123VL123,
				Values: []Measurand{NewMeasurand(0.5), NewMeasurand(-0.25)}}); err != nil {
				t.Fatal(err)
			}
			if m := recv(t, "measurands", h.meas); len(m.Values) != 2 || m.Values[0].Val != 2048 || m.Values[1].Val != -1024 {
				t.Errorf("measurands %+v", m)
			}

			// Commands.
			if err := cli.GeneralCommand(3, 160, InfAutoRecloserActive, DCOOn, 42); err != nil {
				t.Fatal(err)
			}
			if ev := recv(t, "state change", h.events); ev.Inf != InfAutoRecloserActive || ev.Dpi != DPIOn {
				t.Errorf("state change %+v", ev)
			}
			if ack := recv(t, "acknowledgement", h.cmdAcks); ack.Sin != 42 || ack.Dpi != DPIOn {
				t.Errorf("acknowledgement %+v", ack)
			}
			if err := cli.GeneralInterrogation(3, 9); err != nil {
				t.Fatal(err)
			}
			if scn := recv(t, "end of interrogation", h.giTerm); scn != 9 {
				t.Errorf("SCN %d, want 9", scn)
			}
		})
	}
}

func TestServerSurvivesReconnect(t *testing.T) {
	d, h := newDevice(), newRecHandler()
	srv, _ := startTCP(t, d, h, nil, nil)
	for i := 0; i < 3; i++ {
		recv(t, "identification", h.ident)
		recv(t, "end of interrogation", h.giTerm)
		for len(h.events) > 0 {
			<-h.events
		}
		if p := srv.Port(); p != nil {
			_ = p.Close()
		}
	}
}

func TestServerReportsASecondMaster(t *testing.T) {
	d, h, c := newDevice(), newRecHandler(), &collector{}
	srv, _ := startTCP(t, d, h, nil, nil)
	srv.SetCyberEventSink(c)
	recv(t, "identification", h.ident)
	conn, err := net.Dial("tcp", srv.config.TCP.Address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if e := c.wait(t, secevent.KindConnRejectedBusy); e.Protocol != "iec103" || e.Peer.RemoteAddr.String() != conn.LocalAddr().String() {
		t.Errorf("%+v", e)
	}
}

func TestServerCloseFromAHandler(t *testing.T) {
	d, h := newDevice(), newRecHandler()
	closed := make(chan error, 1)
	d.cmd = func(c *Server, _ GeneralCommandInfo) error { closed <- c.Close(); return nil }
	srv, cli := startTCP(t, d, h, nil, nil)
	recv(t, "end of interrogation", h.giTerm)
	if err := cli.GeneralCommand(3, 160, 16, DCOOn, 1); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, "return of Close", closed); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if srv.Start() == nil { // only possible once everything has stopped
			break
		}
		if time.Now().After(end) {
			t.Fatal("the server did not stop")
		}
	}
	if srv.Start() == nil {
		t.Error("started twice")
	}
}

// --- frame by frame ---

// bench drives the link layer directly, so that the absence of an answer can
// be checked without waiting.
type bench struct {
	t    testing.TB
	srv  *Server
	reqs chan request
	fcb  bool
}

func newBench(t testing.TB, d *device) *bench {
	b := &bench{t: t, srv: testServer(t, d), reqs: make(chan request, handlerQueueSize), fcb: true}
	b.srv.fcbExpected = true
	b.srv.connected.Store(true)
	return b
}

// send passes a frame to the device and returns the decoded answer, or nil.
func (b *bench) send(addr, fun byte, fcv, fcb bool, a *ASDU) *cs101.Frame {
	b.t.Helper()
	f := cs101.NewFixedFrame(primControl(fun, fcv, fcb), []byte{addr})
	if a != nil {
		raw, err := a.MarshalBinary()
		if err != nil {
			b.t.Fatal(err)
		}
		f = cs101.NewDataFrame(primControl(fun, fcv, fcb), []byte{addr}, raw)
	}
	resp := b.srv.handleFrame(f, b.reqs)
	if resp == nil {
		return nil
	}
	ctx := context.Background()
	out, err := cs101.ParseFrame(bytes.NewReader(resp), linkAddrSize, &ctx)
	if err != nil {
		b.t.Fatalf("the device sent a bad frame: %v", err)
	}
	if c := out.GetControlField(); c.PRM || byte(out.GetLinkAddress()) != 3 {
		b.t.Fatalf("answer with PRM=%v from address %d", c.PRM, out.GetLinkAddress())
	}
	return out
}

// next sends a frame with FCV=1 and the FCB in turn.
func (b *bench) next(fun byte, a *ASDU) *cs101.Frame {
	b.t.Helper()
	f := b.send(3, fun, true, b.fcb, a)
	b.fcb = !b.fcb
	return f
}

// run executes the requests waiting for the handlers.
func (b *bench) run() {
	for len(b.reqs) > 0 {
		_ = b.srv.handle(<-b.reqs)
	}
}

func (b *bench) reset(fun byte) {
	b.t.Helper()
	if f := b.send(3, fun, false, false, nil); f == nil || f.GetControlField().Fun != cs101.SecFcConfACK || !f.GetControlField().ACD {
		b.t.Fatalf("reset answered with %+v", f)
	}
	b.fcb = true
}

// drain polls class 1 until it is empty and returns what came.
func (b *bench) drain() (out []*ASDU) {
	b.t.Helper()
	for {
		f := b.next(cs101.PrimFcReqData1, nil)
		if f.Start == cs101.StartFixed {
			if c := f.GetControlField(); c.Fun != cs101.SecFcUserDataNoRep || c.ACD {
				b.t.Fatalf("empty class 1 answered with %s", c)
			}
			return out
		}
		out = append(out, asduOf(b.t, f))
	}
}

func asduOf(t testing.TB, f *cs101.Frame) *ASDU {
	t.Helper()
	if f == nil || f.Start != cs101.StartVariable || f.GetControlField().Fun != cs101.SecFcUserDataConf {
		t.Fatalf("no user data: %+v", f)
	}
	a := new(ASDU)
	if err := a.UnmarshalBinary(f.ASDU); err != nil {
		t.Fatal(err)
	}
	return a
}

func event(inf byte) TimeTaggedInfo {
	return TimeTaggedInfo{Fun: 160, Inf: inf, Dpi: DPIOn, Time: time.Now()}
}

func TestResets(t *testing.T) {
	b := newBench(t, newDevice())
	_ = b.srv.SendEvent(CauseSpontaneous, event(1))
	_ = b.srv.SendMeasurands(TypMeasurandsI, MeasurandsInfo{Values: make([]Measurand, 1)})

	// Reset of the frame count bit keeps the data.
	b.reset(PrimFcResetFCB)
	got := b.drain()
	if len(got) != 2 || got[0].Inf() != 1 || got[1].Type != TypIdentification || got[1].Coa != CauseResetFCB || got[1].Inf() != InfResetFCB {
		t.Errorf("after the FCB reset: %v", got)
	}
	// Reset of the communication unit discards it.
	_ = b.srv.SendEvent(CauseSpontaneous, event(1))
	b.reset(cs101.PrimFcResetLink)
	got = b.drain()
	if len(got) != 1 || got[0].Coa != CauseResetCU || got[0].Inf() != InfResetCU {
		t.Errorf("after the CU reset: %v", got)
	}
	if f := b.next(cs101.PrimFcReqData2, nil); f.Start != cs101.StartFixed {
		t.Error("class 2 data survived the CU reset")
	}
}

func TestSilenceBeforeTheFirstReset(t *testing.T) {
	d := newDevice()
	d.cmd = func(*Server, GeneralCommandInfo) error { t.Error("a command ran"); return nil }
	b := newBench(t, d)
	_ = b.srv.SendEvent(CauseSpontaneous, event(1))

	// A master that kept its link state over a reconnect goes on polling. It
	// gets no answer with either FCB, so that it resets the link.
	cmd := NewGeneralCommandASDU(3, 160, 16, DCOOn, 5)
	for _, fcb := range []bool{false, true} {
		for name, f := range map[string]*cs101.Frame{
			"class 1 poll": b.send(3, cs101.PrimFcReqData1, true, fcb, nil),
			"class 2 poll": b.send(3, cs101.PrimFcReqData2, true, fcb, nil),
			"command":      b.send(3, cs101.PrimFcUserDataConf, true, fcb, cmd),
		} {
			if f != nil {
				t.Errorf("%s with FCB %v answered: %+v", name, fcb, f)
			}
		}
	}
	b.run()
	if f := b.send(3, cs101.PrimFcReqStatus, false, false, nil); f == nil {
		t.Error("no answer to the status request")
	}

	// The reset starts the link, and the waiting event is still there.
	b.reset(PrimFcResetFCB)
	if got := b.drain(); len(got) != 2 || got[0].Inf() != 1 || got[1].Type != TypIdentification {
		t.Errorf("after the reset: %v", got)
	}
}

func TestRepeatedFrames(t *testing.T) {
	runs := 0
	d := newDevice()
	d.cmd = func(*Server, GeneralCommandInfo) error { runs++; return nil }
	b := newBench(t, d)
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	_ = b.srv.SendEvent(CauseSpontaneous, event(1))
	_ = b.srv.SendEvent(CauseSpontaneous, event(2))

	// The answer was lost: the same event comes again, then the next one.
	fcb := b.fcb
	for i := 0; i < 3; i++ {
		if a := asduOf(t, b.send(3, cs101.PrimFcReqData1, true, fcb, nil)); a.Inf() != 1 {
			t.Fatalf("poll %d: INF %d, want 1", i, a.Inf())
		}
	}
	b.fcb = !fcb
	if a := asduOf(t, b.next(cs101.PrimFcReqData1, nil)); a.Inf() != 2 {
		t.Errorf("INF %d, want 2", a.Inf())
	}

	// A repeated command runs once.
	cmd := NewGeneralCommandASDU(3, 160, 16, DCOOn, 5)
	fcb = b.fcb
	b.send(3, cs101.PrimFcUserDataConf, true, fcb, cmd)
	b.send(3, cs101.PrimFcUserDataConf, true, fcb, cmd)
	b.fcb = !fcb
	b.run()
	if runs != 1 {
		t.Errorf("the command ran %d times", runs)
	}
	if got := b.drain(); len(got) != 1 {
		t.Errorf("%d acknowledgements", len(got))
	}
}

func TestPollingClasses(t *testing.T) {
	b := newBench(t, newDevice())
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	meas := func(v int16) MeasurandsInfo {
		return MeasurandsInfo{Fun: 160, Inf: 144, Values: []Measurand{{Val: v}}}
	}
	_ = b.srv.SendMeasurands(TypMeasurandsI, meas(1))
	_ = b.srv.SendMeasurands(TypMeasurandsI, meas(2))
	_ = b.srv.SendEvent(CauseSpontaneous, event(1))

	// Only the latest measurands are kept, and ACD announces the event.
	f := b.next(cs101.PrimFcReqData2, nil)
	if m, err := asduOf(t, f).GetMeasurands(); err != nil || m.Values[0].Val != 2 || !f.GetControlField().ACD {
		t.Errorf("%+v, %v, ACD %v", m, err, f.GetControlField().ACD)
	}
	// An empty class 2 does not hand out class 1 data.
	f = b.next(cs101.PrimFcReqData2, nil)
	if c := f.GetControlField(); f.Start != cs101.StartFixed || c.Fun != cs101.SecFcUserDataNoRep || !c.ACD {
		t.Errorf("empty class 2: %s", c)
	}
	if f = b.send(3, cs101.PrimFcReqStatus, false, false, nil); !f.GetControlField().ACD || f.GetControlField().Fun != cs101.SecFcRespStatus {
		t.Errorf("status: %s", f.GetControlField())
	}
	if got := b.drain(); len(got) != 1 {
		t.Errorf("%d events", len(got))
	}
}

func TestFramesThatGetNoAnswer(t *testing.T) {
	d := newDevice()
	d.cmd = func(*Server, GeneralCommandInfo) error { t.Error("a command ran"); return nil }
	d.gi = func(byte) ([]TimeTaggedInfo, error) { t.Error("an interrogation ran"); return nil, nil }
	b := newBench(t, d)
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	cmd := NewGeneralCommandASDU(GlobalCommonAddr, 160, 16, DCOOn, 5)
	for name, f := range map[string]*cs101.Frame{
		"another device":          b.send(4, cs101.PrimFcReqStatus, false, false, nil),
		"broadcast reset":         b.send(255, cs101.PrimFcResetLink, false, false, nil),
		"broadcast poll":          b.send(255, cs101.PrimFcReqData1, true, b.fcb, nil),
		"broadcast command":       b.send(255, cs101.PrimFcUserDataNoConf, false, false, cmd),
		"broadcast interrogation": b.send(255, cs101.PrimFcUserDataNoConf, false, false, NewGeneralInterrogationASDU(255, 1)),
		"command without FCB":     b.send(3, cs101.PrimFcUserDataConf, false, false, NewGeneralCommandASDU(3, 160, 16, DCOOn, 5)),
		"broadcast time":          b.send(255, cs101.PrimFcUserDataNoConf, false, false, NewTimeSyncASDU(255, time.Now())),
	} {
		if f != nil {
			t.Errorf("%s answered with %s", name, f.GetControlField())
		}
	}
	b.run()
	if len(d.sync) != 1 {
		t.Errorf("%d time synchronizations, want 1", len(d.sync))
	}
	if got := b.drain(); len(got) != 0 {
		t.Errorf("a broadcast was answered: %v", got)
	}
	// Addressed to the device, the time is confirmed as received.
	req := NewTimeSyncASDU(3, time.Now())
	b.next(cs101.PrimFcUserDataConf, req)
	b.run()
	if got := b.drain(); len(got) != 1 || got[0].Coa != CauseTimeSync || !bytes.Equal(got[0].InfoObj, req.InfoObj) {
		t.Errorf("time confirmation %v", got)
	}
	// An ASDU for another common address is taken by the link and dropped.
	b.next(cs101.PrimFcUserDataConf, NewGeneralCommandASDU(4, 160, 16, DCOOn, 5))
	b.run()
	if f := b.send(3, cs101.PrimFcTestLink, true, b.fcb, nil); f.GetControlField().Fun != cs101.SecFcRespLinkNI {
		t.Errorf("unsupported function answered with %s", f.GetControlField())
	}
}

func TestInterrogationOrderAndReplacement(t *testing.T) {
	b := newBench(t, newDevice())
	b.reset(cs101.PrimFcResetLink)
	b.drain()

	b.next(cs101.PrimFcUserDataConf, NewGeneralInterrogationASDU(3, 1))
	b.run()
	if a := asduOf(t, b.next(cs101.PrimFcReqData1, nil)); a.Coa != CauseGI {
		t.Fatalf("got %s", a)
	}
	// An event overtakes the rest of the interrogation.
	_ = b.srv.SendEvent(CauseSpontaneous, event(77))
	if a := asduOf(t, b.next(cs101.PrimFcReqData1, nil)); a.Inf() != 77 {
		t.Errorf("got %s before the event", a)
	}
	// Two more requests: only the last one is answered, in full.
	b.next(cs101.PrimFcUserDataConf, NewGeneralInterrogationASDU(3, 2))
	b.next(cs101.PrimFcUserDataConf, NewGeneralInterrogationASDU(3, 3))
	b.run()
	got := b.drain()
	if len(got) != 3 || got[0].Coa != CauseGI || got[1].Coa != CauseGI {
		t.Fatalf("answer %v", got)
	}
	if scn, err := got[2].GetGITermination(); err != nil || scn != 3 {
		t.Errorf("SCN %d (%v), want 3", scn, err)
	}
	// A reset ends an interrogation whose handler has yet to run.
	b.next(cs101.PrimFcUserDataConf, NewGeneralInterrogationASDU(3, 4))
	b.reset(cs101.PrimFcResetLink)
	b.run()
	if got := b.drain(); len(got) != 1 || got[0].Type != TypIdentification {
		t.Errorf("after the reset: %v", got)
	}
}

func TestCommandAcknowledgement(t *testing.T) {
	d := newDevice()
	d.cmd = func(_ *Server, cmd GeneralCommandInfo) error {
		switch cmd.Inf {
		case 17:
			return errors.New("refused")
		case 18:
			panic("boom")
		}
		return nil
	}
	b := newBench(t, d)
	b.srv.Clog.SetLogProvider(silent{})
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	for _, c := range []struct {
		inf  byte
		dco  DCO
		want Cause
	}{
		{16, DCOOff, CauseCommandAckPos},
		{17, DCOOn, CauseCommandAckNeg},
		{18, DCOOn, CauseCommandAckNeg},
		{16, 0, CauseCommandAckNeg},
		{16, 3, CauseCommandAckNeg},
	} {
		b.next(cs101.PrimFcUserDataConf, NewGeneralCommandASDU(3, 160, c.inf, c.dco, 200))
		b.run()
		got := b.drain()
		if len(got) != 1 || got[0].Coa != c.want {
			t.Errorf("INF %d %s: %v, want %s", c.inf, c.dco, got, c.want)
			continue
		}
		if info, err := got[0].GetTimeTagged(); err != nil || info.Sin != 200 || info.Inf != c.inf || info.Dpi != DPI(c.dco) {
			t.Errorf("INF %d: %+v, %v", c.inf, info, err)
		}
	}
}

// silent drops the log of an expected panic.
type silent struct{}

func (silent) Critical(string, ...any) {}
func (silent) Error(string, ...any)    {}
func (silent) Warn(string, ...any)     {}
func (silent) Debug(string, ...any)    {}

// With the handlers stuck the device keeps answering polls, and refuses
// commands in a way that the master's repetition of them is taken as new.
func TestBusyHandlers(t *testing.T) {
	runs := 0
	d := newDevice()
	d.cmd = func(*Server, GeneralCommandInfo) error { runs++; return nil }
	b := newBench(t, d)
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	cmd := NewGeneralCommandASDU(3, 160, 16, DCOOn, 5)
	for i := 0; i < handlerQueueSize; i++ {
		if f := b.next(cs101.PrimFcUserDataConf, cmd); f.GetControlField().Fun != cs101.SecFcConfACK {
			t.Fatalf("command %d: %s", i, f.GetControlField())
		}
	}
	fcb := b.fcb
	if f := b.send(3, cs101.PrimFcUserDataConf, true, fcb, cmd); f.GetControlField().Fun != cs101.SecFcConfNACK {
		t.Fatalf("full queue: %s", f.GetControlField())
	}
	b.run()
	if f := b.send(3, cs101.PrimFcUserDataConf, true, fcb, cmd); f.GetControlField().Fun != cs101.SecFcConfACK {
		t.Fatalf("repetition: %s", f.GetControlField())
	}
	b.fcb = !fcb
	b.run()
	if runs != handlerQueueSize+1 {
		t.Errorf("%d commands ran, want %d", runs, handlerQueueSize+1)
	}
}

func TestServerSecurityEvents(t *testing.T) {
	b, c := newBench(t, newDevice()), &collector{}
	b.srv.SetCyberEventSink(c)
	defer b.srv.cyber.em.Close()
	b.reset(cs101.PrimFcResetLink)
	b.send(9, cs101.PrimFcReqStatus, false, false, nil)
	b.next(cs101.PrimFcUserDataConf, &ASDU{Type: TypGeneralCommand, Coa: CauseGeneralCommand, CommonAddr: 3}) // no FUN or INF
	b.next(cs101.PrimFcUserDataConf, NewGeneralCommandASDU(4, 160, 16, DCOOn, 5))
	b.next(cs101.PrimFcUserDataConf, NewGeneralCommandASDU(3, 160, 16, DCOOn, 5))
	b.run()
	for _, k := range []secevent.Kind{secevent.KindCtrlLinkReset, secevent.KindLinkForeignAddress,
		secevent.KindProtoASDUInvalid, secevent.KindAccessUnknownCA, secevent.KindCmdReceived} {
		if e := c.wait(t, k); e.Protocol != "iec103" || e.Role != "server" {
			t.Errorf("%s from %s %s", k, e.Protocol, e.Role)
		}
	}
}

func TestServerReportsAFailedHandshake(t *testing.T) {
	srvTLS, cliTLS := selfSigned(t)
	c, h := &collector{}, newRecHandler()
	srv, _ := startTCP(t, newDevice(), h, srvTLS, nil) // the client speaks plaintext
	srv.SetCyberEventSink(c)
	c.wait(t, secevent.KindTLSPlaintext)
	// The slot stays free for a master that does speak TLS.
	conn, err := tls.Dial("tcp", srv.config.TCP.Address, cliTLS)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestFaultLocationAndStartMessage(t *testing.T) {
	b := newBench(t, newDevice())
	b.reset(cs101.PrimFcResetLink)
	b.drain()
	_ = b.srv.SendFaultLocation(TimeTaggedMeasurandsInfo{Fun: 128, Inf: InfFaultLocation, Value: 1.5, FaultNumber: 2})
	if err := b.srv.SendIdentification(CauseStartRestart); err != nil {
		t.Fatal(err)
	}
	if b.srv.SendIdentification(CauseCyclic) == nil {
		t.Error("identification with a cyclic cause accepted")
	}
	got := b.drain()
	if len(got) != 2 || got[1].Coa != CauseStartRestart || got[1].Inf() != InfStartRestart {
		t.Fatalf("got %v", got)
	}
	if loc, err := got[0].GetTimeTaggedMeasurands(); err != nil || loc.Value != 1.5 || loc.FaultNumber != 2 {
		t.Errorf("fault location %+v, %v", loc, err)
	}
}

func TestSendLimits(t *testing.T) {
	b := newBench(t, newDevice())
	for i := 0; i < b.srv.config.MaxQueueSize; i++ {
		if err := b.srv.SendEvent(CauseSpontaneous, event(1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.srv.SendEvent(CauseSpontaneous, event(1)); !errors.Is(err, ErrSendQueueFull) {
		t.Errorf("full queue: %v", err)
	}
	if err := b.srv.Send(&ASDU{Type: 200, Coa: 1, InfoObj: make([]byte, ASDUSizeMax)}); !errors.Is(err, ErrLengthOutOfRange) {
		t.Errorf("oversized: %v", err)
	}
	b.srv.connected.Store(false)
	if err := b.srv.SendEvent(CauseSpontaneous, event(1)); !errors.Is(err, ErrUseClosedConnection) {
		t.Errorf("disconnected: %v", err)
	}
}

func TestServerConfig(t *testing.T) {
	ok := func() ServerConfig {
		c := DefaultServerConfig()
		c.Transport, c.TCP.Address = TransportTCPServer, ":0"
		return c
	}
	if _, err := NewServer(newDevice(), ok()); err != nil {
		t.Errorf("valid configuration: %v", err)
	}
	if _, err := NewServer(nil, ok()); err == nil {
		t.Error("accepted a nil handler")
	}
	for name, change := range map[string]func(*ServerConfig){
		"no address":        func(c *ServerConfig) { c.TCP.Address = "" },
		"no serial port":    func(c *ServerConfig) { c.Transport = TransportSerial },
		"broadcast address": func(c *ServerConfig) { c.LinkAddress = 255 },
		"long name":         func(c *ServerConfig) { c.Identification.ASCII = "NINECHARS" },
		"negative queue":    func(c *ServerConfig) { c.MaxQueueSize = -1 },
	} {
		c := ok()
		change(&c)
		if _, err := NewServer(newDevice(), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// FuzzServerFrames feeds the device arbitrary control fields and user data.
func FuzzServerFrames(f *testing.F) {
	f.Add([]byte{0x40, 0x7a, 0x5a}, []byte{7, 0x81, 9, 3, 255, 0, 1})
	f.Add([]byte{0x40, 0x73, 0x5a, 0x7a}, []byte{20, 0x81, 20, 3, 160, 16, 2, 9})
	f.Add([]byte{0x47, 0x44, 0x73}, []byte{6, 0x81, 8, 255, 255, 0, 0, 0, 0, 0, 1, 1, 26})
	f.Fuzz(func(t *testing.T, controls, raw []byte) {
		if len(raw) > ASDUSizeMax || len(controls) > 32 {
			return
		}
		b := newBench(t, newDevice())
		for _, c := range controls {
			for _, addr := range []byte{3, 255} {
				resp := b.srv.handleFrame(cs101.NewDataFrame(c, []byte{addr}, raw), b.reqs)
				if addr == 255 && resp != nil {
					t.Fatalf("control %#x: a broadcast was answered", c)
				}
				b.run()
			}
		}
	})
}
