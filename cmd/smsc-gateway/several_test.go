//go:build unix

package main

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// another prepares a second instance with the same database and next hop.
func (p *gatewayProcess) another(name string) *gatewayProcess {
	q := *p
	q.dir, q.smpp, q.web = p.t.TempDir(), freeAddr(p.t), freeAddr(p.t)
	q.env = append(append([]string(nil), p.env...), "GW_DATABASE_URL="+p.database, "GW_INSTANCE="+name, "GW_LISTEN_ADDR="+q.smpp, "GW_HTTP_ADDR="+q.web, "GW_METRICS_ADDR="+freeAddr(p.t))
	return &q
}

// load submits messages for other numbers each time, until stop is called.
type load struct {
	rc       *rawClient
	prefix   string
	mu       sync.Mutex
	accepted []string
	quit     chan struct{}
	done     chan struct{}
}

func startLoad(rc *rawClient, prefix string) *load {
	l := &load{rc: rc, prefix: prefix, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		t := time.NewTicker(10 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			select {
			case <-l.quit:
				return
			case <-t.C:
			}
			dest := fmt.Sprintf("%s%05d", prefix, i)
			b := []byte("\x00\x05\x00OTA\x00\x01\x01" + dest + "\x00\x00\x00\x00\x00\x00")
			rc.mu.Lock()
			rc.seq++
			_, err := rc.c.Write(rawPDU(smpp.CmdSubmitSM, 0, rc.seq, append(b, 1, 0, 0, 0, 2, 'h', 'i')))
			rc.mu.Unlock()
			if err != nil {
				return
			}
			select {
			case s := <-rc.answers:
				if s == 0 {
					l.mu.Lock()
					l.accepted = append(l.accepted, dest)
					l.mu.Unlock()
				}
			case <-l.quit:
				return
			}
		}
	}()
	return l
}

func (l *load) stop() []string {
	close(l.quit)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted
}

// databaseProxy is the way to the database, which can be cut.
type databaseProxy struct {
	ln    net.Listener
	to    string
	mu    sync.Mutex
	cut   bool
	conns []net.Conn
}

// behindProxy lets p reach its database through a proxy.
func (p *gatewayProcess) behindProxy() *databaseProxy {
	p.t.Helper()
	u, err := url.Parse(p.database)
	if err != nil {
		p.t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = ln.Close() })
	x := &databaseProxy{ln: ln, to: u.Host}
	u.Host = ln.Addr().String()
	p.env = append(p.env, "GW_DATABASE_URL="+u.String())
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go x.pass(c)
		}
	}()
	return x
}

func (x *databaseProxy) pass(c net.Conn) {
	d, err := net.Dial("tcp", x.to)
	if err != nil {
		_ = c.Close()
		return
	}
	x.mu.Lock()
	x.conns = append(x.conns, c, d)
	cut := x.cut
	x.mu.Unlock()
	if cut {
		_, _ = c.Close(), d.Close()
		return
	}
	go func() { _, _ = io.Copy(c, d); _ = c.Close() }()
	_, _ = io.Copy(d, c)
	_ = d.Close()
}

func (x *databaseProxy) set(cut bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.cut = cut
	if cut {
		for _, c := range x.conns {
			_ = c.Close()
		}
		x.conns = nil
	}
}

// Two instances share one connection to the next hop while clients submit at
// both. Whatever happens to one of them, no message is sent twice and each
// accepted one gets its result.
func TestSeveralInstances(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unknown bool // what was with the next hop can end as unknown
		act     func(t *testing.T, one *gatewayProcess, db *databaseProxy)
	}{
		{"kill", true, func(t *testing.T, one *gatewayProcess, _ *databaseProxy) {
			if err := one.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			<-one.exited
		}},
		{"freeze", true, func(t *testing.T, one *gatewayProcess, _ *databaseProxy) {
			if err := one.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			time.Sleep(25 * time.Second) // it is taken over meanwhile
			if err := one.cmd.Process.Signal(syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			select {
			case <-one.exited:
			case <-time.After(10 * time.Second):
				t.Errorf("runs on after its takeover\n%s", one.log())
			}
		}},
		{"no database", true, func(t *testing.T, one *gatewayProcess, db *databaseProxy) {
			db.set(true)
			time.Sleep(25 * time.Second)
			db.set(false)
			select {
			case <-one.exited: // another one has its messages
			case <-time.After(10 * time.Second):
				t.Errorf("runs on after its takeover\n%s", one.log())
			}
		}},
		{"stop", false, func(t *testing.T, one *gatewayProcess, _ *databaseProxy) {
			one.signal()
			one.exit(20 * time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hop := newNextHop(t, 50*time.Millisecond)
			hop.receipts = true
			one := newProcess(t, hop, 30, 100)
			db := one.behindProxy()
			one.start()
			two := one.another("two")
			two.start()
			waitUntil(t, "one has the connection", func() bool { return strings.Contains(one.log(), "southbound pool added") })

			a, b := one.bind("a"), two.bind("b")
			loadA, loadB := startLoad(a, "491"), startLoad(b, "492")
			time.Sleep(2 * time.Second)
			tc.act(t, one, db)
			accepted := loadA.stop()
			a2 := two.bind("a") // the receipts come where its session is
			time.Sleep(2 * time.Second)
			accepted = append(accepted, loadB.stop()...)
			if len(accepted) < 300 {
				t.Errorf("only %d accepted", len(accepted))
			}

			results := func(dest string) (out []string) {
				for _, rc := range []*rawClient{a, a2, b} {
					rc.mu.Lock()
					out = append(out, rc.results[dest]...)
					rc.mu.Unlock()
				}
				return out
			}
			missing := accepted
			for end := time.Now().Add(60 * time.Second); len(missing) > 0 && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
				var left []string
				for _, d := range missing {
					if len(results(d)) == 0 {
						left = append(left, d)
					}
				}
				missing = left
			}
			if len(missing) > 0 {
				t.Errorf("%d of %d without a result, the first is %s", len(missing), len(accepted), missing[0])
			}
			unknown := 0
			for _, d := range accepted {
				r := results(d)
				hop.mu.Lock()
				n := hop.got[d]
				hop.mu.Unlock()
				switch {
				case n > 1:
					t.Errorf("%s was sent %d times", d, n)
				case len(r) > 0 && r[0] == "UNKNOWN":
					unknown++
				case len(r) > 0 && (r[0] != "DELIVRD" || n != 1):
					t.Errorf("%s: %v, sent %d times", d, r, n)
				}
			}
			t.Logf("%d accepted, %d unknown", len(accepted), unknown)
			if unknown > 110 || unknown > 0 && !tc.unknown {
				t.Errorf("%d unknown", unknown)
			}
			if t.Failed() {
				t.Logf("log of two (%s):\n%s", filepath.Join(two.dir, "log"), lastLines(two.log(), 60))
			}
		})
	}
}

func lastLines(s string, n int) string {
	l := strings.Split(s, "\n")
	return strings.Join(l[max(0, len(l)-n):], "\n")
}
