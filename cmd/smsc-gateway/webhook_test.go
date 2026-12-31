//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/gateway"
	"github.com/idnteq/go-smsc/smpp"
)

// webhook takes callbacks and remembers how often it got each message id.
type webhook struct {
	mu  sync.Mutex
	got map[string]int
}

func (w *webhook) serve(t *testing.T, ln net.Listener) {
	srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&m)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.got[m.ID]++
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func (w *webhook) count() (messages, copies int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range w.got {
		copies += n
	}
	return len(w.got), copies
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func heldBy(h *nextHop) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.held)
}

// A webhook accepts connections and never answers. The receipts of an SMPP
// client and of another webhook come as if nothing was wrong. Its own wait over
// a restart and come when it answers.
func TestHangingWebhook(t *testing.T) {
	hop := newNextHop(t, 0)
	hop.receipts, hop.hold = true, true
	p := newProcess(t, hop, 5, 500)
	p.env = append(p.env, "GW_CALLBACK_ALLOW=127.0.0.1", "GW_FORWARD_WORKERS=20")
	store, err := gateway.NewMessageStore(filepath.Join(p.dir, "data"), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateway.NewAPIKeyStore(store).Create("test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	hung := listen(t, "127.0.0.1:0")
	var conns []net.Conn
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			c, err := hung.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()
	good := &webhook{got: map[string]int{}}
	goodLn := listen(t, "127.0.0.1:0")
	good.serve(t, goodLn)

	p.start()
	b := p.bind("b")
	post := func(to string, n int, ln net.Listener) {
		var msgs []string
		for i := range n {
			msgs = append(msgs, fmt.Sprintf(`{"to":"%s%04d","from":"SHOP","body":"x"}`, to, i))
		}
		req, _ := http.NewRequest("POST", "http://"+p.web+"/api/v1/sms/batch",
			strings.NewReader(fmt.Sprintf(`{"callback_url":"http://%s/dlr","messages":[%s]}`, ln.Addr(), strings.Join(msgs, ","))))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if out, _ := io.ReadAll(resp.Body); resp.StatusCode/100 != 2 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
	}
	const forHung, forGood, forB = 500, 300, 300
	post("4915", forHung, hung)
	waitUntil(t, "the messages of the hanging webhook", func() bool { return heldBy(hop) == forHung })
	post("4916", forGood, goodLn)
	for i := range forB { // one after the other, each would wait for the disk
		b.send(smpp.CmdSubmitSM, append([]byte(fmt.Sprintf("\x00\x05\x00OTA\x00\x01\x014917%04d\x00\x00\x00\x00\x00\x00", i)), 1, 0, 0, 0, 2, 'h', 'i'))
	}
	const all = forHung + forGood + forB
	waitUntil(t, "all receipts ready", func() bool { return heldBy(hop) == all })
	time.Sleep(500 * time.Millisecond) // the answers are recorded
	start := time.Now()
	for _, send := range hop.held { // the first ones are for the hanging webhook
		send()
	}
	var tookGood, tookB time.Duration
	for end := time.Now().Add(120 * time.Second); (tookGood == 0 || tookB == 0) && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if n, _ := good.count(); tookGood == 0 && n == forGood {
			tookGood = time.Since(start)
		}
		if tookB == 0 && len(b.receipts) == forB {
			tookB = time.Since(start)
		}
	}
	n, _ := good.count()
	t.Logf("SMPP client: %d of %d receipts, all after %s; good webhook: %d of %d, all after %s", len(b.receipts), forB, tookB, n, forGood, tookGood)
	if tookB == 0 || tookB > 5*time.Second {
		t.Error("the hanging webhook holds up the SMPP client")
	}
	if tookGood == 0 || tookGood > 5*time.Second {
		t.Error("the hanging webhook holds up the other one")
	}

	p.signal()
	p.exit(20 * time.Second)
	_ = hung.Close()
	<-accepted
	for _, c := range conns {
		_ = c.Close()
	}
	back := &webhook{got: map[string]int{}}
	back.serve(t, listen(t, hung.Addr().String()))
	p.start()
	start = time.Now()
	for end := start.Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if n, _ := back.count(); n == forHung {
			break
		}
	}
	n, copies := back.count()
	t.Logf("after a restart: %d of %d, %d copies, in %s", n, forHung, copies, time.Since(start))
	if n != forHung {
		t.Error("receipts for the hanging webhook are lost")
	}
}
