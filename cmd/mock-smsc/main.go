// mock-smsc is an SMSC for load tests: it accepts every submit_sm and reports
// it as delivered after a fixed time. GET / on the -http address returns how
// many messages came in and how many of them were second copies (same number
// and same payload), and starts the count again.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/mocksmsc"
)

func main() {
	host := flag.String("host", "127.0.0.1", "SMPP listen address")
	port := flag.Int("port", 2775, "SMPP port")
	httpAddr := flag.String("http", "127.0.0.1:8090", "address of the counters")
	delay := flag.Duration("delay", 2*time.Second, "time a delivery takes")
	after := flag.Bool("response-after-delivery", true, "answer submit_sm after the delivery, then send the receipt; false answers at once")
	flag.Parse()

	cfg := mocksmsc.Config{Host: *host, Port: *port, DLRSuccessRate: 1, DLRDelayMs: int(delay.Milliseconds())}
	if *after {
		cfg.RespDelayMs = cfg.DLRDelayMs
	}
	srv := mocksmsc.NewServer(cfg, zap.NewNop())
	if err := srv.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	http.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		type key struct{ dest, payload string }
		seen := map[key]bool{}
		msgs := srv.Store().Take()
		for _, m := range msgs {
			seen[key{m.DestAddr, string(m.Payload)}] = true
		}
		_, _ = fmt.Fprintf(w, `{"received": %d, "second_copies": %d}`+"\n", len(msgs), len(msgs)-len(seen))
	})
	fmt.Fprintln(os.Stderr, http.ListenAndServe(*httpAddr, nil))
	os.Exit(1)
}
