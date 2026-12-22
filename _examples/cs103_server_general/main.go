// Command cs103_server_general simulates a protection relay: an IEC
// 60870-5-103 device that serves one master over TCP or a serial port.
package main

import (
	"errors"
	"flag"
	"log"
	"math"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/riclolsen/go-iecp5/cs103"
	"go.bug.st/serial"
)

// fun is the main function type of the simulated relay.
const fun = cs103.FunOvercurrentProtection

// relay is the state of the device: its indications by information number.
type relay struct {
	mu    sync.Mutex
	state map[byte]cs103.DPI
}

func (r *relay) InterrogationHandler(_ *cs103.Server, scn byte) ([]cs103.TimeTaggedInfo, error) {
	log.Printf("general interrogation, scan %d", scn)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []cs103.TimeTaggedInfo
	for inf, dpi := range r.state {
		out = append(out, cs103.TimeTaggedInfo{Fun: fun, Inf: inf, Dpi: dpi, Time: time.Now()})
	}
	return out, nil
}

func (r *relay) CommandHandler(c *cs103.Server, cmd cs103.GeneralCommandInfo) error {
	log.Printf("command FUN %d INF %d %s", cmd.Fun, cmd.Inf, cmd.Dco)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.state[cmd.Inf]; !known || cmd.Fun != fun {
		return errors.New("no such function") // the master gets a negative acknowledgement
	}
	r.state[cmd.Inf] = cs103.DPI(cmd.Dco)
	return c.SendEvent(cs103.CauseRemoteOperation,
		cs103.TimeTaggedInfo{Fun: fun, Inf: cmd.Inf, Dpi: r.state[cmd.Inf], Time: time.Now()})
}

func (r *relay) TimeSyncHandler(_ *cs103.Server, t time.Time) error {
	log.Printf("time synchronization: %s", t)
	return nil // a real device sets its clock here
}

func (r *relay) ASDUHandler(_ *cs103.Server, a *cs103.ASDU) error {
	log.Printf("not handled: %s", a)
	return nil
}

func (r *relay) ASDUHandlerAll(*cs103.Server, *cs103.ASDU) error { return nil }

func main() {
	listen := flag.String("listen", ":2400", "TCP address to listen on")
	port := flag.String("serial", "", "serial port to use instead of TCP")
	addr := flag.Uint("addr", 1, "link address, 0 to 254")
	verbose := flag.Bool("v", false, "log the protocol")
	flag.Parse()
	if *addr > 254 {
		log.Fatal("the link address must be 0 to 254")
	}

	cfg := cs103.DefaultServerConfig()
	cfg.LinkAddress = byte(*addr)
	cfg.Identification = cs103.IdentificationInfo{Fun: fun, ASCII: "GORELAY"}
	if *port != "" {
		cfg.Serial = cs103.SerialConfig{Address: *port, BaudRate: 9600, DataBits: 8,
			Parity: serial.EvenParity, StopBits: serial.OneStopBit}
	} else {
		cfg.Transport = cs103.TransportTCPServer
		cfg.TCP = cs103.TCPConfig{Address: *listen}
	}

	srv, err := cs103.NewServer(&relay{state: map[byte]cs103.DPI{
		cs103.InfAutoRecloserActive: cs103.DPIOff,
		cs103.InfProtectionActive:   cs103.DPIOn,
	}}, cfg)
	if err != nil {
		log.Fatal(err)
	}
	srv.SetLogMode(*verbose)
	if err := srv.Start(); err != nil {
		log.Fatal(err)
	}
	defer srv.Close()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	tick := time.NewTicker(2 * time.Second)
	for {
		select {
		case <-stop:
			return
		case now := <-tick.C:
			if !srv.IsLinkActive() {
				continue
			}
			v := math.Sin(float64(now.Unix()) / 10)
			if err := srv.SendMeasurands(cs103.TypMeasurandsII, cs103.MeasurandsInfo{Fun: fun, Inf: cs103.InfMeasurandIL123VL123,
				Values: []cs103.Measurand{cs103.NewMeasurand(v), cs103.NewMeasurand(-v)}}); err != nil {
				log.Print(err)
			}
		}
	}
}
