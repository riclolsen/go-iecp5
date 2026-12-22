// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs101

import (
	"bytes"
	"context"
	"testing"
)

// FuzzParseFrame reads FT1.2 frames from an arbitrary byte stream.
func FuzzParseFrame(f *testing.F) {
	f.Add([]byte{StartFixed, 0x49, 1, 0x4A, 0x16}, byte(1))
	f.Add([]byte{StartVariable, 3, 3, StartVariable, 0x73, 1, 100, 0xD8, 0x16}, byte(1))
	f.Add([]byte{SingleCharAck}, byte(0))
	f.Fuzz(func(t *testing.T, stream []byte, addrSize byte) {
		ctx := context.Background()
		r := bytes.NewReader(stream)
		for r.Len() > 0 {
			before := r.Len()
			_, _ = ParseFrame(r, addrSize%3, &ctx)
			if r.Len() == before {
				break
			}
		}
	})
}
