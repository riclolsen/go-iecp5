package otfabric

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/cs103"
)

// open103Image is XVincentX/Open103 as OT Fabric packages it, v0.9.1 of
// github.com/otfabric/iec60870-5-interop. Open103 is a controlling system only.
const open103Image = "ghcr.io/otfabric/iec60870-5-interop-iec103-open103" +
	"@sha256:54c997f130b177eef496486bdb775fe63fbd4a255c6cd810f60416950236445c"

// requireImage skips the test where Docker cannot run it, and fetches the
// image when it is missing.
func requireImage(t *testing.T, image string) {
	t.Helper()
	// The container reaches the station over the host's loopback.
	if runtime.GOOS != "linux" {
		t.Skip("needs Docker with host networking (Linux)")
	}
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	if exec.Command("docker", "image", "inspect", image).Run() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "pull", "-q", image).CombinedOutput(); err != nil {
		t.Fatalf("pull %s: %v\n%s", image, err, out)
	}
}

// go-iecp5 as protection equipment of Open103's disturbance transfer.
func TestIEC103DisturbanceRecorderOpen103(t *testing.T) {
	requireImage(t, open103Image)

	cfg := cs103.DefaultServerConfig()
	cfg.Transport = cs103.TransportTCPServer
	cfg.TCP.Address = freeAddr(t)
	cfg.LinkAddress = relayAddr
	cfg.Identification = cs103.IdentificationInfo{Fun: cs103.FunOvercurrentProtection, ASCII: "GOIECP5"}
	h := &relay103{recorder: make(chan *cs103.DisturbanceRecorder, 1)}
	srv, err := cs103.NewServer(h, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := cs103.NewDisturbanceRecorder(srv, cs103.FunOvercurrentProtection)
	h.recorder <- rec
	// One ASDU 30 per channel, because of a bug of Open103: its ASDU30 struct
	// is not packed, so it reads NFE, the number of the first value, one octet
	// late, and drops or misplaces the values of every later ASDU. The first
	// one survives when the first value's low octet is zero, as here.
	want := recording(25)
	// Open103 cannot request the list of disturbances: it takes the first
	// fault of the one that follows its general interrogation. Adding the
	// recording sends that list.
	h.onGI = func() {
		if err := rec.Add(cs103.DisturbanceEntry{Trip: true}, want); err != nil {
			h.errs.add(err)
		}
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	waitListening(t, cfg.TCP.Address)
	host, port, err := net.SplitHostPort(cfg.TCP.Address)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*waitLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "host", open103Image,
		"client", "disturbance-transfer", "--host", host, "--port", port,
		"--link-address", u(int(relayAddr)), "--fan", u(int(fault)))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("open103: %v\n%s%s", err, out.String(), errb.String())
	}
	var res struct {
		OK          bool `json:"ok"`
		Disturbance *struct {
			FAN      uint16 `json:"fan"`
			NOC      int    `json:"noc"`
			NOE      int    `json:"noe"`
			Interval int64  `json:"interval"`
			Start    string `json:"start"`
			Tags     []struct {
				Position uint16 `json:"pos"`
				Fun      byte   `json:"fun"`
				Inf      byte   `json:"inf"`
				DPI      byte   `json:"dpi"`
			} `json:"tags"`
			Channels []struct {
				ACC    byte    `json:"acc"`
				RPV    float32 `json:"rpv"`
				RSV    float32 `json:"rsv"`
				RFA    float32 `json:"rfa"`
				Values []int16 `json:"values"`
			} `json:"channels"`
		} `json:"disturbance"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || !res.OK || res.Disturbance == nil {
		t.Fatalf("open103: %v\n%s%s", err, out.String(), errb.String())
	}
	doc := res.Disturbance
	got := &cs103.Disturbance{FaultNumber: doc.FAN, Samples: doc.NOE, Interval: time.Duration(doc.Interval) * time.Microsecond}
	for _, tag := range doc.Tags {
		got.Tags = append(got.Tags, cs103.DisturbanceTag{Position: tag.Position, Fun: tag.Fun, Inf: tag.Inf, State: cs103.DPI(tag.DPI)})
	}
	for _, c := range doc.Channels {
		got.Channels = append(got.Channels, cs103.DisturbanceChannel{Channel: c.ACC,
			RatedPrimary: c.RPV, RatedSecondary: c.RSV, Reference: c.RFA, Values: c.Values})
	}
	compare(t, got, want)
	if doc.NOC != len(want.Channels) || doc.Start != want.Time.Format("15:04:05.000") {
		t.Errorf("description: %d channels from %q", doc.NOC, doc.Start)
	}

	// Open103 acknowledges positively, so the recording is forgotten.
	waitFor(t, "an empty list", func() bool {
		var list struct {
			Faults []any `json:"faults"`
		}
		mustRun(t, &list, "iec103ctl", "client", "disturbance", "list",
			"--url", "tcp://"+cfg.TCP.Address, "--link-address", u(int(relayAddr)))
		return len(list.Faults) == 0
	})
	h.errs.check(t)
}
