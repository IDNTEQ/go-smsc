//go:build unix

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// frozenEngine binds a client in a process of its own and stops that process
// with SIGSTOP: the TCP connection stays up, and nothing answers.
func (p *gatewayProcess) frozenEngine(id string) *os.Process {
	t := p.t
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestEngineProcess$")
	cmd.Env = append(os.Environ(), "TEST_ENGINE="+p.smpp+"|"+id)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if _, err := out.Read(make([]byte, 5)); err != nil { // it has bound
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	return cmd.Process
}

// TestEngineProcess is the process of frozenEngine; on its own it does nothing.
func TestEngineProcess(t *testing.T) {
	addr, id, ok := strings.Cut(os.Getenv("TEST_ENGINE"), "|")
	if !ok {
		return
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(rawPDU(smpp.CmdBindTransceiver, 0, 1, []byte(id+"\x00pw-"+id+"\x00\x00\x34\x00\x00\x00"))); err != nil {
		t.Fatal(err)
	}
	for {
		cmd, _, seq, _, err := readRawPDU(c)
		if err != nil {
			return
		}
		switch cmd {
		case smpp.CmdBindTransceiverResp:
			fmt.Println("bound")
		case smpp.CmdDeliverSM, smpp.CmdEnquireLink:
			_, _ = c.Write(rawPDU(cmd|0x80000000, 0, seq, []byte{0}[:min(1, int(cmd&1))]))
		}
	}
}

// One of three sessions of client a is frozen. The receipts of client b come
// as if nothing was wrong, those of a at its other sessions, and what the
// frozen one had is there soon after the time it has to answer.
func TestFrozenSession(t *testing.T) {
	hop := newNextHop(t, 0)
	hop.receipts = true
	p := newProcess(t, hop, 30, 100)
	p.start()
	a1, a2, b := p.bind("a"), p.bind("a"), p.bind("b")
	p.frozenEngine("a")

	const forA, forB = 1500, 300
	for i := range forA {
		if s := a1.submit(fmt.Sprintf("4916%06d", i)); s != 0 {
			t.Fatalf("submit: 0x%X", s)
		}
	}
	bStart := time.Now()
	start := bStart // each submit waits for the disk: not what is measured here
	for i := range forB {
		if s := b.submit(fmt.Sprintf("4917%06d", i)); s != 0 {
			t.Fatalf("submit: 0x%X", s)
		}
	}
	gotA := func() int { return len(a1.receipts) + len(a2.receipts) }
	var tookA, tookB, quickA time.Duration
	for end := time.Now().Add(150 * time.Second); (tookA == 0 || tookB == 0) && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if tookB == 0 && len(b.receipts) >= forB {
			tookB = time.Since(bStart)
		}
		if quickA == 0 && gotA() >= forA-100 {
			quickA = time.Since(start)
		}
		if tookA == 0 && gotA() >= forA {
			tookA = time.Since(start)
		}
	}
	t.Logf("b: %d of %d receipts, all after %s; a: %d of %d, all but 100 after %s, all after %s",
		len(b.receipts), forB, tookB, gotA(), forA, quickA, tookA)
	if tookB == 0 || tookB > 5*time.Second {
		t.Error("the frozen session of a holds up b")
	}
	if quickA == 0 || quickA > 8*time.Second {
		t.Error("the frozen session of a holds up its other sessions")
	}
	if tookA == 0 || tookA > 20*time.Second {
		t.Error("the receipts of the frozen session do not come at the others in time")
	}
}
