package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// HTTPSEchoer measures round trips with TCP handshakes to port 443, for
// networks that block pings. A handshake is one round trip, like a ping.
//
// The first connection also checks the server's certificate: hotel and airport
// networks accept connections to any address while waiting for a login, and
// that must not pass for internet access.
type HTTPSEchoer struct {
	port  string         // empty means 443
	roots *x509.CertPool // nil means the system's
}

// DefaultHTTPSOptions is lighter than the ping round: every handshake costs
// more than a ping, and this only complements it.
var DefaultHTTPSOptions = EchoOptions{Count: 3, Interval: 200 * time.Millisecond, Wait: 3 * time.Second}

// Echo opens opts.Count connections to target, one after the other.
func (e HTTPSEchoer) Echo(ctx context.Context, target netip.Addr, opts EchoOptions) (EchoResult, error) {
	if !target.IsValid() {
		return EchoResult{}, errors.New("https echo: invalid target address")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(opts.Count)*opts.Interval+opts.Wait)
	defer cancel()

	port := e.port
	if port == "" {
		port = "443"
	}
	address := net.JoinHostPort(target.String(), port)

	result := EchoResult{Sent: opts.Count}
	for i := range opts.Count {
		if i > 0 {
			select {
			case <-ctx.Done():
				return result, nil // time is up: the rest counts as lost
			case <-time.After(opts.Interval):
			}
		}
		rtt, err := e.handshake(ctx, address, target, len(result.RTTs) == 0)
		if errors.Is(err, errNotTheTarget) {
			return EchoResult{}, err
		}
		if err == nil {
			result.RTTs = append(result.RTTs, rtt)
		}
	}
	return result, nil
}

// errNotTheTarget means something answered in the target's place.
var errNotTheTarget = errors.New("the server could not prove its identity")

func (e HTTPSEchoer) handshake(ctx context.Context, address string, target netip.Addr, verify bool) (rtt time.Duration, err error) {
	var dialer net.Dialer
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return 0, err
	}
	rtt = time.Since(start)
	defer func() { err = errors.Join(err, conn.Close()) }()
	if !verify {
		return rtt, nil
	}
	// The targets' certificates name their IP addresses.
	config := &tls.Config{ServerName: target.String(), RootCAs: e.roots, MinVersion: tls.VersionTLS12}
	if err := tls.Client(conn, config).HandshakeContext(ctx); err != nil {
		return 0, fmt.Errorf("%w: %w", errNotTheTarget, err)
	}
	return rtt, nil
}
