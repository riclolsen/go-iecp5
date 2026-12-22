package cs104

import (
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

type testCmdHandler struct {
	nopClientHandler
	got chan *asdu.ASDU
}

func (h testCmdHandler) TestCommandHandler(_ asdu.Connect, a *asdu.ASDU) error {
	h.got <- a
	return nil
}

// Client.TestCommand sends the test command of the 104 profile, the server
// confirms it without help from the application, and the confirmation reaches
// TestCommandHandler.
func TestTestCommandIsConfirmed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	app := &countingHandler{}
	srv := NewServer(app)
	srv.LogMode(false)
	go func() { _ = srv.ListenAndServer(addr) }()
	defer srv.Close()
	time.Sleep(200 * time.Millisecond)

	opt := NewOption()
	if err := opt.AddRemoteServer(addr); err != nil {
		t.Fatal(err)
	}
	h := testCmdHandler{got: make(chan *asdu.ASDU, 1)}
	cli := NewClient(h, opt)
	cli.LogMode(false)
	activated := make(chan struct{}, 1)
	cli.SetOnConnectHandler(func(c *Client) { c.SendStartDt() })
	cli.SetOnActivatedHandler(func(c *Client) {
		select {
		case activated <- struct{}{}:
		default:
		}
	})
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	select {
	case <-activated:
	case <-time.After(10 * time.Second):
		t.Fatal("data transfer never became active")
	}

	if err := cli.TestCommand(asdu.CauseOfTransmission{Cause: asdu.Activation}, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-h.got:
		if a.Type != asdu.C_TS_TA_1 || a.Coa.Cause != asdu.ActivationCon || a.Coa.IsNegative {
			t.Errorf("confirmation = %v, want positive C_TS_TA_1 ActivationCon", a.Identifier)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no confirmation of the test command")
	}
	if n := app.count(); n != 0 {
		t.Errorf("the server passed %d ASDUs to the application, want 0", n)
	}
}
