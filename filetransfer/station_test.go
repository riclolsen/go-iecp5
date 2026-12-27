package filetransfer

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/cs104"
)

const (
	tCA  = asdu.CommonAddr(1)
	tIOA = asdu.InfoObjAddr(100)
	tNOF = asdu.FileDisturbanceData
)

// wireStations connects a Master and an Outstation. The transport is
// synchronous: an operation has its result before it starts waiting.
func wireStations(m *Master, o *Outstation) (master, outstation *endpoint) {
	master, outstation = newPair(asdu.ParamsWide)
	master.handler = func(c asdu.Connect, a *asdu.ASDU) error { _, _ = m.Handle(c, a); return nil }
	outstation.handler = func(c asdu.Connect, a *asdu.ASDU) error { _, _ = o.Handle(c, a); return nil }
	return
}

func TestStations(t *testing.T) {
	ctx := context.Background()
	store := NewMemStore()
	o := NewOutstation(store)
	m := NewMaster().SetSectionSize(400)
	c, _ := wireStations(m, o)

	if dir, err := m.Directory(ctx, c, tCA); err != nil || len(dir) != 0 {
		t.Fatalf("empty directory: %v, %v", dir, err)
	}
	if _, err := m.Fetch(ctx, c, tCA, tIOA, tNOF, nil, nil); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("fetch of a missing file: %v", err)
	}

	// Sending needs permission.
	want := testData(1000)
	if err := m.Send(ctx, c, tCA, tIOA, tNOF, want, nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("send while disabled: %v", err)
	}
	o.SetAllowUpload(true)
	var progress []int
	if err := m.Send(ctx, c, tCA, tIOA, tNOF, want, func(done, total int) {
		if total != len(want) {
			t.Errorf("total %d", total)
		}
		progress = append(progress, done)
	}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if got, _ := store.Read(tIOA, tNOF); !bytes.Equal(got, want) {
		t.Fatalf("stored %d octets", len(got))
	}
	if len(progress) != 3 || progress[0] != 400 || progress[2] != 1000 {
		t.Errorf("progress %v", progress)
	}

	o.Sender().SetSectionSize(400)
	progress = nil
	var stored []byte
	got, err := m.Fetch(ctx, c, tCA, tIOA, tNOF,
		func(b []byte) error { stored = b; return nil },
		func(done, _ int) { progress = append(progress, done) })
	if err != nil || !bytes.Equal(got, want) || !bytes.Equal(stored, want) {
		t.Fatalf("fetch: %v, %d octets", err, len(got))
	}
	if len(progress) != 3 || progress[0] != 400 || progress[2] != 1000 {
		t.Errorf("progress %v", progress)
	}
	if dir, err := m.Directory(ctx, c, tCA); err != nil || len(dir) != 1 || dir[0].LengthOfFile != 1000 {
		t.Fatalf("directory: %+v, %v", dir, err)
	}

	if err := m.Delete(ctx, c, tCA, tIOA, tNOF); !errors.Is(err, ErrRefused) {
		t.Fatalf("delete while disabled: %v", err)
	}
	o.SetAllowDelete(true)
	if err := m.Delete(ctx, c, tCA, tIOA, tNOF); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := m.Delete(ctx, c, tCA, tIOA, tNOF); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if o.Sender().InProgress() || o.Receiver().InProgress() {
		t.Error("outstation still busy")
	}
}

// A file that could not be stored must not be acknowledged: the station may
// delete it.
func TestStoreFailureRefusesTheFile(t *testing.T) {
	store := NewMemStore()
	_ = store.Write(tIOA, tNOF, testData(10))
	o := NewOutstation(store)
	var result error
	o.Sender().SetDoneHandler(func(_ Entry, err error) { result = err })
	m := NewMaster()
	c, _ := wireStations(m, o)
	full := errors.New("disk full")
	if _, err := m.Fetch(context.Background(), c, tCA, tIOA, tNOF, func([]byte) error { return full }, nil); !errors.Is(err, full) {
		t.Errorf("fetch: %v", err)
	}
	if !errors.Is(result, ErrFileTooLarge) { // no room
		t.Errorf("the station was told %v", result)
	}
}

func TestSizeLimits(t *testing.T) {
	ctx := context.Background()
	store := NewMemStore()
	_ = store.Write(tIOA, tNOF, testData(1000))
	o := NewOutstation(store).SetAllowUpload(true)
	m := NewMaster().SetMaxFileSize(999)
	c, _ := wireStations(m, o)
	if _, err := m.Fetch(ctx, c, tCA, tIOA, tNOF, nil, nil); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("fetch: %v", err)
	}
	if o.Sender().InProgress() {
		t.Error("the station was not told")
	}
	o.Receiver().SetMaxFileSize(5)
	if err := m.Send(ctx, c, tCA, 7, tNOF, testData(6), nil); !errors.Is(err, ErrRefused) {
		t.Errorf("send: %v", err)
	}
	if _, err := store.Read(7, tNOF); !errors.Is(err, ErrFileNotFound) {
		t.Error("oversized file stored")
	}
}

// A station that announces less than it sends must not get past the limit.
func TestSizeLimitWithoutAnnouncedLength(t *testing.T) {
	r := NewReceiver(nil).SetMaxFileSize(100)
	var failed error
	r.SetErrorHandler(func(_ Entry, err error) { failed = err })
	master, outstation := newPair(asdu.ParamsWide)
	master.handler = func(c asdu.Connect, a *asdu.ASDU) error { _, _ = r.Handle(c, a); return nil }
	var stopped bool
	outstation.handler = func(_ asdu.Connect, a *asdu.ASDU) error {
		stopped = a.Type == asdu.F_SC_NA_1 && a.GetCallOrSelectFile().Scq.Action == asdu.SCQDeactivateFile
		return nil
	}
	_ = r.RequestFile(master, tCA, tIOA, tNOF)
	coa := asdu.CauseOfTransmission{Cause: asdu.FileTransfer}
	_ = asdu.FileReady(outstation, coa, tCA, asdu.FileReadyInfo{Ioa: tIOA, Nof: tNOF})
	_ = asdu.SectionReady(outstation, coa, tCA, asdu.SectionReadyInfo{Ioa: tIOA, Nof: tNOF, Nos: 1})
	for i := 0; i < 2; i++ {
		_ = asdu.FileSegment(outstation, coa, tCA, asdu.SegmentInfo{Ioa: tIOA, Nof: tNOF, Nos: 1, Segment: testData(60)})
	}
	if !errors.Is(failed, ErrFileTooLarge) || !stopped || r.InProgress() {
		t.Errorf("failed %v, station told %v", failed, stopped)
	}
}

// The checksum of one octet does not catch every damage; the lengths do.
func TestMissingDataIsDetected(t *testing.T) {
	r := NewReceiver(nil)
	var failed error
	r.SetErrorHandler(func(_ Entry, err error) { failed = err })
	r.SetFileHandler(func(Entry, []byte) { t.Error("incomplete file delivered") })
	master, outstation := newPair(asdu.ParamsWide)
	master.handler = func(c asdu.Connect, a *asdu.ASDU) error { _, _ = r.Handle(c, a); return nil }
	coa := asdu.CauseOfTransmission{Cause: asdu.FileTransfer}
	_ = r.RequestFile(master, tCA, tIOA, tNOF)
	_ = asdu.FileReady(outstation, coa, tCA, asdu.FileReadyInfo{Ioa: tIOA, Nof: tNOF, LengthOfFile: 20})
	_ = asdu.SectionReady(outstation, coa, tCA, asdu.SectionReadyInfo{Ioa: tIOA, Nof: tNOF, Nos: 1, LengthOfSection: 10})
	last := func(lsq asdu.LastSectionQualifier) {
		_ = asdu.LastSectionOrSegment(outstation, coa, tCA, asdu.LastSectionOrSegmentInfo{Ioa: tIOA, Nof: tNOF, Nos: 1, Lsq: lsq})
	}
	// Zeros: the checksum is right with any number of them.
	_ = asdu.FileSegment(outstation, coa, tCA, asdu.SegmentInfo{Ioa: tIOA, Nof: tNOF, Nos: 1, Segment: make([]byte, 5)})
	last(asdu.LSQSectionWithoutDeactivate)
	if failed != nil || !r.InProgress() {
		t.Fatalf("a short section must be requested again, failed %v", failed)
	}
	_ = asdu.FileSegment(outstation, coa, tCA, asdu.SegmentInfo{Ioa: tIOA, Nof: tNOF, Nos: 1, Segment: make([]byte, 10)})
	last(asdu.LSQSectionWithoutDeactivate)
	last(asdu.LSQFileWithoutDeactivate) // the second section never came
	if !errors.Is(failed, ErrLength) {
		t.Errorf("failed %v", failed)
	}
}

func TestDamagedSectionGivesUp(t *testing.T) {
	store := NewMemStore()
	_ = store.Write(tIOA, tNOF, testData(10))
	m := NewMaster()
	c, station := wireStations(m, NewOutstation(store))
	station.corrupt = func(a *asdu.ASDU, raw []byte) {
		if a.Type == asdu.F_SG_NA_1 {
			raw[len(raw)-1] ^= 0xff
		}
	}
	if _, err := m.Fetch(context.Background(), c, tCA, tIOA, tNOF, nil, nil); !errors.Is(err, ErrChecksum) {
		t.Errorf("fetch: %v", err)
	}
	if n := station.sent[asdu.F_SG_NA_1]; n != maxSectionTries {
		t.Errorf("section sent %d times", n)
	}
}

func TestMasterTimeoutCancelAndAbort(t *testing.T) {
	m := NewMaster().SetTimeout(50 * time.Millisecond)
	c, station := newPair(asdu.ParamsWide)
	var stops int
	station.handler = func(_ asdu.Connect, a *asdu.ASDU) error {
		if a.Type == asdu.F_SC_NA_1 && a.GetCallOrSelectFile().Scq.Action == asdu.SCQDeactivateFile {
			stops++
		}
		return nil
	}
	if _, err := m.Fetch(context.Background(), c, tCA, tIOA, tNOF, nil, nil); !errors.Is(err, ErrNoAnswer) || stops != 1 {
		t.Errorf("silent station: %v, %d stops", err, stops)
	}
	if err := m.Delete(context.Background(), c, tCA, tIOA, tNOF); !errors.Is(err, ErrNoAnswer) {
		t.Errorf("delete: %v", err)
	}
	m.SetTimeout(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.Send(ctx, c, tCA, tIOA, tNOF, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: %v", err)
	}
	time.AfterFunc(20*time.Millisecond, m.Abort)
	if _, err := m.Directory(context.Background(), c, tCA); !errors.Is(err, ErrAborted) {
		t.Errorf("connection lost: %v", err)
	}
}

// A station that deletes the file without a word.
func TestDeleteWithoutConfirmation(t *testing.T) {
	store := NewMemStore()
	_ = store.Write(tIOA, tNOF, []byte{1})
	_ = store.Write(tIOA+1, tNOF, []byte{1})
	o := NewOutstation(store).SetAllowDelete(true)
	m := NewMaster().SetTimeout(30 * time.Millisecond)
	c, _ := wireStations(m, o)
	normal := c.handler
	c.handler = func(cn asdu.Connect, a *asdu.ASDU) error {
		if a.Type == asdu.F_AF_NA_1 {
			return nil
		}
		return normal(cn, a)
	}
	if err := m.Delete(context.Background(), c, tCA, tIOA, tNOF); err != nil {
		t.Errorf("delete: %v", err)
	}
	o.SetAllowDelete(false)
	if err := m.Delete(context.Background(), c, tCA, tIOA+1, tNOF); !errors.Is(err, ErrRefused) {
		t.Errorf("silently refused: %v", err)
	}
}

func TestAnnouncement(t *testing.T) {
	store := NewMemStore()
	_ = store.Write(tIOA, tNOF, testData(33))
	o := NewOutstation(store)
	got := make(chan Entry, 1)
	m := NewMaster().SetAnnounceHandler(func(_ asdu.CommonAddr, e Entry) { got <- e })
	_, station := wireStations(m, o)
	if err := o.Sender().Offer(station, tCA, tIOA, tNOF); err != nil {
		t.Fatal(err)
	}
	if e := <-got; e.Ioa != tIOA || e.Nof != tNOF || e.Size != 33 {
		t.Errorf("announced %+v", e)
	}
}

// --- over the real transports ---

type station104 struct {
	outstationHandler
	o *Outstation
}

func (h *station104) ASDUHandler(c asdu.Connect, a *asdu.ASDU) error {
	_, _ = h.o.Handle(c, a)
	return nil
}

type client104 struct {
	masterHandler
	m *Master
}

func (h *client104) ASDUHandler(c asdu.Connect, a *asdu.ASDU, _ *cs104.Server, _ int) error {
	_, _ = h.m.Handle(c, a)
	return nil
}

func start104(t *testing.T, m *Master, o *Outstation) asdu.Connect {
	t.Helper()
	addr := freeAddr(t)
	srv := cs104.NewServer(&station104{o: o})
	srv.LogMode(false)
	go func() { _ = srv.ListenAndServer(addr) }()
	t.Cleanup(func() { _ = srv.Close() })
	time.Sleep(200 * time.Millisecond)
	opt := cs104.NewOption()
	if err := opt.AddRemoteServer(addr); err != nil {
		t.Fatal(err)
	}
	cli := cs104.NewClient(&client104{m: m}, opt)
	cli.LogMode(false)
	active := make(chan struct{})
	var once sync.Once
	cli.SetOnConnectHandler(func(c *cs104.Client) { c.SendStartDt() })
	cli.SetOnActivatedHandler(func(*cs104.Client) { once.Do(func() { close(active) }) })
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	select {
	case <-active:
	case <-time.After(10 * time.Second):
		t.Fatal("no data transfer")
	}
	return cli
}

type station101 struct {
	o   *Outstation
	srv *cs101.Server
}

func (h *station101) InterrogationHandler(*asdu.ASDU, asdu.QualifierOfInterrogation) error {
	return nil
}
func (h *station101) CounterInterrogationHandler(*asdu.ASDU, asdu.QualifierCountCall) error {
	return nil
}
func (h *station101) ReadHandler(*asdu.ASDU, asdu.InfoObjAddr) error { return nil }
func (h *station101) ClockSyncHandler(*asdu.ASDU, time.Time) error   { return nil }
func (h *station101) ResetProcessHandler(*asdu.ASDU, asdu.QualifierOfResetProcessCmd) error {
	return nil
}
func (h *station101) DelayAcquisitionHandler(*asdu.ASDU, uint16) error { return nil }
func (h *station101) ASDUHandlerAll(*asdu.ASDU, int) error             { return nil }
func (h *station101) ASDUHandler(a *asdu.ASDU) error {
	_, _ = h.o.Handle(h.srv, a)
	return nil
}

type client101 struct {
	m   *Master
	cli *cs101.Client
}

func (h *client101) InterrogationHandler(*asdu.ASDU) error        { return nil }
func (h *client101) CounterInterrogationHandler(*asdu.ASDU) error { return nil }
func (h *client101) ReadHandler(*asdu.ASDU) error                 { return nil }
func (h *client101) TestCommandHandler(*asdu.ASDU) error          { return nil }
func (h *client101) ClockSyncHandler(*asdu.ASDU) error            { return nil }
func (h *client101) ResetProcessHandler(*asdu.ASDU) error         { return nil }
func (h *client101) DelayAcquisitionHandler(*asdu.ASDU) error     { return nil }
func (h *client101) ASDUHandlerAll(*asdu.ASDU, int) error         { return nil }
func (h *client101) ASDUHandler(a *asdu.ASDU, _ int) error {
	_, _ = h.m.Handle(h.cli, a)
	return nil
}

func start101(t *testing.T, mode cs101.TransmissionMode, m *Master, o *Outstation) asdu.Connect {
	t.Helper()
	cfg := cs101.DefaultConfig()
	cfg.Mode = mode
	cfg.TCP.Address = freeAddr(t)
	cfg.TimeoutSendLinkMsg = 5 * time.Millisecond
	cfg.MaxSendQueueSize = 8 // less than a section needs
	srvCfg, cliCfg := cfg, cfg
	srvCfg.Transport, cliCfg.Transport = cs101.TransportTCPServer, cs101.TransportTCPClient
	sh := &station101{o: o}
	sh.srv = cs101.NewServer(sh)
	sh.srv.SetConfig(srvCfg)
	sh.srv.SetLogMode(false)
	if err := sh.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sh.srv.Close() })
	opt := cs101.NewOption()
	if err := opt.SetConfig(cliCfg); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(true).SetReconnectInterval(50 * time.Millisecond)
	ch := &client101{m: m}
	ch.cli = cs101.NewClient(ch, opt)
	ch.cli.SetLogMode(false)
	if err := ch.cli.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.cli.Close() })
	for deadline := time.Now().Add(10 * time.Second); !ch.cli.IsLinkActive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("link never became active")
		}
	}
	return ch.cli
}

func TestStationsOverTheTransports(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *Master, *Outstation) asdu.Connect{
		"104": start104,
		"101 unbalanced": func(t *testing.T, m *Master, o *Outstation) asdu.Connect {
			return start101(t, cs101.ModeUnbalanced, m, o)
		},
		"101 balanced": func(t *testing.T, m *Master, o *Outstation) asdu.Connect {
			return start101(t, cs101.ModeBalanced, m, o)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			store := NewMemStore()
			m := NewMaster()
			c := start(t, m, NewOutstation(store).SetAllowUpload(true).SetAllowDelete(true))
			want := testData(10_000)
			if err := m.Send(ctx, c, tCA, tIOA, tNOF, want, nil); err != nil {
				t.Fatalf("send: %v", err)
			}
			dir, err := m.Directory(ctx, c, tCA)
			if err != nil || len(dir) != 1 || dir[0].LengthOfFile != uint32(len(want)) {
				t.Fatalf("directory: %+v, %v", dir, err)
			}
			got, err := m.Fetch(ctx, c, tCA, tIOA, tNOF, nil, nil)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("fetch: %d octets, %v", len(got), err)
			}
			if err := m.Delete(ctx, c, tCA, tIOA, tNOF); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if dir, err := m.Directory(ctx, c, tCA); err != nil || len(dir) != 0 {
				t.Fatalf("directory after delete: %+v, %v", dir, err)
			}
		})
	}
}
