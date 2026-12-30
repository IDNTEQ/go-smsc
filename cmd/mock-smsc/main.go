// mock-smsc is an SMSC for load tests and local stacks: it accepts every
// submit_sm and reports it as delivered after some time. GET / on the -http
// address returns how many messages came in and how many of them were second
// copies (same number and same payload), and starts the count again.
package main

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/mocksmsc"
)

type options struct {
	smsc     mocksmsc.Config
	httpAddr string
	verbose  bool
}

func parse(args []string) (options, error) {
	fs := flag.NewFlagSet("mock-smsc", flag.ContinueOnError)
	host := fs.String("host", "127.0.0.1", "SMPP listen address")
	port := fs.Int("port", 2775, "SMPP port")
	httpAddr := fs.String("http", "127.0.0.1:8090", "address of the counters")
	delay := fs.Duration("delay", 2*time.Second, "time a delivery takes")
	after := fs.Bool("response-after-delivery", true, "answer submit_sm after the delivery, then send the receipt; false answers at once and sends the receipt after 1 to 2 times -delay")
	rate := fs.Float64("dlr-success-rate", 1, "part of the messages reported as delivered, above 0 up to 1; the others are reported as UNDELIV")
	moPayload := fs.String("mo-payload", "", "hex payload of an MO (the card's answer) sent to the client after each successful receipt; empty = none")
	moDelay := fs.Duration("mo-delay", 100*time.Millisecond, "time from the receipt to the MO, up to twice as long")
	verbose := fs.Bool("v", false, "log every message")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}

	var errs []error
	if fs.NArg() > 0 {
		errs = append(errs, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if *delay < time.Millisecond {
		errs = append(errs, errors.New("-delay must be at least 1ms"))
	}
	if !(*rate > 0 && *rate <= 1) {
		errs = append(errs, errors.New("-dlr-success-rate must be above 0 and at most 1"))
	}
	if *moDelay < time.Millisecond {
		errs = append(errs, errors.New("-mo-delay must be at least 1ms"))
	}
	mo, err := hex.DecodeString(*moPayload)
	if err != nil {
		errs = append(errs, fmt.Errorf("-mo-payload: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return options{}, err
	}

	cfg := mocksmsc.Config{
		Host: *host, Port: *port,
		DLRDelayMs: int(delay.Milliseconds()), DLRSuccessRate: *rate,
		EnableMO: len(mo) > 0, MODelayMs: int(moDelay.Milliseconds()), MOPayload: mo,
	}
	if *after {
		cfg.RespDelayMs = cfg.DLRDelayMs
	}
	return options{smsc: cfg, httpAddr: *httpAddr, verbose: *verbose}, nil
}

func main() {
	opts, err := parse(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	logger := zap.NewNop()
	if opts.verbose {
		if logger, err = zap.NewDevelopment(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	srv := mocksmsc.NewServer(opts.smsc, logger)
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
	fmt.Fprintln(os.Stderr, http.ListenAndServe(opts.httpAddr, nil))
	os.Exit(1)
}
