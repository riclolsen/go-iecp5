package cs104

import (
	"crypto/tls"
	"io"
	"net"
	"net/url"
	"testing"
	"time"
)

// A configured TLS config must never result in a cleartext connection, also
// for a bare host:port address, which is recorded as tcp://.
func TestTLSConfigIsNeverDropped(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	first := make(chan byte, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, 1)
		if _, err := io.ReadFull(c, b); err == nil {
			first <- b[0]
		}
	}()

	o := NewOption()
	if err := o.AddRemoteServer(l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	// The listener does not speak TLS, so the dial has to fail.
	conn, err := openConnection(o.server, &tls.Config{InsecureSkipVerify: true}, 500*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatalf("connected in cleartext to %s", (&url.URL{Scheme: o.server.Scheme, Host: o.server.Host}))
	}
	select {
	case b := <-first:
		if b != 0x16 { // TLS handshake record
			t.Errorf("first octet on the wire = %#x, want a TLS handshake", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was sent")
	}
}
