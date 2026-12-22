package probe

import (
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

var (
	loopback    = netip.MustParseAddr("127.0.0.1")
	fastOptions = EchoOptions{Count: 3, Interval: 10 * time.Millisecond, Wait: time.Second}
)

func TestHTTPSEchoerMeasuresHandshakes(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler()) // its certificate names 127.0.0.1
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	got, err := HTTPSEchoer{port: port, roots: roots}.Echo(t.Context(), loopback, fastOptions)
	if err != nil {
		t.Fatal(err)
	}
	if got.Sent != 3 || len(got.RTTs) != 3 {
		t.Errorf("result = %+v, want 3 answers out of 3", got)
	}

	// The login page of a hotel network: it answers, but is not the target.
	_, err = HTTPSEchoer{port: port}.Echo(t.Context(), loopback, fastOptions)
	if !errors.Is(err, errNotTheTarget) {
		t.Errorf("error = %v, want errNotTheTarget for an unknown certificate", err)
	}
}

func TestHTTPSEchoerCountsRefusedConnectionsAsLost(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil { // nobody listens there anymore
		t.Fatal(err)
	}
	got, err := HTTPSEchoer{port: port}.Echo(t.Context(), loopback, EchoOptions{Count: 2, Interval: 10 * time.Millisecond, Wait: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if got.Sent != 2 || len(got.RTTs) != 0 {
		t.Errorf("result = %+v, want everything lost", got)
	}
}
