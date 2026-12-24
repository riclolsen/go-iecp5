package cs101

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"
)

// A primary that gets no answer must repeat the very same frame (FCB
// unchanged) a configurable number of times, and a "link busy" NACK is an
// answer, not a lost frame: it must not use those repeats up.

// scriptedSecondary answers link initialisation, then answers each class 2
// request with whatever reply() returns (nil: stay silent). It records every
// frame the primary sends after the link is up.
type scriptedSecondary struct {
	port  *duplex
	reply func(n int) *ControlField // n: 0-based index of the class 2 request

	mu     sync.Mutex
	polls  [][]byte // raw class 2 requests, in order
	class2 int
}

func (s *scriptedSecondary) run() {
	ctx := context.Background()
	for {
		f, err := ParseFrame(s.port, 1, &ctx)
		if err != nil {
			return
		}
		raw, _ := f.MarshalBinary(1)
		var ans *ControlField
		switch f.GetControlField().Fun {
		case PrimFcReqStatus:
			ans = &ControlField{Fun: SecFcRespStatus}
		case PrimFcResetLink:
			ans = &ControlField{Fun: SecFcConfACK}
		case PrimFcReqData2:
			s.mu.Lock()
			n := s.class2
			s.class2++
			s.polls = append(s.polls, raw)
			s.mu.Unlock()
			ans = s.reply(n)
		default:
			ans = &ControlField{Fun: SecFcConfACK}
		}
		if ans == nil {
			continue
		}
		out := &Frame{Start: StartFixed, Control: ans.Value(), LinkAddr: []byte{0x01}}
		b, err := out.MarshalBinary(1)
		if err != nil {
			return
		}
		if _, err := s.port.Write(b); err != nil {
			return
		}
	}
}

func (s *scriptedSecondary) snapshot() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.polls...)
}

func waitFor(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// The first class 2 request is never answered: it must be sent 1 + 3 times,
// byte for byte the same, and then the link is declared down.
func TestUnansweredFrameRepeatedThreeTimes(t *testing.T) {
	portA, portB := pipeLine()
	sec := &scriptedSecondary{port: portB, reply: func(int) *ControlField { return nil }}
	go sec.run()

	cfg := testConfig(ModeUnbalanced) // T1 2 s, T2 1 s
	cli, stop := startClient(t, &cliHandler{}, cfg, portA)
	defer stop()

	if !waitFor(3*time.Second, cli.IsLinkActive) {
		t.Fatal("link never became active")
	}
	// 2 s + 3 × 1 s, plus margin
	if !waitFor(8*time.Second, func() bool { return !cli.IsLinkActive() }) {
		t.Fatal("link still active long after the repeats")
	}
	polls := sec.snapshot()
	if len(polls) != 4 {
		t.Fatalf("class 2 request sent %d times, want 4 (1 + 3 repeats)", len(polls))
	}
	for i, p := range polls[1:] {
		if !bytes.Equal(p, polls[0]) {
			t.Errorf("repeat %d is % x, first was % x: a repeat must be the same frame (same FCB)", i+1, p, polls[0])
		}
	}
}

// NoRetries: no repeat at all.
func TestNoRetries(t *testing.T) {
	portA, portB := pipeLine()
	sec := &scriptedSecondary{port: portB, reply: func(int) *ControlField { return nil }}
	go sec.run()

	cfg := testConfig(ModeUnbalanced)
	cfg.MaxRetries = NoRetries
	cli, stop := startClient(t, &cliHandler{}, cfg, portA)
	defer stop()

	if !waitFor(3*time.Second, cli.IsLinkActive) {
		t.Fatal("link never became active")
	}
	if !waitFor(5*time.Second, func() bool { return !cli.IsLinkActive() }) {
		t.Fatal("link still active")
	}
	if n := len(sec.snapshot()); n != 1 {
		t.Fatalf("class 2 request sent %d times, want 1", n)
	}
}

// Busy three times, then "no data": with only one retry allowed the link
// must stay up, the busy repeats must be the same frame, and the next poll
// after the positive answer must carry the toggled FCB.
func TestLinkBusyUsesNoRetry(t *testing.T) {
	portA, portB := pipeLine()
	sec := &scriptedSecondary{port: portB, reply: func(n int) *ControlField {
		if n < 3 {
			return &ControlField{Fun: SecFcConfNACK}
		}
		return &ControlField{Fun: SecFcUserDataNoRep}
	}}
	go sec.run()

	cfg := testConfig(ModeUnbalanced)
	cfg.MaxRetries = 1
	cli, stop := startClient(t, &cliHandler{}, cfg, portA)
	defer stop()

	if !waitFor(3*time.Second, cli.IsLinkActive) {
		t.Fatal("link never became active")
	}
	// 3 busy answers, each followed by a T2 (1 s) pause, then polling resumes
	if !waitFor(6*time.Second, func() bool { return len(sec.snapshot()) >= 6 }) {
		t.Fatalf("polling did not resume after link busy: %d class 2 requests", len(sec.snapshot()))
	}
	if !cli.IsLinkActive() {
		t.Fatal("link declared down by link-busy answers")
	}
	polls := sec.snapshot()
	for i := 1; i <= 3; i++ {
		if !bytes.Equal(polls[i], polls[0]) {
			t.Errorf("repeat %d after busy is % x, want the same frame % x", i, polls[i], polls[0])
		}
	}
	f0 := ParseControlField(polls[0][1])
	f4 := ParseControlField(polls[4][1])
	if f0.FCB == f4.FCB {
		t.Errorf("FCB not toggled after the positive answer (FCB %v both times)", f0.FCB)
	}
}

// A station that never stops answering busy is eventually declared down.
func TestLinkBusyForeverIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about 13 s")
	}
	portA, portB := pipeLine()
	sec := &scriptedSecondary{port: portB, reply: func(int) *ControlField { return &ControlField{Fun: SecFcConfNACK} }}
	go sec.run()

	cfg := testConfig(ModeUnbalanced)
	cli, stop := startClient(t, &cliHandler{}, cfg, portA)
	defer stop()

	if !waitFor(3*time.Second, cli.IsLinkActive) {
		t.Fatal("link never became active")
	}
	// 10 busy repeats × T2 (1 s), then the last frame's T1 (2 s) ends it
	if !waitFor(16*time.Second, func() bool { return !cli.IsLinkActive() }) {
		t.Fatal("link still active after endless link-busy answers")
	}
	if n := len(sec.snapshot()); n != 1+maxBusyRepeats {
		t.Errorf("class 2 request sent %d times, want %d", n, 1+maxBusyRepeats)
	}
}

func TestMaxRetriesConfig(t *testing.T) {
	cfg := testConfig(ModeUnbalanced)
	if err := cfg.Valid(); err != nil || cfg.MaxRetries != DefaultMaxRetries {
		t.Fatalf("default: err %v, MaxRetries %d", err, cfg.MaxRetries)
	}
	cfg = testConfig(ModeUnbalanced)
	cfg.MaxRetries = NoRetries
	if err := cfg.Valid(); err != nil {
		t.Fatalf("NoRetries refused: %v", err)
	}
	for _, bad := range []int{-2, 256} {
		cfg = testConfig(ModeUnbalanced)
		cfg.MaxRetries = bad
		if cfg.Valid() == nil {
			t.Errorf("MaxRetries %d accepted", bad)
		}
	}
}
