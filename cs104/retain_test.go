package cs104

import (
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// Spontaneous data a lost connection left unconfirmed (IEC 60870-5-104
// subclause 5.1) is sent first on the next connection; interrogation replies
// are not, and a server that does not retain keeps the old behaviour.

func retainServer(t *testing.T, max int) (*Server, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	srv := NewServer(nullHandler{})
	srv.LogMode(false)
	srv.SetRetainUnconfirmed(max, func(string) {})
	go func() { _ = srv.ListenAndServer(addr) }()
	t.Cleanup(func() { _ = srv.Close() })
	for deadline := time.Now().Add(5 * time.Second); ; {
		srv.mux.Lock()
		ready := srv.listen != nil
		srv.mux.Unlock()
		if ready {
			return srv, addr
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start listening")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startedConn(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	write(t, conn, startDtAct)
	if got := readFrame(conn, 2*time.Second); len(got) != 6 || got[2] != uStartDtConfirm|0x03 {
		t.Fatalf("no STARTDT con: % x", got)
	}
	return conn
}

func waitSessions(t *testing.T, srv *Server, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); srv.GetSessionsLen() != n; {
		if time.Now().After(deadline) {
			t.Fatalf("sessions: %d, want %d", srv.GetSessionsLen(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ioasOf reads I-frames for d and returns the IOA and cause of each.
func ioasOf(conn net.Conn, d time.Duration) (ioas []int, causes []int) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		f := readFrame(conn, time.Until(end))
		if f == nil {
			break
		}
		if len(f) < 6+10 || f[2]&1 != 0 { // not an I-frame
			continue
		}
		a := f[6:] // ASDU: type, vsq, cot(2), ca(2), ioa(3)
		causes = append(causes, int(a[2]&0x3f))
		ioas = append(ioas, int(a[6])|int(a[7])<<8|int(a[8])<<16)
	}
	return
}

func sendSP(t *testing.T, srv *Server, cause asdu.Cause, ioa int) {
	t.Helper()
	if err := asdu.Single(srv, false, asdu.CauseOfTransmission{Cause: cause}, 1,
		asdu.SinglePointInfo{Ioa: asdu.InfoObjAddr(ioa), Value: true}); err != nil {
		t.Fatal(err)
	}
}

func TestRetainUnconfirmedSpontaneous(t *testing.T) {
	srv, addr := retainServer(t, 100)
	c1 := startedConn(t, addr)
	waitSessions(t, srv, 1)
	// the controlling station reads but never confirms (cable pulled after
	// the frames left): 3 spontaneous, 1 interrogation reply
	sendSP(t, srv, asdu.Spontaneous, 1)
	sendSP(t, srv, asdu.Spontaneous, 2)
	sendSP(t, srv, asdu.InterrogatedByStation, 50)
	sendSP(t, srv, asdu.Spontaneous, 3)
	if got, _ := ioasOf(c1, 500*time.Millisecond); len(got) != 4 {
		t.Fatalf("first connection got %v", got)
	}
	_ = c1.Close()
	waitSessions(t, srv, 0)

	c2 := startedConn(t, addr)
	sendSP(t, srv, asdu.Spontaneous, 4)
	got, causes := ioasOf(c2, 500*time.Millisecond)
	want := []int{1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("second connection got %v (causes %v), want %v", got, causes, want)
	}
	for i := range want {
		if got[i] != want[i] || causes[i] != 3 {
			t.Fatalf("second connection got %v (causes %v), want %v all spontaneous", got, causes, want)
		}
	}
}

func TestRetainConfirmedNotResent(t *testing.T) {
	srv, addr := retainServer(t, 100)
	c1 := startedConn(t, addr)
	waitSessions(t, srv, 1)
	sendSP(t, srv, asdu.Spontaneous, 1)
	sendSP(t, srv, asdu.Spontaneous, 2)
	if got, _ := ioasOf(c1, 300*time.Millisecond); len(got) != 2 {
		t.Fatalf("first connection got %v", got)
	}
	write(t, c1, []byte{startFrame, 4, 0x01, 0, 4, 0}) // S-frame: N(R)=2, both confirmed
	time.Sleep(200 * time.Millisecond)
	_ = c1.Close()
	waitSessions(t, srv, 0)
	c2 := startedConn(t, addr)
	if got, _ := ioasOf(c2, 400*time.Millisecond); len(got) != 0 {
		t.Fatalf("confirmed data sent again: %v", got)
	}
}

func TestRetainOffByDefault(t *testing.T) {
	srv, addr := retainServer(t, 0)
	c1 := startedConn(t, addr)
	waitSessions(t, srv, 1)
	sendSP(t, srv, asdu.Spontaneous, 1)
	_, _ = ioasOf(c1, 300*time.Millisecond)
	_ = c1.Close()
	waitSessions(t, srv, 0)
	c2 := startedConn(t, addr)
	if got, _ := ioasOf(c2, 400*time.Millisecond); len(got) != 0 {
		t.Fatalf("server without retention sent %v", got)
	}
}

func TestRetainBounded(t *testing.T) {
	srv, addr := retainServer(t, 2)
	c1 := startedConn(t, addr)
	waitSessions(t, srv, 1)
	for i := 1; i <= 5; i++ {
		sendSP(t, srv, asdu.Spontaneous, i)
	}
	_, _ = ioasOf(c1, 300*time.Millisecond)
	_ = c1.Close()
	waitSessions(t, srv, 0)
	c2 := startedConn(t, addr)
	got, _ := ioasOf(c2, 400*time.Millisecond)
	if len(got) != 2 || got[0] != 4 || got[1] != 5 {
		t.Fatalf("bounded retention got %v, want the newest [4 5]", got)
	}
}
