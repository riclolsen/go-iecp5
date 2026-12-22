package cs101

import (
	"testing"

	"github.com/riclolsen/go-iecp5/asdu"
)

type routeHandler struct{ got string }

func (h *routeHandler) hit(s string) error                       { h.got += s; return nil }
func (h *routeHandler) InterrogationHandler(*asdu.ASDU) error    { return h.hit("interrogation") }
func (h *routeHandler) ReadHandler(*asdu.ASDU) error             { return h.hit("read") }
func (h *routeHandler) TestCommandHandler(*asdu.ASDU) error      { return h.hit("test") }
func (h *routeHandler) ClockSyncHandler(*asdu.ASDU) error        { return h.hit("clock") }
func (h *routeHandler) ResetProcessHandler(*asdu.ASDU) error     { return h.hit("reset") }
func (h *routeHandler) ASDUHandler(*asdu.ASDU, int) error        { return h.hit("generic") }
func (h *routeHandler) ASDUHandlerAll(*asdu.ASDU, int) error     { return nil }
func (h *routeHandler) DelayAcquisitionHandler(*asdu.ASDU) error { return h.hit("delay") }
func (h *routeHandler) CounterInterrogationHandler(*asdu.ASDU) error {
	return h.hit("counter")
}

// The mirrored system commands must reach their dedicated handlers, whether the
// secondary confirms or refuses them.
func TestClientRoutesReplies(t *testing.T) {
	cases := []struct {
		typ   asdu.TypeID
		cause asdu.Cause
		want  string
	}{
		{asdu.C_RD_NA_1, asdu.UnknownIOA, "read"},
		{asdu.C_CS_NA_1, asdu.ActivationCon, "clock"},
		{asdu.C_TS_NA_1, asdu.ActivationCon, "test"},
		{asdu.C_TS_TA_1, asdu.UnknownCOT, "test"},
		{asdu.C_RP_NA_1, asdu.ActivationCon, "reset"},
		{asdu.C_CD_NA_1, asdu.ActivationCon, "delay"},
		{asdu.C_IC_NA_1, asdu.ActivationCon, "generic"},
		{asdu.C_SC_NA_1, asdu.ActivationTerm, "generic"},
		{asdu.M_SP_NA_1, asdu.InterrogatedByStation, "interrogation"},
		{asdu.M_IT_NA_1, asdu.RequestByGeneralCounter, "counter"},
		{asdu.M_SP_NA_1, asdu.Request, "generic"},
	}
	for _, c := range cases {
		h := &routeHandler{}
		cli := &Client{handler: h}
		cli.callHandler(asdu.NewASDU(asdu.ParamsStandard101, asdu.Identifier{
			Type: c.typ,
			Coa:  asdu.CauseOfTransmission{Cause: c.cause},
		}))
		if h.got != c.want {
			t.Errorf("type %d cause %d routed to %q, want %q", c.typ, c.cause, h.got, c.want)
		}
	}
}
