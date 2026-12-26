// ===== NEW FILE: doh-client/h3transport.go =====
//
// Adds an HTTP/3 upstream transport with automatic fallback to the existing
// HTTP/2 transport. HTTP/3 is attempted first unless `no_http3 = true` is set
// under [others].

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

const (
	// h3AttemptTimeout bounds how long one HTTP/3 attempt may take to return
	// response headers. A QUIC connection whose server restarted stays
	// half-open — UDP has no FIN/RST — so without this bound a request written
	// onto it would hang until the client's overall timeout. If the caller's
	// context deadline is shorter, that one wins.
	h3AttemptTimeout = 2 * time.Second

	// h3MinBackoff and h3MaxBackoff bound how long HTTP/3 is skipped for an
	// upstream that just failed. Upstreams that do not speak HTTP/3 are
	// common, and retrying every query would add a failed QUIC attempt to
	// each of them.
	h3MinBackoff = 30 * time.Second
	h3MaxBackoff = 10 * time.Minute
)

// h3RoundTripper tries HTTP/3 first and falls back to the h2 RoundTripper
// (the existing *http.Transport) when the QUIC attempt fails.
type h3RoundTripper struct {
	h3    *http3.Transport
	h2    http.RoundTripper
	dial  *h3Dialer
	hosts h3HostCache
}

func (t *h3RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host

	// A body that cannot be rewound cannot be replayed over HTTP/2 after a
	// failed HTTP/3 attempt, so send such requests over HTTP/2 directly.
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	if !replayable || t.hosts.blocked(host) {
		return t.h2.RoundTrip(req)
	}

	// Bound only the HTTP/3 attempt. The caller's context is used untouched
	// for the HTTP/2 fallback. A timer rather than a deadline is used so the
	// deadline can be lifted once response headers arrive and a large or slow
	// body is not cut off mid-read.
	attemptCtx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(h3AttemptTimeout, cancel)

	resp, err := t.roundTripH3(req, attemptCtx)
	sawReset := isStatelessReset(err)
	if sawReset {
		// The server has forgotten this connection but still speaks HTTP/3:
		// it answered with a stateless reset, which happens when a server
		// restarts while using a stable quic_host_key. Drop the dead
		// connection and retry once on a fresh one within the same attempt.
		t.h3.CloseIdleConnections()
		resp, err = t.roundTripH3(req, attemptCtx)
	}
	if err == nil {
		timer.Stop()
		t.hosts.recordSuccess(host)
		// The attempt context must stay alive while the caller reads the
		// body; release it when the body is closed.
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
		return resp, nil
	}
	timer.Stop()
	cancel()
	if !sawReset {
		// A reset means the server speaks HTTP/3, so do not penalise it with
		// the backoff meant for servers that do not.
		t.hosts.recordFailure(host)
	}

	// quic-go drops the failed client from its cache on error, but be
	// explicit: no later request may be routed onto the same dead connection.
	t.h3.CloseIdleConnections()

	// Fall back to HTTP/2. POST bodies must be rewound: http.NewRequest
	// sets GetBody for *bytes.Buffer / *bytes.Reader / *strings.Reader.
	if req.GetBody != nil {
		body, berr := req.GetBody()
		if berr != nil {
			return nil, err
		}
		req2 := req.Clone(req.Context())
		req2.Body = body
		return t.h2.RoundTrip(req2)
	}
	return t.h2.RoundTrip(req)
}

// roundTripH3 sends one HTTP/3 attempt using ctx, giving it a private copy of
// req and (when possible) of its body so req can still be replayed over HTTP/2.
func (t *h3RoundTripper) roundTripH3(req *http.Request, ctx context.Context) (*http.Response, error) {
	h3req := req.Clone(ctx)
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		h3req.Body = body
	}
	return t.h3.RoundTrip(h3req)
}

// isStatelessReset reports whether err is a QUIC stateless reset, i.e. the
// server answered with a reset token for a connection it no longer knows.
func isStatelessReset(err error) bool {
	var resetErr *quic.StatelessResetError
	return errors.As(err, &resetErr)
}

func (t *h3RoundTripper) Close() {
	t.h3.Close()
	if t.dial != nil {
		t.dial.Close()
	}
}

// cancelOnCloseBody invokes a context's cancel function when the response
// body is closed, so the HTTP/3 attempt context does not leak.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// h3HostCache remembers upstreams for which HTTP/3 recently failed, so that
// queries to them go straight to HTTP/2 instead of paying for a failed QUIC
// attempt each time. The backoff doubles on each consecutive failure up to
// h3MaxBackoff and is cleared by a successful HTTP/3 response.
type h3HostCache struct {
	mu      sync.Mutex
	entries map[string]*h3HostEntry
}

type h3HostEntry struct {
	until   time.Time
	backoff time.Duration
}

func (c *h3HostCache) blocked(host string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[host]
	return ok && time.Now().Before(e.until)
}

func (c *h3HostCache) recordFailure(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*h3HostEntry)
	}
	e, ok := c.entries[host]
	if !ok {
		e = &h3HostEntry{backoff: h3MinBackoff}
		c.entries[host] = e
	} else {
		e.backoff *= 2
		if e.backoff > h3MaxBackoff {
			e.backoff = h3MaxBackoff
		}
	}
	e.until = time.Now().Add(e.backoff)
}

func (c *h3HostCache) recordSuccess(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, host)
}

// h3Dialer keeps the quic.Transport objects created for each dial so their
// UDP sockets can be closed when the connection ends or the HTTP client is
// recreated.
type h3Dialer struct {
	mu         sync.Mutex
	transports map[*quic.Transport]struct{}
}

func (d *h3Dialer) add(tr *quic.Transport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.transports == nil {
		d.transports = make(map[*quic.Transport]struct{})
	}
	d.transports[tr] = struct{}{}
}

func (d *h3Dialer) remove(tr *quic.Transport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.transports, tr)
}

func (d *h3Dialer) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for tr := range d.transports {
		tr.Close()
	}
	d.transports = nil
}

func (c *Client) newH3Transport() (*h3RoundTripper, error) {
	tlsConf := &tls.Config{
		InsecureSkipVerify: c.conf.Other.TLSInsecureSkipVerify,
		NextProtos:         []string{http3.NextProtoH3},
		MinVersion:         tls.VersionTLS13,
	}
	quicConf := &quic.Config{
		// Keep the handshake short so an unreachable server fails over to
		// HTTP/2 quickly instead of stalling for the full request timeout.
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       90 * time.Second,
		KeepAlivePeriod:      30 * time.Second,
	}

	dialer := &h3Dialer{}
	h3tr := &http3.Transport{
		TLSClientConfig: tlsConf,
		QUICConfig:      quicConf,
	}

	// Signature in quic-go v0.65:
	//   func(ctx context.Context, addr string, tlsConf *tls.Config, quicConf *quic.Config) (*quic.Conn, error)
	// Check with: go doc github.com/quic-go/quic-go/http3.Transport
	h3tr.Dial = func(ctx context.Context, addr string, tc *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, err
		}
		ips, err := c.bootstrapResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		localV4, localV6, err := c.getInterfaceIPs()
		if err != nil {
			return nil, err
		}

		var lastErr error
		for _, ip := range ips {
			is4 := ip.IP.To4() != nil
			if c.conf.Other.NoIPv6 && !is4 {
				continue
			}
			network := "udp6"
			var local *net.UDPAddr
			if is4 {
				network = "udp4"
				if c.conf.Other.Interface != "" {
					if localV4 == nil {
						continue
					}
					local = &net.UDPAddr{IP: localV4}
				}
			} else if c.conf.Other.Interface != "" {
				if localV6 == nil {
					continue
				}
				local = &net.UDPAddr{IP: localV6}
			}

			udpConn, err := net.ListenUDP(network, local)
			if err != nil {
				lastErr = err
				continue
			}
			qtr := &quic.Transport{Conn: udpConn}
			remote := &net.UDPAddr{IP: ip.IP, Port: port}
			conn, err := qtr.Dial(ctx, remote, tc, qc)
			if err != nil {
				qtr.Close()
				lastErr = err
				continue
			}
			dialer.add(qtr)
			// The UDP socket only serves this connection: release it when the
			// connection ends instead of holding it until the whole HTTP
			// client is rebuilt.
			go func(c *quic.Conn, tr *quic.Transport) {
				<-c.Context().Done()
				tr.Close()
				dialer.remove(tr)
			}(conn, qtr)
			return conn, nil
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("h3: no usable address for %s", addr)
	}

	return &h3RoundTripper{h3: h3tr, h2: c.httpTransport, dial: dialer}, nil
}
