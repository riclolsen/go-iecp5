// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package asdu

import (
	"encoding/json"
	"testing"
)

// FuzzUnmarshalBinary decodes arbitrary octets as an ASDU and renders what was
// accepted, which runs every information object decoder.
func FuzzUnmarshalBinary(f *testing.F) {
	f.Add([]byte{byte(M_SP_NA_1), 1, 3, 0, 1, 0, 1, 0, 0, 1})
	f.Add([]byte{byte(M_ME_NC_1), 1, 3, 0, 1, 0, 1, 0, 0, 0, 0, 0xC0, 0x7F, 0})
	f.Add([]byte{byte(M_EP_TF_1), 0x81, 3, 0, 1, 0, 1, 0, 0})
	f.Add([]byte{byte(F_DR_TA_1), 2, 5, 0, 1, 0, 1, 0, 0})
	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, p := range []*Params{ParamsWide, ParamsNarrow, ParamsStandard101} {
			a := NewEmptyASDU(p)
			if a.UnmarshalBinary(raw) != nil {
				continue
			}
			_ = a.String()
			if _, err := json.Marshal(a); err != nil {
				t.Errorf("MarshalJSON of % x: %v", raw, err)
			}
		}
	})
}
