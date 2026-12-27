// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package filetransfer

import (
	"errors"
	"sync"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// DefaultSectionSize is the default number of octets per section.
const DefaultSectionSize = 4096

// Sender is the sending side of a file transfer. On a controlled station
// (outstation) it announces the files of its store, answers directory calls,
// and serves the sections and segments the controlling station asks for. With
// SendFile it sends one file in the control direction.
//
// One transfer runs at a time, which is what the standard's procedure
// allows per common address.
type Sender struct {
	mu          sync.Mutex
	store       Store
	sectionSize int
	allowDelete bool

	// active transfer state
	active   bool
	ca       asdu.CommonAddr
	ioa      asdu.InfoObjAddr
	nof      asdu.NameOfFile
	sections [][]byte
	cur      int  // index of the section being served
	tries    int  // times the current section was refused
	only     bool // sending with SendFile: serves this file and nothing else

	onDone     func(Entry, error)
	onProgress func(Entry, int)
}

// NewSender returns a Sender serving files out of store, which may be nil when
// only SendFile is used.
func NewSender(store Store) *Sender {
	return &Sender{store: store, sectionSize: DefaultSectionSize}
}

// SetSectionSize sets the maximum number of octets per section
// (default DefaultSectionSize). Sections are the unit that carries a
// checksum, so smaller sections detect corruption earlier at the cost of
// more round trips.
func (sf *Sender) SetSectionSize(n int) *Sender {
	sf.mu.Lock()
	if n > 0 {
		sf.sectionSize = n
	}
	sf.mu.Unlock()
	return sf
}

// SetAllowDelete lets the controlling station delete files from the store
// ([F_SC_NA_1] with SCQ = delete file). It is off by default: a delete
// request is answered with a negative acknowledge and ErrDeleteDisabled.
func (sf *Sender) SetAllowDelete(allow bool) *Sender {
	sf.mu.Lock()
	sf.allowDelete = allow
	sf.mu.Unlock()
	return sf
}

// SetDoneHandler sets the callback invoked when a transfer ends: with nil once
// the peer has acknowledged the file, with the reason otherwise. A transfer
// that the peer abandons without a word is not reported.
func (sf *Sender) SetDoneHandler(f func(Entry, error)) *Sender {
	sf.mu.Lock()
	sf.onDone = f
	sf.mu.Unlock()
	return sf
}

// SetProgressHandler sets the callback invoked after each section that the
// peer acknowledges, with the octets sent so far.
func (sf *Sender) SetProgressHandler(f func(Entry, int)) *Sender {
	sf.mu.Lock()
	sf.onProgress = f
	sf.mu.Unlock()
	return sf
}

// InProgress reports whether a transfer is currently running.
func (sf *Sender) InProgress() bool {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.active
}

// Abort clears any transfer in progress without notifying the peer.
func (sf *Sender) Abort() {
	sf.mu.Lock()
	sf.reset()
	sf.mu.Unlock()
}

// Cancel ends the transfer in progress and tells the peer.
func (sf *Sender) Cancel(c asdu.Connect) error {
	sf.mu.Lock()
	var acts []action
	if sf.active {
		acts = sf.abortActions()
	}
	sf.reset()
	sf.mu.Unlock()
	return run(c, acts)
}

// SendFile sends a file to the peer without a store. It is how a controlling
// station sends one in the control direction: the station answers the
// announcement [F_FR_NA_1] by calling the file, and the transfer then runs on
// its own. The done handler receives the result. It returns ErrBusy while
// another transfer runs.
func (sf *Sender) SendFile(c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile, data []byte) error {
	if len(data) > asdu.LengthOfFileMax {
		return ErrFileTooLarge
	}
	sf.mu.Lock()
	if sf.active {
		sf.mu.Unlock()
		return ErrBusy
	}
	sf.begin(ca, ioa, nof, data)
	sf.only = true
	sf.mu.Unlock()
	err := fileReady(c, ca, Entry{Ioa: ioa, Nof: nof, Size: uint32(len(data))})
	if err != nil {
		sf.Abort()
	}
	return err
}

// fileReady announces a file with [F_FR_NA_1].
func fileReady(c asdu.Connect, ca asdu.CommonAddr, e Entry) error {
	return asdu.FileReady(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca,
		asdu.FileReadyInfo{Ioa: e.Ioa, Nof: e.Nof, LengthOfFile: e.Size})
}

// entry describes the current transfer. The caller must hold the lock.
func (sf *Sender) entry() Entry {
	return Entry{Ioa: sf.ioa, Nof: sf.nof, Size: sf.sent(len(sf.sections))}
}

// sent returns the length of the first n sections. The caller must hold the
// lock.
func (sf *Sender) sent(n int) uint32 {
	total := uint32(0)
	for _, s := range sf.sections[:n] {
		total += uint32(len(s))
	}
	return total
}

// finish ends the current transfer and returns the action that reports it. The
// caller must hold the lock.
func (sf *Sender) finish(err error) []action {
	f, e := sf.onDone, sf.entry()
	sf.reset()
	if f == nil {
		return nil
	}
	return []action{func(asdu.Connect) error { f(e, err); return nil }}
}

// reset clears the transfer state. The caller must hold the lock.
func (sf *Sender) reset() {
	sf.active = false
	sf.only = false
	sf.tries = 0
	sf.sections = nil
	sf.cur = 0
	sf.ioa = 0
	sf.nof = 0
}

// Offer announces that a file is ready for transfer by sending
// [F_FR_NA_1]. A controlling station typically answers by selecting the
// file, which starts the transfer.
func (sf *Sender) Offer(c asdu.Connect, ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile) error {
	if sf.store == nil {
		return ErrFileNotFound
	}
	data, err := sf.store.Read(ioa, nof)
	if err != nil {
		return err
	}
	if len(data) > asdu.LengthOfFileMax {
		return ErrFileTooLarge
	}
	return fileReady(c, ca, Entry{Ioa: ioa, Nof: nof, Size: uint32(len(data))})
}

// Handle processes one received ASDU. It reports whether the ASDU belonged
// to the file transfer service; when it returns false the caller should
// continue with its own dispatch.
func (sf *Sender) Handle(c asdu.Connect, a *asdu.ASDU) (bool, error) {
	if !isFileASDU(a.Type) {
		return false, nil
	}

	sf.mu.Lock()
	actions, err := sf.step(c, a)
	sf.mu.Unlock()

	// Actions run outside the lock so that a synchronous transport cannot
	// re-enter this state machine while it is locked.
	if sendErr := run(patientConn{c}, actions); sendErr != nil {
		sf.mu.Lock()
		var acts []action
		if sf.active {
			acts = sf.finish(sendErr)
		}
		sf.mu.Unlock()
		_ = run(c, acts)
		return true, sendErr
	}
	report(c, a, err)
	return true, err
}

// step performs the state transition for one ASDU and returns the ASDUs to
// transmit. The caller must hold the lock.
func (sf *Sender) step(c asdu.Connect, a *asdu.ASDU) ([]action, error) {
	switch a.Type {
	case asdu.F_SC_NA_1:
		return sf.onCallOrSelect(c, a)
	case asdu.F_AF_NA_1:
		return sf.onAck(a)
	case asdu.F_FR_NA_1:
		// Our announcement mirrored back: the station does not take the file.
		info := a.GetFileReady()
		if sf.only && isMirrored(a) && a.CommonAddr == sf.ca && info.Ioa == sf.ioa && info.Nof == sf.nof {
			return sf.finish(ErrRefused), ErrRefused
		}
		return nil, ErrUnsupported
	case asdu.F_SR_NA_1, asdu.F_LS_NA_1, asdu.F_SG_NA_1, asdu.F_DR_TA_1:
		// Monitor-direction ASDUs: this component produces them, a
		// controlled station does not receive them.
		return nil, ErrUnsupported
	}
	return nil, nil
}

func (sf *Sender) onCallOrSelect(c asdu.Connect, a *asdu.ASDU) ([]action, error) {
	req := a.GetCallOrSelectFile()
	ca := a.CommonAddr
	if sf.only {
		if ca != sf.ca || req.Ioa != sf.ioa || req.Nof != sf.nof {
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedNameOfFile), ErrFileNotFound
		}
		switch req.Scq.Action {
		case asdu.SCQDefault, asdu.SCQDeleteFile:
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedService), ErrUnsupported
		}
	}

	switch req.Scq.Action {
	case asdu.SCQDefault: // call directory
		return sf.directoryActions(ca, req)

	case asdu.SCQSelectFile:
		// Select file: the file becomes the current one and its length is
		// announced with [F_FR_NA_1]; the controlling station then calls it.
		if err := sf.load(ca, req); err != nil {
			return sf.negAckFileActions(ca, req, fileError(err)), err
		}
		e := sf.entry()
		return []action{func(c asdu.Connect) error { return fileReady(c, ca, e) }}, nil

	case asdu.SCQRequestFile:
		// Call file: serve the first section. A call without a preceding
		// select is accepted and selects the file implicitly.
		if !sf.active || sf.ioa != req.Ioa || sf.nof != req.Nof {
			if err := sf.load(ca, req); err != nil {
				return sf.negAckFileActions(ca, req, fileError(err)), err
			}
		}
		sf.cur = 0
		return sf.sectionReadyActions(), nil

	case asdu.SCQSelectSection:
		if !sf.active || req.Nof != sf.nof {
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedNameOfFile), ErrNoTransfer
		}
		idx := int(req.Nos) - 1
		if idx < 0 || idx >= len(sf.sections) {
			return sf.negAckSectionActions(ca, req, asdu.FileErrUnexpectedNameOfSection), ErrNoTransfer
		}
		sf.cur = idx
		return sf.sectionReadyActions(), nil

	case asdu.SCQRequestSection:
		if !sf.active || req.Nof != sf.nof {
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedNameOfFile), ErrNoTransfer
		}
		if req.Nos != 0 {
			idx := int(req.Nos) - 1
			if idx < 0 || idx >= len(sf.sections) {
				return sf.negAckSectionActions(ca, req, asdu.FileErrUnexpectedNameOfSection), ErrNoTransfer
			}
			sf.cur = idx
		}
		return sf.sectionDataActions(), nil

	case asdu.SCQDeactivateFile, asdu.SCQDeactivateSection:
		if !sf.active {
			return nil, nil
		}
		return sf.finish(ErrAborted), nil

	case asdu.SCQDeleteFile:
		if !sf.allowDelete {
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedService), ErrDeleteDisabled
		}
		err := ErrFileNotFound
		if sf.store != nil {
			err = sf.store.Delete(req.Ioa, req.Nof)
		}
		if err != nil {
			return sf.negAckFileActions(ca, req, fileError(err)), err
		}
		if sf.active && sf.ioa == req.Ioa && sf.nof == req.Nof {
			sf.reset()
		}
		// Confirm it. The standard leaves this open; without an answer the
		// master would have to call the directory to learn the result.
		return ackActions(ca, asdu.AckFileOrSectionInfo{Ioa: req.Ioa, Nof: req.Nof,
			Afq: asdu.AckFileOrSectionQualifier{Action: asdu.AFQPosAckFile}}), nil
	}
	return nil, nil
}

func (sf *Sender) onAck(a *asdu.ASDU) ([]action, error) {
	ack := a.GetAckFileOrSection()
	if !sf.active || a.CommonAddr != sf.ca || ack.Ioa != sf.ioa || ack.Nof != sf.nof {
		return nil, ErrNoTransfer
	}

	switch ack.Afq.Action {
	case asdu.AFQPosAckSection:
		if ack.Nos != 0 && int(ack.Nos) != sf.cur+1 || sf.cur >= len(sf.sections) {
			return nil, ErrNoTransfer
		}
		sf.cur++
		sf.tries = 0
		var acts []action
		if f, e, n := sf.onProgress, sf.entry(), int(sf.sent(sf.cur)); f != nil {
			acts = append(acts, func(asdu.Connect) error { f(e, n); return nil })
		}
		if sf.cur < len(sf.sections) {
			return append(acts, sf.sectionReadyActions()...), nil
		}
		// all sections acknowledged: close the file
		return append(acts, sf.lastSectionActions()...), nil

	case asdu.AFQNegAckSection:
		// The receiving station rejected the section (typically a checksum
		// mismatch): serve it again.
		if sf.cur >= len(sf.sections) {
			return nil, ErrNoTransfer
		}
		if sf.tries++; sf.tries >= maxSectionTries {
			acts := sf.abortActions()
			return append(acts, sf.finish(ErrChecksum)...), ErrChecksum
		}
		return sf.sectionDataActions(), nil

	case asdu.AFQPosAckFile:
		if sf.cur < len(sf.sections) {
			// Acknowledged before all of it was sent.
			return sf.finish(ErrAborted), ErrAborted
		}
		return sf.finish(nil), nil

	case asdu.AFQNegAckFile:
		err := ErrRefused
		switch ack.Afq.Error {
		case asdu.FileErrChecksumFailed:
			err = ErrChecksum
		case asdu.FileErrMemoryUnavailable:
			err = ErrFileTooLarge
		}
		return sf.finish(err), nil
	}
	return nil, nil
}

// fileError returns the error code that describes a failure of the store.
func fileError(err error) asdu.FileError {
	if errors.Is(err, ErrFileNotFound) {
		return asdu.FileErrUnexpectedNameOfFile
	}
	return asdu.FileErrUnexpectedService
}

// load makes the requested file the current transfer. The caller must hold
// the lock.
func (sf *Sender) load(ca asdu.CommonAddr, req asdu.CallOrSelectFileInfo) error {
	if sf.only { // the caller has checked that it is this one
		return nil
	}
	if sf.store == nil {
		return ErrFileNotFound
	}
	data, err := sf.store.Read(req.Ioa, req.Nof)
	if err != nil {
		return err
	}
	if len(data) > asdu.LengthOfFileMax {
		return ErrFileTooLarge
	}
	sf.begin(ca, req.Ioa, req.Nof, data)
	return nil
}

// begin makes data the current transfer. The caller must hold the lock.
func (sf *Sender) begin(ca asdu.CommonAddr, ioa asdu.InfoObjAddr, nof asdu.NameOfFile, data []byte) {
	sf.reset()
	sf.active = true
	sf.ca, sf.ioa, sf.nof = ca, ioa, nof
	// Larger sections than configured when the file would otherwise need more
	// of them than can be numbered.
	size := sf.sectionSize
	if min := (len(data) + maxSections - 1) / maxSections; size < min {
		size = min
	}
	sf.sections = splitSections(data, size)
}

// directoryActions builds the directory reply [F_DR_TA_1].
func (sf *Sender) directoryActions(ca asdu.CommonAddr, req asdu.CallOrSelectFileInfo) ([]action, error) {
	var entries []Entry
	if sf.store != nil {
		var err error
		if entries, err = sf.store.List(); err != nil {
			return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedService), err
		}
	}
	infos := make([]asdu.DirectoryInfo, 0, len(entries))
	for i, e := range entries {
		t := e.Time
		if t.IsZero() {
			t = time.Now()
		}
		infos = append(infos, asdu.DirectoryInfo{
			Ioa:          e.Ioa,
			Nof:          e.Nof,
			LengthOfFile: e.Size,
			Sof: asdu.StatusOfFile{
				IsLastFileOfDirectory: i == len(entries)-1,
				IsDirectory:           e.IsDirectory,
			},
			Time: t,
		})
	}
	if len(infos) == 0 {
		// The standard has no ASDU for an empty directory. A refusal that
		// says there is no such file tells the master so, without a timeout.
		req.Nof, req.Nos = asdu.FileDefault, 0
		return sf.negAckFileActions(ca, req, asdu.FileErrUnexpectedNameOfFile), nil
	}
	// One action per ASDU, so that a retry never repeats entries already
	// sent. Only the final entry carries the last-file flag.
	return []action{func(c asdu.Connect) error {
		params := c.Params()
		// 13 octets per entry besides the address: name, length, status, time.
		per := (asdu.ASDUSizeMax - params.IdentifierSize()) / (params.InfoObjAddrSize + 13)
		per = min(max(per, 1), 127)
		for rest := infos; len(rest) > 0; {
			n := min(per, len(rest))
			if err := asdu.FileDirectory(c, asdu.CauseOfTransmission{Cause: asdu.Request}, ca, rest[:n]...); err != nil {
				return err
			}
			rest = rest[n:]
		}
		return nil
	}}, nil
}

// sectionReadyActions announces the current section [F_SR_NA_1].
func (sf *Sender) sectionReadyActions() []action {
	info := asdu.SectionReadyInfo{
		Ioa:             sf.ioa,
		Nof:             sf.nof,
		Nos:             byte(sf.cur + 1),
		LengthOfSection: uint32(len(sf.sections[sf.cur])),
	}
	ca := sf.ca
	return []action{func(c asdu.Connect) error {
		return asdu.SectionReady(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca, info)
	}}
}

// sectionDataActions transmits the current section as segments followed by
// the last-segment marker carrying the section checksum.
func (sf *Sender) sectionDataActions() []action {
	section := sf.sections[sf.cur]
	nos := byte(sf.cur + 1)
	ioa, nof, ca := sf.ioa, sf.nof, sf.ca
	chs := asdu.FileChecksum(section)

	acts := []action{func(c asdu.Connect) error {
		max := c.Params().MaxSegmentSize()
		if max <= 0 {
			return asdu.ErrParam
		}
		for off := 0; off < len(section); off += max {
			end := off + max
			if end > len(section) {
				end = len(section)
			}
			err := asdu.FileSegment(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca,
				asdu.SegmentInfo{Ioa: ioa, Nof: nof, Nos: nos, Segment: section[off:end]})
			if err != nil {
				return err
			}
		}
		return nil
	}}

	acts = append(acts, func(c asdu.Connect) error {
		return asdu.LastSectionOrSegment(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca,
			asdu.LastSectionOrSegmentInfo{
				Ioa: ioa, Nof: nof, Nos: nos,
				Lsq: asdu.LSQSectionWithoutDeactivate,
				Chs: chs,
			})
	})
	return acts
}

// lastSectionActions closes the file [F_LS_NA_1 with LSQ = file].
func (sf *Sender) lastSectionActions() []action {
	var chs byte // checksum of the whole file
	for _, sec := range sf.sections {
		chs += asdu.FileChecksum(sec)
	}
	info := asdu.LastSectionOrSegmentInfo{
		Ioa: sf.ioa,
		Nof: sf.nof,
		Nos: byte(len(sf.sections)),
		Lsq: asdu.LSQFileWithoutDeactivate,
		Chs: chs,
	}
	ca := sf.ca
	return []action{func(c asdu.Connect) error {
		return asdu.LastSectionOrSegment(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca, info)
	}}
}

// abortActions tells the peer that the current file is given up [F_LS_NA_1
// with LSQ = file with deactivation]. The caller must hold the lock.
func (sf *Sender) abortActions() []action {
	ca := sf.ca
	info := asdu.LastSectionOrSegmentInfo{Ioa: sf.ioa, Nof: sf.nof,
		Nos: byte(min(sf.cur+1, len(sf.sections))), Lsq: asdu.LSQFileWithDeactivate}
	return []action{func(c asdu.Connect) error {
		return asdu.LastSectionOrSegment(c, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, ca, info)
	}}
}

func (sf *Sender) negAckFileActions(ca asdu.CommonAddr, req asdu.CallOrSelectFileInfo, fe asdu.FileError) []action {
	return ackActions(ca, asdu.AckFileOrSectionInfo{Ioa: req.Ioa, Nof: req.Nof, Nos: req.Nos,
		Afq: asdu.AckFileOrSectionQualifier{Action: asdu.AFQNegAckFile, Error: fe}})
}

func (sf *Sender) negAckSectionActions(ca asdu.CommonAddr, req asdu.CallOrSelectFileInfo, fe asdu.FileError) []action {
	return ackActions(ca, asdu.AckFileOrSectionInfo{Ioa: req.Ioa, Nof: req.Nof, Nos: req.Nos,
		Afq: asdu.AckFileOrSectionQualifier{Action: asdu.AFQNegAckSection, Error: fe}})
}
