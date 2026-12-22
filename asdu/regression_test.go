// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package asdu

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestTimeThatCannotBeEncodedIsMarkedInvalid(t *testing.T) {
	for _, tm := range []time.Time{{}, time.Date(1999, 12, 31, 0, 0, 0, 0, time.UTC),
		time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)} {
		b := CP56Time2a(tm, time.UTC)
		if b[2]&0x80 == 0 || !ParseCP56Time2a(b, time.UTC).IsZero() {
			t.Errorf("CP56Time2a(%v) = % x", tm, b)
		}
	}
	if b := CP24Time2a(time.Time{}, time.UTC); b[2]&0x80 == 0 {
		t.Errorf("CP24Time2a(zero) = % x", b)
	}
}

func TestMarshalJSONOfNotANumber(t *testing.T) {
	a := NewASDU(ParamsWide, Identifier{Type: M_ME_NC_1, Variable: VariableStruct{Number: 1},
		Coa: CauseOfTransmission{Cause: Spontaneous}, CommonAddr: 1})
	if err := a.AppendInfoObjAddr(1); err != nil {
		t.Fatal(err)
	}
	a.AppendFloat32(float32(math.NaN())).AppendBytes(0)
	b, err := json.Marshal(a)
	if err != nil || !strings.Contains(string(b), `"NaN"`) {
		t.Errorf("json = %s, %v", b, err)
	}
}

func TestSequenceOfNoElementsIsRefused(t *testing.T) {
	a := NewEmptyASDU(ParamsWide)
	if err := a.UnmarshalBinary([]byte{byte(C_SE_NA_1), 0x80, 6, 0, 1, 0, 1, 0, 0}); err == nil {
		t.Error("accepted")
	}
}
