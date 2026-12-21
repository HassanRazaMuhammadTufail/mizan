package prove

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

// The fault proxies stand in for Toxiproxy (ADR-008): small TCP proxies in
// the harness that pass bytes through and, on command, cut a connection at
// the moment that matters, after the request has reached the server and
// before its answer reaches the caller.

// closeBoth closes both ends of a proxied connection once.
type closeBoth struct {
	once sync.Once
	a, b net.Conn
}

func (c *closeBoth) close() {
	c.once.Do(func() {
		_ = c.a.Close()
		_ = c.b.Close()
	})
}

// CutResult says what a one-call cut proxy did.
type CutResult struct {
	// Cut is true when the proxy dropped the connection.
	Cut bool
	// AfterAnswer is true when it dropped it only after the server had
	// started to answer the request: the server had finished the call
	// (committed, for a write), and the caller never saw the answer.
	AfterAnswer bool
	// Swallowed is how many bytes from the server the caller never got.
	Swallowed int64
}

// cutAnswerBytes is how many bytes the server must send after the request
// before the proxy takes it as the answer. The proxy cannot read the
// traffic (it is TLS), but it can count it: before the answer the server
// sends at most small HTTP/2 control frames (a PING for bandwidth
// estimation, a WINDOW_UPDATE), each under 60 bytes on the wire with TLS
// overhead; an answer carries a Transaction, a few hundred bytes. A refusal
// can be shorter; then the proxy cuts on cutAnswerWait instead.
const (
	cutAnswerBytes = 150
	cutAnswerWait  = 1500 * time.Millisecond
)

// cutProxy carries one gRPC connection to the ledger. Until it is armed it
// passes bytes both ways. Once armed, everything the client sends still
// goes through, but nothing more from the server reaches the client: the
// proxy swallows the server's bytes and, as soon as they amount to an
// answer (or cutAnswerWait passes), closes both sides. The server has then
// done the work; the client sees the connection drop and does not know
// the outcome.
type cutProxy struct {
	ln       net.Listener
	upstream string

	armed   atomic.Bool
	armedAt atomic.Int64 // unix nano

	mu     sync.Mutex
	result CutResult
	conns  []*closeBoth
	done   chan struct{} // closed when the cut happened
	closed bool
}

func newCutProxy(upstream string) (*cutProxy, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &cutProxy{ln: ln, upstream: upstream, done: make(chan struct{})}
	go p.accept()
	return p, nil
}

func (p *cutProxy) Addr() string { return p.ln.Addr().String() }

// Arm makes the proxy cut the connection when the server next answers.
func (p *cutProxy) Arm() {
	p.armedAt.Store(time.Now().UnixNano())
	p.armed.Store(true)
}

func (p *cutProxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.serve(c)
	}
}

func (p *cutProxy) serve(client net.Conn) {
	server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	cb := &closeBoth{a: client, b: server}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cb.close()
		return
	}
	p.conns = append(p.conns, cb)
	p.mu.Unlock()

	go func() { _, _ = io.Copy(server, client); cb.close() }()

	var swallowed atomic.Int64
	var timer *time.Timer
	cut := func(after bool) {
		p.mu.Lock()
		if !p.result.Cut {
			p.result = CutResult{Cut: true, AfterAnswer: after, Swallowed: swallowed.Load()}
			close(p.done)
		}
		p.mu.Unlock()
		cb.close()
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := server.Read(buf)
		if n > 0 {
			if !p.armed.Load() {
				if _, werr := client.Write(buf[:n]); werr != nil {
					cb.close()
					return
				}
			} else {
				total := swallowed.Add(int64(n))
				if timer == nil {
					wait := cutAnswerWait - time.Since(time.Unix(0, p.armedAt.Load()))
					timer = time.AfterFunc(max(wait, 0), func() { cut(false) })
				}
				if total >= cutAnswerBytes {
					timer.Stop()
					cut(true)
					return
				}
			}
		}
		if err != nil {
			cb.close()
			return
		}
	}
}

// Result waits briefly for the cut and reports it.
func (p *cutProxy) Result(wait time.Duration) CutResult {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.done:
	case <-t.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.result
}

// Close stops the proxy and drops its connections.
func (p *cutProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	p.closed = true
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// Postgres wire protocol codes.
const (
	pgSSLRequest     = 80877103
	pgGSSENCRequest  = 80877104
	pgCancelRequest  = 80877102
	pgMaxStartupSize = 10_000
	pgMaxMessageSize = 64 << 20
)

// PGProxyStats is what the Postgres proxy saw and did.
type PGProxyStats struct {
	Conns      int64 // client connections accepted
	TLS        int64 // of which upgraded to TLS
	Commits    int64 // COMMIT statements forwarded
	Cuts       int64 // COMMITs whose answer was swallowed and the connection cut
	CutsOnOK   int64 // of which the server had answered CommandComplete: committed
	CutsOnErr  int64 // of which the server had answered with an error
	CutsNoResp int64 // of which the server closed without answering
}

// pgProxy sits between a ledger and Postgres. It terminates TLS for the
// ledger (so the ledger runs with its production rule, sslmode=verify-full,
// against a certificate from the run's throwaway CA) and speaks plaintext
// to the throwaway Postgres container, which lets it read the protocol: it
// recognises a COMMIT, forwards it, and, when told to cut (at random with
// the seed, or on demand), waits for Postgres's answer, swallows it and
// closes both sides. Postgres has committed; the ledger never learns it.
type pgProxy struct {
	ln       net.Listener
	upstream string
	tls      *tls.Config // nil: plaintext only

	rate  float64
	mu    sync.Mutex
	rng   *rand.Rand
	armed atomic.Int64

	conns, tlsConns, commits, cuts, cutsOK, cutsErr, cutsNone atomic.Int64

	wg     sync.WaitGroup
	cmu    sync.Mutex
	live   map[*closeBoth]struct{}
	closed bool
}

// newPGProxy listens on 127.0.0.1. rate is the chance that a COMMIT is cut.
func newPGProxy(upstream string, tlsCfg *tls.Config, seed uint64, rate float64) (*pgProxy, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &pgProxy{
		ln: ln, upstream: upstream, tls: tlsCfg, rate: rate,
		rng:  rand.New(rand.NewPCG(seed, 4242)), //nolint:gosec // seeded fault schedule, not security
		live: map[*closeBoth]struct{}{},
	}
	p.wg.Add(1)
	go p.accept()
	return p, nil
}

func (p *pgProxy) Addr() *net.TCPAddr { return p.ln.Addr().(*net.TCPAddr) }

// CutNextCommits makes the proxy cut the next n COMMITs, whatever the rate.
func (p *pgProxy) CutNextCommits(n int64) { p.armed.Add(n) }

// SetRate changes the chance that a COMMIT is cut.
func (p *pgProxy) SetRate(rate float64) {
	p.mu.Lock()
	p.rate = rate
	p.mu.Unlock()
}

// Stats returns the counts so far.
func (p *pgProxy) Stats() PGProxyStats {
	return PGProxyStats{
		Conns: p.conns.Load(), TLS: p.tlsConns.Load(), Commits: p.commits.Load(), Cuts: p.cuts.Load(),
		CutsOnOK: p.cutsOK.Load(), CutsOnErr: p.cutsErr.Load(), CutsNoResp: p.cutsNone.Load(),
	}
}

func (p *pgProxy) decide() bool {
	for {
		n := p.armed.Load()
		if n <= 0 {
			break
		}
		if p.armed.CompareAndSwap(n, n-1) {
			return true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rate > 0 && p.rng.Float64() < p.rate
}

// Close stops the proxy and drops every connection.
func (p *pgProxy) Close() {
	_ = p.ln.Close()
	p.cmu.Lock()
	p.closed = true
	for c := range p.live {
		c.close()
	}
	p.cmu.Unlock()
	p.wg.Wait()
}

func (p *pgProxy) accept() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.conns.Add(1)
		p.wg.Add(1)
		go func() { defer p.wg.Done(); p.serve(c) }()
	}
}

func (p *pgProxy) track(cb *closeBoth) bool {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	if p.closed {
		return false
	}
	p.live[cb] = struct{}{}
	return true
}

func (p *pgProxy) untrack(cb *closeBoth) {
	p.cmu.Lock()
	delete(p.live, cb)
	p.cmu.Unlock()
	cb.close()
}

func (p *pgProxy) serve(raw net.Conn) {
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	client := raw
	var startup []byte
	for startup == nil {
		var hdr [8]byte
		if _, err := io.ReadFull(client, hdr[:]); err != nil {
			_ = client.Close()
			return
		}
		size := binary.BigEndian.Uint32(hdr[:4])
		code := binary.BigEndian.Uint32(hdr[4:])
		if size < 8 || size > pgMaxStartupSize {
			_ = client.Close()
			return
		}
		switch {
		case size == 8 && code == pgSSLRequest:
			if p.tls == nil || client != raw {
				if _, err := client.Write([]byte{'N'}); err != nil {
					_ = client.Close()
					return
				}
				continue
			}
			if _, err := client.Write([]byte{'S'}); err != nil {
				_ = client.Close()
				return
			}
			tc := tls.Server(raw, p.tls)
			if err := tc.HandshakeContext(context.Background()); err != nil { // the deadline above bounds it
				_ = raw.Close()
				return
			}
			p.tlsConns.Add(1)
			client = tc
		case size == 8 && code == pgGSSENCRequest:
			if _, err := client.Write([]byte{'N'}); err != nil {
				_ = client.Close()
				return
			}
		default:
			// A startup message or a cancel request: pass it on whole.
			msg := make([]byte, size)
			copy(msg, hdr[:])
			if _, err := io.ReadFull(client, msg[8:]); err != nil {
				_ = client.Close()
				return
			}
			startup = msg
			if code == pgCancelRequest {
				p.cancel(client, msg)
				return
			}
		}
	}
	_ = raw.SetDeadline(time.Time{})

	server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	cb := &closeBoth{a: client, b: server}
	if !p.track(cb) {
		cb.close()
		return
	}
	defer p.untrack(cb)
	if _, err := server.Write(startup); err != nil {
		return
	}

	// cutting is set, by the client side, just before it forwards a COMMIT
	// that is to be cut. Every earlier answer has reached the client by
	// then (the client waits for it before sending COMMIT), so the next
	// bytes from the server are the COMMIT's answer.
	var cutting atomic.Bool
	go func() {
		defer cb.close()
		buf := make([]byte, 32<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 && cutting.Load() {
				p.cuts.Add(1)
				switch buf[0] {
				case 'C':
					p.cutsOK.Add(1)
				case 'E':
					p.cutsErr.Add(1)
				default:
					p.cutsNone.Add(1)
				}
				return
			}
			if n > 0 {
				if _, werr := client.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if cutting.Load() {
					p.cuts.Add(1)
					p.cutsNone.Add(1)
				}
				return
			}
		}
	}()

	r := bufio.NewReaderSize(client, 32<<10)
	w := bufio.NewWriterSize(server, 32<<10)
	var hdr [5]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(hdr[1:])
		if size < 4 || size > pgMaxMessageSize {
			return
		}
		body := make([]byte, size-4)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		cut := false
		if hdr[0] == 'Q' && isCommit(body) {
			p.commits.Add(1)
			cut = p.decide()
		}
		if cut {
			cutting.Store(true)
		}
		if _, err := w.Write(hdr[:]); err != nil {
			return
		}
		if _, err := w.Write(body); err != nil {
			return
		}
		if cut || r.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return
			}
		}
		if cut {
			// Wait for the answer (the server goroutine closes both),
			// sending nothing more.
			_, _ = io.Copy(io.Discard, r)
			return
		}
	}
}

// cancel forwards a cancel request to Postgres in plaintext.
func (p *pgProxy) cancel(client net.Conn, msg []byte) {
	defer func() { _ = client.Close() }()
	server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", p.upstream)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	_ = server.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := server.Write(msg); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, server) // Postgres closes it when done
}

// isCommit says whether a simple-query body is COMMIT (pgx's tx.Commit
// sends "commit" as a simple query).
func isCommit(body []byte) bool {
	q := strings.TrimRight(string(body), "\x00")
	q = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(q), ";"))
	return strings.EqualFold(q, "commit") || strings.EqualFold(q, "end") || strings.EqualFold(q, "commit transaction")
}

// CutCall is a one-call money connection to the ledger through its own
// cutProxy. Open it, let it connect, arm it, make the call: the call's
// connection is cut after the ledger has answered.
type CutCall struct {
	Client ledgerv1.LedgerServiceClient
	cc     *grpc.ClientConn
	proxy  *cutProxy
}

// openCutCall dials addr through a new cut proxy and waits until the
// connection is ready (TLS and HTTP/2 set up), so that what the server
// sends after Arm is about the call.
func openCutCall(ctx context.Context, addr string, creds credentials.TransportCredentials) (*CutCall, error) {
	p, err := newCutProxy(addr)
	if err != nil {
		return nil, err
	}
	cc, err := grpc.NewClient(p.Addr(), grpc.WithTransportCredentials(creds))
	if err != nil {
		p.Close()
		return nil, err
	}
	c := &CutCall{Client: ledgerv1.NewLedgerServiceClient(cc), cc: cc, proxy: p}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cc.Connect()
	for s := cc.GetState(); s != connectivity.Ready; s = cc.GetState() {
		if !cc.WaitForStateChange(rctx, s) {
			c.Close()
			return nil, fmt.Errorf("prove: cut connection not ready: %w", rctx.Err())
		}
	}
	// Let the handshake's last control frames (SETTINGS acks) pass.
	time.Sleep(20 * time.Millisecond)
	p.Arm()
	return c, nil
}

// Close tears the call's connection down and reports what the proxy did.
func (c *CutCall) Close() CutResult {
	res := c.proxy.Result(100 * time.Millisecond)
	_ = c.cc.Close()
	c.proxy.Close()
	return res
}
