// Copyright 2020 thinkgos (thinkgo@aliyun.com).  All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package asdu

import (
	"encoding/binary"
	"time"
)

// CP56Time2a , CP24Time2a, CP16Time2a
// |         Milliseconds(D7--D0)        | Milliseconds = 0-59999
// |         Milliseconds(D15--D8)       |
// | IV(D7)   RES1(D6)  Minutes(D5--D0)  | Minutes = 1-59, IV = invalid,0 = valid, 1 = invalid
// | SU(D7)   RES2(D6-D5)  Hours(D4--D0) | Hours = 0-23, SU = summer Time,0 = standard time, 1 = summer time,
// | DayOfWeek(D7--D5) DayOfMonth(D4--D0)| DayOfMonth = 1-31  DayOfWeek = 1-7
// | RES3(D7--D4)        Months(D3--D0)  | Months = 1-12
// | RES4(D7)            Year(D6--D0)    | Year = 0-99

// CP56Time2a time to CP56Time2a
//
// The zero time, and a time outside the years 2000 to 2099 that the format
// can carry, is encoded with the IV (invalid) bit set and nothing else.
func CP56Time2a(t time.Time, loc *time.Location) []byte {
	if loc == nil {
		loc = time.UTC
	}
	ts := t.In(loc)
	if t.IsZero() || ts.Year() < 2000 || ts.Year() > 2099 {
		return []byte{0, 0, 0x80, 0, 0, 0, 0}
	}
	msec := ts.Nanosecond()/int(time.Millisecond) + ts.Second()*1000
	// IEC 60870-5-4 day of week: 1 = Monday .. 7 = Sunday (0 = not used).
	// Go's Weekday has Sunday = 0, so map it to 7.
	dow := byte(ts.Weekday())
	if dow == 0 {
		dow = 7
	}
	return []byte{byte(msec), byte(msec >> 8), byte(ts.Minute()) | ivBit(t), summerTimeHour(ts),
		dow<<5 | byte(ts.Day()), byte(ts.Month()), byte(ts.Year() - 2000)}
}

// The IV (invalid) bit of a binary time. A time read with IV set keeps its value and carries the
// mark (one nanosecond past the millisecond, which the binary times cannot hold); a time carrying the
// mark is encoded with IV set. Before, a time with IV set was decoded as no time at all.
const timeInvalidMark = 1

// MarkTimeInvalid returns t (to the millisecond) marked as an invalid time.
func MarkTimeInvalid(t time.Time) time.Time {
	return t.Truncate(time.Millisecond).Add(timeInvalidMark)
}

// IsTimeInvalid reports whether t carries the invalid-time mark.
func IsTimeInvalid(t time.Time) bool {
	return !t.IsZero() && t.Nanosecond()%int(time.Millisecond) == timeInvalidMark
}

// ClearTimeInvalid removes the mark.
func ClearTimeInvalid(t time.Time) time.Time {
	if IsTimeInvalid(t) {
		return t.Add(-timeInvalidMark)
	}
	return t
}

func ivBit(t time.Time) byte {
	if IsTimeInvalid(t) {
		return 0x80
	}
	return 0
}

// summerTimeHour builds the hour octet: the hour in D4-D0 and the SU flag in
// D7. SU says the reading is expressed in summer time, which is what lets a
// receiver resolve the hour that occurs twice when the clocks go back. It is
// zero for UTC and for any fixed zone, because neither observes summer time.
func summerTimeHour(ts time.Time) byte {
	h := byte(ts.Hour())
	if ts.IsDST() {
		h |= 0x80
	}
	return h
}

// ResolveSummerTime picks the instant matching a CP56Time2a or CP32Time2a SU
// (summer time) flag.
//
// A wall clock reading is ambiguous for one hour a year: when the clocks go
// back the same local time occurs twice, once in summer time and once in
// standard time. time.Date resolves that arbitrarily — the standard provides
// the SU bit to settle it.
//
// It returns t unchanged when t already agrees with su, and when no instant
// with the same wall clock reading agrees. The latter happens when the
// sender's summer time rules differ from loc's, and there the wall clock is
// the only thing the two ends agree on.
func ResolveSummerTime(t time.Time, su bool) time.Time {
	if t.IsDST() == su {
		return t
	}
	y, mo, d := t.Date()
	h, mi, s := t.Clock()
	// A summer time offset is an hour almost everywhere and half an hour in
	// a few places; the shifted instant is only the right one if it still
	// reads as the same wall clock.
	for _, delta := range []time.Duration{
		-time.Hour, time.Hour,
		-30 * time.Minute, 30 * time.Minute,
		-2 * time.Hour, 2 * time.Hour,
	} {
		alt := t.Add(delta)
		if alt.IsDST() != su {
			continue
		}
		ay, amo, ad := alt.Date()
		ah, ami, as := alt.Clock()
		if ay == y && amo == mo && ad == d && ah == h && ami == mi && as == s {
			return alt
		}
	}
	return t
}

// ParseCP56Time2a 7 octets binary time, it is recommended to use UTC for all time stamps, read 7 bytes, return time
// The year is assumed to be in the 20th century.
// See IEC 60870-5-4 § 6.8 and IEC 60870-5-101 second edition § 7.2.6.18.
func ParseCP56Time2a(bytes []byte, loc *time.Location) time.Time {
	if len(bytes) < 7 {
		return time.Time{}
	}
	if bytes[2]&0x80 == 0x80 { // keep the time, marked invalid
		b := append([]byte(nil), bytes[:7]...)
		b[2] &^= 0x80
		if t := ParseCP56Time2a(b, loc); !t.IsZero() {
			return MarkTimeInvalid(t)
		}
		return time.Time{}
	}

	x := int(binary.LittleEndian.Uint16(bytes))
	msec := x % 1000
	sec := x / 1000
	min := int(bytes[2] & 0x3f)
	hour := int(bytes[3] & 0x1f)
	day := int(bytes[4] & 0x1f)
	month := time.Month(bytes[5] & 0x0f)
	year := 2000 + int(bytes[6]&0x7f)

	// Every field is wider than the range the standard defines for it, so a
	// value outside that range is a fault in the sender, not a time. Left to
	// time.Date these do not fail: they are normalised into a neighbouring
	// instant that looks perfectly ordinary — month 0 becomes December of
	// the previous year, hour 31 becomes 07:30 the next day. An event log
	// cannot show that as suspect, so it is refused here instead.
	if x >= 60000 || min > 59 || hour > 23 ||
		day < 1 || month < time.January || month > time.December || year > 2099 {
		return time.Time{}
	}

	nsec := msec * int(time.Millisecond)
	if loc == nil {
		loc = time.UTC
	}
	ts := time.Date(year, month, day, hour, min, sec, nsec, loc)

	// A day the month does not have (31 April) is in range field by field,
	// and so is a wall clock the zone skips when the clocks go forward.
	// time.Date moves both; if anything moved, the reading was not a time.
	if ts.Year() != year || ts.Month() != month || ts.Day() != day ||
		ts.Hour() != hour || ts.Minute() != min || ts.Second() != sec {
		return time.Time{}
	}
	return ResolveSummerTime(ts, bytes[3]&0x80 != 0)
}

// CP24Time2a time to CP56Time2a 3 octets binary time, UTC is recommended for all time scales
// See companion standard 101, subclass 7.2.6.19.
// The zero time is encoded with the IV (invalid) bit set.
func CP24Time2a(t time.Time, loc *time.Location) []byte {
	if t.IsZero() {
		return []byte{0, 0, 0x80}
	}
	if loc == nil {
		loc = time.UTC
	}
	ts := t.In(loc)
	msec := ts.Nanosecond()/int(time.Millisecond) + ts.Second()*1000
	return []byte{byte(msec), byte(msec >> 8), byte(ts.Minute()) | ivBit(t)}
}

// ParseCP24Time2a 3 octets binary time, it is recommended that all time scales use UTC, read 3 bytes, and return a time
// See companion standard 101, subclass 7.2.6.19.
func ParseCP24Time2a(bytes []byte, loc *time.Location) time.Time {
	if len(bytes) < 3 {
		return time.Time{}
	}
	if bytes[2]&0x80 == 0x80 { // keep the time, marked invalid
		b := []byte{bytes[0], bytes[1], bytes[2] &^ 0x80}
		if t := ParseCP24Time2a(b, loc); !t.IsZero() {
			return MarkTimeInvalid(t)
		}
		return time.Time{}
	}
	x := int(binary.LittleEndian.Uint16(bytes))
	msec := x % 1000
	sec := (x / 1000)
	min := int(bytes[2] & 0x3f)

	// Milliseconds run to 59999 and minutes to 59; the fields are wider than
	// that, and time.Date would roll a surplus into the next minute or hour
	// rather than refusing it.
	if x >= 60000 || min > 59 {
		return time.Time{}
	}

	if loc == nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	year, month, day := now.Date()
	hour, currentMin, _ := now.Clock()

	nsec := msec * int(time.Millisecond)
	val := time.Date(year, month, day, hour, min, sec, nsec, loc)

	// CP24Time2a only carries minutes and milliseconds; the date and hour are
	// taken from the local clock. If the encoded minute is well ahead of the
	// current minute, the tag belongs to the previous hour (5 minute skew
	// allowance, 55 minute span).
	if min > currentMin+5 {
		val = val.Add(-time.Hour)
	}

	return val
}

// CP16Time2a msec to CP16Time2a 2 octets binary time
// See companion standard 101, subclass 7.2.6.20.
func CP16Time2a(msec uint16) []byte {
	return []byte{byte(msec), byte(msec >> 8)}
}

// ParseCP16Time2a 2 octet binary time, read 2 bytes, return a value
// See companion standard 101, subclass 7.2.6.20.
func ParseCP16Time2a(b []byte) uint16 {
	return binary.LittleEndian.Uint16(b)
}
