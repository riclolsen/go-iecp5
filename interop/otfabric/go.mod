// A module of its own, so that the OT Fabric tools and libraries used as peers
// stay out of the dependencies of go-iecp5.
module github.com/riclolsen/go-iecp5/interop/otfabric

go 1.26.0

require (
	github.com/otfabric/go-iec60870-5 v0.25.1
	github.com/riclolsen/go-iecp5 v0.0.0
)

require (
	github.com/creack/goselect v0.1.3 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/otfabric/go-serial v0.7.0 // indirect
	github.com/otfabric/iec60870ctl v0.18.10 // indirect
	github.com/spf13/cobra v1.10.2 // indirect
	github.com/spf13/pflag v1.0.10 // indirect
	go.bug.st/serial v1.6.4 // indirect
	golang.org/x/sys v0.42.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/riclolsen/go-iecp5 => ../..

tool (
	github.com/otfabric/iec60870ctl/cmd/iec103ctl
	github.com/otfabric/iec60870ctl/cmd/iec104ctl
)
