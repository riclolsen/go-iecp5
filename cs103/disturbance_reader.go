// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"context"
	"errors"
	"sync"
	"time"
)

// DefaultDisturbanceTimeout is how long a DisturbanceReader waits for the next
// ASDU of the device.
const DefaultDisturbanceTimeout = 30 * time.Second

// maxDisturbanceTags bounds a recording whose tags never end.
const maxDisturbanceTags = 100000

// DisturbanceReader retrieves the disturbance recordings of one device. Its
// operations block until the result is known, and run one at a time: a second
// one waits.
//
// Pass the ASDUs that arrive at ASDUHandler to Handle. Do not call an
// operation from the handler itself, which has to stay free to receive the
// answer.
type DisturbanceReader struct {
	send func(*ASDU) error
	addr byte
	busy chan struct{}

	mu      sync.Mutex
	fun     byte
	timeout time.Duration
	onList  func([]DisturbanceEntry)
	op      *disturbanceOp
}

// disturbanceOp is one operation in progress.
type disturbanceOp struct {
	list     bool
	fault    uint16
	store    func(*Disturbance) error
	progress func(done, total int)

	entries  []DisturbanceEntry
	d        *Disturbance
	channels int                 // number announced
	cur      *DisturbanceChannel // being received
	first    int                 // number of its first value, 0 or 1
	bad      bool                // cur has a gap
	badTags  bool
	received int // values

	done     chan error
	activity chan struct{}
	finished bool
}

// NewDisturbanceReader returns the reader for the device with the given
// address.
func NewDisturbanceReader(c *Client, addr byte) *DisturbanceReader {
	return newDisturbanceReader(func(a *ASDU) error { return c.SendTo(a, addr) }, addr)
}

func newDisturbanceReader(send func(*ASDU) error, addr byte) *DisturbanceReader {
	return &DisturbanceReader{send: send, addr: addr, busy: make(chan struct{}, 1),
		fun: FunGlobal, timeout: DefaultDisturbanceTimeout}
}

// SetFunctionType sets the function type of the orders. By default it is the
// one of the last list the device sent, and FunGlobal before that.
func (sf *DisturbanceReader) SetFunctionType(fun byte) *DisturbanceReader {
	sf.mu.Lock()
	sf.fun = fun
	sf.mu.Unlock()
	return sf
}

// SetTimeout sets how long an operation waits for the next ASDU of the device
// (default DefaultDisturbanceTimeout).
func (sf *DisturbanceReader) SetTimeout(d time.Duration) *DisturbanceReader {
	sf.mu.Lock()
	if d > 0 {
		sf.timeout = d
	}
	sf.mu.Unlock()
	return sf
}

// SetListHandler sets the callback for lists that the device sends unasked,
// which it does after it has recorded a disturbance. The callback must not
// call an operation directly, but may start one in another goroutine.
func (sf *DisturbanceReader) SetListHandler(f func([]DisturbanceEntry)) *DisturbanceReader {
	sf.mu.Lock()
	sf.onList = f
	sf.mu.Unlock()
	return sf
}

// List requests the list of recorded disturbances. Many devices leave out the
// recordings that a master has already acknowledged.
func (sf *DisturbanceReader) List(ctx context.Context) ([]DisturbanceEntry, error) {
	op := &disturbanceOp{list: true}
	if err := sf.run(ctx, op, OrderRequestList); err != nil {
		return nil, err
	}
	return op.entries, nil
}

// Fetch retrieves the recording with the given fault number. When store is not
// nil it receives the recording before the device gets the final
// acknowledgement: devices usually discard a recording that was acknowledged,
// so save it there. If store fails, the recording is not acknowledged and
// Fetch returns that error. progress, which may be nil, is called with the
// number of values received and their total. Neither may call methods of the
// reader.
func (sf *DisturbanceReader) Fetch(ctx context.Context, fault uint16, store func(*Disturbance) error,
	progress func(done, total int)) (*Disturbance, error) {
	op := &disturbanceOp{fault: fault, store: store, progress: progress}
	if err := sf.run(ctx, op, OrderSelectFault); err != nil {
		return nil, err
	}
	return op.d, nil
}

// Abort ends the operation in progress with ErrDisturbanceAborted, without
// telling the device. Call it when the connection is lost.
func (sf *DisturbanceReader) Abort() {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if sf.op != nil {
		sf.op.finish(ErrDisturbanceAborted)
	}
}

func (op *disturbanceOp) finish(err error) {
	if !op.finished {
		op.finished = true
		op.done <- err
	}
}

func (sf *DisturbanceReader) run(ctx context.Context, op *disturbanceOp, order DisturbanceOrder) error {
	select {
	case sf.busy <- struct{}{}:
		defer func() { <-sf.busy }()
	case <-ctx.Done():
		return ctx.Err()
	}
	op.done, op.activity = make(chan error, 1), make(chan struct{}, 1)
	sf.mu.Lock()
	sf.op = op
	timeout := sf.timeout
	err := sf.control(TypOrderDisturbanceTransmission, order, op.fault, 0)
	sf.mu.Unlock()
	defer func() {
		sf.mu.Lock()
		sf.op = nil
		sf.mu.Unlock()
	}()
	if err != nil {
		return err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case err := <-op.done:
			return err
		case <-op.activity:
			timer.Reset(timeout)
			continue
		case <-timer.C:
			err = ErrDisturbanceNoAnswer
		case <-ctx.Done():
			err = ctx.Err()
		}
		break
	}
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if op.finished { // meanwhile, and perhaps already stored
		return <-op.done
	}
	op.finished = true
	if !op.list {
		_ = sf.control(TypOrderDisturbanceTransmission, OrderAbortData, op.fault, 0)
	}
	return err
}

// control sends an order or an acknowledgement. The caller must hold the lock.
func (sf *DisturbanceReader) control(typ TypeID, order DisturbanceOrder, fault uint16, channel byte) error {
	a, err := NewDisturbanceControlASDU(typ, sf.addr,
		DisturbanceControl{Fun: sf.fun, Order: order, FaultNumber: fault, Channel: channel})
	if err != nil {
		return err
	}
	return sf.send(a)
}

// Handle processes one received ASDU. It reports whether the ASDU belonged to
// the disturbance data of this device; otherwise the caller should continue
// with its own dispatch.
func (sf *DisturbanceReader) Handle(a *ASDU) (bool, error) {
	if a.CommonAddr != sf.addr || a.Type < TypListOfRecordedDisturbances || a.Type > TypEndDisturbanceTransmission {
		return false, nil
	}
	sf.mu.Lock()
	op := sf.op
	if op != nil {
		select {
		case op.activity <- struct{}{}:
		default:
		}
	}
	if a.Type == TypListOfRecordedDisturbances {
		list, err := a.GetDisturbanceList()
		if err != nil {
			sf.mu.Unlock()
			return true, err
		}
		sf.fun = a.Fun()
		if op != nil && op.list && !op.finished {
			op.entries = list
			op.finish(nil)
			sf.mu.Unlock()
			return true, nil
		}
		f := sf.onList
		sf.mu.Unlock()
		if f != nil {
			f(list)
		}
		return true, nil
	}
	defer sf.mu.Unlock()
	if op == nil || op.list || op.finished {
		return true, ErrDisturbanceAborted // left over from an operation given up
	}
	err := sf.step(op, a)
	if err != nil && !errors.Is(err, errOtherFault) {
		op.finish(err)
	}
	return true, err
}

// errOtherFault marks an ASDU about a recording that is not being read.
var errOtherFault = errors.New("cs103: disturbance data of another fault number")

// step handles one ASDU of a recording. An error ends the operation. The
// caller must hold the lock.
func (sf *DisturbanceReader) step(op *disturbanceOp, a *ASDU) error {
	order := func(o DisturbanceOrder, channel byte) error {
		return sf.control(TypOrderDisturbanceTransmission, o, op.fault, channel)
	}
	ack := func(ok bool, o DisturbanceOrder, channel byte) error {
		if !ok {
			o++ // the negative one follows the positive one
		}
		return sf.control(TypAckDisturbanceTransmission, o, op.fault, channel)
	}
	if op.d == nil && a.Type != TypReadyDisturbanceData && a.Type != TypEndDisturbanceTransmission {
		return errOtherFault // nothing was announced yet
	}

	switch a.Type {
	case TypReadyDisturbanceData:
		d, channels, err := a.GetDisturbanceReady()
		if err != nil {
			return err
		}
		if d.FaultNumber != op.fault {
			return errOtherFault
		}
		op.d, op.channels, op.cur, op.received = &d, channels, nil, 0
		return order(OrderRequestData, 0)

	case TypReadyDisturbanceTags:
		if fault, err := a.GetDisturbanceTagsReady(); err != nil || fault != op.fault {
			return errors.Join(err, errOtherFault)
		}
		op.d.Tags, op.badTags = nil, false
		return order(OrderRequestTags, 0)

	case TypTransmissionDisturbanceTags:
		tags, fault, err := a.GetDisturbanceTags()
		if err != nil {
			return err
		}
		if fault != op.fault {
			return errOtherFault
		}
		if op.d.Tags = append(op.d.Tags, tags...); len(op.d.Tags) > maxDisturbanceTags {
			_ = order(OrderAbortData, 0)
			return ErrDisturbanceCount
		}
		return nil

	case TypReadyDisturbanceChannel:
		c, fault, err := a.GetDisturbanceChannel()
		if err != nil {
			return err
		}
		if fault != op.fault {
			return errOtherFault
		}
		op.cur, op.bad = &c, false
		return order(OrderRequestChan, c.Channel)

	case TypTransmissionDisturbanceValues:
		v, err := a.GetDisturbanceValues()
		if err != nil {
			return err
		}
		if v.FaultNumber != op.fault || op.cur == nil || v.Channel != op.cur.Channel {
			return errOtherFault
		}
		n := len(op.cur.Values)
		if n == 0 {
			// Values count from 0; tolerate devices that count from 1.
			op.first = min(int(v.First), 1)
		}
		if int(v.First) != op.first+n || op.d.Samples > 0 && n+len(v.Values) > op.d.Samples {
			op.bad = true
			return nil
		}
		op.cur.Values = append(op.cur.Values, v.Values...)
		op.received += len(v.Values)
		if op.progress != nil {
			op.progress(op.received, max(op.received, op.channels*op.d.Samples))
		}
		return nil

	case TypEndDisturbanceTransmission:
		return sf.end(op, a, ack)
	}
	return errOtherFault
}

// end handles ASDU 31. The caller must hold the lock.
func (sf *DisturbanceReader) end(op *disturbanceOp, a *ASDU, ack func(ok bool, o DisturbanceOrder, channel byte) error) error {
	c, err := a.GetDisturbanceControl()
	if err != nil {
		return err
	}
	if c.FaultNumber != op.fault {
		return errOtherFault
	}
	if op.d == nil {
		if c.Order != EndDataByDevice {
			return errOtherFault // the end of an earlier attempt
		}
		// The device ends what it never started: it refuses the selection.
		return ErrDisturbanceUnknown
	}
	switch c.Order {
	case EndTags, EndTagsByDevice, EndTagsByMaster:
		op.badTags = c.Order != EndTags
		return ack(!op.badTags, AckTags, 0)

	case EndChannel, EndChannelByDevice, EndChannelByMaster:
		cur := op.cur
		op.cur = nil
		ok := cur != nil && !op.bad && c.Order == EndChannel && (op.d.Samples == 0 || len(cur.Values) == op.d.Samples)
		if cur != nil {
			if !ok {
				op.received -= len(cur.Values) // the device may send it again
			} else {
				op.d.Channels = append(op.d.Channels, *cur)
			}
		}
		return ack(ok, AckChannel, c.Channel)

	case EndData:
		if op.badTags || op.channels > 0 && len(op.d.Channels) != op.channels {
			return errors.Join(ErrDisturbanceIncomplete, ack(false, AckData, 0))
		}
		if op.store != nil {
			if err := op.store(op.d); err != nil {
				_ = ack(false, AckData, 0)
				return err
			}
		}
		// Received and stored, whatever becomes of the acknowledgement.
		err := ack(true, AckData, 0)
		op.finish(nil)
		if err != nil {
			return errors.Join(errOtherFault, err)
		}
		return nil

	case EndDataByDevice, EndDataByMaster:
		return ErrDisturbanceAborted
	}
	return nil
}
