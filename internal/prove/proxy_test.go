package prove

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// The cut proxy passes traffic until armed; armed, it lets the request
// through, swallows the answer and drops the connection.
func TestCutProxyCutsAfterTheAnswer(t *testing.T) {
	ln := listen(t)
	got := make(chan string, 4)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			got <- strings.TrimSpace(line)
			_, _ = c.Write([]byte(strings.Repeat("a", 300)))
		}
	}()
	p, err := newCutProxy(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	if _, err := c.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 300)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("unarmed proxy must pass the answer: %v", err)
	}
	p.Arm()
	if _, err := c.Write([]byte("during\n")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := c.Read(buf)
	if err == nil || n > 0 {
		t.Fatalf("armed proxy delivered %d bytes (err %v); want a dropped connection", n, err)
	}
	if <-got != "before" || <-got != "during" {
		t.Fatal("server did not get both requests")
	}
	res := p.Result(time.Second)
	if !res.Cut || !res.AfterAnswer || res.Swallowed < cutAnswerBytes {
		t.Fatalf("result %+v, want a cut after the answer", res)
	}
}

// fakePG answers a startup with 'Z' and every simple query with
// CommandComplete, recording the queries.
func fakePG(t *testing.T, ln net.Listener, queries chan<- string) {
	t.Helper()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			r := bufio.NewReader(c)
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return
			}
			rest := make([]byte, binary.BigEndian.Uint32(hdr[:])-4)
			if _, err := io.ReadFull(r, rest); err != nil {
				return
			}
			_, _ = c.Write(pgMsg('Z', []byte{'I'}))
			for {
				var h [5]byte
				if _, err := io.ReadFull(r, h[:]); err != nil {
					return
				}
				body := make([]byte, binary.BigEndian.Uint32(h[1:])-4)
				if _, err := io.ReadFull(r, body); err != nil {
					return
				}
				queries <- strings.TrimRight(string(body), "\x00")
				_, _ = c.Write(append(pgMsg('C', []byte("OK\x00")), pgMsg('Z', []byte{'I'})...))
			}
		}()
	}
}

func pgMsg(typ byte, body []byte) []byte {
	b := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[1:], uint32(len(body)+4)) //nolint:gosec // test sizes
	return append(b, body...)
}

func startup() []byte {
	body := []byte("\x00\x03\x00\x00user\x00x\x00\x00")
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(len(body)+4)) //nolint:gosec // test sizes
	return append(b, body...)
}

func query(t *testing.T, c net.Conn, q string) (answered bool) {
	t.Helper()
	if _, err := c.Write(pgMsg('Q', []byte(q+"\x00"))); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var h [5]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return false
	}
	rest := make([]byte, binary.BigEndian.Uint32(h[1:])-4)
	if _, err := io.ReadFull(c, rest); err != nil {
		t.Fatal(err)
	}
	var z [6]byte
	if _, err := io.ReadFull(c, z[:]); err != nil {
		t.Fatal(err)
	}
	return true
}

// The Postgres proxy terminates TLS, passes queries, and on demand cuts a
// COMMIT after Postgres answered it.
func TestPGProxyCutsACommitAfterPostgresAnswered(t *testing.T) {
	ln := listen(t)
	queries := make(chan string, 16)
	go fakePG(t, ln, queries)

	ca := mtlstest.NewCA(t, "pg-test")
	f := ca.Issue("postgres")
	cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPGProxy(ln.Addr().String(), &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	raw, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	ssl := make([]byte, 8)
	binary.BigEndian.PutUint32(ssl, 8)
	binary.BigEndian.PutUint32(ssl[4:], pgSSLRequest)
	if _, err := raw.Write(ssl); err != nil {
		t.Fatal(err)
	}
	var s [1]byte
	if _, err := io.ReadFull(raw, s[:]); err != nil || s[0] != 'S' {
		t.Fatalf("SSLRequest answered %q, %v", s[:], err)
	}
	pool := x509.NewCertPool()
	pem, err := os.ReadFile(f.CA)
	if err != nil {
		t.Fatal(err)
	}
	pool.AppendCertsFromPEM(pem)
	c := tls.Client(raw, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12})
	if _, err := c.Write(startup()); err != nil {
		t.Fatal(err)
	}
	var z [6]byte
	if _, err := io.ReadFull(c, z[:]); err != nil {
		t.Fatal(err)
	}

	if !query(t, c, "select 1") || !query(t, c, "commit") {
		t.Fatal("an unarmed proxy must answer")
	}
	p.CutNextCommits(1)
	if !query(t, c, "select 2") {
		t.Fatal("only COMMIT is cut")
	}
	if query(t, c, "COMMIT") {
		t.Fatal("the armed COMMIT was answered")
	}
	var seen []string
	for range 4 {
		seen = append(seen, <-queries)
	}
	if seen[3] != "COMMIT" {
		t.Fatalf("Postgres got %v; the cut COMMIT must reach it", seen)
	}
	deadline := time.Now().Add(2 * time.Second)
	for p.Stats().Cuts == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	st := p.Stats()
	if st.TLS != 1 || st.Commits != 2 || st.Cuts != 1 || st.CutsOnOK != 1 {
		t.Fatalf("stats %+v", st)
	}
}

func TestIsCommit(t *testing.T) {
	for q, want := range map[string]bool{"commit\x00": true, " COMMIT; \x00": true, "end": true, "select 1": false, "rollback": false} {
		if isCommit([]byte(q)) != want {
			t.Errorf("isCommit(%q) != %v", q, want)
		}
	}
}
