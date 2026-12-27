package otfabric

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	ofasdu "github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	ofclient "github.com/otfabric/go-iec60870-5/iec101/client"
	ofserver "github.com/otfabric/go-iec60870-5/iec101/server"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/filetransfer"
)

// Neither iec101ctl nor go-iec60870-5 has a file service for IEC 101, so the
// peer below runs the procedure of IEC 60870-5-101 7.4.11 itself. The link
// layer and the coding of every ASDU are OT Fabric's.

// peerSegment is the number of octets the peer puts in one segment.
const peerSegment = 200

var modes101 = map[string]struct {
	ours cs101.TransmissionMode
	peer iec101.Mode
}{
	"unbalanced": {cs101.ModeUnbalanced, iec101.ModeUnbalanced},
	"balanced":   {cs101.ModeBalanced, iec101.ModeBalanced},
}

var params101 = &asdu.Params{CauseSize: 1, CommonAddrSize: 1, InfoObjAddrSize: 2, InfoObjTimeZone: time.UTC}

func peerParams(mode iec101.Mode) iec101.Params {
	p := iec101.DefaultParams()
	p.Mode = mode
	p.ASDU = ofasdu.Params{CauseSize: 1, CommonAddrSize: 1, IOASize: 2}
	return p
}

func config101(mode cs101.TransmissionMode, transport cs101.TransportType, addr string) cs101.Config {
	cfg := cs101.DefaultConfig()
	cfg.Mode = mode
	cfg.LinkAddress = 1
	cfg.LinkAddrSize = 1
	// The pace of the frames go-iecp5 starts. The default of 200 ms suits slow
	// serial lines and makes these transfers over TCP take many seconds.
	cfg.TimeoutSendLinkMsg = 10 * time.Millisecond
	cfg.Transport = transport
	cfg.TCP = cs101.TCPConfig{Address: addr, ConnectTimeout: 5 * time.Second}
	return cfg
}

// splitSections cuts data into sections of at most size octets.
func splitSections(data []byte, size int) (sections [][]byte) {
	for len(data) > size {
		sections, data = append(sections, data[:size]), data[size:]
	}
	return append(sections, data)
}

// segments returns the F_SG_NA_1 objects of a section, then its F_LS_NA_1.
func segments(ioa ofasdu.IOA, name uint16, section uint8, data []byte) (objs []ofasdu.InformationObject) {
	for rest := data; len(rest) > 0; {
		n := min(len(rest), peerSegment)
		objs = append(objs, ofasdu.FileSegment{IOA: ioa, Name: name, Section: section, Data: rest[:n]})
		rest = rest[n:]
	}
	return append(objs, ofasdu.FileLastSegment{IOA: ioa, Name: name, Section: section,
		Qualifier: ofasdu.LastSectionNoDeactivation, Checksum: checksum(data)})
}

// collector gathers the file a peer sends to us.
type collector struct {
	file    []byte
	section []byte
}

// lastSegment checks the checksum of a section or file and returns the
// acknowledgement it asks for.
func (c *collector) lastSegment(o ofasdu.FileLastSegment) (ofasdu.FileAck, error) {
	ack := ofasdu.FileAck{IOA: o.IOA, Name: o.Name, Section: o.Section}
	switch o.Qualifier {
	case ofasdu.LastSectionNoDeactivation:
		if checksum(c.section) != o.Checksum {
			return ack, errors.New("wrong checksum of a section")
		}
		c.file, c.section = append(c.file, c.section...), nil
		ack.Qualifier = ofasdu.AckSectionPositive
	case ofasdu.LastFileNoDeactivation:
		if checksum(c.file) != o.Checksum {
			return ack, errors.New("wrong checksum of the file")
		}
		ack.Qualifier = ofasdu.AckFilePositive
	default:
		return ack, errors.New("the transfer was deactivated")
	}
	return ack, nil
}

// peerStation is a controlled station with files, built on go-iec60870-5. Its
// state belongs to the goroutine that calls HandleASDU.
type peerStation struct {
	files    map[ofasdu.IOA][]byte
	sections [][]byte // of the file being sent
	cur      int
	upload   collector
	stored   chan []byte // uploads, once complete
	sent     chan ofasdu.IOA
	errs     lockedErrors
}

func (p *peerStation) HandleASDU(s *ofserver.Server, a *ofasdu.ASDU) {
	send := func(cause ofasdu.Cause, objs ...ofasdu.InformationObject) {
		for _, o := range objs {
			if err := s.Send(ofasdu.New(cause, a.CommonAddr, o)); err != nil {
				p.errs.add(err)
			}
		}
	}
	file := func(o ofasdu.InformationObject) { send(ofasdu.CauseFileTransfer, o) }
	sectionReady := func(ioa ofasdu.IOA, name uint16) {
		file(ofasdu.SectionReady{IOA: ioa, Name: name, Section: uint8(p.cur + 1), Length: uint32(len(p.sections[p.cur]))})
	}

	switch o := a.First().(type) {
	case ofasdu.FileCall:
		switch {
		case a.Cause == ofasdu.CauseRequest:
			p.directory(s, a)
		case o.Qualifier == ofasdu.FileSelect:
			data := p.files[o.IOA]
			p.sections, p.cur = splitSections(data, 1000), 0
			file(ofasdu.FileReady{IOA: o.IOA, Name: o.Name, Length: uint32(len(data))})
		case o.Qualifier == ofasdu.FileRequest:
			sectionReady(o.IOA, o.Name)
		case o.Qualifier == ofasdu.SectionRequest:
			send(ofasdu.CauseFileTransfer, segments(o.IOA, o.Name, o.Section, p.sections[p.cur])...)
		}
	case ofasdu.FileAck:
		switch o.Qualifier {
		case ofasdu.AckSectionPositive:
			if p.cur++; p.cur < len(p.sections) {
				sectionReady(o.IOA, o.Name)
				return
			}
			file(ofasdu.FileLastSegment{IOA: o.IOA, Name: o.Name, Section: uint8(p.cur),
				Qualifier: ofasdu.LastFileNoDeactivation, Checksum: checksum(p.files[o.IOA])})
		case ofasdu.AckFilePositive:
			p.sections = nil
			p.sent <- o.IOA
		default:
			p.errs.add(errors.New("negative acknowledgement"))
		}

	// An upload: the controlling station announces a file.
	case ofasdu.FileReady:
		p.upload = collector{}
		file(ofasdu.FileCall{IOA: o.IOA, Name: o.Name, Qualifier: ofasdu.FileRequest})
	case ofasdu.SectionReady:
		file(ofasdu.FileCall{IOA: o.IOA, Name: o.Name, Section: o.Section, Qualifier: ofasdu.SectionRequest})
	case ofasdu.FileSegment:
		p.upload.section = append(p.upload.section, o.Data...)
	case ofasdu.FileLastSegment:
		ack, err := p.upload.lastSegment(o)
		if err != nil {
			p.errs.add(err)
			return
		}
		if ack.Qualifier == ofasdu.AckFilePositive {
			p.stored <- p.upload.file
		}
		file(ack)
	}
}

func (p *peerStation) directory(s *ofserver.Server, a *ofasdu.ASDU) {
	var entries []ofasdu.InformationObject
	for ioa := ofasdu.IOA(fileIOA); ioa <= ofasdu.IOA(textIOA); ioa++ {
		e := ofasdu.FileDirectoryEntry{IOA: ioa, Name: uint16(fileName), Length: uint32(len(p.files[ioa])),
			Time: ofasdu.Timestamp{Time: time.Now().UTC()}}
		if ioa == ofasdu.IOA(textIOA) {
			e.Status = ofasdu.FileLastOfDirectory
		}
		entries = append(entries, e)
	}
	d := ofasdu.New(ofasdu.CauseRequest, a.CommonAddr, entries...)
	d.Sequence = true
	if err := s.Send(d); err != nil {
		p.errs.add(err)
	}
}

// master101 passes what a station sends to the file service.
type master101 struct {
	m    *filetransfer.Master
	cli  *cs101.Client
	errs lockedErrors
}

func (h *master101) ASDUHandler(a *asdu.ASDU, _ int) error {
	if handled, err := h.m.Handle(h.cli, a); handled && err != nil {
		h.errs.add(err)
	}
	return nil
}

func (h *master101) InterrogationHandler(*asdu.ASDU) error        { return nil }
func (h *master101) CounterInterrogationHandler(*asdu.ASDU) error { return nil }
func (h *master101) ReadHandler(*asdu.ASDU) error                 { return nil }
func (h *master101) TestCommandHandler(*asdu.ASDU) error          { return nil }
func (h *master101) ClockSyncHandler(*asdu.ASDU) error            { return nil }
func (h *master101) ResetProcessHandler(*asdu.ASDU) error         { return nil }
func (h *master101) DelayAcquisitionHandler(*asdu.ASDU) error     { return nil }
func (h *master101) ASDUHandlerAll(*asdu.ASDU, int) error         { return nil }

// go-iecp5 as controlling station of a go-iec60870-5 station.
func TestIEC101Master(t *testing.T) {
	for name, mode := range modes101 {
		t.Run(name, func(t *testing.T) {
			big, text := pattern(5500, 5), []byte("a file of one section\n")
			peer := &peerStation{
				files:  map[ofasdu.IOA][]byte{ofasdu.IOA(fileIOA): big, ofasdu.IOA(textIOA): text},
				stored: make(chan []byte, 1), sent: make(chan ofasdu.IOA, 4),
			}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			station := make(chan *ofserver.Server, 1)
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				s, err := ofserver.New(conn, ofserver.Config{Params: peerParams(mode.peer),
					LinkAddr: 1, Remote: 1, CommonAddr: ofasdu.CommonAddr(fileCA), Handler: peer})
				if err != nil {
					peer.errs.add(err)
					_ = conn.Close()
					return
				}
				station <- s
			}()

			h := &master101{m: filetransfer.NewMaster().SetTimeout(10 * time.Second)}
			opt := cs101.NewOption()
			if err := opt.SetConfig(config101(mode.ours, cs101.TransportTCPClient, l.Addr().String())); err != nil {
				t.Fatal(err)
			}
			if err := opt.SetParams(params101); err != nil {
				t.Fatal(err)
			}
			opt.SetAutoReconnect(false)
			h.cli = cs101.NewClient(h, opt)
			if err := h.cli.Start(); err != nil {
				t.Fatal(err)
			}
			defer h.cli.Close()
			select {
			case s := <-station:
				defer s.Close()
			case <-time.After(waitLimit):
				t.Fatal("no station")
			}
			waitFor(t, "the link", h.cli.IsLinkActive)
			ctx, cancel := context.WithTimeout(context.Background(), 2*waitLimit)
			defer cancel()

			list, err := h.m.Directory(ctx, h.cli, fileCA)
			if err != nil || len(list) != 2 || list[0].Ioa != fileIOA || list[0].LengthOfFile != uint32(len(big)) ||
				list[1].Ioa != textIOA || list[1].LengthOfFile != uint32(len(text)) {
				t.Fatalf("directory: %+v, %v", list, err)
			}

			for ioa, want := range map[asdu.InfoObjAddr][]byte{fileIOA: big, textIOA: text} {
				got, err := h.m.Fetch(ctx, h.cli, fileCA, ioa, fileName, nil, nil)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("fetch %d: %d octets, %v", ioa, len(got), err)
				}
				select {
				case got := <-peer.sent:
					if got != ofasdu.IOA(ioa) {
						t.Fatalf("station sent %d, want %d", got, ioa)
					}
				case <-time.After(waitLimit):
					t.Fatal("the station never got the acknowledgement")
				}
			}

			put := pattern(3500, 6)
			h.m.SetSectionSize(1000)
			if err := h.m.Send(ctx, h.cli, fileCA, putIOA, fileName, put, nil); err != nil {
				t.Fatalf("send: %v", err)
			}
			select {
			case got := <-peer.stored:
				if !bytes.Equal(got, put) {
					t.Fatalf("delivered file: %d octets, want %d", len(got), len(put))
				}
			default:
				t.Fatal("the file was acknowledged but not stored")
			}
			h.errs.check(t)
			peer.errs.check(t)
		})
	}
}

// outstation101 passes file transfer ASDUs to the file service.
type outstation101 struct {
	o    *filetransfer.Outstation
	srv  *cs101.Server
	errs lockedErrors
}

func (h *outstation101) ASDUHandler(a *asdu.ASDU) error {
	if handled, err := h.o.Handle(h.srv, a); handled && err != nil {
		h.errs.add(err)
	}
	return nil
}

func (h *outstation101) InterrogationHandler(*asdu.ASDU, asdu.QualifierOfInterrogation) error {
	return nil
}
func (h *outstation101) CounterInterrogationHandler(*asdu.ASDU, asdu.QualifierCountCall) error {
	return nil
}
func (h *outstation101) ReadHandler(*asdu.ASDU, asdu.InfoObjAddr) error { return nil }
func (h *outstation101) ClockSyncHandler(*asdu.ASDU, time.Time) error   { return nil }
func (h *outstation101) ResetProcessHandler(*asdu.ASDU, asdu.QualifierOfResetProcessCmd) error {
	return nil
}
func (h *outstation101) DelayAcquisitionHandler(*asdu.ASDU, uint16) error { return nil }
func (h *outstation101) ASDUHandlerAll(*asdu.ASDU, int) error             { return nil }

// peerMaster is the controlling station of a file transfer, built on
// go-iec60870-5.
type peerMaster struct {
	t   *testing.T
	c   *ofclient.Client
	ctx context.Context
	in  chan *ofasdu.ASDU
}

func (p *peerMaster) send(cause ofasdu.Cause, objs ...ofasdu.InformationObject) {
	p.t.Helper()
	for _, o := range objs {
		if err := p.c.Send(p.ctx, ofasdu.New(cause, ofasdu.CommonAddr(fileCA), o)); err != nil {
			p.t.Fatalf("send %T: %v", o, err)
		}
	}
}

func (p *peerMaster) file(objs ...ofasdu.InformationObject) {
	p.t.Helper()
	p.send(ofasdu.CauseFileTransfer, objs...)
}

// next returns the next ASDU of the file transfer.
func (p *peerMaster) next() *ofasdu.ASDU {
	p.t.Helper()
	for {
		select {
		case a := <-p.in:
			if a.Type >= ofasdu.F_FR_NA_1 && a.Type <= ofasdu.F_DR_TA_1 {
				return a
			}
		case <-p.ctx.Done():
			p.t.Fatal("no answer from the station")
		}
	}
}

// expect returns the first object of the next ASDU, which has to be a T.
func expect[T ofasdu.InformationObject](p *peerMaster) T {
	p.t.Helper()
	a := p.next()
	o, ok := a.First().(T)
	if !ok {
		p.t.Fatalf("got %v, want %T", a, o)
	}
	return o
}

// download fetches a file and acknowledges it.
func (p *peerMaster) download(ioa ofasdu.IOA) []byte {
	p.t.Helper()
	name := uint16(fileName)
	p.file(ofasdu.FileCall{IOA: ioa, Name: name, Qualifier: ofasdu.FileSelect})
	ready := expect[ofasdu.FileReady](p)
	if ready.Qualifier&ofasdu.FileNegative != 0 {
		p.t.Fatalf("file %d refused", ioa)
	}
	p.file(ofasdu.FileCall{IOA: ioa, Name: name, Qualifier: ofasdu.FileRequest})
	var c collector
	for {
		switch o := p.next().First().(type) {
		case ofasdu.SectionReady:
			p.file(ofasdu.FileCall{IOA: ioa, Name: name, Section: o.Section, Qualifier: ofasdu.SectionRequest})
		case ofasdu.FileSegment:
			c.section = append(c.section, o.Data...)
		case ofasdu.FileLastSegment:
			ack, err := c.lastSegment(o)
			if err != nil {
				p.t.Fatal(err)
			}
			p.file(ack)
			if ack.Qualifier == ofasdu.AckFilePositive {
				if len(c.file) != int(ready.Length) {
					p.t.Fatalf("%d octets, %d announced", len(c.file), ready.Length)
				}
				return c.file
			}
		default:
			p.t.Fatalf("unexpected %T", o)
		}
	}
}

// upload delivers a file and waits until the station acknowledges it.
func (p *peerMaster) upload(ioa ofasdu.IOA, data []byte) {
	p.t.Helper()
	name := uint16(fileName)
	p.file(ofasdu.FileReady{IOA: ioa, Name: name, Length: uint32(len(data))})
	if call := expect[ofasdu.FileCall](p); call.Qualifier != ofasdu.FileRequest {
		p.t.Fatalf("call %+v", call)
	}
	sections := splitSections(data, 1000)
	for i, s := range sections {
		p.file(ofasdu.SectionReady{IOA: ioa, Name: name, Section: uint8(i + 1), Length: uint32(len(s))})
		if call := expect[ofasdu.FileCall](p); call.Qualifier != ofasdu.SectionRequest {
			p.t.Fatalf("call %+v", call)
		}
		p.file(segments(ioa, name, uint8(i+1), s)...)
		if ack := expect[ofasdu.FileAck](p); ack.Qualifier != ofasdu.AckSectionPositive {
			p.t.Fatalf("section %d: ack %+v", i+1, ack)
		}
	}
	p.file(ofasdu.FileLastSegment{IOA: ioa, Name: name, Section: uint8(len(sections)),
		Qualifier: ofasdu.LastFileNoDeactivation, Checksum: checksum(data)})
	if ack := expect[ofasdu.FileAck](p); ack.Qualifier != ofasdu.AckFilePositive {
		p.t.Fatalf("file: ack %+v", ack)
	}
}

// go-iecp5 as controlled station of a go-iec60870-5 controlling station.
func TestIEC101Outstation(t *testing.T) {
	for name, mode := range modes101 {
		t.Run(name, func(t *testing.T) {
			big, text := pattern(5500, 7), []byte("a file of one section\n")
			store := filetransfer.NewMemStore()
			for ioa, data := range map[asdu.InfoObjAddr][]byte{fileIOA: big, textIOA: text} {
				if err := store.Write(ioa, fileName, data); err != nil {
					t.Fatal(err)
				}
			}
			h := &outstation101{o: filetransfer.NewOutstation(store).SetAllowUpload(true)}
			h.o.Sender().SetSectionSize(1000)
			addr := freeAddr(t)
			h.srv = cs101.NewServer(h)
			h.srv.SetConfig(config101(mode.ours, cs101.TransportTCPServer, addr)).SetParams(params101)
			if err := h.srv.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.srv.Close() })

			var conn net.Conn
			waitFor(t, "the station", func() bool {
				var err error
				conn, err = net.Dial("tcp", addr)
				return err == nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*waitLimit)
			defer cancel()
			p := &peerMaster{t: t, ctx: ctx, in: make(chan *ofasdu.ASDU, 1000)}
			c, err := ofclient.New(conn, ofclient.Config{Params: peerParams(mode.peer), LinkAddr: 1, OwnAddr: 1,
				Handler: func(a *ofasdu.ASDU) { p.in <- a }})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.WaitUp(ctx); err != nil {
				t.Fatalf("link: %v", err)
			}
			p.c = c

			p.send(ofasdu.CauseRequest, ofasdu.FileCall{})
			lengths := map[ofasdu.IOA]uint32{}
			for last := false; !last; {
				for _, o := range p.next().Objects {
					e, ok := o.(ofasdu.FileDirectoryEntry)
					if !ok {
						t.Fatalf("directory: got %T", o)
					}
					lengths[e.IOA] = e.Length
					last = e.Status&ofasdu.FileLastOfDirectory != 0
				}
			}
			if len(lengths) != 2 || lengths[ofasdu.IOA(fileIOA)] != uint32(len(big)) || lengths[ofasdu.IOA(textIOA)] != uint32(len(text)) {
				t.Fatalf("directory: %v", lengths)
			}

			for ioa, want := range map[ofasdu.IOA][]byte{ofasdu.IOA(fileIOA): big, ofasdu.IOA(textIOA): text} {
				if got := p.download(ioa); !bytes.Equal(got, want) {
					t.Fatalf("download %d: %d octets, want %d", ioa, len(got), len(want))
				}
			}

			put := pattern(3500, 8)
			p.upload(ofasdu.IOA(putIOA), put)
			got, err := store.Read(putIOA, fileName)
			if err != nil || !bytes.Equal(got, put) {
				t.Fatalf("delivered file: %d octets, %v", len(got), err)
			}
			h.errs.check(t)
		})
	}
}
