# File transfer interoperability with OT Fabric

go-iecp5 file transfer against [OT Fabric](https://github.com/otfabric)'s
implementation of IEC 60870-5: the command line tools of
[iec60870ctl](https://github.com/otfabric/iec60870ctl) and the library
[go-iec60870-5](https://github.com/otfabric/go-iec60870-5), at the versions
pinned in `go.mod`.

## Running

No hardware: the tools are built from the Go module cache and everything runs
on loopback. Only the Open103 test needs Docker (Linux, for host networking);
it is skipped elsewhere, and pulls its image when missing. It is a module of its own, so the peers are not
dependencies of go-iecp5 and `go test ./...` at the root does not run it.

```sh
cd interop/otfabric
go test -v ./...
```

It needs Go 1.26 or newer.

## What is tested

| Standard | Test | go-iecp5 is | Peer | Operations |
|----------|------|-------------|------|------------|
| 101 | `TestIEC101Master` | controlling station | go-iec60870-5 `iec101/server` | directory, fetch, send |
| 101 | `TestIEC101Outstation` | controlled station | go-iec60870-5 `iec101/client` | directory, fetch, send |
| 103 | `TestIEC103DisturbanceReader` | controlling system | `iec103ctl server start` | list, transfer, refusal to store, unknown fault |
| 103 | `TestIEC103DisturbanceRecorder` | protection equipment | `iec103ctl client disturbance` | list, transfer, record forgotten afterwards |
| 103 | `TestIEC103DisturbanceRecorderOpen103` | protection equipment | [Open103](https://github.com/XVincentX/Open103), image of iec60870-5-interop | transfer, record forgotten afterwards |
| 104 | `TestIEC104Master` | controlling station | `iec104ctl server start` | directory, fetch, unknown file, send |
| 104 | `TestIEC104Outstation` | controlled station | `iec104ctl client file` | directory, fetch, unknown file, send refused and accepted |

IEC 101 runs in unbalanced and balanced transmission. 101 and 103 carry their
FT 1.2 frames over TCP, as through a terminal server.

## What this does not show

- **IEC 101**: neither `iec101ctl` nor go-iec60870-5 has a file service, so the
  file procedure of the peer is written in `iec101_test.go`. OT Fabric
  contributes the link layer and the ASDU coding only; the order of the
  procedure is checked against our own reading of IEC 60870-5-101 7.4.11.
- **Open103** is a controlling system only, and its transfer is tested with 25
  values per channel, one ASDU 30. It reads the number of the first value one
  octet late (its `ASDU30` struct is not packed), so it loses the later ASDUs
  of a longer recording. It also cannot request the list of disturbances: the
  test adds the recording during its general interrogation, which sends the
  list. A go-iecp5 `DisturbanceRecorder` does not send it on an interrogation
  by itself.
- **IEC 102** has no file transfer, and go-iecp5 does not implement 102.
- **IEC 103** defines no upload: disturbance data travels from the equipment
  only.
- Deleting files is not tested: the tools have no delete command.
- Nothing here runs on a real serial line.
