package cs101

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
	"github.com/riclolsen/go-iecp5/secevent"
)

// selfSigned returns a certificate for 127.0.0.1 and a pool trusting it.
func selfSigned(t *testing.T, cn string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// Over TLS, the events of both stations name the certificate of the other one.
func TestTLSPeerInSecurityEvents(t *testing.T) {
	addr := freeTCPAddr(t)
	srvCert, srvPool := selfSigned(t, "outstation")
	cliCert, cliPool := selfSigned(t, "master")

	cfg := testConfig(ModeUnbalanced)
	cfg.Serial = SerialConfig{}
	cfg.TCP.Address = addr

	srvCfg := cfg
	srvCfg.Transport = TransportTCPServer
	srvCfg.TCP.TLSConfig = &tls.Config{Certificates: []tls.Certificate{srvCert},
		ClientCAs: cliPool, ClientAuth: tls.RequireAndVerifyClientCert}
	sh := &srvHandler{gotCmd: make(chan asdu.QualifierOfInterrogation, 4), any: make(chan *asdu.ASDU, 4)}
	srv := NewServer(sh)
	sh.srv = srv
	srv.SetConfig(srvCfg)
	srv.SetLogMode(false)
	serverEvents := &collector{}
	srv.SetCyberEventSink(serverEvents)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	cliCfg := cfg
	cliCfg.Transport = TransportTCPClient
	cliCfg.TCP.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cliCert}, RootCAs: srvPool,
		ServerName: "127.0.0.1"} // the cs101 transport does not take it from the address
	opt := NewOption()
	if err := opt.SetConfig(cliCfg); err != nil {
		t.Fatal(err)
	}
	opt.SetReconnectInterval(50 * time.Millisecond)
	cli := NewClient(&cliHandler{inro: make(chan *asdu.ASDU, 4), any: make(chan *asdu.ASDU, 4)}, opt)
	cli.SetLogMode(false)
	clientEvents := &collector{}
	cli.SetCyberEventSink(clientEvents)
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	deadline := time.After(10 * time.Second)
	for !cli.IsLinkActive() {
		select {
		case <-deadline:
			t.Fatal("link never became active over TLS")
		case <-time.After(10 * time.Millisecond):
		}
	}

	srv.ReportCyberEvent(secevent.Event{Kind: secevent.KindLinkForeignAddress})
	cli.ReportCyberEvent(secevent.Event{Kind: secevent.KindLinkUnexpectedAddr})
	for _, c := range []struct {
		events *collector
		kind   secevent.Kind
		want   string
	}{
		{serverEvents, secevent.KindLinkForeignAddress, "CN=master"},
		{clientEvents, secevent.KindLinkUnexpectedAddr, "CN=outstation"},
	} {
		p := c.events.wait(t, c.kind).Peer
		if p.TLS == nil || p.TLS.Subject != c.want || !p.TLS.Verified || p.Network != "tcp" {
			t.Errorf("peer = %+v, TLS = %+v, want verified %s", p, p.TLS, c.want)
		}
	}
	if p := srv.PeerInfo(); p.TLS == nil {
		t.Error("Server.PeerInfo has no TLS state")
	}
}
