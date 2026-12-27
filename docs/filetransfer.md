# `filetransfer` — IEC 60870-5-101/104 file transfer

The `filetransfer` package implements the file transfer procedures of
IEC 60870-5-101 subclause 7.4.11 (used unchanged by IEC 60870-5-104). Files
travel in the **monitor direction**, from the controlled station (outstation)
to the controlling station (master), for example to fetch disturbance records,
and optionally in the **control direction**.

All components act on an `asdu.Connect` and consume the ASDUs handed to them by
your ASDU handler, so they work with cs104 and cs101:

| Type | Role | Station |
|------|------|---------|
| `Master` | lists, fetches, sends and deletes files with calls that block until the result is known | controlling (master) |
| `Outstation` | serves a `Store`; takes and deletes files if allowed | controlled (outstation) |
| `Sender` | event-driven part: offers files, answers directory calls, serves sections/segments | either |
| `Receiver` | event-driven part: calls the directory, requests files, verifies and assembles them | either |

Most programs need only `Master` or `Outstation`. They are made of the other two.

## Master

```go
files := filetransfer.NewMaster() // one per connection

func (h *myHandler) ASDUHandler(c asdu.Connect, a *asdu.ASDU, _ *cs104.Server, _ int) error {
	if handled, _ := files.Handle(c, a); handled {
		return nil
	}
	// ... your data handling
	return nil
}

// in any goroutine but the ASDU handler's
dir, err := files.Directory(ctx, client, 1)
data, err := files.Fetch(ctx, client, 1, 100, asdu.FileDisturbanceData, save, progress)
err = files.Send(ctx, client, 1, 200, asdu.FileTransparent, data, progress)
err = files.Delete(ctx, client, 1, 100, asdu.FileDisturbanceData)
```

- One operation runs at a time; others wait for it.
- `save`, a `func([]byte) error` that may be nil, runs **before** the station gets
  the final acknowledgement. Stations may discard a file that was acknowledged
  (lib60870 does), so store the file there. If it fails, the file is refused.
- An operation fails with `ErrNoAnswer` when nothing arrives for `SetTimeout`
  (default 30 s). A section must fit in that time. When it fails or its context
  ends, the station is told to stop.
- Call `Abort` when the connection is lost. The operation ends with `ErrAborted`.
- `SetMaxFileSize` limits the size, `SetAnnounceHandler` reports files a station
  announces. They are not fetched on their own.
- A station without files may stay silent, which gives `ErrNoAnswer`. An
  `Outstation` answers, and the list is empty.
- The standard does not say how a deletion is confirmed. When the station does
  not answer, `Delete` looks the file up in the directory.

## Outstation

```go
files := filetransfer.NewOutstation(store) // one per connection, any may share the store
files.SetAllowUpload(true)                 // off by default
files.SetAllowDelete(true)                 // off by default
files.Receiver().SetMaxFileSize(1 << 20)
files.Receiver().SetAcceptHandler(func(ca asdu.CommonAddr, e filetransfer.Entry) error {
	return nil // an error refuses the file
})

func (h *myHandler) ASDUHandler(c asdu.Connect, a *asdu.ASDU) error {
	if handled, _ := files.Handle(c, a); handled {
		return nil // never return its error: cs104 would refuse the ASDU again
	}
	// ... your own types
	return nil
}
```

`files.Sender().Offer` announces a file. `SetDoneHandler` on the sender tells
when the master has acknowledged one. A received file is written to the store
before it is acknowledged.

A deletion and an empty directory have no standard answer. The outstation
confirms a deletion with a positive file acknowledgement, and answers the call of
an empty directory with a negative one carrying "unexpected name of file".

## The event-driven parts

The ASDU codecs themselves live in the `asdu` package
(`asdu.FileReady`, `asdu.FileSegment`, `asdu.GetFileDirectory`, …) and can
be used directly if you want to drive the procedure yourself.

## Wiring it into cs104

File transfer ASDUs are not special-cased by the cs104 dispatcher, so they
arrive at the generic `ASDUHandler`. Delegate them:

```go
sender := filetransfer.NewSender(store) // outstation side

func (h *myHandler) ASDUHandler(c asdu.Connect, a *asdu.ASDU) error {
	if handled, err := sender.Handle(c, a); handled {
		return nil // consumed by the transfer service
		_ = err   // inspect/log if you want to see protocol faults
	}
	switch a.Type { // your own types
	// ...
	}
	return nil
}
```

`Handle` returns `handled == false` for every ASDU that is not part of the
file transfer set, so your own dispatch continues untouched.

On the master side the client handler takes the extra `*cs104.Server, int`
parameters but is otherwise identical:

```go
receiver := filetransfer.NewReceiver(store)

func (h *myHandler) ASDUHandler(c asdu.Connect, a *asdu.ASDU, _ *cs104.Server, _ int) error {
	if handled, _ := receiver.Handle(c, a); handled {
		return nil
	}
	// ... your data handling
	return nil
}
```

## Fetching a file (master)

```go
receiver := filetransfer.NewReceiver(store)
receiver.SetFileHandler(func(e filetransfer.Entry, data []byte) {
	log.Printf("file %d/%d complete: %d octets", e.Ioa, e.Nof, len(data))
})
receiver.SetDirectoryHandler(func(ca asdu.CommonAddr, d []asdu.DirectoryInfo) {
	for _, f := range d {
		log.Printf("station %d has file ioa=%d nof=%d size=%d", ca, f.Ioa, f.Nof, f.LengthOfFile)
	}
})

_ = receiver.RequestDirectory(client, 1)                              // list files
_ = receiver.RequestFile(client, 1, 100, asdu.FileDisturbanceData)    // fetch one
```

After `RequestFile` the transfer runs on its own: the receiver requests each
section, accumulates its segments, verifies the section checksum,
acknowledges it, and finally acknowledges the file and delivers it to the
file handler (and to the `Store`, when one was given).

If the outstation refuses the request, `Handle` returns `ErrFileNotFound` or
`ErrRefused` and the receiver is ready for the next one. `SetErrorHandler`
receives every failure that ends a transfer, `SetProgressHandler` each completed
section. The receiver has no timeout: call `Cancel` when a station stops
answering. A requested
directory is delivered to the handler once, complete, when the entry flagged
as the last one arrives.

When the outstation announces a file on its own (`Sender.Offer` →
`F_FR_NA_1`), the receiver selects it automatically. Turn that off with
`SetAutoAccept(false)` to decide per file.

## Serving files (outstation)

```go
store := filetransfer.NewMemStore()
_ = store.Write(100, asdu.FileDisturbanceData, record) // whatever you captured

sender := filetransfer.NewSender(store).SetSectionSize(4096)

// optionally tell the master a new record is waiting:
_ = sender.Offer(conn, 1, 100, asdu.FileDisturbanceData)
```

The sender answers directory calls from the store's `List`, splits a
selected file into sections of at most `SetSectionSize` octets (default
`DefaultSectionSize` = 4096), and each section into segments that fit one
ASDU (`asdu.Params.MaxSegmentSize()`, 236 octets with the 104 standard
parameters). A section rejected by the master — a checksum mismatch — is
served again, up to five times. A file that would need more than 255 sections, the most the
protocol can number, gets larger sections than configured; a file over
16 MiB − 1 cannot be described at all and is refused with `ErrFileTooLarge`.
A directory too long for one ASDU is sent as several.

**Deleting is off by default.** A delete request is answered with a negative
acknowledge (`ErrDeleteDisabled`) unless you call `SetAllowDelete(true)`.

## The Store

```go
type Store interface {
	List() ([]Entry, error)
	Read(ioa asdu.InfoObjAddr, nof asdu.NameOfFile) ([]byte, error)
	Write(ioa asdu.InfoObjAddr, nof asdu.NameOfFile, data []byte) error
	Delete(ioa asdu.InfoObjAddr, nof asdu.NameOfFile) error
}
```

Files are addressed by the pair (information object address, name of file).
`NewMemStore()` is an in-memory implementation; implement the interface
yourself to back transfers with disk, a database, or a live record
generator. Implementations must be safe for concurrent use.
`Read` returns `ErrFileNotFound` for an unknown file, which the sender turns
into a negative acknowledge carrying `asdu.FileErrUnexpectedNameOfFile`.

A `Receiver` may be constructed with a `nil` store when the completion
callback is all you need.

## The procedure on the wire

```
outstation                              master
     |  F_FR_NA_1  file ready  ------------>|   (optional, Sender.Offer)
     |<---------- F_SC_NA_1  select file    |   SCQ = 1
     |  F_SR_NA_1  section ready ---------->|
     |<---------- F_SC_NA_1  request section|   SCQ = 6
     |  F_SG_NA_1  segment ...  ----------->|   (repeated)
     |  F_LS_NA_1  last segment + CHS ----->|   LSQ = 3
     |<---------- F_AF_NA_1  ack section    |   AFQ = 3 (or 4 on checksum failure)
     |            ... next section ...      |
     |  F_LS_NA_1  last section ----------->|   LSQ = 1
     |<---------- F_AF_NA_1  ack file       |   AFQ = 1
```

The directory call is a single exchange: `F_SC_NA_1` with SCQ = 0 answered
by `F_DR_TA_1`.

In the control direction the same exchange runs the other way round. The
outstation answers the file ready by requesting the file (SCQ = 2), and refuses
it by sending the file ready back with a negative "unknown information object
address". All transfer ASDUs use cause of transmission 13
(`asdu.FileTransfer`); the directory uses 5 (`Request`) or 3 (`Spontaneous`).

Each section carries a checksum (`CHS`, the arithmetic sum of its segment
octets modulo 256) which the receiver verifies before acknowledging. One octet
does not catch every error, so the receiver also compares the length of each
section and of the file with the announced one, unless that is zero. A checksum
of the whole file of zero counts as not given.

Either station can give up: the receiver deactivates the file (SCQ = 3, or a
negative file acknowledgement in the control direction), the sender sends a last
section with LSQ = 2.

## Throughput

A transfer is round-trip heavy: roughly four master↔outstation turnarounds
per section, plus the segments themselves, so large files are latency bound
on a slow link. Larger sections mean fewer turnarounds, at the cost of
retransmitting more data when a checksum fails.

A section may hold more segments than the connection's send buffer. The
sender then waits for room, giving up after 30 s without any.

## Limits and non-goals

- **One transfer at a time** per `Sender`/`Receiver`, which is what the
  standard's procedure provides for. `RequestFile` returns `ErrBusy` while
  another transfer is running.
- `F_SC_NB_1` <127> (QueryLog / request archive file, an edition 2
  extension) is **not** implemented.
- The IEC 60870-5-103 disturbance data transfer (ASDU 23–31) is a different
  service, see [the cs103 guide](cs103.md#disturbance-data).

## Verification status

The transfer is covered by an in-process loopback (every ASDU round-tripped
through the wire codecs, including multi-section files, empty files, a
corrupted segment forcing a section retry, and directory calls) and by
transfers in both directions over real TCP connections, with cs104 and with cs101
in balanced and unbalanced mode. The ASDU layouts are pinned by byte-level tests
in the `asdu` package.

It was checked by hand against the current lib60870-C (server) and lib60870.NET
(server and client) over 104: directory (.NET only, C does not implement it),
fetching, sending, and refusals. These two do not implement deletion. A
lib60870.NET client does not understand the refusal of an unknown file and runs
into its timeout.

It has **not** been verified against a real device. Test against your
counterpart equipment before relying on it in the field.

## Working examples

- [`_examples/cs104_server_general`](../_examples/cs104_server_general) — an
  outstation that seeds two sample files, serves them, and announces the
  disturbance record shortly after a master connects.
- [`_examples/cs104_explorer`](../_examples/cs104_explorer) — the terminal
  master: its **Files** tab calls the directory (`d`), fetches the selected
  file (`enter`), auto-accepts announced files, and writes completed
  transfers to `./iec104-files/`.

Run them against each other: `go run .` in the server directory, then
`go run . 127.0.0.1:2404` in the explorer directory.
