---
name: go-iecp5
description: Build IEC 60870-5-104 (TCP), IEC 60870-5-101 (serial) and IEC 60870-5-103 (protection relays) SCADA/telecontrol masters and outstations in Go with the go-iecp5 library. Use when implementing an IEC 104 client/server, an IEC 101 primary/secondary station, an IEC 103 relay master, a protocol gateway, an RTU simulator, or when parsing/sending ASDUs (single points, measured values, commands, interrogation).
---

# Building IEC 60870-5-104/101/103 apps with go-iecp5

Module: `github.com/riclolsen/go-iecp5` (Go ≥ 1.25, GPL v3).
Packages: `asdu` (101/104 application layer), `cs104` (TCP), `cs101` (serial),
`cs103` (protection relays, serial, master and device), `clog` (logging).
Detailed docs: `docs/asdu.md`, `docs/cs104.md`, `docs/cs101.md`, `docs/cs103.md`.

## Pick the right endpoint

| You are building | Use |
|---|---|
| Master polling devices over TCP | `cs104.Client` |
| Outstation/RTU serving masters over TCP | `cs104.Server` (listens) |
| Outstation that dials out to the master (NAT) | `cs104.NewServerSpecial` |
| Master on a serial line (RS-232/485) | `cs101.Client` |
| Outstation on a serial line | `cs101.Server` |
| Master for protection relays (serial) | `cs103.Client` |
| Protection relay / relay simulator (serial) | `cs103.Server` |
| 101/103 through a terminal server (serial-over-TCP) | same endpoints with `cfg.Transport = TransportTCPClient/Server` |

Vocabulary: master = controlling station = client; outstation = RTU = slave =
controlled station = server. Monitor direction = data flowing to the master
(`M_*` types). Control direction = commands to the outstation (`C_*` types).

## Core concepts (5 minutes)

- **ASDU**: one application message. `Identifier` = TypeID + variable
  structure (object count) + cause of transmission (COT) + common address
  (CA, the station). Each information object has an information object
  address (IOA, the point number).
- **`asdu.Params`** sets the byte widths of COT/CA/IOA. It must be identical
  on both peers. Use `asdu.ParamsWide` for 104 (its standard; cs104
  default), `asdu.ParamsStandard101` for 101 (cs101 default). Only override
  when the device profile says so.
- **`asdu.Connect`** is the interface every endpoint implements
  (`Params()`, `Send(*ASDU)`, `UnderlyingConn()`). All `asdu.*` send
  helpers take it as the first argument, so the same data-sending code works
  on cs104 and cs101 endpoints.
- **COT matters.** Helpers validate it and return `asdu.ErrCmdCause` when
  wrong. Rules of thumb: commands are sent with `Activation` (6); the
  outstation confirms with `ActivationCon` (7) and finishes with
  `ActivationTerm` (10); spontaneous data uses `Spontaneous` (3);
  interrogation responses use `InterrogatedByStation` (20); cyclic data uses
  `Periodic` (1).
- **Sends are queued, not blocking.** `ErrBufferFulled`/`ErrSendQueueFull`
  mean back off and retry.

## Recipe: IEC 104 outstation (server)

```go
package main

import (
	"log"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs104"
)

type h struct{}

func (h) InterrogationHandler(c asdu.Connect, pack *asdu.ASDU, qoi asdu.QualifierOfInterrogation) error {
	if qoi != asdu.QOIStation { // only station interrogation supported here
		pack.Coa.IsNegative = true
		return pack.SendReplyMirror(c, asdu.ActivationCon)
	}
	_ = pack.SendReplyMirror(c, asdu.ActivationCon)
	coa := asdu.CauseOfTransmission{Cause: asdu.InterrogatedByStation}
	_ = asdu.Single(c, false, coa, pack.CommonAddr,
		asdu.SinglePointInfo{Ioa: 100, Value: true, Qds: asdu.QDSGood})
	_ = asdu.MeasuredValueFloat(c, false, coa, pack.CommonAddr,
		asdu.MeasuredValueFloatInfo{Ioa: 400, Value: 22.5, Qds: asdu.QDSGood})
	return pack.SendReplyMirror(c, asdu.ActivationTerm)
}

// Control commands arrive at ASDUHandler — parse, act, confirm.
func (h) ASDUHandler(c asdu.Connect, pack *asdu.ASDU) error {
	switch pack.Type {
	case asdu.C_SC_NA_1, asdu.C_SC_TA_1: // single command
		cmd := pack.GetSingleCmd()
		log.Printf("command IOA=%d value=%v select=%v", cmd.Ioa, cmd.Value, cmd.Qoc.InSelect)
		_ = pack.SendReplyMirror(c, asdu.ActivationCon)
		return pack.SendReplyMirror(c, asdu.ActivationTerm)
	case asdu.C_SE_NC_1: // float setpoint
		sp := pack.GetSetpointFloatCmd()
		_ = sp
		return pack.SendReplyMirror(c, asdu.ActivationCon)
	}
	return nil
}

func (h) CounterInterrogationHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierCountCall) error  { return nil }
func (h) ReadHandler(asdu.Connect, *asdu.ASDU, asdu.InfoObjAddr) error                        { return nil }
func (h) ClockSyncHandler(asdu.Connect, *asdu.ASDU, time.Time) error                           { return nil }
func (h) ResetProcessHandler(asdu.Connect, *asdu.ASDU, asdu.QualifierOfResetProcessCmd) error  { return nil }
func (h) DelayAcquisitionHandler(asdu.Connect, *asdu.ASDU, uint16) error                       { return nil }
func (h) ASDUHandlerAll(asdu.Connect, *asdu.ASDU, int) error                                   { return nil }

func main() {
	srv := cs104.NewServer(h{})
	srv.LogMode(true)

	go func() { // spontaneous event push: srv.Send broadcasts to all masters
		for range time.Tick(10 * time.Second) {
			_ = asdu.Single(srv, false,
				asdu.CauseOfTransmission{Cause: asdu.Spontaneous}, 1,
				asdu.SinglePointInfo{Ioa: 100, Value: true, Time: time.Now()})
		}
	}()

	if err := srv.ListenAndServer(":2404"); err != nil { // blocks
		log.Fatal(err)
	}
}
```

## Recipe: IEC 104 master (client)

```go
package main

import (
	"log"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/cs104"
)

type h struct{}

// Process data lands here (interrogation responses AND spontaneous data).
func (h) ASDUHandler(c asdu.Connect, pack *asdu.ASDU, _ *cs104.Server, _ int) error {
	switch pack.Type {
	case asdu.M_SP_NA_1, asdu.M_SP_TA_1, asdu.M_SP_TB_1:
		for _, p := range pack.GetSinglePoint() {
			log.Printf("SP ioa=%d v=%v q=%v t=%v", p.Ioa, p.Value, p.Qds, p.Time)
		}
	case asdu.M_ME_NC_1, asdu.M_ME_TC_1, asdu.M_ME_TF_1:
		for _, m := range pack.GetMeasuredValueFloat() {
			log.Printf("ME ioa=%d v=%g q=%v", m.Ioa, m.Value, m.Qds)
		}
	}
	return nil
}

// These receive the mirrored command confirmations (ActCon/ActTerm), not data.
func (h) InterrogationHandler(_ asdu.Connect, pack *asdu.ASDU) error {
	log.Printf("interrogation %s", pack.Coa)
	return nil
}
func (h) CounterInterrogationHandler(asdu.Connect, *asdu.ASDU) error       { return nil }
func (h) ReadHandler(asdu.Connect, *asdu.ASDU) error                       { return nil }
func (h) TestCommandHandler(asdu.Connect, *asdu.ASDU) error                { return nil }
func (h) ClockSyncHandler(asdu.Connect, *asdu.ASDU) error                  { return nil }
func (h) ResetProcessHandler(asdu.Connect, *asdu.ASDU) error               { return nil }
func (h) DelayAcquisitionHandler(asdu.Connect, *asdu.ASDU) error           { return nil }
func (h) ASDUHandlerAll(asdu.Connect, *asdu.ASDU, *cs104.Server, int) error { return nil }

func main() {
	opt := cs104.NewOption()
	if err := opt.AddRemoteServer("127.0.0.1:2404"); err != nil {
		log.Fatal(err)
	}

	cli := cs104.NewClient(h{}, opt)
	cli.LogMode(true)
	cli.SetOnConnectHandler(func(c *cs104.Client) { c.SendStartDt() }) // REQUIRED
	cli.SetOnActivatedHandler(func(c *cs104.Client) { // StartDT confirmed → interrogate
		_ = c.InterrogationCmd(asdu.CauseOfTransmission{Cause: asdu.Activation}, 1, asdu.QOIStation)
	})
	if err := cli.Start(); err != nil {
		log.Fatal(err)
	}

	// send a control command later (client must be active):
	time.Sleep(3 * time.Second)
	_ = asdu.SingleCmd(cli, asdu.C_SC_NA_1,
		asdu.CauseOfTransmission{Cause: asdu.Activation}, 1,
		asdu.SingleCommandInfo{Ioa: 6000, Value: true})

	select {}
}
```

## Recipe: IEC 101 (serial)

Master and outstation mirror the 104 recipes with these differences:

```go
// shared serial + link config (both ends must match LinkAddrSize/Mode/params)
cfg := cs101.DefaultConfig()
cfg.Serial = cs101.SerialConfig{Address: "COM3", BaudRate: 9600, DataBits: 8,
	StopBits: serial.OneStopBit, Parity: serial.EvenParity} // 8E1 standard
cfg.LinkAddress = 1

// master
opt := cs101.NewOption()
_ = opt.SetConfig(cfg)
// multi-drop: opt.AddSecondaryAddress(1); opt.AddSecondaryAddress(2); ...
cli := cs101.NewClient(handler, opt) // returns nil if serial config missing!
_ = cli.Start()                      // link init + class polling is automatic

// outstation
srv := cs101.NewServer(handler)
srv.SetConfig(cfg)
_ = srv.Start()
```

- cs101 handler interfaces have **different signatures** than cs104
  (no `asdu.Connect` parameter — capture the client/server in your handler
  struct to reply). See `docs/cs101.md` for the exact interfaces.
- cs101 client routes by COT: interrogation-caused data →
  `InterrogationHandler`; everything else → `ASDUHandler(pack, int)`.
- cs101 server handlers receive the full ASDU plus the decoded
  qualifier/time as dedicated arguments. Reply via the captured
  `*cs101.Server` (e.g. `pack.SendReplyMirror(srv, asdu.ActivationCon)`).
- On the outstation, `Send` buffers into class 1/2 queues; a standard master
  collects them by polling (class 2 = `Periodic`/`Background` causes,
  class 1 = everything else, announced via the ACD bit). No unsolicited
  transmission in unbalanced mode.
- Balanced point-to-point: `cfg.Mode = cs101.ModeBalanced` on both ends,
  same `LinkAddress`; then both sides transmit spontaneously.
- Multi-drop targeting: `cli.SendTo(pack, linkAddr)`; `cli.Send` targets the
  first configured secondary.
- TCP encapsulation (terminal server): `cfg.Transport =
  cs101.TransportTCPClient` (dial) or `TransportTCPServer` (listen, one
  connection at a time) with `cfg.TCP = cs101.TCPConfig{Address:
  "host:2400"}`; `cfg.Serial` is then unused. Same fields exist on
  `cs103.Config`. Optional `TCPConfig.TLSConfig`. It is still 101/103
  framing inside TCP — not IEC 104.

## Recipe: IEC 103 relay master

103 is a different application layer (own package, no `asdu.Params`): FUN/INF
addressing instead of IOAs, 13-bit measurands, CP32 time tags. The client
automates the whole procedure — link init, identification collection, time
sync + general interrogation (`AutoInit`, default on), class 2 polling with
class 1 event fetch on ACD.

```go
opt := cs103.NewOption()
cfg := cs103.DefaultConfig()
cfg.Serial = cs103.SerialConfig{Address: "COM4", BaudRate: 9600, DataBits: 8,
	StopBits: serial.OneStopBit, Parity: serial.EvenParity}
cfg.LinkAddress = 3 // relay address (multi-drop: opt.AddSecondaryAddress(...))
_ = opt.SetConfig(cfg)

cli := cs103.NewClient(handler, opt) // cs103.ClientHandlerInterface; nil if serial unset
_ = cli.Start()

// commands / requests (queued):
_ = cli.GeneralCommand(3, cs103.FunOvercurrentProtection,
	cs103.InfAutoRecloserActive, cs103.DCOOn, 42 /* RII */)
_ = cli.GeneralInterrogation(3, 1)
_ = cli.TimeSync(3)
```

Handler dispatch: ASDU 1/2 → `TimeTaggedHandler` (check `a.Coa`:
`CauseSpontaneous` = event, `CauseGI` = interrogation reply,
`CauseCommandAckPos/Neg` = command result with the RII in `info.Sin`);
ASDU 3/9 → `MeasurandsHandler` (`m.Values[i].Float64()` = fraction of full
scale); ASDU 5 → `IdentificationHandler`; ASDU 8 → `GITerminationHandler`;
rest → `ASDUHandler`. The device is identified by `a.CommonAddr`.
Disturbance recordings (ASDU 23–31): `cs103.NewDisturbanceReader(cli, 3)`,
delegate `ASDUHandler` to its `Handle`, then `List(ctx)` and
`Fetch(ctx, faultNumber, save, nil)`; a device uses `NewDisturbanceRecorder`.
Not implemented: generic services codecs.

## Recipe: IEC 103 device (relay simulator)

```go
cfg := cs103.DefaultServerConfig()
cfg.Serial = cs103.SerialConfig{Address: "COM5", BaudRate: 9600, DataBits: 8,
	StopBits: serial.OneStopBit, Parity: serial.EvenParity}
cfg.LinkAddress = 3 // also the common address of its ASDUs
cfg.Identification = cs103.IdentificationInfo{
	Fun: cs103.FunOvercurrentProtection, ASCII: "MYRELAY"} // up to 8 characters
srv, err := cs103.NewServer(handler, cfg) // cs103.ServerHandlerInterface
_ = srv.Start()

_ = srv.SendEvent(cs103.CauseSpontaneous, cs103.TimeTaggedInfo{...})
_ = srv.SendMeasurands(cs103.TypMeasurandsII, cs103.MeasurandsInfo{...})
```

The server answers resets, interrogations, time synchronization and commands
by itself; handlers only supply the state (`InterrogationHandler`) or accept
and refuse (`CommandHandler`: nil = positive, error = negative
acknowledgement). Data waits until the master polls, and the master's initial
reset discards it. After a command, report the new state with `SendEvent` and
`CauseRemoteOperation`.

## Recipe: file transfer (fetching disturbance records)

File transfer ASDUs arrive at the generic `ASDUHandler`. Delegate them to a
`filetransfer.Master` or `Outstation`, one per connection. The procedure —
select, sectioning, segmentation, checksums, retry — runs itself.

```go
// master
files := filetransfer.NewMaster()

func (h *myHandler) ASDUHandler(c asdu.Connect, a *asdu.ASDU, _ *cs104.Server, _ int) error {
	if handled, _ := files.Handle(c, a); handled {
		return nil
	}
	... // your own types
	return nil
}

// blocking calls: never from the ASDU handler
dir, err := files.Directory(ctx, client, 1)
data, err := files.Fetch(ctx, client, 1, 100, asdu.FileDisturbanceData, save, nil)
err = files.Send(ctx, client, 1, 200, asdu.FileTransparent, data, nil)
err = files.Delete(ctx, client, 1, 100, asdu.FileDisturbanceData)
// when the connection is lost: files.Abort()

// outstation
store := filetransfer.NewMemStore()
_ = store.Write(100, asdu.FileDisturbanceData, record)
files := filetransfer.NewOutstation(store) // delegate the same way in ASDUHandler
files.SetAllowUpload(true).SetAllowDelete(true) // both off by default
_ = files.Sender().Offer(conn, 1, 100, asdu.FileDisturbanceData) // optional announcement
```

Store a fetched file in `save` (`func([]byte) error`): it runs before the final
acknowledgement, after which stations may discard the file. For event-driven use
there are `filetransfer.Receiver` and `Sender`.

Files are addressed by (IOA, name of file); `asdu.FileDisturbanceData` and
friends are the predefined names. Implement `filetransfer.Store` to back
transfers with disk or a database. Transfers are round-trip heavy — see the
throughput note in `docs/cs104.md`.

## Recipe: security events

```go
srv.SetCyberEventSink(secevent.JSONLinesSink(os.Stdout)) // cs104/cs101 server, client, cs103 client
p := secevent.DefaultPolicy()                           // report-only until you opt in
p.AllowedPeers = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}
srv.SetSecurityPolicy(p)
```

From a handler use `secevent.Report(conn, event)`; `session.PeerInfo()` gives the
peer address and MAC (same-link peers only). Details: `docs/security.md`.

## Cause-of-transmission cheat sheet

| Situation | COT to use |
|---|---|
| Master sends any command | `asdu.Activation` |
| Outstation confirms a command | `SendReplyMirror(c, asdu.ActivationCon)` |
| Outstation finishes a command/interrogation | `SendReplyMirror(c, asdu.ActivationTerm)` |
| Outstation rejects | set `pack.Coa.IsNegative = true` then mirror `ActivationCon` |
| Interrogation response data | `asdu.InterrogatedByStation` (or `InterrogatedByGroupN`) |
| Event/change data | `asdu.Spontaneous` |
| Cyclic measurements | `asdu.Periodic` (untagged types only) |
| Counter responses | `asdu.RequestByGeneralCounter` … `RequestByGroup4Counter` |
| Protocol errors | mirror `asdu.UnknownTypeID` / `UnknownCOT` / `UnknownCA` / `UnknownIOA` |

## Choosing a type ID

- Boolean status → `M_SP_*`; three-state switchgear → `M_DP_*`.
- Analog: float `M_ME_NC_1` (easiest), scaled int16 `M_ME_NB_1`,
  normalized −1..1 `M_ME_NA_1` (`asdu.Normalize`, `Float64()` to convert).
- Counters → `M_IT_*`. 32 status bits → `M_BO_*`.
- Suffix picks the time tag: `_NA`=none, `_TA/_TB`(1–16)=CP24,
  `_TB/_TD/_TE/_TF`(30+)=CP56. Prefer CP56 (`...CP56Time2a` helpers) for
  events; untagged for interrogation/cyclic data.
- Commands: `C_SC`(bool), `C_DC`(double: `DCOOn`/`DCOOff`),
  `C_RC`(step up/down), `C_SE_NA/NB/NC`(setpoints), `C_BO`(bitstring).

## Pitfalls (read before debugging)

1. **cs104 client: call `SendStartDt()`** in `SetOnConnectHandler`, or the
   link stays in STOPDT and nothing flows; `Send` returns `ErrNotActive`.
2. The `Get*` getters, `String()` and `json.Marshal` are non-destructive and
   can be called in any order; only the low-level `Decode*` methods consume
   the ASDU buffer — avoid them unless you are hand-parsing.
3. **`asdu.Params` mismatch** = garbage decoding (wrong types/COTs). Both
   ends identical. 104 ⇒ `ParamsWide`. 101 ⇒ `ParamsStandard101` unless the
   device profile differs.
4. `asdu.ErrCmdCause` means your COT is not allowed for that type — see the
   cheat sheet.
5. On the cs104 **client**, interrogation *data* arrives in `ASDUHandler`,
   not `InterrogationHandler` (which gets the C_IC confirmations).
6. Broadcast: use `asdu.GlobalCommonAddr` (65535) — never 255, even with
   1-byte CA. Legal only for C_IC/C_CI/C_CS/C_RP.
7. IOA 0 is "irrelevant" and reserved for system commands; real points start
   at 1. Max IOA depends on `InfoObjAddrSize`.
8. Max ~249 bytes per ASDU (`ErrLengthOutOfRange`): batch large point sets
   into several helper calls, or use `isSequence=true` for contiguous IOAs.
9. `cs101.NewClient` returns **nil** when `Serial.Address` is empty — check.
10. Handlers run on the connection goroutine: don't block; hand work to your
    own goroutines and use the endpoint's `Send` later (it is thread-safe).
11. Select-before-execute is application-level: check
    `cmd.Qoc.InSelect` / `Qos.InSelect` and confirm without operating when
    it's a select.
12. `F_SC_NB_1` <127> and the IEC 62351-5 (S_*) types are not implemented.
    Many stations accept files only in the monitor direction (outstation →
    master).
13. **cs104 outstation STOPDT con waits for acks** (IEC 104 §5.3): new
    I-frames stop at once, but STOPDT con is sent only after every sent
    I-frame is acknowledged. A master that stops acking after STOPDT act
    gets no con and the link closes at t1. The cs104 client acks on its own.

## Verification without hardware

- Loop a cs104 client against a cs104 server on `127.0.0.1:2404`.
- For cs101 logic, see `cs101/link_test.go` — it wires client and server
  through an in-memory pipe (`io.Pipe`) and is the reference for driving the
  stack in tests.
- Third-party interop: `lib60870` (C), OpenMUC j60870, QTester104, mosaik,
  or any IEC 104 test set with defaults k=12, w=8, t1=15s, t2=10s, t3=20s.
  Config rules: t2 < t1 is enforced (an invalid `Server.SetConfig` silently
  falls back to defaults — enable logging; `ClientOption.SetConfig` returns
  the error). w ≤ ⅔·k (peer's k) is only warned about.


## Sending in bulk: the one mistake that loses data

`Send` does not block. When a session's send buffer (`k << 4`, 192 by
default) is full it returns `cs104.ErrBufferFulled` and **queues nothing**.

```go
// WRONG — works on a small database, silently loses ASDUs on a large one.
_ = asdu.MeasuredValueFloat(c, false, cause, ca, values...)
```

An interrogation reply over a few thousand information objects fills that
buffer long before the master can acknowledge it, so the outstation believes
it answered in full while the master has holes it cannot detect.

```go
// RIGHT — the reply waits for buffer room instead of dropping.
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()
w := cs104.Waiting(ctx, c)

for _, batch := range database {
	if err := asdu.MeasuredValueFloat(w, false, cause, ca, batch...); err != nil {
		return err // a real failure, not a full buffer
	}
}
```

Rules:

- Never write `_ =` in front of an `asdu.*` send. Check it or route it
  through `cs104.Waiting`.
- Always give `Waiting` a context deadline: a master that stopped
  acknowledging must not block a handler for ever.
- To broadcast to every master with data transfer started (a standby that has
  not sent STARTDT is skipped) use `srv.SendWait(ctx, a)`, not a
  retry loop around `srv.Send` — a retry would duplicate to the sessions that
  already accepted it.
- On the receive side the library blocks rather than drops, so back-pressure
  reaches TCP and nothing is lost. A handler that does slow per-ASDU work
  throttles the peer; accumulate arrivals and process them in batches
  instead.
