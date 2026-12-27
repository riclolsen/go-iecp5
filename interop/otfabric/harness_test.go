// Package otfabric tests the file transfer of go-iecp5 against OT Fabric's
// implementation of IEC 60870-5: the command line tools of
// github.com/otfabric/iec60870ctl where they can transfer files (103 and 104),
// and the library github.com/otfabric/go-iec60870-5 for 101. See README.md.
package otfabric

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// waitLimit bounds one step of a test.
const waitLimit = 30 * time.Second

// binDir holds the tools built by TestMain, at the versions of go.mod.
var binDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "iec60870ctl")
	if err != nil {
		panic(err)
	}
	build := exec.Command("go", "build", "-o", dir+string(filepath.Separator),
		"github.com/otfabric/iec60870ctl/cmd/iec103ctl",
		"github.com/otfabric/iec60870ctl/cmd/iec104ctl")
	if out, err := build.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "build the OT Fabric tools: %v\n%s", err, out)
		os.Exit(1)
	}
	binDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// command returns a tool invocation without the settings the tools take from
// the environment.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, name), args...)
	prefix := strings.ToUpper(name) + "_"
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, prefix) {
			cmd.Env = append(cmd.Env, e)
		}
	}
	return cmd
}

// run runs a client command with JSON output, decodes the document into v
// (which may be nil) and returns the exit code with everything printed.
func run(t *testing.T, v any, name string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	cmd := command(ctx, name, append(args, "--format", "json")...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	all := out.String() + errb.String()
	if err != nil {
		if cmd.ProcessState == nil || ctx.Err() != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, all)
		}
		return cmd.ProcessState.ExitCode(), all
	}
	if v != nil {
		if err := json.Unmarshal(out.Bytes(), v); err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, all)
		}
	}
	return 0, all
}

// mustRun is run for a command that has to succeed.
func mustRun(t *testing.T, v any, name string, args ...string) {
	t.Helper()
	if code, out := run(t, v, name, args...); code != 0 {
		t.Fatalf("%s %s: exit code %d\n%s", name, strings.Join(args, " "), code, out)
	}
}

// event is one line of the event stream of a simulated station.
type event struct {
	Event  string `json:"event"`
	Detail string `json:"detail"`
	IOA    uint32 `json:"ioa"`
}

// simulator is a station of a tool, serving on a loopback port.
type simulator struct {
	addr   string
	port   string
	events chan event
}

// startSimulator runs "<name> server start" with the model on a free port.
func startSimulator(t *testing.T, name, model string) *simulator {
	t.Helper()
	config := filepath.Join(t.TempDir(), "station.yaml")
	if err := os.WriteFile(config, []byte(model), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := command(ctx, name, "server", "start", "--config", config,
		"--listen", "127.0.0.1", "--port", port, "--format", "json")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errb, other bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &simulator{addr: addr, port: port, events: make(chan event, 1000)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		for sc := bufio.NewScanner(stdout); sc.Scan(); {
			var e event
			if json.Unmarshal(sc.Bytes(), &e) != nil || e.Event == "" {
				other.Write(append(sc.Bytes(), '\n')) // an error document
			} else {
				select {
				case s.events <- e:
				default:
				}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-read
		_ = cmd.Wait()
		if t.Failed() && errb.Len()+other.Len() > 0 {
			t.Logf("%s server:\n%s%s", name, other.String(), errb.String())
		}
	})
	s.wait(t, "listening")
	return s
}

// wait returns the next event of that name.
func (s *simulator) wait(t *testing.T, name string) event {
	t.Helper()
	timeout := time.After(waitLimit)
	for {
		select {
		case e := <-s.events:
			if e.Event == name {
				return e
			}
		case <-timeout:
			t.Fatalf("the station never reported %q", name)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// waitFor polls until ok reports true.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// waitListening waits until addr accepts connections.
func waitListening(t *testing.T, addr string) {
	t.Helper()
	waitFor(t, "a listener on "+addr, func() bool {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
}

// pattern returns n octets that differ from file to file and section to
// section.
func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i) ^ byte(i>>8)*7 ^ seed
	}
	return b
}

func checksum(b []byte) (sum uint8) {
	for _, c := range b {
		sum += c
	}
	return sum
}

func u(n int) string { return strconv.Itoa(n) }

// lockedErrors collects the errors of handlers that run on other goroutines.
type lockedErrors struct {
	mu   sync.Mutex
	errs []error
}

func (l *lockedErrors) add(err error) {
	l.mu.Lock()
	l.errs = append(l.errs, err)
	l.mu.Unlock()
}

// check fails the test when an error was collected.
func (l *lockedErrors) check(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, err := range l.errs {
		t.Errorf("handler: %v", err)
	}
}
