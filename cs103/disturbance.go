// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// Transmission of disturbance data, ASDU 23 to 31.
//
//	23 list of recorded disturbances       device -> master
//	24 order                               master -> device
//	25 acknowledgement                     master -> device
//	26 ready for a disturbance             device -> master
//	27 ready for a channel                 device -> master
//	28 ready for tags                      device -> master
//	29 tags                                device -> master
//	30 disturbance values                  device -> master
//	31 end of transmission                 device -> master
//
// DisturbanceReader runs the procedure for a master, DisturbanceRecorder for a
// device. The builders and getters below serve programs that run it themselves.

// Errors of the disturbance data transmission.
var (
	ErrDisturbanceNoAnswer   = errors.New("cs103: no answer to the disturbance data order")
	ErrDisturbanceAborted    = errors.New("cs103: disturbance data transmission aborted")
	ErrDisturbanceIncomplete = errors.New("cs103: disturbance data incomplete")
	ErrDisturbanceUnknown    = errors.New("cs103: the device has no such disturbance")
	ErrDisturbanceCount      = errors.New("cs103: too many elements for one disturbance data ASDU")
)

// Limits of the disturbance data ASDUs.
const (
	// DisturbanceListMax is the number of disturbances an ASDU 23 lists.
	DisturbanceListMax = 8
	// DisturbanceTagsMax is the number of tags an ASDU 29 can carry.
	DisturbanceTagsMax = (ASDUSizeMax - identifierSize - 7) / 3
	// DisturbanceValuesMax is the number of values an ASDU 30 can carry.
	DisturbanceValuesMax = (ASDUSizeMax - identifierSize - 10) / 2

	// tovInstantaneous is the only type of disturbance values the standard
	// defines: instantaneous values.
	tovInstantaneous = 1
)

// DisturbanceOrder is the type of order (TOO) of ASDU 24, 25 and 31.
type DisturbanceOrder byte

// Types of order.
const (
	// ASDU 24, orders of the master.
	OrderSelectFault   DisturbanceOrder = 1
	OrderRequestData   DisturbanceOrder = 2
	OrderAbortData     DisturbanceOrder = 3
	OrderRequestChan   DisturbanceOrder = 8
	OrderAbortChan     DisturbanceOrder = 9
	OrderRequestTags   DisturbanceOrder = 16
	OrderAbortTags     DisturbanceOrder = 17
	OrderRequestList   DisturbanceOrder = 24
	EndData            DisturbanceOrder = 32 // ASDU 31: end, not aborted
	EndDataByMaster    DisturbanceOrder = 33 // aborted by the master
	EndDataByDevice    DisturbanceOrder = 34 // aborted by the device
	EndChannel         DisturbanceOrder = 35
	EndChannelByMaster DisturbanceOrder = 36
	EndChannelByDevice DisturbanceOrder = 37
	EndTags            DisturbanceOrder = 38
	EndTagsByMaster    DisturbanceOrder = 39
	EndTagsByDevice    DisturbanceOrder = 40
	AckData            DisturbanceOrder = 64 // ASDU 25: received
	NackData           DisturbanceOrder = 65 // not received
	AckChannel         DisturbanceOrder = 66
	NackChannel        DisturbanceOrder = 67
	AckTags            DisturbanceOrder = 68
	NackTags           DisturbanceOrder = 69
)

// Actual channel (ACC) numbers. From 64 on they are private.
const (
	ChannelGlobal byte = 0
	ChannelIL1    byte = 1
	ChannelIL2    byte = 2
	ChannelIL3    byte = 3
	ChannelIN     byte = 4
	ChannelVL1E   byte = 5
	ChannelVL2E   byte = 6
	ChannelVL3E   byte = 7
	ChannelVEN    byte = 8
)

// DisturbanceEntry is one line of the list of recorded disturbances.
type DisturbanceEntry struct {
	FaultNumber  uint16 // FAN, identifies the recording in the orders
	Trip         bool   // the device tripped during the fault
	Transmitting bool   // the data is being transmitted
	Test         bool   // recorded in test mode
	OtherEvent   bool   // recording started by something else than a pick-up
	Time         time.Time
}

// DisturbanceTag is a change of a recorded binary signal.
type DisturbanceTag struct {
	Position uint16 // TAP, number of the sample at which it changed
	Fun      byte
	Inf      byte
	State    DPI
}

// DisturbanceChannel is a recorded analog signal.
type DisturbanceChannel struct {
	Channel        byte    // ACC, see the Channel constants
	RatedPrimary   float32 // RPV
	RatedSecondary float32 // RSV
	Reference      float32 // RFA, reference factor
	// Values are the samples as sent (SDV): fractions of 32768.
	Values []int16
}

// Factor converts Values to primary quantities: the reference factor gives the
// secondary one, and the ratio of the rated values the primary one. Without
// usable rated values it converts to secondary quantities.
//
// The standard leaves room for interpretation here, and devices make use of
// it. Compare a recording with the display of the relay before relying on it.
func (c *DisturbanceChannel) Factor() float64 {
	f := float64(c.Reference) / 32768
	if ratio := float64(c.RatedPrimary) / float64(c.RatedSecondary); ratio != 0 && !math.IsNaN(ratio) && !math.IsInf(ratio, 0) {
		f *= ratio
	}
	return f
}

// Disturbance is a disturbance recording.
type Disturbance struct {
	Fun         byte
	FaultNumber uint16        // FAN
	GridFaults  uint16        // NOF, number of the grid fault
	Samples     int           // NOE, values per channel
	Interval    time.Duration // INT, between two samples; whole microseconds
	// Time is the time of ASDU 26, which has no date: a reader takes today or
	// yesterday. DisturbanceEntry.Time has the date of the recording.
	Time     time.Time
	Channels []DisturbanceChannel
	Tags     []DisturbanceTag
}

// DisturbanceControl is the content of ASDU 24, 25 and 31.
type DisturbanceControl struct {
	Fun         byte
	Order       DisturbanceOrder
	FaultNumber uint16
	Channel     byte // for orders about a channel
}

func disturbanceASDU(typ TypeID, commonAddr, fun byte) *ASDU {
	return NewASDU(typ, vsqOne(), CauseDisturbanceData, commonAddr).AppendBytes(fun, 0)
}

func (a *ASDU) appendUint16(v uint16) *ASDU {
	a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, v)
	return a
}

// NewDisturbanceListASDU builds an ASDU 23, the list of recorded disturbances.
func NewDisturbanceListASDU(commonAddr, fun byte, list []DisturbanceEntry) (*ASDU, error) {
	if len(list) > DisturbanceListMax {
		return nil, ErrDisturbanceCount
	}
	a := NewASDU(TypListOfRecordedDisturbances, asdu.VariableStruct{Number: byte(len(list))}, CauseDisturbanceData, commonAddr)
	a.AppendBytes(fun, 0)
	for _, e := range list {
		var sof byte
		for i, b := range []bool{e.Trip, e.Transmitting, e.Test, e.OtherEvent} {
			if b {
				sof |= 1 << i
			}
		}
		a.appendUint16(e.FaultNumber).AppendBytes(sof)
		a.AppendBytes(asdu.CP56Time2a(e.Time, time.UTC)...)
	}
	return a, nil
}

// NewDisturbanceControlASDU builds an ASDU 24 (order), 25 (acknowledgement) or
// 31 (end of transmission).
func NewDisturbanceControlASDU(typ TypeID, commonAddr byte, c DisturbanceControl) (*ASDU, error) {
	switch typ {
	case TypOrderDisturbanceTransmission, TypAckDisturbanceTransmission, TypEndDisturbanceTransmission:
	default:
		return nil, ErrTypeIDNotMatch
	}
	a := disturbanceASDU(typ, commonAddr, c.Fun)
	a.AppendBytes(byte(c.Order), tovInstantaneous).appendUint16(c.FaultNumber)
	return a.AppendBytes(c.Channel), nil
}

// NewDisturbanceReadyASDU builds an ASDU 26, which describes the recording.
func NewDisturbanceReadyASDU(commonAddr byte, d *Disturbance) (*ASDU, error) {
	interval := d.Interval / time.Microsecond
	if len(d.Channels) > 255 || d.Samples < 0 || d.Samples > 65535 || interval < 0 || interval > 65535 {
		return nil, ErrDisturbanceCount
	}
	a := disturbanceASDU(TypReadyDisturbanceData, commonAddr, d.Fun)
	a.AppendBytes(0, tovInstantaneous).appendUint16(d.FaultNumber).appendUint16(d.GridFaults)
	a.AppendBytes(byte(len(d.Channels))).appendUint16(uint16(d.Samples)).appendUint16(uint16(interval))
	return a.AppendBytes(CP32Time2a(d.Time, time.UTC)...), nil
}

// NewDisturbanceChannelASDU builds an ASDU 27, which describes a channel.
func NewDisturbanceChannelASDU(commonAddr, fun byte, fault uint16, c *DisturbanceChannel) *ASDU {
	a := disturbanceASDU(TypReadyDisturbanceChannel, commonAddr, fun)
	a.AppendBytes(0, tovInstantaneous).appendUint16(fault).AppendBytes(c.Channel)
	for _, f := range []float32{c.RatedPrimary, c.RatedSecondary, c.Reference} {
		a.InfoObj = binary.LittleEndian.AppendUint32(a.InfoObj, math.Float32bits(f))
	}
	return a
}

// NewDisturbanceTagsReadyASDU builds an ASDU 28, which announces the tags.
func NewDisturbanceTagsReadyASDU(commonAddr, fun byte, fault uint16) *ASDU {
	return disturbanceASDU(TypReadyDisturbanceTags, commonAddr, fun).AppendBytes(0, 0).appendUint16(fault)
}

// NewDisturbanceTagsASDU builds an ASDU 29 with tags of one position.
func NewDisturbanceTagsASDU(commonAddr, fun byte, fault, position uint16, tags []DisturbanceTag) (*ASDU, error) {
	if len(tags) > DisturbanceTagsMax {
		return nil, ErrDisturbanceCount
	}
	a := disturbanceASDU(TypTransmissionDisturbanceTags, commonAddr, fun)
	a.appendUint16(fault).AppendBytes(byte(len(tags))).appendUint16(position)
	for _, t := range tags {
		a.AppendBytes(t.Fun, t.Inf, byte(t.State&3))
	}
	return a, nil
}

// NewDisturbanceValuesASDU builds an ASDU 30. first is the number of the first
// of the values in the channel, counted from 0.
func NewDisturbanceValuesASDU(commonAddr, fun byte, fault uint16, channel byte, first uint16, values []int16) (*ASDU, error) {
	if len(values) > DisturbanceValuesMax {
		return nil, ErrDisturbanceCount
	}
	a := disturbanceASDU(TypTransmissionDisturbanceValues, commonAddr, fun)
	a.AppendBytes(0, tovInstantaneous).appendUint16(fault)
	a.AppendBytes(channel, byte(len(values))).appendUint16(first)
	for _, v := range values {
		a.appendUint16(uint16(v))
	}
	return a, nil
}

// payload checks the type and returns the octets after FUN and INF.
func (a *ASDU) payload(need int, types ...TypeID) ([]byte, error) {
	for _, t := range types {
		if a.Type == t {
			if len(a.InfoObj) < 2+need {
				return nil, io.ErrUnexpectedEOF
			}
			return a.InfoObj[2:], nil
		}
	}
	return nil, ErrTypeIDNotMatch
}

// GetDisturbanceList decodes ASDU 23. The list may be empty.
func (a *ASDU) GetDisturbanceList() ([]DisturbanceEntry, error) {
	n := int(a.Variable.Number)
	b, err := a.payload(10*n, TypListOfRecordedDisturbances)
	if err != nil {
		return nil, err
	}
	out := make([]DisturbanceEntry, 0, n)
	for ; n > 0; n-- {
		out = append(out, DisturbanceEntry{
			FaultNumber:  binary.LittleEndian.Uint16(b),
			Trip:         b[2]&1 != 0,
			Transmitting: b[2]&2 != 0,
			Test:         b[2]&4 != 0,
			OtherEvent:   b[2]&8 != 0,
			Time:         asdu.ParseCP56Time2a(b[3:10], time.UTC),
		})
		b = b[10:]
	}
	return out, nil
}

// GetDisturbanceControl decodes ASDU 24, 25 or 31.
func (a *ASDU) GetDisturbanceControl() (DisturbanceControl, error) {
	b, err := a.payload(5, TypOrderDisturbanceTransmission, TypAckDisturbanceTransmission, TypEndDisturbanceTransmission)
	if err != nil {
		return DisturbanceControl{}, err
	}
	return DisturbanceControl{Fun: a.Fun(), Order: DisturbanceOrder(b[0]),
		FaultNumber: binary.LittleEndian.Uint16(b[2:]), Channel: b[4]}, nil
}

// GetDisturbanceReady decodes ASDU 26 and also returns the number of channels
// that follow.
func (a *ASDU) GetDisturbanceReady() (d Disturbance, channels int, err error) {
	b, err := a.payload(15, TypReadyDisturbanceData)
	if err != nil {
		return d, 0, err
	}
	u := func(i int) uint16 { return binary.LittleEndian.Uint16(b[i:]) }
	return Disturbance{Fun: a.Fun(), FaultNumber: u(2), GridFaults: u(4), Samples: int(u(7)),
		Interval: time.Duration(u(9)) * time.Microsecond, Time: ParseCP32Time2a(b[11:], time.UTC)}, int(b[6]), nil
}

// GetDisturbanceChannel decodes ASDU 27: a channel without its values, and the
// fault number.
func (a *ASDU) GetDisturbanceChannel() (DisturbanceChannel, uint16, error) {
	b, err := a.payload(17, TypReadyDisturbanceChannel)
	if err != nil {
		return DisturbanceChannel{}, 0, err
	}
	f := func(i int) float32 { return math.Float32frombits(binary.LittleEndian.Uint32(b[i:])) }
	return DisturbanceChannel{Channel: b[4], RatedPrimary: f(5), RatedSecondary: f(9), Reference: f(13)},
		binary.LittleEndian.Uint16(b[2:]), nil
}

// GetDisturbanceTagsReady decodes ASDU 28 and returns the fault number.
func (a *ASDU) GetDisturbanceTagsReady() (uint16, error) {
	b, err := a.payload(4, TypReadyDisturbanceTags)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(b[2:]), nil
}

// GetDisturbanceTags decodes ASDU 29 and returns the tags and the fault number.
func (a *ASDU) GetDisturbanceTags() ([]DisturbanceTag, uint16, error) {
	b, err := a.payload(5, TypTransmissionDisturbanceTags)
	if err != nil {
		return nil, 0, err
	}
	n, pos := int(b[2]), binary.LittleEndian.Uint16(b[3:])
	fault := binary.LittleEndian.Uint16(b)
	if b = b[5:]; len(b) < 3*n {
		return nil, 0, io.ErrUnexpectedEOF
	}
	out := make([]DisturbanceTag, n)
	for i := range out {
		out[i] = DisturbanceTag{Position: pos, Fun: b[3*i], Inf: b[3*i+1], State: DPI(b[3*i+2] & 3)}
	}
	return out, fault, nil
}

// DisturbanceValues is the content of ASDU 30.
type DisturbanceValues struct {
	FaultNumber uint16
	Channel     byte
	First       uint16 // NFE, number of the first value
	Values      []int16
}

// GetDisturbanceValues decodes ASDU 30.
func (a *ASDU) GetDisturbanceValues() (DisturbanceValues, error) {
	b, err := a.payload(8, TypTransmissionDisturbanceValues)
	if err != nil {
		return DisturbanceValues{}, err
	}
	out := DisturbanceValues{FaultNumber: binary.LittleEndian.Uint16(b[2:]), Channel: b[4],
		First: binary.LittleEndian.Uint16(b[6:]), Values: make([]int16, b[5])}
	if b = b[8:]; len(b) < 2*len(out.Values) {
		return DisturbanceValues{}, io.ErrUnexpectedEOF
	}
	for i := range out.Values {
		out.Values[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out, nil
}

func (o DisturbanceOrder) String() string { return fmt.Sprintf("TOO<%d>", byte(o)) }
