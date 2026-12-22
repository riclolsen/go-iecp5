// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs101

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// An address that does not fit the configured size is refused, not cut down to
// one that names another station.
func TestCommandsRefuseAddressesThatDoNotFit(t *testing.T) {
	portA, _ := pipeLine()
	cli, stop := startClient(t, &cliHandler{}, testConfig(ModeUnbalanced), portA)
	defer stop()

	act := asdu.CauseOfTransmission{Cause: asdu.Activation}
	if err := cli.ResetProcessCmd(act, 300, asdu.QPRGeneralRest); !errors.Is(err, asdu.ErrParam) {
		t.Errorf("ResetProcessCmd(ca=300) = %v", err)
	}
	req := asdu.CauseOfTransmission{Cause: asdu.Request}
	if err := cli.ReadCmd(req, 1, 1<<24); !errors.Is(err, asdu.ErrInfoObjAddrFit) {
		t.Errorf("ReadCmd(ioa=2^24) = %v", err)
	}
}

func TestServerSendRefusesWhatCannotBeEncoded(t *testing.T) {
	_, portB := pipeLine()
	srv, stop := startServer(t, &srvHandler{}, testConfig(ModeUnbalanced), portB)
	defer stop()

	a := asdu.NewASDU(srv.Params(), asdu.Identifier{Type: asdu.M_SP_NA_1,
		Variable: asdu.VariableStruct{Number: 1},
		Coa:      asdu.CauseOfTransmission{Cause: asdu.Spontaneous}, CommonAddr: 300})
	a.InfoObj = []byte{1, 0, 1}
	if err := srv.Send(a); !errors.Is(err, asdu.ErrParam) {
		t.Errorf("Send = %v", err)
	}
}

type blockedHandler struct {
	srvHandler
	release chan struct{}
}

func (h *blockedHandler) ASDUHandler(*asdu.ASDU) error { <-h.release; return nil }

// A handler that does not return must not stop the link layer.
func TestLinkAnswersWhileHandlersAreBusy(t *testing.T) {
	portA, portB := pipeLine()
	h := &blockedHandler{release: make(chan struct{})}
	_, stop := startServer(t, h, testConfig(ModeUnbalanced), portB)
	defer stop()
	defer close(h.release)

	a := asdu.NewASDU(asdu.ParamsStandard101, asdu.Identifier{Type: asdu.C_SC_NA_1,
		Variable: asdu.VariableStruct{Number: 1},
		Coa:      asdu.CauseOfTransmission{Cause: asdu.Activation}, CommonAddr: 1})
	a.InfoObj = []byte{0x64, 0x00, 0x01}
	raw, err := a.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	exchange := func(f *Frame) *Frame {
		t.Helper()
		out, err := f.MarshalBinary(1)
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan *Frame, 1)
		go func() {
			_, _ = portA.Write(out)
			r, _ := ParseFrame(portA, 1, &ctx)
			got <- r
		}()
		select {
		case r := <-got:
			if r == nil {
				t.Fatal("unreadable reply")
			}
			return r
		case <-time.After(2 * time.Second):
			t.Fatal("the link layer stopped answering")
			return nil
		}
	}

	fcb := byte(CtrlFCB)
	refused := 0
	for i := 0; i < 80; i++ {
		r := exchange(NewDataFrame(CtrlPRM|CtrlFCV|fcb|PrimFcUserDataConf, []byte{1}, raw))
		switch r.GetControlField().Fun {
		case SecFcConfACK:
			fcb ^= CtrlFCB
		case SecFcConfNACK:
			refused++
		default:
			t.Fatalf("reply %d: %s", i, r.GetControlField())
		}
	}
	if refused == 0 {
		t.Error("no user data was refused although the handlers were stuck")
	}
	if fun := exchange(NewFixedFrame(CtrlPRM|PrimFcReqStatus, []byte{1})).GetControlField().Fun; fun != SecFcRespStatus {
		t.Errorf("status request answered with function %d", fun)
	}
}

// A peer that opens the TLS port and says nothing must not keep others out,
// and is reported.
func TestSilentPeerDoesNotHoldTheTLSServer(t *testing.T) {
	cert, pool := selfSigned(t, "outstation")
	tr := NewTransporter(TransportTCPServer, SerialConfig{}, TCPConfig{Address: "127.0.0.1:0",
		ConnectTimeout: time.Second, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}})
	failed := make(chan error, 1)
	tr.SetHandshakeErrorHandler(func(_ net.Addr, err error) { failed <- err })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opened := make(chan error, 1)
	go func() {
		conn, _, err := tr.Open(ctx)
		if err == nil {
			defer conn.Close()
		}
		opened <- err
	}()
	for tr.ListenAddr() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	addr := tr.ListenAddr().String()

	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	// A client that does not name the server: the address is what is checked.
	cli := NewTransporter(TransportTCPClient, SerialConfig{}, TCPConfig{Address: addr,
		ConnectTimeout: 5 * time.Second, TLSConfig: &tls.Config{RootCAs: pool}})
	conn, _, err := cli.Open(ctx)
	if err != nil {
		t.Fatalf("legitimate client refused: %v", err)
	}
	defer conn.Close()

	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server never got the connection")
	}
	select {
	case err := <-failed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("handshake error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the silent peer was not reported")
	}
}
