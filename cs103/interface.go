// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package cs103

import "time"

// ClientHandlerInterface is the interface of the primary station (master)
// handler. The device (station) that produced an ASDU is identified by
// its common address, available as a.CommonAddr.
//
// Dispatch by received type identification:
//
//	ASDU 1/2  -> TimeTaggedHandler (the cause distinguishes spontaneous
//	             events, general interrogation replies and command
//	             acknowledgements — cause 20/21 with the RII in Sin)
//	ASDU 3/9  -> MeasurandsHandler
//	ASDU 5    -> IdentificationHandler (sent by devices after reset/start)
//	ASDU 8    -> GITerminationHandler (scan number of the completed GI)
//	other     -> ASDUHandler (ASDU 4, 6, generic and disturbance types)
//
// ASDUHandlerAll additionally sees every received ASDU before dispatch.
type ClientHandlerInterface interface {
	TimeTaggedHandler(*ASDU, TimeTaggedInfo) error
	MeasurandsHandler(*ASDU, MeasurandsInfo) error
	IdentificationHandler(*ASDU, IdentificationInfo) error
	GITerminationHandler(*ASDU, byte) error
	ASDUHandler(*ASDU) error
	ASDUHandlerAll(*ASDU) error
}

// ServerHandlerInterface is the interface of the secondary station (device)
// handler. Handlers run one at a time, apart from the link layer: the device
// keeps answering polls while one runs. They may call the Send methods.
type ServerHandlerInterface interface {
	// InterrogationHandler returns the state of the device for a general
	// interrogation (ASDU 7). The server sends each entry with CauseGI and
	// then the termination. After an error nothing is sent.
	InterrogationHandler(c *Server, scn byte) ([]TimeTaggedInfo, error)
	// CommandHandler runs a general command (ASDU 20). The server
	// acknowledges it: positively for nil, negatively for an error. The new
	// state is reported apart, with SendEvent and CauseRemoteOperation.
	CommandHandler(c *Server, cmd GeneralCommandInfo) error
	// TimeSyncHandler sets the clock of the device (ASDU 6). The server
	// confirms unless it returns an error or the master sent a broadcast.
	TimeSyncHandler(c *Server, t time.Time) error
	// ASDUHandler receives every other type, such as generic services and
	// disturbance data, which the server does not answer.
	ASDUHandler(c *Server, a *ASDU) error
	// ASDUHandlerAll sees every ASDU before it is dispatched.
	ASDUHandlerAll(c *Server, a *ASDU) error
}
