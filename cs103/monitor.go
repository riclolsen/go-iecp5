// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import (
	"encoding/binary"
	"math"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

// Limits of the monitor-direction ASDUs.
const (
	// MeasurandsIMax is the number of values an ASDU 3 can carry.
	MeasurandsIMax = 4
	// MeasurandsIIMax is the number of values an ASDU 9 can carry.
	MeasurandsIIMax = 9

	measurandMin = -4096
	measurandMax = 4095

	identTextLen  = 8
	identExtraLen = 4
)

// NewMeasurand converts a fraction of full scale, in [-1, 1), to a measurand.
// A value outside that range is limited to it and flagged as overflow; NaN is
// flagged as invalid.
func NewMeasurand(v float64) Measurand {
	if math.IsNaN(v) {
		return Measurand{Invalid: true}
	}
	switch r := math.Round(v * 4096); {
	case r > measurandMax:
		// Full scale itself is one step past the largest value: that is
		// rounding, not an overflow.
		return Measurand{Val: measurandMax, Overflow: v > 1}
	case r < measurandMin:
		return Measurand{Val: measurandMin, Overflow: true}
	default:
		return Measurand{Val: int16(r)}
	}
}

// --- monitor-direction ASDU builders ---

// NewTimeTaggedASDU builds an ASDU 1 (time-tagged message). RelativeTime and
// FaultNumber are not carried by this type. A zero Time is sent as invalid.
func NewTimeTaggedASDU(commonAddr byte, cause Cause, info TimeTaggedInfo) *ASDU {
	a := NewASDU(TypTimeTagged, vsqOne(), cause, commonAddr)
	a.AppendBytes(info.Fun, info.Inf, byte(info.Dpi&0x03))
	a.AppendBytes(CP32Time2a(info.Time, time.UTC)...)
	return a.AppendBytes(info.Sin)
}

// NewTimeTaggedRelASDU builds an ASDU 2 (time-tagged message with relative
// time), used for the events of a fault. A zero Time is sent as invalid.
func NewTimeTaggedRelASDU(commonAddr byte, cause Cause, info TimeTaggedInfo) *ASDU {
	a := NewASDU(TypTimeTaggedRel, vsqOne(), cause, commonAddr)
	a.AppendBytes(info.Fun, info.Inf, byte(info.Dpi&0x03))
	a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, info.RelativeTime)
	a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, info.FaultNumber)
	a.AppendBytes(CP32Time2a(info.Time, time.UTC)...)
	return a.AppendBytes(info.Sin)
}

// NewMeasurandsASDU builds an ASDU 3 (typ TypMeasurandsI, up to 4 values) or an
// ASDU 9 (typ TypMeasurandsII, up to 9 values).
func NewMeasurandsASDU(typ TypeID, commonAddr byte, cause Cause, info MeasurandsInfo) (*ASDU, error) {
	limit := MeasurandsIMax
	switch typ {
	case TypMeasurandsI:
	case TypMeasurandsII:
		limit = MeasurandsIIMax
	default:
		return nil, ErrTypeIDNotMatch
	}
	if n := len(info.Values); n == 0 || n > limit {
		return nil, ErrMeasurandCount
	}
	// Unlike the other types, measurands are sent with SQ=0, although one FUN
	// and INF covers all of them. Masters refuse them otherwise.
	a := NewASDU(typ, asdu.VariableStruct{Number: byte(len(info.Values))}, cause, commonAddr)
	a.AppendBytes(info.Fun, info.Inf)
	for _, m := range info.Values {
		if m.Val < measurandMin || m.Val > measurandMax {
			return nil, ErrMeasurandRange
		}
		a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, m.Value())
	}
	return a, nil
}

// NewTimeTaggedMeasurandsASDU builds an ASDU 4 (time-tagged measurands with
// relative time), which carries the fault location. A zero Time is sent as
// invalid.
func NewTimeTaggedMeasurandsASDU(commonAddr byte, cause Cause, info TimeTaggedMeasurandsInfo) *ASDU {
	a := NewASDU(TypTimeTaggedMeasurands, vsqOne(), cause, commonAddr)
	a.AppendBytes(info.Fun, info.Inf)
	a.InfoObj = binary.LittleEndian.AppendUint32(a.InfoObj, math.Float32bits(info.Value))
	a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, info.RelativeTime)
	a.InfoObj = binary.LittleEndian.AppendUint16(a.InfoObj, info.FaultNumber)
	return a.AppendBytes(CP32Time2a(info.Time, time.UTC)...)
}

// NewIdentificationASDU builds an ASDU 5 (identification message). The text is
// padded with spaces to 8 characters and Extra with zeros to 4 octets.
func NewIdentificationASDU(commonAddr byte, cause Cause, info IdentificationInfo) (*ASDU, error) {
	if len(info.ASCII) > identTextLen || len(info.Extra) > identExtraLen {
		return nil, ErrIdentification
	}
	for i := 0; i < len(info.ASCII); i++ {
		if info.ASCII[i] > 0x7f {
			return nil, ErrIdentification
		}
	}
	text := []byte("        ")
	copy(text, info.ASCII)
	extra := make([]byte, identExtraLen)
	copy(extra, info.Extra)

	a := NewASDU(TypIdentification, vsqOne(), cause, commonAddr)
	a.AppendBytes(info.Fun, info.Inf, info.Col)
	return a.AppendBytes(text...).AppendBytes(extra...), nil
}

// NewGITerminationASDU builds an ASDU 8 (termination of general interrogation)
// with the scan number of the request it completes.
func NewGITerminationASDU(commonAddr, scn byte) *ASDU {
	a := NewASDU(TypGITermination, vsqOne(), CauseGITermination, commonAddr)
	return a.AppendBytes(FunGlobal, 0, scn)
}
