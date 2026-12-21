package processing

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Listener is the issuer's framed ISO 8583 endpoint: TLS 1.3, client
// certificates required, and only the network's certificate is served. One
// connection carries one frame and, for a request, its answer; after an
// advice the connection is closed once the advice is processed, which is
// how the network knows it may send the next frame.
type Listener struct {
	eng     *Engine
	tls     *tls.Config
	timeout time.Duration

	mu     sync.Mutex
	ln     net.Listener
	conns  sync.WaitGroup
	closed bool
}

// NewListener serves eng with server TLS configuration tcfg (from
// mtls.ServerConfig). timeout bounds one exchange (default 10s).
func NewListener(eng *Engine, tcfg *tls.Config, timeout time.Duration) *Listener {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Listener{eng: eng, tls: tcfg, timeout: timeout}
}

// Serve accepts connections on ln (a plain TCP listener; TLS is added
// here) until Close.
func (l *Listener) Serve(ln net.Listener) error {
	l.mu.Lock()
	l.ln = ln
	l.mu.Unlock()
	tln := tls.NewListener(ln, l.tls)
	for {
		c, err := tln.Accept()
		if err != nil {
			l.mu.Lock()
			closed := l.closed
			l.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		l.conns.Add(1)
		go func() {
			defer l.conns.Done()
			l.serve(c)
		}()
	}
}

// Close stops accepting and waits for exchanges in progress.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	ln := l.ln
	l.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	l.conns.Wait()
	return err
}

func (l *Listener) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	log := l.eng.log
	tc, ok := c.(*tls.Conn)
	if !ok {
		return
	}
	_ = tc.SetDeadline(time.Now().Add(l.timeout))
	ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
	defer cancel()
	if err := tc.HandshakeContext(ctx); err != nil {
		log.Warn("network connection refused: handshake failed", "remote", c.RemoteAddr().String())
		return
	}
	peer, err := mtls.PeerName(tc.ConnectionState())
	if err != nil || peer != l.eng.cfg.Network {
		log.Warn("network connection refused: caller is not the card network", "peer", peer)
		return
	}
	raw, err := cardnet.ReadFrame(tc)
	if err != nil {
		log.Warn("bad frame from the network")
		return
	}
	m, err := iso8583.Decode(raw)
	if err != nil {
		// A FieldError names the field and a fixed reason, never a value.
		log.Warn("undecodable message from the network", "error", err.Error())
		return
	}
	resp, err := l.eng.Handle(ctx, m)
	if err != nil {
		log.Error("message not processed", "mti", m.MTI, "stan", m.STAN, "rrn", m.RRN, "error", err.Error())
		return
	}
	if resp != nil {
		if err := cardnet.WriteFrame(tc, resp); err != nil {
			// The network may have given up already (it then stands in).
			log.Info("answer not delivered", "mti", m.MTI, "stan", m.STAN, "rrn", m.RRN)
		}
	}
}
