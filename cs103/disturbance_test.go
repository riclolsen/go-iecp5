package cs103

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func testDisturbance(fault uint16, samples int) *Disturbance {
	d := &Disturbance{FaultNumber: fault, GridFaults: 7, Samples: samples, Interval: 625 * time.Microsecond,
		Time: time.Now().UTC().Truncate(time.Millisecond),
		Tags: []DisturbanceTag{{0, 160, 67, DPIOff}, {0, 160, 68, DPIOff}, {12, 160, 67, DPIOn}, {30, 160, 68, DPIOn}}}
	for i, ch := range []byte{ChannelIL1, ChannelIL2, 64} {
		c := DisturbanceChannel{Channel: ch, RatedPrimary: 600, RatedSecondary: 1, Reference: 100}
		for k := 0; k < samples; k++ {
			c.Values = append(c.Values, int16(30000*math.Sin(float64(k)/10+float64(i))))
		}
		d.Channels = append(d.Channels, c)
	}
	return d
}

// The layouts as octets, so that builder and getter cannot be wrong together.
func TestDisturbanceLayouts(t *testing.T) {
	at := time.Date(2026, 3, 9, 14, 25, 30, 500e6, time.UTC) // a Monday
	list, err := NewDisturbanceListASDU(3, 160, []DisturbanceEntry{{FaultNumber: 0x0102, Trip: true, Test: true, Time: at}})
	if err != nil {
		t.Fatal(err)
	}
	d := &Disturbance{Fun: 160, FaultNumber: 0x0102, GridFaults: 5, Samples: 1000, Interval: 833 * time.Microsecond, Time: at,
		Channels: make([]DisturbanceChannel, 4)}
	ready, err := NewDisturbanceReadyASDU(3, d)
	if err != nil {
		t.Fatal(err)
	}
	order, _ := NewDisturbanceControlASDU(TypOrderDisturbanceTransmission, 3,
		DisturbanceControl{Fun: 160, Order: OrderRequestChan, FaultNumber: 0x0102, Channel: 2})
	tags, _ := NewDisturbanceTagsASDU(3, 160, 0x0102, 0x0203, []DisturbanceTag{{Fun: 160, Inf: 68, State: DPIOn}})
	values, _ := NewDisturbanceValuesASDU(3, 160, 0x0102, 2, 0x0304, []int16{1, -2})
	for name, tc := range map[string]struct {
		a    *ASDU
		want []byte
	}{
		"list": {list, []byte{23, 0x01, 31, 3, 160, 0, 0x02, 0x01, 0x05,
			0x24, 0x77, 25, 14, 0x29, 3, 26}},
		"order":   {order, []byte{24, 0x81, 31, 3, 160, 0, 8, 1, 0x02, 0x01, 2}},
		"ready":   {ready, []byte{26, 0x81, 31, 3, 160, 0, 0, 1, 0x02, 0x01, 5, 0, 4, 0xe8, 0x03, 0x41, 0x03, 0x24, 0x77, 25, 14}},
		"channel": {NewDisturbanceChannelASDU(3, 160, 0x0102, &DisturbanceChannel{Channel: 2, RatedPrimary: 2, RatedSecondary: 1, Reference: 0.5}), []byte{27, 0x81, 31, 3, 160, 0, 0, 1, 0x02, 0x01, 2, 0, 0, 0, 0x40, 0, 0, 0x80, 0x3f, 0, 0, 0, 0x3f}},
		"tagged":  {NewDisturbanceTagsReadyASDU(3, 160, 0x0102), []byte{28, 0x81, 31, 3, 160, 0, 0, 0, 0x02, 0x01}},
		"tags":    {tags, []byte{29, 0x81, 31, 3, 160, 0, 0x02, 0x01, 1, 0x03, 0x02, 160, 68, 2}},
		"values":  {values, []byte{30, 0x81, 31, 3, 160, 0, 0, 1, 0x02, 0x01, 2, 2, 0x04, 0x03, 1, 0, 0xfe, 0xff}},
	} {
		raw, err := tc.a.MarshalBinary()
		if err != nil || !bytes.Equal(raw, tc.want) {
			t.Errorf("%s: % x, %v\nwant % x", name, raw, err, tc.want)
		}
	}
}

// readerHandler passes disturbance data to a reader.
type readerHandler struct {
	*recHandler
	r atomic.Pointer[DisturbanceReader]
}

func (h *readerHandler) ASDUHandler(a *ASDU) error {
	if r := h.r.Load(); r != nil {
		_, _ = r.Handle(a)
	}
	return nil
}

// startRecorder runs a device with a recorder and a master with a reader.
func startRecorder(t *testing.T) (*DisturbanceRecorder, *DisturbanceReader, *Server) {
	t.Helper()
	d, h := newDevice(), newRecHandler()
	mh := &readerHandler{recHandler: h}
	srv, cli := startTCP(t, d, mh, nil, nil)
	rec := NewDisturbanceRecorder(srv, FunOvercurrentProtection)
	go func() {
		for a := range d.other {
			_, _ = rec.Handle(a)
		}
	}()
	mh.r.Store(NewDisturbanceReader(cli, 3).SetTimeout(3 * time.Second))
	recv(t, "identification", h.ident)
	recv(t, "end of the interrogation", h.giTerm)
	return rec, mh.r.Load(), srv
}

func TestDisturbanceTransmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rec, r, srv := startRecorder(t)
	if list, err := r.List(ctx); err != nil || len(list) != 0 {
		t.Fatalf("empty list: %v, %v", list, err)
	}
	if _, err := r.Fetch(ctx, 9, nil, nil); !errors.Is(err, ErrDisturbanceUnknown) {
		t.Fatalf("unknown fault: %v", err)
	}

	unasked := make(chan []DisturbanceEntry, 10)
	r.SetListHandler(func(l []DisturbanceEntry) { unasked <- l })
	want := testDisturbance(9, 400)
	if err := rec.Add(DisturbanceEntry{Trip: true}, want); err != nil {
		t.Fatal(err)
	}
	if l := recv(t, "new list", unasked); len(l) != 1 || l[0].FaultNumber != 9 || !l[0].Trip || !l[0].Time.Equal(want.Time) {
		t.Fatalf("list %+v", l)
	}

	// Refused by the store: the device keeps it.
	full := errors.New("disk full")
	if _, err := r.Fetch(ctx, 9, func(*Disturbance) error { return full }, nil); !errors.Is(err, full) {
		t.Fatalf("store failure: %v", err)
	}
	stored := false
	last := 0
	got, err := r.Fetch(ctx, 9, func(*Disturbance) error { stored = true; return nil }, func(done, total int) {
		if last = done; total != 1200 {
			t.Errorf("total %d", total)
		}
		if done == 25 { // an event must find room in the buffer
			if err := srv.SendEvent(CauseSpontaneous, TimeTaggedInfo{Fun: 160, Inf: 68, Dpi: DPIOn}); err != nil {
				t.Errorf("event during the transmission: %v", err)
			}
		}
	})
	if err != nil || !stored || last != 1200 {
		t.Fatalf("fetch: %v, stored %v, %d values", err, stored, last)
	}
	got.Fun = 0
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if l := recv(t, "list after the transmission", unasked); len(l) != 0 {
		t.Errorf("still offered: %+v", l)
	}
}

func TestDisturbanceCancel(t *testing.T) {
	rec, r, _ := startRecorder(t)
	if err := rec.Add(DisturbanceEntry{}, testDisturbance(1, 5000)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := r.Fetch(ctx, 1, nil, func(int, int) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	// It can be read again.
	ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if d, err := r.Fetch(ctx, 1, nil, nil); err != nil || len(d.Channels) != 3 || len(d.Channels[2].Values) != 5000 {
		t.Fatalf("second attempt: %v", err)
	}
}

// lossyLink connects a reader to a recorder without a transport and drops or
// changes what the device sends.
func lossyLink(t *testing.T, d *Disturbance, filter func(a *ASDU) bool) *DisturbanceReader {
	t.Helper()
	srv := testServer(t, newDevice())
	srv.connected.Store(true)
	rec := NewDisturbanceRecorder(srv, 160)
	rec.recs = []recording{{DisturbanceEntry{FaultNumber: d.FaultNumber}, d}}
	orders := make(chan *ASDU, 100)
	r := newDisturbanceReader(func(a *ASDU) error { orders <- a; return nil }, 3)
	r.SetTimeout(300 * time.Millisecond)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case a := <-orders:
				_, _ = rec.Handle(a)
			default:
			}
			srv.dataMu.Lock()
			var q *queued
			if len(srv.class1) > 0 {
				q = &srv.class1[0]
				srv.class1 = srv.class1[1:]
			}
			srv.dataMu.Unlock()
			if q == nil {
				time.Sleep(time.Millisecond)
				continue
			}
			a := new(ASDU)
			if a.UnmarshalBinary(q.raw) == nil && filter(a) {
				_, _ = r.Handle(a)
			}
		}
	}()
	return r
}

func TestDisturbanceMissingValues(t *testing.T) {
	d := testDisturbance(1, 100)
	drops := 1
	lose := func(a *ASDU) bool {
		if v, err := a.GetDisturbanceValues(); err == nil && v.Channel == ChannelIL2 && v.First == 50 && drops > 0 {
			drops--
			return false
		}
		return true
	}
	r := lossyLink(t, d, lose)
	got, err := r.Fetch(context.Background(), 1, nil, nil)
	if err != nil || len(got.Channels) != 3 || !reflect.DeepEqual(got.Channels[1], d.Channels[1]) {
		t.Fatalf("a channel with a gap must be sent again: %v", err)
	}
	// Never complete: not stored, not acknowledged.
	drops = 100
	r = lossyLink(t, d, lose)
	if _, err := r.Fetch(context.Background(), 1, func(*Disturbance) error {
		t.Error("incomplete recording stored")
		return nil
	}, nil); !errors.Is(err, ErrDisturbanceIncomplete) {
		t.Fatalf("incomplete: %v", err)
	}
	if l, err := r.List(context.Background()); err != nil || len(l) != 1 {
		t.Errorf("the device must keep it: %v, %v", l, err)
	}
}

func TestDisturbanceNoAnswerAndAbort(t *testing.T) {
	var last DisturbanceOrder
	r := newDisturbanceReader(func(a *ASDU) error {
		c, _ := a.GetDisturbanceControl()
		last = c.Order
		return nil
	}, 3).SetTimeout(30 * time.Millisecond)
	if _, err := r.Fetch(context.Background(), 1, nil, nil); !errors.Is(err, ErrDisturbanceNoAnswer) || last != OrderAbortData {
		t.Errorf("fetch: %v, last order %v", err, last)
	}
	r.SetTimeout(time.Minute)
	time.AfterFunc(20*time.Millisecond, r.Abort)
	if _, err := r.List(context.Background()); !errors.Is(err, ErrDisturbanceAborted) {
		t.Errorf("list: %v", err)
	}
}

func TestDisturbanceFactor(t *testing.T) {
	// 100 A secondary at full scale, transformer 600:1.
	c := DisturbanceChannel{RatedPrimary: 600, RatedSecondary: 1, Reference: 100}
	if got := c.Factor() * -32768; math.Abs(got+60000) > 1e-6 {
		t.Errorf("primary value %v", got)
	}
	c.RatedSecondary = 0
	if got := c.Factor() * 32768; got != 100 {
		t.Errorf("without rated values %v", got)
	}
}
