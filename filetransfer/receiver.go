// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package filetransfer

import (
	"sync"

	"github.com/riclolsen/go-iecp5/asdu"
)

// maxDirectoryEntries bounds a listing whose last entry never comes.
const maxDirectoryEntries = 10000

// maxSectionTries is how many times a section that arrives damaged is
// transferred before the file is given up.
const maxSectionTries = 5

// Receiver is the receiving side of a file transfer. It verifies the checksum
// and the length of each section and of the file, and assembles the result.
//
// NewReceiver returns the one of the controlling station (master), which calls
// the directory, selects files and requests their sections. NewUploadReceiver
// returns the one of a controlled station, for files the master sends.
//
// One transfer runs at a time.
type Receiver struct {
	mu    sync.Mutex
	store Store

	autoAccept bool
	upload     bool // receives in the control direction
	maxSize    int

	// active transfer state
	active     bool
	deleting   bool // the active request is a delete
	ca         asdu.CommonAddr
	ioa        asdu.InfoObjAddr
	nof        asdu.NameOfFile
	nos        byte
	called     bool   // call file was sent after the file ready
	length     uint32 // announced length of file, 0 when not given
	secLength  uint32 // announced length of section, 0 when not given
	tries      int    // failed transfers of the current section
	sectionBuf []byte
	fileBuf    []byte

	// directory call state
	dirPending bool
	dirCA      asdu.CommonAddr
	dirBuf     []asdu.DirectoryInfo // listing received so far

	onFile      func(Entry, []byte)
	onDirectory func(asdu.CommonAddr, []asdu.DirectoryInfo)
	onListing   func([]asdu.DirectoryInfo) // replaces onDirectory for requested ones
	onAnnounce  func(asdu.CommonAddr, Entry)
	onProgress  func(Entry, int)
	onError     func(Entry, error)
	onDelete    func(Entry)
	accept      func(asdu.CommonAddr, Entry) error

	// callbacks a transition wants run once the lock is released: before and
	// after its ASDUs are sent
	before, after []func()
}

// NewReceiver returns a Receiver storing completed files in store. The
// store may be nil when only the completion callback is used.
func NewReceiver(store Store) *Receiver {
	return &Receiver{store: store, autoAccept: true, maxSize: asdu.LengthOfFileMax}
}

// NewUploadReceiver returns the Receiver of a controlled station for files
// that the controlling station sends (control direction). A file announced by
// the master is requested at once, unless the accept handler refuses it, and
// written to store. A new announcement replaces a transfer left unfinished.
func NewUploadReceiver(store Store) *Receiver {
	r := NewReceiver(store)
	r.upload = true
	return r
}

// SetAutoAccept controls whether an announced file ([F_FR_NA_1] from the
// outstation) is selected automatically. Default true; set false to decide
// per file and call RequestFile yourself, see SetAnnounceHandler.
func (sf *Receiver) SetAutoAccept(b bool) *Receiver {
	sf.mu.Lock()
	sf.autoAccept = b
	sf.mu.Unlock()
	return sf
}

// SetMaxFileSize limits the octets accepted per file. A longer one is refused
// or aborted with ErrFileTooLarge. The default, and the most the protocol can
// describe, is asdu.LengthOfFileMax.
func (sf *Receiver) SetMaxFileSize(n int) *Receiver {
	sf.mu.Lock()
	if n > 0 && n <= asdu.LengthOfFileMax {
		sf.maxSize = n
	}
	sf.mu.Unlock()
	return sf
}

// SetFileHandler sets the callback invoked with each completed file. The
// data slice belongs to the callback.
func (sf *Receiver) SetFileHandler(f func(Entry, []byte)) *Receiver {
	sf.mu.Lock()
	sf.onFile = f
	sf.mu.Unlock()
	return sf
}

// SetDirectoryHandler sets the callback invoked with each received
// directory listing. A requested listing that spans several ASDUs is
// delivered once, when the entry flagged as the last one arrives. The listing
// is empty when the station reports that it has no files.
func (sf *Receiver) SetDirectoryHandler(f func(asdu.CommonAddr, []asdu.DirectoryInfo)) *Receiver {
	sf.mu.Lock()
	sf.onDirectory = f
	sf.mu.Unlock()
	return sf
}

// SetAnnounceHandler sets the callback invoked for a file that the station
// announces and that is not selected automatically (SetAutoAccept(false)).
func (sf *Receiver) SetAnnounceHandler(f func(asdu.CommonAddr, Entry)) *Receiver {
	sf.mu.Lock()
	sf.onAnnounce = f
	sf.mu.Unlock()
	return sf
}

// SetAcceptHandler sets the callback that decides on a file the master
// announces to an upload receiver. An error refuses the file. It must not call
// methods of the Receiver.
func (sf *Receiver) SetAcceptHandler(f func(asdu.CommonAddr, Entry) error) *Receiver {
	sf.mu.Lock()
	sf.accept = f
	sf.mu.Unlock()
	return sf
}

// SetProgressHandler sets the callback invoked after each section with the
// octets received so far. Entry.Size is the announced length.
func (sf *Receiver) SetProgressHandler(f func(Entry, int)) *Receiver {
	sf.mu.Lock()
	sf.onProgress = f
	sf.mu.Unlock()
	return sf
}

// SetErrorHandler sets the callback invoked when a request or a transfer ends
// without success. A section that is requested again does not count.
func (sf *Receiver) SetErrorHandler(f func(Entry, error)) *Receiver {
	sf.mu.Lock()
	sf.onError = f
	sf.mu.Unlock()
	return sf
}

// SetDeleteHandler sets the callback invoked when the station confirms a
// RequestDelete.
func (sf *Receiver) SetDeleteHandler(f func(Entry)) *Receiver {
	sf.mu.Lock()
	sf.onDelete = f
	sf.mu.Unlock()
	return sf
}

// InProgress reports whether a transfer is currently running.
func (sf *Receiver) InProgress() bool {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.active
}

// Abort clears any transfer or directory call in progress without notifying
// the peer.
func (sf *Receiver) Abort() {
	sf.mu.Lock()
	sf.reset()
	sf.dirPending, sf.dirBuf = false, nil
	sf.mu.Unlock()
}

// Cancel ends the transfer in progress and tells the peer.
func (sf *Receiver) Cancel(c asdu.Connect) error {
	sf.mu.Lock()
	var acts []action
	if sf.active && !sf.deleting {
		acts = sf.stopActions(asdu.FileErrNone)
	}
	sf.reset()
	sf.dirPending, sf.dirBuf = false, nil
	sf.mu.Unlock()
	return run(c, acts)
}

// reset clears the transfer state. The caller must hold the lock.
func (sf *Receiver) reset() {
	sf.active, sf.deleting, sf.called = false, false, false
	sf.sectionBuf, sf.fileBuf = nil, nil
	sf.length, sf.secLength, sf.tries = 0, 0, 0
	sf.nos, sf.ioa, sf.nof = 0, 0, 0
}

// begin makes the given file the current transfer. The caller must hold the
// lock.
func (sf *Receiver) begin(ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) {
	sf.reset()
	sf.active = true
	sf.ca, sf.ioa, sf.nof = ca, ioa, nof
}

// entry describes the current transfer. The caller must hold the lock.
func (sf *Receiver) entry() Entry { return Entry{Ioa: sf.ioa, Nof: sf.nof, Size: sf.length} }

// fail ends the current transfer with err. The caller must hold the lock.
func (sf *Receiver) fail(err error) error {
	if f, e := sf.onError, sf.entry(); f != nil {
		sf.after = append(sf.after, func() { f(e, err) })
	}
	sf.reset()
	return err
}

// callActions sends [F_SC_NA_1] for the current file. The caller must hold
// the lock.
func (sf *Receiver) callActions(scq asdu.SCQAction, nos byte) []action {
	ca := sf.ca
	info := asdu.CallOrSelectFileInfo{Ioa: sf.ioa, Nof: sf.nof, Nos: nos,
		Scq: asdu.SelectAndCallQualifier{Action: scq}}
	return []action{func(c asdu.Connect) error {
		return asdu.CallOrSelectFile(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca, info)
	}}
}

// ackActions sends [F_AF_NA_1] for the current file. The caller must hold the
// lock.
func (sf *Receiver) ackActions(afq asdu.AFQAction, nos byte, fe asdu.FileError) []action {
	return ackActions(sf.ca, asdu.AckFileOrSectionInfo{Ioa: sf.ioa, Nof: sf.nof, Nos: nos,
		Afq: asdu.AckFileOrSectionQualifier{Action: afq, Error: fe}})
}

// stopActions tells the peer to stop sending the current file: the master
// deactivates it, a controlled station refuses it. The caller must hold the
// lock.
func (sf *Receiver) stopActions(fe asdu.FileError) []action {
	if sf.upload {
		return sf.ackActions(asdu.AFQNegAckFile, sf.nos, fe)
	}
	return sf.callActions(asdu.SCQDeactivateFile, 0)
}

// RequestDirectory calls the directory of the given common address
// ([F_SC_NA_1] with SCQ = default).
func (sf *Receiver) RequestDirectory(c asdu.Connect, ca asdu.CommonAddr) error {
	sf.mu.Lock()
	sf.dirPending, sf.dirCA, sf.dirBuf = true, ca, nil
	sf.mu.Unlock()
	err := asdu.CallOrSelectFile(c, asdu.CauseOfTransmission{Cause: asdu.Request}, ca,
		asdu.CallOrSelectFileInfo{
			Ioa: asdu.InfoObjAddrIrrelevant,
			Nof: asdu.FileDefault,
			Scq: asdu.SelectAndCallQualifier{Action: asdu.SCQDefault},
		})
	if err != nil {
		sf.mu.Lock()
		sf.dirPending = false
		sf.mu.Unlock()
	}
	return err
}

// RequestFile selects a file for transfer ([F_SC_NA_1] with SCQ = select
// file). The outstation answers with the file ready, the receiver calls the
// file, and the transfer then runs on its own until the file is complete.
func (sf *Receiver) RequestFile(c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) error {
	return sf.request(c, ca, ioa, nof, asdu.SCQSelectFile)
}

// RequestDelete asks the station to delete a file ([F_SC_NA_1] with SCQ =
// delete file). A positive acknowledgement of the file reaches the delete
// handler, a refusal the error handler. The standard does not say how a
// deletion is confirmed, so a station may delete the file and stay silent:
// call the directory, or use Master.Delete, which does.
func (sf *Receiver) RequestDelete(c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) error {
	return sf.request(c, ca, ioa, nof, asdu.SCQDeleteFile)
}

func (sf *Receiver) request(c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile, scq asdu.SCQAction) error {
	sf.mu.Lock()
	if sf.active {
		sf.mu.Unlock()
		return ErrBusy
	}
	sf.begin(ca, ioa, nof)
	sf.deleting = scq == asdu.SCQDeleteFile
	acts := sf.callActions(scq, 0)
	sf.mu.Unlock()

	err := run(c, acts)
	if err != nil {
		sf.Abort()
	}
	return err
}

// Handle processes one received ASDU. It reports whether the ASDU belonged
// to the file transfer service; when it returns false the caller should
// continue with its own dispatch.
func (sf *Receiver) Handle(c asdu.Connect, a *asdu.ASDU) (bool, error) {
	if !isFileASDU(a.Type) {
		return false, nil
	}

	sf.mu.Lock()
	actions, done, err := sf.step(a)
	before, after := sf.before, sf.after
	sf.before, sf.after = nil, nil
	onFile, onError := sf.onFile, sf.onError
	sf.mu.Unlock()
	for _, f := range before {
		f()
	}

	// Sends and callbacks run outside the lock. A completed file is stored
	// before it is acknowledged, because the station may discard it then. The
	// acknowledgement goes out before the file handler runs, so a caller that
	// closes the connection from it cannot cut the acknowledgement off.
	if done != nil {
		if sf.store != nil {
			err = sf.store.Write(done.entry.Ioa, done.entry.Nof, done.data)
		}
		if err != nil {
			actions = done.nack
			if onError != nil {
				after = append(after, func() { onError(done.entry, err) })
			}
		} else if onFile != nil {
			after = append(after, func() { onFile(done.entry, done.data) })
		}
	}
	sendErr := run(patientConn{c}, actions)
	if sendErr != nil && done == nil {
		sf.mu.Lock()
		if sf.active {
			_ = sf.fail(sendErr)
			after = append(after, sf.after...)
			sf.after = nil
		}
		sf.mu.Unlock()
	}
	for _, f := range after {
		f()
	}
	if sendErr != nil {
		return true, sendErr
	}
	report(c, a, err)
	return true, err
}

// completed carries a finished file out of the locked state transition.
type completed struct {
	entry Entry
	data  []byte
	nack  []action // sent instead of the acknowledgement when storing fails
}

// matches reports whether an ASDU belongs to the current transfer. The caller
// must hold the lock.
func (sf *Receiver) matches(ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) bool {
	return sf.active && !sf.deleting && ca == sf.ca && ioa == sf.ioa && nof == sf.nof
}

// step performs the state transition for one ASDU. The caller must hold the
// lock.
func (sf *Receiver) step(a *asdu.ASDU) ([]action, *completed, error) {
	switch a.Type {
	case asdu.F_DR_TA_1:
		sf.onDirectoryASDU(a)
		return nil, nil, nil

	case asdu.F_FR_NA_1:
		return sf.onFileReady(a)

	case asdu.F_SR_NA_1:
		info := a.GetSectionReady()
		if !sf.matches(a.CommonAddr, info.Ioa, info.Nof) {
			return nil, nil, ErrNoTransfer
		}
		if info.Srq.IsNotReady {
			acts := sf.stopActions(asdu.FileErrNone)
			return acts, nil, sf.fail(ErrRefused)
		}
		if len(sf.fileBuf)+int(info.LengthOfSection) > sf.maxSize {
			acts := sf.stopActions(asdu.FileErrMemoryUnavailable)
			return acts, nil, sf.fail(ErrFileTooLarge)
		}
		if info.Nos != sf.nos {
			sf.tries = 0
		}
		sf.nos, sf.secLength, sf.sectionBuf = info.Nos, info.LengthOfSection, nil
		return sf.callActions(asdu.SCQRequestSection, sf.nos), nil, nil

	case asdu.F_SG_NA_1:
		info := a.GetFileSegment()
		if !sf.matches(a.CommonAddr, info.Ioa, info.Nof) || info.Nos != sf.nos {
			return nil, nil, ErrNoTransfer
		}
		if len(sf.fileBuf)+len(sf.sectionBuf)+len(info.Segment) > sf.maxSize {
			acts := sf.stopActions(asdu.FileErrMemoryUnavailable)
			return acts, nil, sf.fail(ErrFileTooLarge)
		}
		sf.sectionBuf = append(sf.sectionBuf, info.Segment...)
		return nil, nil, nil

	case asdu.F_LS_NA_1:
		return sf.onLastSectionOrSegment(a)

	case asdu.F_AF_NA_1:
		return nil, nil, sf.onRefusalOrDeleted(a)

	case asdu.F_SC_NA_1:
		req := a.GetCallOrSelectFile()
		if isMirrored(a) {
			// Our own request mirrored back as not understood.
			if sf.dirPending && req.Scq.Action == asdu.SCQDefault {
				sf.endDirectory(ErrRefused)
				return nil, nil, ErrRefused
			}
			if !sf.active || a.CommonAddr != sf.ca || req.Ioa != sf.ioa || req.Nof != sf.nof {
				return nil, nil, ErrNoTransfer
			}
			if a.Coa.Cause == asdu.UnknownIOA {
				return nil, nil, sf.fail(ErrFileNotFound)
			}
			return nil, nil, sf.fail(ErrRefused)
		}
		return nil, nil, ErrUnsupported
	}
	return nil, nil, nil
}

func (sf *Receiver) onDirectoryASDU(a *asdu.ASDU) {
	dir, ca := a.GetFileDirectory(), a.CommonAddr
	last := len(dir) > 0 && dir[len(dir)-1].Sof.IsLastFileOfDirectory
	switch {
	case sf.dirPending && a.Coa.Cause != asdu.Spontaneous:
		// A station may list several common addresses in one answer; only the
		// very last entry is flagged then.
		if ca == sf.dirCA || sf.dirCA == asdu.GlobalCommonAddr {
			sf.dirBuf = append(sf.dirBuf, dir...)
		}
		if last || len(sf.dirBuf) >= maxDirectoryEntries {
			sf.endDirectory(nil)
		}
	case sf.onDirectory != nil:
		cb := sf.onDirectory
		sf.after = append(sf.after, func() { cb(ca, dir) })
	}
}

// endDirectory delivers the result of a directory call. The caller must hold
// the lock.
func (sf *Receiver) endDirectory(err error) {
	ca, dir := sf.dirCA, sf.dirBuf
	sf.dirPending, sf.dirBuf = false, nil
	if err != nil {
		if f := sf.onError; f != nil {
			sf.after = append(sf.after, func() { f(Entry{IsDirectory: true}, err) })
		}
	} else if f := sf.onListing; f != nil {
		sf.after = append(sf.after, func() { f(dir) })
	} else if f := sf.onDirectory; f != nil {
		sf.after = append(sf.after, func() { f(ca, dir) })
	}
}

func (sf *Receiver) onFileReady(a *asdu.ASDU) ([]action, *completed, error) {
	info := a.GetFileReady()
	entry := Entry{Ioa: info.Ioa, Nof: info.Nof, Size: info.LengthOfFile}
	if sf.upload {
		if info.Frq.IsNegative {
			return nil, nil, ErrUnsupported
		}
		var err error
		if int64(info.LengthOfFile) > int64(sf.maxSize) {
			err = ErrFileTooLarge
		} else if sf.accept != nil {
			err = sf.accept(a.CommonAddr, entry)
		}
		if err != nil {
			if f := sf.onError; f != nil {
				sf.after = append(sf.after, func() { f(entry, err) })
			}
			return []action{func(c asdu.Connect) error {
				return a.SendReplyMirror(c, asdu.UnknownIOA)
			}}, nil, err
		}
		sf.begin(a.CommonAddr, info.Ioa, info.Nof)
		sf.called, sf.length = true, info.LengthOfFile
		return sf.callActions(asdu.SCQRequestFile, 0), nil, nil
	}

	if sf.matches(a.CommonAddr, info.Ioa, info.Nof) {
		if info.Frq.IsNegative {
			return nil, nil, sf.fail(ErrFileNotFound)
		}
		if sf.called {
			return nil, nil, nil
		}
		// Answer to our select: call the file (once).
		sf.length = info.LengthOfFile
		if int64(info.LengthOfFile) > int64(sf.maxSize) {
			acts := sf.stopActions(asdu.FileErrMemoryUnavailable)
			return acts, nil, sf.fail(ErrFileTooLarge)
		}
		sf.called = true
		return sf.callActions(asdu.SCQRequestFile, 0), nil, nil
	}
	if info.Frq.IsNegative {
		return nil, nil, ErrFileNotFound
	}
	if !sf.autoAccept {
		if f, ca := sf.onAnnounce, a.CommonAddr; f != nil {
			sf.after = append(sf.after, func() { f(ca, entry) })
		}
		return nil, nil, nil
	}
	if sf.active {
		return nil, nil, nil
	}
	sf.begin(a.CommonAddr, info.Ioa, info.Nof)
	return sf.callActions(asdu.SCQSelectFile, 0), nil, nil
}

// onRefusalOrDeleted handles the acknowledgements the controlling station
// receives: the refusal of a request and the result of a delete.
func (sf *Receiver) onRefusalOrDeleted(a *asdu.ASDU) error {
	ack := a.GetAckFileOrSection()
	refused := ack.Afq.Action == asdu.AFQNegAckFile || ack.Afq.Action == asdu.AFQNegAckSection
	err := ErrRefused
	if ack.Afq.Error == asdu.FileErrUnexpectedNameOfFile {
		err = ErrFileNotFound
	}
	switch {
	case sf.active && a.CommonAddr == sf.ca && ack.Ioa == sf.ioa && ack.Nof == sf.nof:
		if refused {
			return sf.fail(err)
		}
		if sf.deleting && ack.Afq.Action == asdu.AFQPosAckFile {
			if f, e := sf.onDelete, sf.entry(); f != nil {
				sf.after = append(sf.after, func() { f(e) })
			}
			sf.reset()
			return nil
		}
	case sf.dirPending && refused && a.CommonAddr == sf.dirCA && ack.Nof == asdu.FileDefault:
		if err == ErrFileNotFound {
			sf.endDirectory(nil) // the station has no files
			return nil
		}
		sf.endDirectory(err)
		return err
	}
	return ErrUnsupported
}

func (sf *Receiver) onLastSectionOrSegment(a *asdu.ASDU) ([]action, *completed, error) {
	info := a.GetLastSectionOrSegment()
	if !sf.matches(a.CommonAddr, info.Ioa, info.Nof) {
		return nil, nil, ErrNoTransfer
	}

	switch info.Lsq {
	case asdu.LSQSectionWithoutDeactivate, asdu.LSQSectionWithDeactivate:
		// End of a section: verify it before acknowledging.
		n := uint32(len(sf.sectionBuf))
		if asdu.FileChecksum(sf.sectionBuf) != info.Chs || sf.secLength != 0 && n != sf.secLength {
			err := ErrChecksum
			if asdu.FileChecksum(sf.sectionBuf) == info.Chs {
				err = ErrLength
			}
			sf.sectionBuf = nil
			if sf.tries++; sf.tries >= maxSectionTries {
				acts := sf.stopActions(asdu.FileErrChecksumFailed)
				return acts, nil, sf.fail(err)
			}
			return sf.ackActions(asdu.AFQNegAckSection, sf.nos, asdu.FileErrChecksumFailed), nil, err
		}
		sf.fileBuf = append(sf.fileBuf, sf.sectionBuf...)
		sf.sectionBuf, sf.secLength, sf.tries = nil, 0, 0
		if f, e, n := sf.onProgress, sf.entry(), len(sf.fileBuf); f != nil {
			sf.before = append(sf.before, func() { f(e, n) })
		}
		return sf.ackActions(asdu.AFQPosAckSection, sf.nos, asdu.FileErrNone), nil, nil

	case asdu.LSQFileWithoutDeactivate, asdu.LSQFileWithDeactivate:
		data := sf.fileBuf
		complete := sf.length == 0 || uint32(len(data)) == sf.length
		if info.Lsq == asdu.LSQFileWithDeactivate && (sf.length == 0 || !complete) {
			// The sender gave the transfer up.
			return nil, nil, sf.fail(ErrAborted)
		}
		// End of the file: acknowledge and deliver. Some stations leave the
		// checksum of the file at zero; those of the sections were verified.
		var err error
		if info.Chs != 0 && asdu.FileChecksum(data) != info.Chs {
			err = ErrChecksum
		} else if !complete {
			err = ErrLength
		}
		if err != nil {
			acts := sf.ackActions(asdu.AFQNegAckFile, info.Nos, asdu.FileErrChecksumFailed)
			return acts, nil, sf.fail(err)
		}
		done := &completed{
			entry: Entry{Ioa: sf.ioa, Nof: sf.nof, Size: uint32(len(data))},
			data:  data,
			nack:  sf.ackActions(asdu.AFQNegAckFile, info.Nos, asdu.FileErrMemoryUnavailable),
		}
		acts := sf.ackActions(asdu.AFQPosAckFile, info.Nos, asdu.FileErrNone)
		sf.reset()
		return acts, done, nil
	}
	return nil, nil, nil
}

// isMirrored reports whether an ASDU is one of ours sent back by the peer as
// not understood or refused.
func isMirrored(a *asdu.ASDU) bool {
	return a.Coa.IsNegative || a.Coa.Cause >= asdu.UnknownTypeID && a.Coa.Cause <= asdu.UnknownIOA
}
