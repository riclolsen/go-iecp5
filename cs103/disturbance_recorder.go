// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// maxChannelTries is how often a channel the master refuses is sent.
const maxChannelTries = 3

// DisturbanceRecorder offers the disturbance recordings of a device and sends
// them on request. It keeps the latest DisturbanceListMax ones and forgets one
// when the master has acknowledged it.
//
// Pass the ASDUs that arrive at ASDUHandler to Handle.
type DisturbanceRecorder struct {
	srv *Server
	fun byte

	mu   sync.Mutex
	recs []recording
	cur  *Disturbance // being sent
	next int          // index of the channel being sent
	// tries counts the transmissions of that channel.
	tries  int
	cancel context.CancelFunc // stops the stream of tags or values
}

type recording struct {
	entry DisturbanceEntry
	d     *Disturbance
}

// NewDisturbanceRecorder returns the recorder of a device. fun is the function
// type of its ASDUs.
func NewDisturbanceRecorder(srv *Server, fun byte) *DisturbanceRecorder {
	return &DisturbanceRecorder{srv: srv, fun: fun}
}

// Add offers a recording and sends the new list to the master. The fault
// number and, if the entry has none, the time are taken from the recording,
// which must not be changed afterwards. Without a connection the master learns
// of it when it asks for the list.
func (sf *DisturbanceRecorder) Add(entry DisturbanceEntry, d *Disturbance) error {
	for _, c := range d.Channels {
		if len(c.Values) != d.Samples {
			return ErrDisturbanceIncomplete
		}
	}
	if _, err := NewDisturbanceReadyASDU(0, d); err != nil {
		return err
	}
	entry.FaultNumber = d.FaultNumber
	if entry.Time.IsZero() {
		entry.Time = d.Time
	}
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.drop(d.FaultNumber)
	sf.recs = append(sf.recs, recording{entry, d})
	if n := len(sf.recs) - DisturbanceListMax; n > 0 {
		sf.recs = append([]recording(nil), sf.recs[n:]...)
	}
	if err := sf.sendList(); err != nil && !errors.Is(err, ErrUseClosedConnection) {
		return err
	}
	return nil
}

// drop forgets a recording. The caller must hold the lock.
func (sf *DisturbanceRecorder) drop(fault uint16) {
	kept := sf.recs[:0:0]
	for _, r := range sf.recs {
		if r.d.FaultNumber != fault {
			kept = append(kept, r)
		}
	}
	sf.recs = kept
}

func (sf *DisturbanceRecorder) sendList() error {
	list := make([]DisturbanceEntry, len(sf.recs))
	for i, r := range sf.recs {
		list[i] = r.entry
		list[i].Transmitting = r.d == sf.cur
	}
	a, err := NewDisturbanceListASDU(sf.srv.config.LinkAddress, sf.fun, list)
	if err != nil {
		return err
	}
	return sf.srv.Send(a)
}

// Handle processes one received ASDU. It reports whether the ASDU was an order
// or an acknowledgement for disturbance data.
func (sf *DisturbanceRecorder) Handle(a *ASDU) (bool, error) {
	if a.Type != TypOrderDisturbanceTransmission && a.Type != TypAckDisturbanceTransmission {
		return false, nil
	}
	c, err := a.GetDisturbanceControl()
	if err != nil {
		return true, err
	}
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return true, sf.step(c)
}

// step handles one order or acknowledgement. The caller must hold the lock.
func (sf *DisturbanceRecorder) step(c DisturbanceControl) error {
	switch c.Order {
	case OrderRequestList:
		return sf.sendList()
	case OrderSelectFault:
		sf.stop()
		sf.cur = nil
		for _, r := range sf.recs {
			if r.d.FaultNumber == c.FaultNumber {
				a, err := NewDisturbanceReadyASDU(sf.srv.config.LinkAddress, r.d)
				if err != nil {
					return err
				}
				sf.cur, sf.next, sf.tries = r.d, -1, 0
				a.InfoObj[0] = sf.fun
				return sf.srv.Send(a)
			}
		}
		return errors.Join(ErrDisturbanceUnknown, sf.end(EndDataByDevice, c.FaultNumber, 0))
	}

	if sf.cur == nil || c.FaultNumber != sf.cur.FaultNumber {
		return ErrDisturbanceUnknown
	}
	addr, fault := sf.srv.config.LinkAddress, sf.cur.FaultNumber
	switch c.Order {
	case OrderRequestData:
		if len(sf.cur.Tags) > 0 {
			return sf.srv.Send(NewDisturbanceTagsReadyASDU(addr, sf.fun, fault))
		}
		return sf.nextChannel()
	case OrderRequestTags:
		return sf.stream(tagASDUs(addr, sf.fun, sf.cur), EndTags, 0)
	case AckTags, NackTags:
		return sf.nextChannel()
	case OrderRequestChan:
		if sf.next < 0 || sf.next >= len(sf.cur.Channels) || sf.cur.Channels[sf.next].Channel != c.Channel {
			return ErrDisturbanceUnknown
		}
		return sf.stream(valueASDUs(addr, sf.fun, sf.cur, sf.next), EndChannel, c.Channel)
	case NackChannel:
		if sf.next >= 0 && sf.tries < maxChannelTries {
			sf.next-- // send it again
			tries := sf.tries
			err := sf.nextChannel()
			sf.tries = tries + 1
			return err
		}
		return sf.nextChannel()
	case AckChannel:
		return sf.nextChannel()
	case AckData:
		sf.stop()
		sf.cur = nil
		sf.drop(fault)
		return sf.sendList()
	case NackData:
		sf.stop()
		sf.cur = nil
		return nil
	case OrderAbortData:
		sf.stop()
		sf.cur = nil
		return sf.end(EndDataByMaster, fault, 0)
	case OrderAbortChan:
		sf.stop()
		return sf.end(EndChannelByMaster, fault, c.Channel)
	case OrderAbortTags:
		sf.stop()
		return sf.end(EndTagsByMaster, fault, 0)
	}
	return nil
}

// nextChannel announces the next channel, or the end. The caller must hold the
// lock.
func (sf *DisturbanceRecorder) nextChannel() error {
	sf.stop()
	sf.next++
	sf.tries = 1
	if sf.next >= len(sf.cur.Channels) {
		return sf.end(EndData, sf.cur.FaultNumber, 0)
	}
	return sf.srv.Send(NewDisturbanceChannelASDU(sf.srv.config.LinkAddress, sf.fun, sf.cur.FaultNumber, &sf.cur.Channels[sf.next]))
}

func (sf *DisturbanceRecorder) end(order DisturbanceOrder, fault uint16, channel byte) error {
	a, err := NewDisturbanceControlASDU(TypEndDisturbanceTransmission, sf.srv.config.LinkAddress,
		DisturbanceControl{Fun: sf.fun, Order: order, FaultNumber: fault, Channel: channel})
	if err != nil {
		return err
	}
	return sf.srv.Send(a)
}

// stop ends the stream in progress. The caller must hold the lock.
func (sf *DisturbanceRecorder) stop() {
	if sf.cancel != nil {
		sf.cancel()
		sf.cancel = nil
	}
}

// stream sends ASDUs and the end that follows them. It leaves the lock free
// and waits while the send buffer is full, so that the master can abort. The
// caller must hold the lock.
func (sf *DisturbanceRecorder) stream(next func() *ASDU, end DisturbanceOrder, channel byte) error {
	sf.stop()
	ctx, cancel := context.WithCancel(context.Background())
	sf.cancel = cancel
	fault := sf.cur.FaultNumber
	go func() {
		defer cancel()
		for a := next(); ; a = next() {
			for {
				sf.mu.Lock()
				if ctx.Err() != nil {
					sf.mu.Unlock()
					return
				}
				var err error
				if a == nil {
					err = sf.end(end, fault, channel)
				} else {
					err = sf.srv.sendBulk(a)
				}
				sf.mu.Unlock()
				if err == nil {
					break
				}
				if !errors.Is(err, ErrSendQueueFull) {
					return // connection lost; the master selects it again
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
			if a == nil {
				return
			}
		}
	}()
	return nil
}

// tagASDUs returns the ASDU 29 of a recording one by one, then nil.
func tagASDUs(addr, fun byte, d *Disturbance) func() *ASDU {
	tags := append([]DisturbanceTag(nil), d.Tags...)
	sort.SliceStable(tags, func(i, j int) bool { return tags[i].Position < tags[j].Position })
	return func() *ASDU {
		n := 0
		for n < len(tags) && n < DisturbanceTagsMax && tags[n].Position == tags[0].Position {
			n++
		}
		if n == 0 {
			return nil
		}
		a, _ := NewDisturbanceTagsASDU(addr, fun, d.FaultNumber, tags[0].Position, tags[:n])
		tags = tags[n:]
		return a
	}
}

// valuesPerASDU is the number of values sent in one ASDU 30. More would fit,
// but the standard speaks of up to 25.
const valuesPerASDU = 25

// valueASDUs returns the ASDU 30 of a channel one by one, then nil.
func valueASDUs(addr, fun byte, d *Disturbance, channel int) func() *ASDU {
	c := &d.Channels[channel]
	first := 0
	return func() *ASDU {
		n := min(valuesPerASDU, len(c.Values)-first)
		if n <= 0 {
			return nil
		}
		a, _ := NewDisturbanceValuesASDU(addr, fun, d.FaultNumber, c.Channel, uint16(first), c.Values[first:first+n])
		first += n
		return a
	}
}
