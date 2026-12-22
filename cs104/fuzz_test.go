// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs104

import "testing"

// FuzzParseAPDU feeds arbitrary octets to the APCI parser.
func FuzzParseAPDU(f *testing.F) {
	f.Add([]byte{startFrame, 4, 0x07, 0, 0, 0})
	f.Add([]byte{startFrame, 4, 0x01, 0, 2, 0})
	f.Add([]byte{startFrame, 14, 0, 0, 0, 0, 100, 1, 6, 0, 1, 0, 0, 0, 0, 20})
	f.Fuzz(func(t *testing.T, apdu []byte) {
		_, _, _ = parse(apdu)
	})
}
