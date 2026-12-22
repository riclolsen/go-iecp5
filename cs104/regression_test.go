// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs104

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

func serveOnLoopback(t *testing.T, h ServerHandlerInterface) (*Server, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(h)
	go func() { _ = srv.serve(l) }()
	return srv, l.Addr().String()
}

func dial(t *testing.T, addr string, start bool) *Client {
	t.Helper()
	opt := NewOption()
	if err := opt.AddRemoteServer(addr); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(false)
	cli := NewClient(testCmdHandler{got: make(chan *asdu.ASDU, 1024)}, opt)
	up := make(chan struct{}, 1)
	cli.SetOnConnectHandler(func(c *Client) {
		if start {
			c.SendStartDt()
		} else {
			up <- struct{}{}
		}
	})
	cli.SetOnActivatedHandler(func(*Client) { up <- struct{}{} })
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	select {
	case <-up:
	case <-time.After(10 * time.Second):
		t.Fatal("client did not come up")
	}
	return cli
}

// A connected master that never sent STARTDT takes no part in broadcasts.
func TestStandbyMasterDoesNotHoldUpBroadcasts(t *testing.T) {
	srv, addr := serveOnLoopback(t, &countingHandler{})
	defer srv.Close()
	dial(t, addr, true)
	dial(t, addr, false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i := 0; i < 600; i++ {
		a := asdu.NewASDU(srv.Params(), asdu.Identifier{Type: asdu.M_SP_NA_1,
			Variable: asdu.VariableStruct{Number: 1},
			Coa:      asdu.CauseOfTransmission{Cause: asdu.Spontaneous}, CommonAddr: 1})
		a.InfoObj = []byte{1, 0, 0, 1}
		if err := srv.SendWait(ctx, a); err != nil {
			t.Fatalf("broadcast %d: %v", i, err)
		}
	}
}

func TestNoReconnectAfterALostConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()

	opt := NewOption()
	if err := opt.AddRemoteServer(l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(false)
	cli := NewClient(testCmdHandler{got: make(chan *asdu.ASDU, 1)}, opt)
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	time.Sleep(2500 * time.Millisecond)
	if n := accepted.Load(); n != 1 {
		t.Errorf("connected %d times, want 1", n)
	}
}

type closingHandler struct {
	countingHandler
	srv  atomic.Pointer[Server]
	done chan struct{}
}

func (h *closingHandler) InterrogationHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierOfInterrogation) error {
	_ = h.srv.Load().Close()
	close(h.done)
	return nil
}

func TestCloseFromAHandlerReturns(t *testing.T) {
	h := &closingHandler{done: make(chan struct{})}
	srv, addr := serveOnLoopback(t, h)
	h.srv.Store(srv)
	cli := dial(t, addr, true)

	if err := cli.InterrogationCmd(asdu.CauseOfTransmission{Cause: asdu.Activation}, 1, asdu.QOIStation); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close called from a handler never returned")
	}
}

func TestCloseBeforeServing(t *testing.T) {
	srv := NewServer(&countingHandler{})
	_ = srv.Close()
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServer("127.0.0.1:0") }()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("ListenAndServer = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server started although it had been closed")
	}
}
