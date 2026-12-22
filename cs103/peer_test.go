package cs103

import (
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/cs101"
	"github.com/riclolsen/go-iecp5/secevent"
)

// Over the TCP transport, events describe the TCP peer and not a serial line.
func TestSecurityEventsNameTheTCPPeer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	cfg := testConfig()
	cfg.Transport = cs101.TransportTCPClient
	cfg.TCP.Address = l.Addr().String()
	opt := NewOption()
	if err := opt.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cli := NewClient(&recHandler{}, opt)
	cli.SetLogMode(false)
	c := &collector{}
	cli.SetCyberEventSink(c)
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The first octets show that the client has taken the connection over.
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	cli.ReportCyberEvent(secevent.Event{Kind: secevent.KindLinkUnexpectedAddr})
	p := c.wait(t, secevent.KindLinkUnexpectedAddr).Peer
	if p.Network != "tcp" || p.RemoteAddr.String() != l.Addr().String() {
		t.Errorf("peer = %+v, want tcp %s", p, l.Addr())
	}
}
