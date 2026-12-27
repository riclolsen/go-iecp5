// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import "testing"

// FuzzUnmarshalBinary decodes arbitrary octets as an ASDU and runs the typed
// decoders over what was accepted.
func FuzzUnmarshalBinary(f *testing.F) {
	f.Add([]byte{byte(TypTimeTagged), 0x81, 1, 1, 128, 1, 2, 0, 0, 1, 2, 3})
	f.Add([]byte{byte(TypMeasurandsII), 0x81, 2, 1, 128, 148, 1, 2})
	f.Add([]byte{byte(TypListOfRecordedDisturbances), 1, 31, 1, 128, 0, 1, 0, 1, 0, 0, 0, 0, 1, 1, 26})
	f.Add([]byte{byte(TypTransmissionDisturbanceTags), 0x81, 31, 1, 128, 0, 1, 0, 1, 0, 0, 128, 68, 2})
	f.Add([]byte{byte(TypTransmissionDisturbanceValues), 0x81, 31, 1, 128, 0, 0, 1, 1, 0, 1, 1, 0, 0, 5, 6})
	f.Fuzz(func(t *testing.T, raw []byte) {
		a := new(ASDU)
		if a.UnmarshalBinary(raw) != nil {
			return
		}
		_ = a.String()
		_, _ = a.GetTimeTagged()
		_, _ = a.GetMeasurands()
		_, _ = a.GetIdentification()
		_, _ = a.GetGITermination()
		_, _ = a.GetDisturbanceList()
		_, _ = a.GetDisturbanceControl()
		_, _, _ = a.GetDisturbanceReady()
		_, _, _ = a.GetDisturbanceChannel()
		_, _ = a.GetDisturbanceTagsReady()
		_, _, _ = a.GetDisturbanceTags()
		_, _ = a.GetDisturbanceValues()
	})
}
