package otfabric

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs104"
	"github.com/riclolsen/go-iecp5/filetransfer"
)

const (
	fileCA   = asdu.CommonAddr(1)
	fileIOA  = asdu.InfoObjAddr(30000) // multi-section file of a station
	textIOA  = asdu.InfoObjAddr(30001) // single-section file of a station
	putIOA   = asdu.InfoObjAddr(40000) // file delivered to a station
	fileName = asdu.FileDisturbanceData
)

// master104 passes what a station sends to the file service.
type master104 struct {
	m    *filetransfer.Master
	errs lockedErrors
}

func (h *master104) ASDUHandler(c asdu.Connect, a *asdu.ASDU, _ *cs104.Server, _ int) error {
	if handled, err := h.m.Handle(c, a); handled && err != nil {
		h.errs.add(err)
	}
	return nil
}

func (h *master104) InterrogationHandler(asdu.Connect, *asdu.ASDU) error        { return nil }
func (h *master104) CounterInterrogationHandler(asdu.Connect, *asdu.ASDU) error { return nil }
func (h *master104) ReadHandler(asdu.Connect, *asdu.ASDU) error                 { return nil }
func (h *master104) TestCommandHandler(asdu.Connect, *asdu.ASDU) error          { return nil }
func (h *master104) ClockSyncHandler(asdu.Connect, *asdu.ASDU) error            { return nil }
func (h *master104) ResetProcessHandler(asdu.Connect, *asdu.ASDU) error         { return nil }
func (h *master104) DelayAcquisitionHandler(asdu.Connect, *asdu.ASDU) error     { return nil }
func (h *master104) ASDUHandlerAll(asdu.Connect, *asdu.ASDU, *cs104.Server, int) error {
	return nil
}

// go-iecp5 as controlling station of "iec104ctl server start".
func TestIEC104Master(t *testing.T) {
	dir := t.TempDir()
	big, text := pattern(20000, 1), []byte("a file of one section\n")
	bigPath, textPath := filepath.Join(dir, "big.bin"), filepath.Join(dir, "text.txt")
	for path, data := range map[string][]byte{bigPath: big, textPath: text} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	uploads := filepath.Join(dir, "uploads")
	sim := startSimulator(t, "iec104ctl", fmt.Sprintf(`
station: {common_address: %d}
points:
  - {ioa: 100, type: M_SP_NA_1, value: true}
files:
  - {ioa: %d, name: %d, path: %q, section_size: 4096}
  - {ioa: %d, name: %d, path: %q}
uploads: {accept: true, dir: %q}
`, fileCA, fileIOA, fileName, bigPath, textIOA, fileName, textPath, uploads))

	h := &master104{m: filetransfer.NewMaster().SetTimeout(10 * time.Second)}
	opt := cs104.NewOption()
	if err := opt.AddRemoteServer(sim.addr); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(false)
	cli := cs104.NewClient(h, opt)
	active := make(chan struct{}, 1)
	cli.SetOnConnectHandler(func(c *cs104.Client) { c.SendStartDt() })
	cli.SetOnActivatedHandler(func(*cs104.Client) { active <- struct{}{} })
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	select {
	case <-active:
	case <-time.After(waitLimit):
		t.Fatal("data transfer never became active")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*waitLimit)
	defer cancel()

	list, err := h.m.Directory(ctx, cli, fileCA)
	if err != nil {
		t.Fatalf("directory: %v", err)
	}
	lengths := map[asdu.InfoObjAddr]uint32{}
	for _, e := range list {
		lengths[e.Ioa] = e.LengthOfFile
	}
	if len(list) != 2 || lengths[fileIOA] != uint32(len(big)) || lengths[textIOA] != uint32(len(text)) {
		t.Fatalf("directory: %+v", list)
	}

	for ioa, want := range map[asdu.InfoObjAddr][]byte{fileIOA: big, textIOA: text} {
		got, err := h.m.Fetch(ctx, cli, fileCA, ioa, fileName, nil, nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("fetch %d: %d octets, %v", ioa, len(got), err)
		}
		if e := sim.wait(t, "file-sent"); e.IOA != uint32(ioa) {
			t.Fatalf("station sent %d, want %d", e.IOA, ioa)
		}
	}

	put := pattern(10000, 2)
	h.m.SetSectionSize(3000)
	if err := h.m.Send(ctx, cli, fileCA, putIOA, fileName, put, nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	sim.wait(t, "file-received")
	got, err := os.ReadFile(filepath.Join(uploads, fmt.Sprintf("ioa-%d-name-%d.bin", putIOA, fileName)))
	if err != nil || !bytes.Equal(got, put) {
		t.Fatalf("delivered file: %d octets, %v", len(got), err)
	}
	h.errs.check(t)

	// Last, because the handler also reports the refusal, possibly after
	// Fetch has returned.
	if _, err := h.m.Fetch(ctx, cli, fileCA, 999, fileName, nil, nil); err == nil || errors.Is(err, filetransfer.ErrNoAnswer) {
		t.Fatalf("fetch of an unknown file: %v", err)
	}
}

// outstation104 passes file transfer ASDUs to the file service.
type outstation104 struct {
	o    *filetransfer.Outstation
	errs lockedErrors
}

func (h *outstation104) ASDUHandler(c asdu.Connect, a *asdu.ASDU) error {
	if handled, err := h.o.Handle(c, a); handled && err != nil {
		h.errs.add(err)
	}
	return nil
}

func (h *outstation104) InterrogationHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierOfInterrogation) error {
	return nil
}
func (h *outstation104) CounterInterrogationHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierCountCall) error {
	return nil
}
func (h *outstation104) ReadHandler(asdu.Connect, *asdu.ASDU, asdu.InfoObjAddr) error { return nil }
func (h *outstation104) ClockSyncHandler(asdu.Connect, *asdu.ASDU, time.Time) error   { return nil }
func (h *outstation104) ResetProcessHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierOfResetProcessCmd) error {
	return nil
}
func (h *outstation104) DelayAcquisitionHandler(asdu.Connect, *asdu.ASDU, uint16) error { return nil }
func (h *outstation104) ASDUHandlerAll(asdu.Connect, *asdu.ASDU, int) error             { return nil }

// go-iecp5 as controlled station of "iec104ctl client file".
func TestIEC104Outstation(t *testing.T) {
	big, text := pattern(20000, 3), []byte("a file of one section\n")
	store := filetransfer.NewMemStore()
	for ioa, data := range map[asdu.InfoObjAddr][]byte{fileIOA: big, textIOA: text} {
		if err := store.Write(ioa, fileName, data); err != nil {
			t.Fatal(err)
		}
	}
	h := &outstation104{o: filetransfer.NewOutstation(store)}
	h.o.Sender().SetSectionSize(4096)
	srv := cs104.NewServer(h)
	addr := freeAddr(t)
	go func() { _ = srv.ListenAndServer(addr) }()
	t.Cleanup(func() { _ = srv.Close() })
	waitListening(t, addr)
	at := []string{"--url", "tcp://" + addr, "--ca", u(int(fileCA))}
	file := func(verb string, args ...string) []string {
		return append(append([]string{"client", "file", verb}, at...), args...)
	}
	id := func(ioa asdu.InfoObjAddr) []string {
		return []string{"--ioa", u(int(ioa)), "--name", u(int(fileName))}
	}

	var list struct {
		Entries []struct {
			IOA    uint32 `json:"ioa"`
			Name   uint16 `json:"name"`
			Length int    `json:"length"`
		} `json:"entries"`
	}
	mustRun(t, &list, "iec104ctl", file("list")...)
	lengths := map[uint32]int{}
	for _, e := range list.Entries {
		lengths[e.IOA] = e.Length
	}
	if len(list.Entries) != 2 || lengths[uint32(fileIOA)] != len(big) || lengths[uint32(textIOA)] != len(text) {
		t.Fatalf("directory: %+v", list)
	}

	for ioa, want := range map[asdu.InfoObjAddr][]byte{fileIOA: big, textIOA: text} {
		out := filepath.Join(t.TempDir(), "got.bin")
		mustRun(t, nil, "iec104ctl", file("get", append(id(ioa), "--output", out)...)...)
		got, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("get %d: %d octets, %v", ioa, len(got), err)
		}
	}
	h.errs.check(t) // the refusals below are errors of the service on purpose

	out := filepath.Join(t.TempDir(), "none.bin")
	if code, msg := run(t, nil, "iec104ctl", file("get", append(id(999), "--output", out)...)...); code != 6 {
		t.Errorf("get of an unknown file: exit code %d, want 6 (refused)\n%s", code, msg)
	}

	put := pattern(10000, 4)
	in := filepath.Join(t.TempDir(), "put.bin")
	if err := os.WriteFile(in, put, 0o600); err != nil {
		t.Fatal(err)
	}
	args := file("put", append(id(putIOA), "--input", in, "--section-size", "3000")...)
	if code, msg := run(t, nil, "iec104ctl", args...); code != 6 {
		t.Errorf("put with uploads off: exit code %d, want 6 (refused)\n%s", code, msg)
	}
	h.o.SetAllowUpload(true)
	mustRun(t, nil, "iec104ctl", args...)
	// The station stores the file before it acknowledges it.
	got, err := store.Read(putIOA, fileName)
	if err != nil || !bytes.Equal(got, put) {
		t.Fatalf("delivered file: %d octets, %v", len(got), err)
	}
}
