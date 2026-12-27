// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package filetransfer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// DefaultTimeout is how long a Master waits for the next ASDU of an operation.
const DefaultTimeout = 30 * time.Second

// Outstation is the file service of a controlled station: a Sender for the
// files the master fetches, and an upload Receiver for those it sends.
//
// Uploads and deletion are off until allowed. Use one Outstation per
// connection; several may share a Store.
type Outstation struct {
	sender   *Sender
	receiver *Receiver

	mu     sync.Mutex
	upload bool
}

// NewOutstation returns the file service for the files of store.
func NewOutstation(store Store) *Outstation {
	return &Outstation{sender: NewSender(store), receiver: NewUploadReceiver(store)}
}

// SetAllowUpload lets the master send files, which are written to the store.
// While it is off, an announced file is refused.
func (sf *Outstation) SetAllowUpload(allow bool) *Outstation {
	sf.mu.Lock()
	sf.upload = allow
	sf.mu.Unlock()
	return sf
}

// SetAllowDelete lets the master delete files from the store.
func (sf *Outstation) SetAllowDelete(allow bool) *Outstation {
	sf.sender.SetAllowDelete(allow)
	return sf
}

// Sender returns the part that serves files, to configure it or to announce a
// file with Offer.
func (sf *Outstation) Sender() *Sender { return sf.sender }

// Receiver returns the part that takes files sent by the master, to configure
// it: size limit, accept handler and result handlers.
func (sf *Outstation) Receiver() *Receiver { return sf.receiver }

// Handle processes one received ASDU, like Sender.Handle. The peer has already
// been answered when it returns an error: do not return that error from a
// cs104 server handler, which would refuse the ASDU a second time.
func (sf *Outstation) Handle(c asdu.Connect, a *asdu.ASDU) (bool, error) {
	sf.mu.Lock()
	upload := sf.upload
	sf.mu.Unlock()
	switch a.Type {
	case asdu.F_FR_NA_1, asdu.F_SR_NA_1, asdu.F_LS_NA_1, asdu.F_SG_NA_1:
		if isMirrored(a) { // one of ours, which the master does not know
			return true, ErrUnsupported
		}
		if upload {
			return sf.receiver.Handle(c, a)
		}
		var err error
		if a.Type == asdu.F_FR_NA_1 {
			err = a.SendReplyMirror(patientConn{c}, asdu.UnknownIOA)
		}
		if err == nil {
			err = ErrUnsupported
		}
		report(c, a, err)
		return true, err
	case asdu.F_SC_NA_1, asdu.F_AF_NA_1:
		if isMirrored(a) {
			return sf.receiver.Handle(c, a)
		}
	}
	return sf.sender.Handle(c, a)
}

// Abort forgets the transfers in progress. Call it when the connection is lost.
func (sf *Outstation) Abort() {
	sf.sender.Abort()
	sf.receiver.Abort()
}

// Master is the file service of a controlling station. Its operations block
// until the result is known, and run one at a time: a second one waits.
//
// The ASDUs of the connection must be passed to Handle. Do not call an
// operation from the ASDU handler itself, which has to stay free to receive
// the answer.
type Master struct {
	receiver *Receiver
	sender   *Sender
	busy     chan struct{}

	mu      sync.Mutex
	timeout time.Duration
	op      *operation
}

// operation is one blocking call in progress.
type operation struct {
	ioa      asdu.InfoObjAddr
	nof      asdu.NameOfFile
	progress func(done, total int)
	commit   func([]byte) error

	done     chan error
	activity chan struct{}

	mu     sync.Mutex // held while commit runs
	closed bool
	stored bool
	data   []byte
	dir    []asdu.DirectoryInfo
}

func (op *operation) finish(err error) {
	select {
	case op.done <- err:
	default:
	}
}

// NewMaster returns the file service of a controlling station.
func NewMaster() *Master {
	m := &Master{busy: make(chan struct{}, 1), timeout: DefaultTimeout}
	m.receiver = NewReceiver(masterStore{m: m}).SetAutoAccept(false)
	m.sender = NewSender(nil)
	forFile := func(e Entry) *operation {
		if op := m.current(); op != nil && op.ioa == e.Ioa && op.nof == e.Nof {
			return op
		}
		return nil
	}
	finish := func(e Entry, err error) {
		if op := forFile(e); op != nil {
			op.finish(err)
		}
	}
	progress := func(e Entry, n int) {
		if op := forFile(e); op != nil && op.progress != nil {
			op.progress(n, int(e.Size))
		}
	}
	m.receiver.SetFileHandler(func(e Entry, _ []byte) { finish(e, nil) })
	m.receiver.SetDeleteHandler(func(e Entry) { finish(e, nil) })
	m.receiver.SetErrorHandler(finish).SetProgressHandler(progress)
	m.sender.SetDoneHandler(finish).SetProgressHandler(progress)
	m.receiver.onListing = func(dir []asdu.DirectoryInfo) {
		if op := m.current(); op != nil {
			op.dir = dir
			op.finish(nil)
		}
	}
	return m
}

// SetTimeout sets how long an operation waits for the next ASDU of the station
// before it fails with ErrNoAnswer (default DefaultTimeout). A section must fit
// in it, which matters on slow serial lines.
func (sf *Master) SetTimeout(d time.Duration) *Master {
	sf.mu.Lock()
	if d > 0 {
		sf.timeout = d
	}
	sf.mu.Unlock()
	return sf
}

// SetMaxFileSize limits the octets accepted per file, see
// Receiver.SetMaxFileSize.
func (sf *Master) SetMaxFileSize(n int) *Master { sf.receiver.SetMaxFileSize(n); return sf }

// SetSectionSize sets the section size of files sent, see
// Sender.SetSectionSize.
func (sf *Master) SetSectionSize(n int) *Master { sf.sender.SetSectionSize(n); return sf }

// SetAnnounceHandler sets the callback invoked when a station announces a
// file. It must not call an operation directly, but may start one in another
// goroutine.
func (sf *Master) SetAnnounceHandler(f func(asdu.CommonAddr, Entry)) *Master {
	sf.receiver.SetAnnounceHandler(f)
	return sf
}

// SetDirectoryHandler sets the callback invoked with a directory that a
// station sends unasked.
func (sf *Master) SetDirectoryHandler(f func(asdu.CommonAddr, []asdu.DirectoryInfo)) *Master {
	sf.receiver.SetDirectoryHandler(f)
	return sf
}

func (sf *Master) current() *operation {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.op
}

// Handle processes one received ASDU. It reports whether the ASDU belonged to
// the file transfer service.
func (sf *Master) Handle(c asdu.Connect, a *asdu.ASDU) (bool, error) {
	if !isFileASDU(a.Type) {
		return false, nil
	}
	if op := sf.current(); op != nil {
		select {
		case op.activity <- struct{}{}:
		default:
		}
	}
	var toSender bool
	switch a.Type {
	case asdu.F_FR_NA_1, asdu.F_SR_NA_1, asdu.F_LS_NA_1, asdu.F_SG_NA_1:
		toSender = isMirrored(a)
	case asdu.F_SC_NA_1:
		toSender = !isMirrored(a)
	case asdu.F_AF_NA_1:
		toSender = !isMirrored(a) && sf.sender.InProgress()
	}
	if toSender {
		return sf.sender.Handle(c, a)
	}
	return sf.receiver.Handle(c, a)
}

// Abort ends the operation in progress with ErrAborted, without telling the
// station. Call it when the connection is lost.
func (sf *Master) Abort() {
	sf.receiver.Abort()
	sf.sender.Abort()
	if op := sf.current(); op != nil {
		op.finish(ErrAborted)
	}
}

// Directory lists the files of a station. The list is empty when the station
// says that it has none; one that stays silent in this case gives ErrNoAnswer.
func (sf *Master) Directory(ctx context.Context, c asdu.Connect, ca asdu.CommonAddr) ([]asdu.DirectoryInfo, error) {
	if err := sf.acquire(ctx); err != nil {
		return nil, err
	}
	defer sf.release()
	return sf.directory(ctx, c, ca)
}

func (sf *Master) directory(ctx context.Context, c asdu.Connect, ca asdu.CommonAddr) ([]asdu.DirectoryInfo, error) {
	op := &operation{}
	err := sf.run(ctx, c, op, func(c asdu.Connect) error { return sf.receiver.RequestDirectory(c, ca) })
	if err != nil {
		return nil, err
	}
	return op.dir, nil
}

// Fetch transfers a file from a station. When store is not nil it receives the
// content before the station gets the final acknowledgement: stations may
// discard a file that was acknowledged, so save it there. If store fails, the
// file is refused and Fetch returns that error. progress, which may be nil, is
// called after each section with the octets received and the announced length.
func (sf *Master) Fetch(ctx context.Context, c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile,
	store func(data []byte) error, progress func(done, total int)) ([]byte, error) {
	if err := sf.acquire(ctx); err != nil {
		return nil, err
	}
	defer sf.release()
	op := &operation{ioa: ioa, nof: nof, commit: store, progress: progress}
	err := sf.run(ctx, c, op, func(c asdu.Connect) error { return sf.receiver.RequestFile(c, ca, ioa, nof) })
	if err != nil {
		return nil, err
	}
	return op.data, nil
}

// Send transfers a file to a station (control direction). Many stations do not
// support it and refuse the file or do not answer. progress may be nil.
func (sf *Master) Send(ctx context.Context, c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile,
	data []byte, progress func(done, total int)) error {
	if err := sf.acquire(ctx); err != nil {
		return err
	}
	defer sf.release()
	op := &operation{ioa: ioa, nof: nof, progress: progress}
	return sf.run(ctx, c, op, func(c asdu.Connect) error { return sf.sender.SendFile(c, ca, ioa, nof, data) })
}

// Delete deletes a file of a station. When the station does not confirm it, the
// directory tells whether the file is gone.
func (sf *Master) Delete(ctx context.Context, c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) error {
	if err := sf.acquire(ctx); err != nil {
		return err
	}
	defer sf.release()
	op := &operation{ioa: ioa, nof: nof}
	err := sf.run(ctx, c, op, func(c asdu.Connect) error { return sf.receiver.RequestDelete(c, ca, ioa, nof) })
	if !errors.Is(err, ErrNoAnswer) {
		return err
	}
	dir, dirErr := sf.directory(ctx, c, ca)
	if dirErr != nil {
		return err
	}
	for _, e := range dir {
		if e.Ioa == ioa && e.Nof == nof {
			return ErrRefused
		}
	}
	return nil
}

func (sf *Master) acquire(ctx context.Context) error {
	select {
	case sf.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (sf *Master) release() { <-sf.busy }

// run starts an operation and waits for its result. The caller must have
// acquired the service.
func (sf *Master) run(ctx context.Context, c asdu.Connect, op *operation, start func(asdu.Connect) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	op.done, op.activity = make(chan error, 1), make(chan struct{}, 1)
	sf.receiver.Abort()
	sf.sender.Abort()
	sf.mu.Lock()
	sf.op = op
	timeout := sf.timeout
	sf.mu.Unlock()
	defer func() {
		sf.mu.Lock()
		sf.op = nil
		sf.mu.Unlock()
	}()

	c = patientConn{c}
	if err := start(c); err != nil {
		return err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var err error
	for {
		select {
		case err = <-op.done:
			return err
		case <-op.activity:
			timer.Reset(timeout)
			continue
		case <-timer.C:
			err = ErrNoAnswer
		case <-ctx.Done():
			err = ctx.Err()
		}
		break
	}
	// Given up, unless the file is being stored at this moment: once stored it
	// is acknowledged, and the station may have discarded it.
	op.mu.Lock()
	op.closed = true
	stored := op.stored
	op.mu.Unlock()
	if stored {
		return nil
	}
	_ = sf.receiver.Cancel(c)
	_ = sf.sender.Cancel(c)
	return err
}

// masterStore hands a completed file to the operation waiting for it.
type masterStore struct {
	Store // only Write is used by a Receiver
	m     *Master
}

func (sf masterStore) Write(ioa asdu.InfoObjAddr, nof asdu.NameOfFile, data []byte) error {
	op := sf.m.current()
	if op == nil || op.ioa != ioa || op.nof != nof {
		return ErrNoTransfer
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.closed {
		return ErrAborted
	}
	if op.commit != nil {
		if err := op.commit(data); err != nil {
			return err
		}
	}
	op.data, op.stored = data, true
	return nil
}
