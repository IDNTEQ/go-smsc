package gateway

import (
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

// A device can connect to any instance, and a message for it comes in at any.
func TestInstances_Devices(t *testing.T) {
	several(t)
	url := pgtest.URL(t)
	long := func(c *DeviceConfig) { c.MTTimeout, c.Hold = 20*time.Second, 20*time.Second }
	a := newDevTestAt(t, "a", url, long)
	b := newDevTestAt(t, "b", url, long)
	b.token = a.token
	waitUntil(t, "two instances", func() bool { return a.store.live() == 2 && b.store.live() == 2 })

	answer := func(f *fakeDev, gwID string) {
		t.Helper()
		mt := f.expect("sms.mt")
		f.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
		var d *smpp.Deliver
		select { // the engine has a session at each
		case d = <-a.got:
		case d = <-b.got:
		case <-time.After(wait):
			t.Fatal("no receipt")
		}
		if r := smpp.ParseDLRReceipt(string(d.Payload)); d.ReceiptMessageID() != gwID || r.Status != "DELIVRD" {
			t.Errorf("receipt %q, want one for %s", d.Payload, gwID)
		}
		f.nothing(100 * time.Millisecond)
	}

	// Two messages wait for the device at one instance, and it connects to the other.
	// A third one is from a program that uses the library and does not store it.
	first, second := a.submit(devMSISDN), a.submit(devMSISDN)
	if r, err := a.gw.Submitter().SubmitRaw(submitBody("1", 1, 1, devMSISDN, 0, 0x7f, 0xf6, 1, []byte("x"))); err != nil || r.Error != nil {
		t.Fatalf("%v, %v", r, err)
	}
	waitUntil(t, "the messages to wait", func() bool { return a.gw.State(a.dev.ID).Queued == 3 })
	atB, _ := b.connect(nil)
	m1 := atB.expect("sms.mt")
	atB.send(map[string]any{"type": "sms.mt.result", "re": m1["id"], "outcome": "rp-ack"})
	m2 := atB.expect("sms.mt")
	atB.send(map[string]any{"type": "sms.mt.result", "re": m2["id"], "outcome": "rp-ack"})
	got := map[string]bool{}
	for range 2 {
		select {
		case d := <-a.got:
			got[d.ReceiptMessageID()] = true
		case d := <-b.got:
			got[d.ReceiptMessageID()] = true
		case <-time.After(wait):
			t.Fatal("no receipt")
		}
	}
	if !got[first] || !got[second] {
		t.Errorf("receipts %v", got)
	}
	waitUntil(t, "the state", func() bool { st := a.gw.State(a.dev.ID); return st.Connected && st.Instance == "b" })

	answer(atB, a.submit(devMSISDN))
	answer(atB, b.submit(devMSISDN))

	// The newest connection wins.
	atA, _ := a.connect(nil)
	if code := atB.closeCode(); code != closeReplaced {
		t.Errorf("close %d, want 4409", code)
	}
	answer(atA, b.submit(devMSISDN))

	// The instance with the device dies.
	a.store.abandon()
	_ = atA.ws.CloseNow()
	waitUntil(t, "b alone", b.store.Alone)
	id := b.submit(devMSISDN)
	atB, _ = b.connect(nil)
	answer(atB, id)
}

// A token that is revoked at one instance ends the connection at another.
func TestInstances_RevokeDevice(t *testing.T) {
	several(t)
	url := pgtest.URL(t)
	a := newDevTestAt(t, "a", url, nil)
	b := newDevTestAt(t, "b", url, func(c *DeviceConfig) { c.ExpiryCheck = time.Hour })
	b.token = a.token
	f, _ := b.connect(nil)
	if _, err := a.gw.Revoke(a.dev.ID); err != nil {
		t.Fatal(err)
	}
	if code := f.closeCode(); code != websocket.StatusCode(closeRevoked) {
		t.Errorf("close %d, want 4410", code)
	}
	waitUntil(t, "no lease left", func() bool { return countRows(t, a.store, "leases WHERE name LIKE 'device:%'") == 0 })
}

// A device whose lease is gone has no entry, which look relies on.
func TestWithLease(t *testing.T) {
	all := withLease(nil, "device:x", []lease{{owner: 1}})
	if len(all["device:x"]) != 1 {
		t.Errorf("%v", all)
	}
	if all = withLease(all, "device:x", nil); len(all) != 0 {
		t.Errorf("%v after the lease has gone", all)
	}
}

// The device connects to another instance while its message, which could not be
// sent here, is being stored as not sent.
func TestDeviceMovesWhileUnsent(t *testing.T) {
	g := &DeviceGateway{sessions: map[string]*deviceSession{}}
	e := &mtEntry{}
	s := &deviceSession{id: "x", inflight: e}
	g.sessions["x"] = s
	passed := int32(0)
	e.keeper = &mtKeeper{
		send: func() error { return nil },
		unsent: func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			e.moved, s.inflight = 7, nil // as passOnDevice does
			delete(g.sessions, "x")
		},
		pass: func(to int32) { passed = to },
	}
	g.markMT("x", e)
	if passed != 7 {
		t.Errorf("passed on to %d, want 7", passed)
	}
}
