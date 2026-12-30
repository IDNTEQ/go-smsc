package gateway

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Messages in progress beyond the concurrent streams an SMSF allows on one
// HTTP/2 connection go over more connections: GW_5G_WINDOW is the limit, not
// the peer's SETTINGS. With GW_5G_LOAD set it measures the 5G module:
//
//	GW_5G_LOAD=20000 GW_5G_LOAD_WINDOW=5000 GW_5G_LOAD_DELAY=1s go test ./gateway -run TestFiveGMoreMessagesThanStreams -v
func TestFiveGMoreMessagesThanStreams(t *testing.T) {
	messages, window, delay := 600, 300, 200*time.Millisecond
	load := os.Getenv("GW_5G_LOAD") != ""
	if load {
		messages, _ = strconv.Atoi(os.Getenv("GW_5G_LOAD"))
		window, _ = strconv.Atoi(os.Getenv("GW_5G_LOAD_WINDOW"))
		delay, _ = time.ParseDuration(os.Getenv("GW_5G_LOAD_DELAY"))
	}
	h := startFiveG(t, func(c *FiveGConfig) { c.Window, c.MTTimeout, c.Timeout = window, 30*time.Second, 10*time.Second })
	const numbers = 200
	for i := range numbers {
		dest := fmt.Sprintf("99910%06d", i)
		h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: smsfOnly(dest)}}
		h.core.mtPlans["smsf|"+testSupi(dest)] = []smsfAnswer{{rpdu: "02MR", delay: delay}}
	}
	var wg sync.WaitGroup
	var next, failed atomic.Int64
	start := time.Now()
	for range window {
		wg.Go(func() {
			for {
				n := int(next.Add(1)) - 1
				if n >= messages {
					return
				}
				dest := fmt.Sprintf("99910%06d", n%numbers)
				if resp, _, err := h.g.submit(BuildSubmitSMBody("1", dest, []byte("hi"))); err != nil || resp.Error != nil {
					if failed.Add(1) == 1 {
						t.Logf("first failure: %+v %v", resp, err)
					}
				}
			}
		})
	}
	wg.Wait()
	d := time.Since(start)
	t.Logf("%d messages, window %d, SMSF answers after %s with %d streams per connection: %.0f msg/s, %d connections, %d failed",
		messages, window, delay, smsfStreams, float64(messages)/d.Seconds(), h.core.smsfConns.Load(), failed.Load())
	h.core.mu.Lock()
	peak := h.core.peak
	h.core.mu.Unlock()
	if peak <= smsfStreams && !load {
		t.Errorf("at most %d messages at a time: they waited for the streams of one connection", peak)
	}
	if failed.Load() > 0 {
		t.Errorf("%d messages failed", failed.Load())
	}
	if want := int64((window + smsfStreams - 1) / smsfStreams); h.core.smsfConns.Load() > want {
		t.Errorf("%d connections for %d messages at a time, want at most %d", h.core.smsfConns.Load(), window, want)
	}
}
