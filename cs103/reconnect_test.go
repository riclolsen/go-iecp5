package cs103

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/cs101"
)

// stuckPort is a transport whose peer neither sends nor takes anything: reads
// and writes block until it is closed.
type stuckPort struct {
	once    sync.Once
	closed  chan struct{}
	writing chan struct{}
}

func newStuckPort() *stuckPort {
	return &stuckPort{closed: make(chan struct{}), writing: make(chan struct{}, 1)}
}

func (p *stuckPort) Read([]byte) (int, error) {
	<-p.closed
	return 0, io.EOF
}

func (p *stuckPort) Write([]byte) (int, error) {
	select {
	case p.writing <- struct{}{}:
	default:
	}
	<-p.closed
	return 0, io.ErrClosedPipe
}

func (p *stuckPort) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func reconnectClient(t *testing.T, addr string) *Client {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Transport = cs101.TransportTCPClient
	cfg.TCP.Address = addr
	opt := NewOption()
	if err := opt.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	opt.SetAutoReconnect(true).SetReconnectInterval(time.Millisecond)
	cli := NewClient(nil, opt)
	cli.SetLogMode(false)
	// shorter than a valid configuration allows
	cli.option.config.TimeoutResponseT1 = 10 * time.Millisecond
	cli.option.config.TimeoutRepeatT2 = 5 * time.Millisecond
	cli.option.config.TimeoutSendLinkMsg = time.Millisecond
	return cli
}

// A connection given up because the station does not answer must be finished
// before the next one starts. Run with -race: the loops of the old connection
// used to share its state with the new one.
func TestClientReconnectsAfterSilentStation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conns := make(chan struct{}, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns <- struct{}{}
			go func() {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}()
		}
	}()
	cli := reconnectClient(t, l.Addr().String())
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	timeout := time.After(10 * time.Second)
	for i := 0; i < 20; i++ {
		select {
		case <-conns:
		case <-timeout:
			t.Fatalf("only %d connections", i)
		}
	}
}

// Neither Close nor a response timeout may hang on, or leave behind, a write
// the peer does not take.
func TestClientStopsWithBlockedWrite(t *testing.T) {
	for name, closeIt := range map[string]bool{"close": true, "response timeout": false} {
		t.Run(name, func(t *testing.T) {
			cli := reconnectClient(t, "127.0.0.1:1")
			if closeIt {
				cli.option.config.TimeoutResponseT1 = time.Minute
			}
			port := newStuckPort()
			defer port.Close()
			cli.port = port
			cli.setConnectStatus(statusConnected)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cli.connCtx, cli.connCancel = ctx, cancel

			done := make(chan error, 1)
			go func() { done <- cli.runProtocol() }()
			select {
			case <-port.writing:
			case <-time.After(5 * time.Second):
				t.Fatal("nothing written")
			}
			want := ErrTimeoutT1
			if closeIt {
				cancel()
				want = context.Canceled
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting for the blocked write")
			}
			select {
			case <-port.closed:
			default:
				t.Fatal("returned with the port open and the write still blocked")
			}
		})
	}
}
