package cs103

import (
	"bytes"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

// recode sends an ASDU through its binary form.
func recode(t *testing.T, a *ASDU) *ASDU {
	t.Helper()
	raw, err := a.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got := new(ASDU)
	if err := got.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	return got
}

// The octets are written out so that a mistake shared by the builder and the
// decoder does not pass.
func TestMonitorASDUOctets(t *testing.T) {
	at := time.Date(2026, 5, 4, 13, 14, 15, 160e6, time.UTC) // 15160 ms = 0x3B38
	ev := TimeTaggedInfo{Fun: 160, Inf: 68, Dpi: DPIOn, RelativeTime: 0x0102, FaultNumber: 0x0304, Time: at, Sin: 7}
	meas, err := NewMeasurandsASDU(TypMeasurandsI, 3, CauseCyclic, MeasurandsInfo{Fun: 160, Inf: 145,
		Values: []Measurand{{Val: 2048}, {Val: -1, Invalid: true}}})
	if err != nil {
		t.Fatal(err)
	}
	ident, err := NewIdentificationASDU(3, CauseResetCU, IdentificationInfo{Fun: 160, Inf: 3, Col: 2, ASCII: "RELAY", Extra: []byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		a    *ASDU
		want []byte
	}{
		"ASDU 1": {NewTimeTaggedASDU(3, CauseSpontaneous, ev),
			[]byte{1, 0x81, 1, 3, 160, 68, 2, 0x38, 0x3b, 14, 13, 7}},
		"ASDU 2": {NewTimeTaggedRelASDU(3, CauseSpontaneous, ev),
			[]byte{2, 0x81, 1, 3, 160, 68, 2, 2, 1, 4, 3, 0x38, 0x3b, 14, 13, 7}},
		"ASDU 3": {meas, []byte{3, 0x82, 2, 3, 160, 145, 0x00, 0x40, 0xfa, 0xff}},
		"ASDU 4": {NewTimeTaggedMeasurandsASDU(3, CauseSpontaneous, TimeTaggedMeasurandsInfo{Fun: 128, Inf: 73,
			Value: 1, RelativeTime: 0x0102, FaultNumber: 0x0304, Time: at}),
			[]byte{4, 0x81, 1, 3, 128, 73, 0, 0, 0x80, 0x3f, 2, 1, 4, 3, 0x38, 0x3b, 14, 13}},
		"ASDU 5": {ident, []byte{5, 0x81, 4, 3, 160, 3, 2, 'R', 'E', 'L', 'A', 'Y', ' ', ' ', ' ', 1, 0, 0, 0}},
		"ASDU 8": {NewGITerminationASDU(3, 9), []byte{8, 0x81, 10, 3, 255, 0, 9}},
	} {
		got, err := c.a.MarshalBinary()
		if err != nil || !bytes.Equal(got, c.want) {
			t.Errorf("%s: % x (%v), want % x", name, got, err, c.want)
		}
	}
}

func TestMonitorASDURoundTrip(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	ev := TimeTaggedInfo{Fun: 160, Inf: 68, Dpi: DPIOff, RelativeTime: 500, FaultNumber: 12, Time: at, Sin: 255}
	if got, err := recode(t, NewTimeTaggedRelASDU(1, CauseGI, ev)).GetTimeTagged(); err != nil || got != ev {
		t.Errorf("ASDU 2: %+v, %v", got, err)
	}
	loc := TimeTaggedMeasurandsInfo{Fun: 128, Inf: 73, Value: 12.5, RelativeTime: 1, FaultNumber: 2, Time: at}
	if got, err := recode(t, NewTimeTaggedMeasurandsASDU(1, CauseSpontaneous, loc)).GetTimeTaggedMeasurands(); err != nil || got != loc {
		t.Errorf("ASDU 4: %+v, %v", got, err)
	}
	m := MeasurandsInfo{Fun: 128, Inf: 148, Values: make([]Measurand, MeasurandsIIMax)}
	m.Values[0], m.Values[8] = Measurand{Val: -4096}, Measurand{Val: 4095, Overflow: true}
	a, err := NewMeasurandsASDU(TypMeasurandsII, 1, CauseCyclic, m)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := recode(t, a).GetMeasurands(); err != nil || !reflect.DeepEqual(got, m) {
		t.Errorf("ASDU 9: %+v, %v", got, err)
	}
	// An unknown time must not reach the master as midnight.
	ev.Time = time.Time{}
	if got, err := recode(t, NewTimeTaggedASDU(1, CauseSpontaneous, ev)).GetTimeTagged(); err != nil || !got.Time.IsZero() {
		t.Errorf("zero time decoded as %v, %v", got.Time, err)
	}
}

func TestMonitorBuildersRefuseWhatDoesNotFit(t *testing.T) {
	vals := func(n int) MeasurandsInfo { return MeasurandsInfo{Values: make([]Measurand, n)} }
	for name, c := range map[string]struct {
		typ  TypeID
		info MeasurandsInfo
		want error
	}{
		"none":            {TypMeasurandsI, vals(0), ErrMeasurandCount},
		"five in ASDU 3":  {TypMeasurandsI, vals(5), ErrMeasurandCount},
		"ten in ASDU 9":   {TypMeasurandsII, vals(10), ErrMeasurandCount},
		"another type":    {TypTimeTagged, vals(1), ErrTypeIDNotMatch},
		"value too large": {TypMeasurandsI, MeasurandsInfo{Values: []Measurand{{Val: 4096}}}, ErrMeasurandRange},
	} {
		if _, err := NewMeasurandsASDU(c.typ, 1, CauseCyclic, c.info); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	for _, info := range []IdentificationInfo{{ASCII: "NINECHARS"}, {ASCII: "é"}, {Extra: make([]byte, 5)}} {
		if _, err := NewIdentificationASDU(1, CauseResetCU, info); !errors.Is(err, ErrIdentification) {
			t.Errorf("%+v: %v", info, err)
		}
	}
}

func TestNewMeasurand(t *testing.T) {
	for v, want := range map[float64]Measurand{
		0:           {},
		0.5:         {Val: 2048},
		-0.25:       {Val: -1024},
		-1:          {Val: -4096},
		1:           {Val: 4095},
		1.1:         {Val: 4095, Overflow: true},
		math.Inf(1): {Val: 4095, Overflow: true},
		-1.1:        {Val: -4096, Overflow: true},
	} {
		if got := NewMeasurand(v); got != want {
			t.Errorf("%v: %+v, want %+v", v, got, want)
		}
	}
	if !NewMeasurand(math.NaN()).Invalid {
		t.Error("NaN is not flagged invalid")
	}
}
