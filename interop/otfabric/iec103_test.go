package otfabric

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/cs103"
)

// IEC 103 has no general file transfer: its files are the disturbance
// recordings, which travel from the protection equipment only.

const (
	relayAddr = byte(1)
	fault     = uint16(7)
	samples   = 210 // several ASDU 30 per channel, the last one not full
)

// recording is a disturbance of that many values per channel.
func recording(samples int) *cs103.Disturbance {
	d := &cs103.Disturbance{
		FaultNumber: fault, GridFaults: 3, Samples: samples, Interval: 625 * time.Microsecond,
		Time: time.Date(2026, 3, 9, 14, 25, 30, 500e6, time.UTC),
		Tags: []cs103.DisturbanceTag{
			{Position: 0, Fun: 160, Inf: 84, State: cs103.DPIOff},
			{Position: 0, Fun: 160, Inf: 68, State: cs103.DPIOff},
			{Position: uint16(samples / 2), Fun: 160, Inf: 84, State: cs103.DPIOn},
			{Position: uint16(samples * 6 / 7), Fun: 160, Inf: 68, State: cs103.DPIOn},
		},
	}
	for i, ch := range []byte{cs103.ChannelIL1, cs103.ChannelIL2, 64} {
		c := cs103.DisturbanceChannel{Channel: ch, RatedPrimary: 600, RatedSecondary: 1, Reference: 2}
		for k := range samples {
			c.Values = append(c.Values, int16(30000*math.Sin(float64(k)/10+float64(i))))
		}
		c.Values[0], c.Values[1] = math.MinInt16, math.MaxInt16
		d.Channels = append(d.Channels, c)
	}
	return d
}

// compare checks what go-iecp5 and the tool have in common of a recording.
func compare(t *testing.T, got, want *cs103.Disturbance) {
	t.Helper()
	if got.FaultNumber != want.FaultNumber || got.Samples != want.Samples || got.Interval != want.Interval {
		t.Errorf("description: fault %d, %d values of %v", got.FaultNumber, got.Samples, got.Interval)
	}
	if !reflect.DeepEqual(got.Tags, want.Tags) {
		t.Errorf("tags: %+v\nwant %+v", got.Tags, want.Tags)
	}
	if !reflect.DeepEqual(got.Channels, want.Channels) {
		t.Errorf("channels differ: got %d, want %d", len(got.Channels), len(want.Channels))
	}
}

// model103 is the recording as a model of "iec103ctl server start", which
// serves link address 1.
func model103(d *cs103.Disturbance) string {
	var b strings.Builder
	fmt.Fprintf(&b, `
station:
  identification: { fun: 160, col: 3, ascii: "OTFABRIC", software: "00010000" }
disturbances:
  - fan: %d
    sof: { tp: true }
    time: %q
    nof: %d
    interval: %d
    start: %q
    tags:
`, d.FaultNumber, d.Time.Format("2006-01-02T15:04:05.000Z07:00"), d.GridFaults,
		d.Interval.Microseconds(), d.Time.Format("15:04:05.000"))
	for _, tag := range d.Tags {
		fmt.Fprintf(&b, "      - { pos: %d, fun: %d, inf: %d, dpi: %d }\n", tag.Position, tag.Fun, tag.Inf, tag.State)
	}
	b.WriteString("    channels:\n")
	for _, c := range d.Channels {
		values := strings.Join(strings.Fields(fmt.Sprint(c.Values)), ", ")
		fmt.Fprintf(&b, "      - { acc: %d, rpv: %v, rsv: %v, rfa: %v, values: %s }\n",
			c.Channel, c.RatedPrimary, c.RatedSecondary, c.Reference, values)
	}
	return b.String()
}

var errDiskFull = errors.New("disk full")

// master103 passes what a device sends to the disturbance reader.
type master103 struct {
	reader chan *cs103.DisturbanceReader // holds the reader
	errs   lockedErrors
}

func (h *master103) ASDUHandler(a *cs103.ASDU) error {
	r := <-h.reader
	h.reader <- r
	// The refusal to store is provoked below and checked there.
	if _, err := r.Handle(a); err != nil && !errors.Is(err, errDiskFull) {
		h.errs.add(err)
	}
	return nil
}

func (h *master103) TimeTaggedHandler(*cs103.ASDU, cs103.TimeTaggedInfo) error { return nil }
func (h *master103) MeasurandsHandler(*cs103.ASDU, cs103.MeasurandsInfo) error { return nil }
func (h *master103) IdentificationHandler(*cs103.ASDU, cs103.IdentificationInfo) error {
	return nil
}
func (h *master103) GITerminationHandler(*cs103.ASDU, byte) error { return nil }
func (h *master103) ASDUHandlerAll(*cs103.ASDU) error             { return nil }

// go-iecp5 as controlling system of "iec103ctl server start".
func TestIEC103DisturbanceReader(t *testing.T) {
	want := recording(samples)
	sim := startSimulator(t, "iec103ctl", model103(want))

	cfg := cs103.DefaultConfig()
	cfg.Transport = cs103.TransportTCPClient
	cfg.TCP = cs103.TCPConfig{Address: sim.addr, ConnectTimeout: 5 * time.Second}
	cfg.LinkAddress = relayAddr
	opt := cs103.NewOption()
	if err := opt.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(false)
	h := &master103{reader: make(chan *cs103.DisturbanceReader, 1)}
	cli := cs103.NewClient(h, opt)
	r := cs103.NewDisturbanceReader(cli, relayAddr).SetTimeout(10 * time.Second)
	h.reader <- r
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	waitFor(t, "the link", cli.IsLinkActive)
	ctx, cancel := context.WithTimeout(context.Background(), 2*waitLimit)
	defer cancel()

	list, err := r.List(ctx)
	if err != nil || len(list) != 1 || list[0].FaultNumber != fault || !list[0].Trip || !list[0].Time.Equal(want.Time) {
		t.Fatalf("list: %+v, %v", list, err)
	}

	// A recording that cannot be stored is refused, and stays on the device.
	if _, err := r.Fetch(ctx, fault, func(*cs103.Disturbance) error { return errDiskFull }, nil); !errors.Is(err, errDiskFull) {
		t.Fatalf("store failure: %v", err)
	}
	if e := sim.wait(t, "disturbance-transmitted"); e.Detail != "positive=false" {
		t.Errorf("after a store failure: %q", e.Detail)
	}

	got, err := r.Fetch(ctx, fault, nil, nil)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	compare(t, got, want)
	if got.GridFaults != want.GridFaults {
		t.Errorf("number of grid faults %d, want %d", got.GridFaults, want.GridFaults)
	}
	if e := sim.wait(t, "disturbance-transmitted"); e.Detail != "positive=true" {
		t.Errorf("after a transfer: %q", e.Detail)
	}
	h.errs.check(t)

	if _, err := r.Fetch(ctx, fault+1, nil, nil); !errors.Is(err, cs103.ErrDisturbanceUnknown) {
		t.Errorf("unknown fault: %v", err)
	}
}

// relay103 is a go-iecp5 device with a disturbance recorder.
type relay103 struct {
	recorder chan *cs103.DisturbanceRecorder // holds the recorder
	onGI     func()                          // when set, runs at a general interrogation
	errs     lockedErrors
}

func (h *relay103) ASDUHandler(_ *cs103.Server, a *cs103.ASDU) error {
	r := <-h.recorder
	h.recorder <- r
	if _, err := r.Handle(a); err != nil {
		h.errs.add(err)
	}
	return nil
}

func (h *relay103) InterrogationHandler(*cs103.Server, byte) ([]cs103.TimeTaggedInfo, error) {
	if h.onGI != nil {
		h.onGI()
	}
	return nil, nil
}
func (h *relay103) CommandHandler(*cs103.Server, cs103.GeneralCommandInfo) error { return nil }
func (h *relay103) TimeSyncHandler(*cs103.Server, time.Time) error               { return nil }
func (h *relay103) ASDUHandlerAll(*cs103.Server, *cs103.ASDU) error              { return nil }

// go-iecp5 as protection equipment of "iec103ctl client disturbance".
func TestIEC103DisturbanceRecorder(t *testing.T) {
	cfg := cs103.DefaultServerConfig()
	cfg.Transport = cs103.TransportTCPServer
	cfg.TCP.Address = freeAddr(t)
	cfg.LinkAddress = relayAddr
	cfg.Identification = cs103.IdentificationInfo{Fun: cs103.FunOvercurrentProtection, ASCII: "GOIECP5"}
	h := &relay103{recorder: make(chan *cs103.DisturbanceRecorder, 1)}
	srv, err := cs103.NewServer(h, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := cs103.NewDisturbanceRecorder(srv, cs103.FunOvercurrentProtection)
	h.recorder <- rec
	want := recording(samples)
	if err := rec.Add(cs103.DisturbanceEntry{Trip: true}, want); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	waitListening(t, cfg.TCP.Address)
	_, port, err := net.SplitHostPort(cfg.TCP.Address)
	if err != nil {
		t.Fatal(err)
	}
	at := []string{"--url", "tcp://127.0.0.1:" + port, "--link-address", u(int(relayAddr))}
	disturbance := func(verb string, args ...string) []string {
		return append(append([]string{"client", "disturbance", verb}, at...), args...)
	}

	type faults struct {
		Faults []struct {
			FAN uint16 `json:"fan"`
			SOF struct {
				TP bool `json:"tp"`
			} `json:"sof"`
			Time time.Time `json:"time"`
		} `json:"faults"`
	}
	var list faults
	mustRun(t, &list, "iec103ctl", disturbance("list")...)
	if len(list.Faults) != 1 || list.Faults[0].FAN != fault || !list.Faults[0].SOF.TP || !list.Faults[0].Time.Equal(want.Time) {
		t.Fatalf("list: %+v", list)
	}

	var doc struct {
		FAN      uint16 `json:"fan"`
		NOF      uint16 `json:"nof"`
		NOE      int    `json:"noe"`
		Interval int64  `json:"interval_us"`
		Tags     []struct {
			Position uint16 `json:"pos"`
			Fun      byte   `json:"fun"`
			Inf      byte   `json:"inf"`
			DPI      byte   `json:"dpi"`
		} `json:"tags"`
		Channels []struct {
			ACC    byte    `json:"acc"`
			RPV    float32 `json:"rpv"`
			RSV    float32 `json:"rsv"`
			RFA    float32 `json:"rfa"`
			Values []int16 `json:"values"`
		} `json:"channels"`
	}
	mustRun(t, &doc, "iec103ctl", disturbance("get", "--fan", u(int(fault)))...)
	got := &cs103.Disturbance{FaultNumber: doc.FAN, Samples: doc.NOE, Interval: time.Duration(doc.Interval) * time.Microsecond}
	for _, tag := range doc.Tags {
		got.Tags = append(got.Tags, cs103.DisturbanceTag{Position: tag.Position, Fun: tag.Fun, Inf: tag.Inf, State: cs103.DPI(tag.DPI)})
	}
	for _, c := range doc.Channels {
		got.Channels = append(got.Channels, cs103.DisturbanceChannel{Channel: c.ACC,
			RatedPrimary: c.RPV, RatedSecondary: c.RSV, Reference: c.RFA, Values: c.Values})
	}
	compare(t, got, want)
	if doc.NOF != want.GridFaults {
		t.Errorf("number of grid faults %d, want %d", doc.NOF, want.GridFaults)
	}

	// The acknowledged recording is forgotten.
	waitFor(t, "an empty list", func() bool {
		var list faults
		mustRun(t, &list, "iec103ctl", disturbance("list")...)
		return len(list.Faults) == 0
	})
	h.errs.check(t)
	if code, out := run(t, nil, "iec103ctl", disturbance("get", "--fan", u(int(fault)))...); code != 6 {
		t.Errorf("get of a forgotten recording: exit code %d, want 6 (refused)\n%s", code, out)
	}
}
