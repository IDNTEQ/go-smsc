// Command testreport checks the output of "go test -json" for CI.
//
//	go test -race -count=1 -json ./... > test-report.json
//	go run ./tools/testreport -allow .github/test-skips.txt test-report.json
//
// It fails when a package failed to build, a test failed, a test or package
// started and did not end (go test was killed), no test ran, or a
// test skipped without an entry in the allow-list. A skipped test counts as a
// failure because a test that silently skips proves nothing (gsm0348 passed CI
// for months with its golden-vector test skipping itself).
//
// Allow-list lines are "<package> <test>  # <reason>"; the reason is
// required. Blank lines and lines starting with # are ignored.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
)

type event struct {
	Action  string
	Package string
	Test    string
	Output  string
}

type allowEntry struct {
	reason string
	used   bool
}

func main() {
	allowPath := flag.String("allow", "", "allow-list of tests that may skip")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: testreport [-allow file] test-report.json")
		os.Exit(2)
	}
	allow, err := readAllow(*allowPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testreport:", err)
		os.Exit(2)
	}
	f, err := os.Open(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "testreport:", err)
		os.Exit(2)
	}
	defer func() { _ = f.Close() }()
	if !report(f, allow, os.Stdout) {
		os.Exit(1)
	}
}

func readAllow(path string) (map[string]*allowEntry, error) {
	allow := map[string]*allowEntry{}
	if path == "" {
		return allow, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, reason, ok := strings.Cut(line, "#")
		reason = strings.TrimSpace(reason)
		fields := strings.Fields(key)
		if !ok || reason == "" || len(fields) != 2 {
			return nil, fmt.Errorf("%s:%d: want \"<package> <test>  # <reason>\"", path, i+1)
		}
		allow[fields[0]+" "+fields[1]] = &allowEntry{reason: reason}
	}
	return allow, nil
}

// report prints a summary and returns false when CI must fail.
func report(r io.Reader, allow map[string]*allowEntry, w io.Writer) bool {
	output := map[string]*strings.Builder{} // per test (or package), for failures
	var failed, skipped, buildFailed []string
	passed := 0
	running := map[string]bool{} // started, no result yet
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		var e event
		if err := json.Unmarshal(line, &e); err != nil {
			// go test prints some build errors as plain text before the JSON.
			_, _ = fmt.Fprintf(w, "%s\n", line)
			continue
		}
		key := e.Package
		if e.Test != "" {
			key += " " + e.Test
		}
		switch e.Action {
		case "start", "run":
			running[key] = true
		case "pass", "fail", "skip":
			delete(running, key)
		}
		switch e.Action {
		case "output", "build-output":
			b := output[key]
			if b == nil {
				b = &strings.Builder{}
				output[key] = b
			}
			b.WriteString(e.Output)
		case "pass":
			if e.Test != "" {
				passed++
			}
		case "fail":
			failed = append(failed, key)
		case "build-fail":
			buildFailed = append(buildFailed, key)
		case "skip":
			if e.Test != "" { // a package without test files also "skips"
				skipped = append(skipped, key)
			}
		}
	}
	if err := sc.Err(); err != nil {
		_, _ = fmt.Fprintln(w, "testreport: read:", err)
		return false
	}

	ok := true
	for _, k := range buildFailed {
		ok = false
		_, _ = fmt.Fprintf(w, "BUILD FAIL %s\n%s\n", k, text(output[k]))
	}
	for _, k := range failed {
		ok = false
		// Package-level failures repeat the test output; print only tests,
		// and packages that failed without a failing test (e.g. TestMain, panic).
		if !strings.Contains(k, " ") && hasFailedTest(failed, k) {
			continue
		}
		_, _ = fmt.Fprintf(w, "FAIL %s\n%s\n", k, text(output[k]))
	}
	sort.Strings(skipped)
	var unallowed []string
	for _, k := range skipped {
		if a := allow[k]; a != nil {
			a.used = true
			_, _ = fmt.Fprintf(w, "allowed skip: %s (%s)\n", k, a.reason)
			continue
		}
		unallowed = append(unallowed, k)
	}
	for _, k := range unallowed {
		ok = false
		_, _ = fmt.Fprintf(w, "SKIP NOT ALLOWED %s\n%s\n", k, text(output[k]))
	}
	var stale []string
	for k, a := range allow {
		if !a.used {
			stale = append(stale, k)
		}
	}
	sort.Strings(stale)
	for _, k := range stale {
		_, _ = fmt.Fprintf(w, "note: allow-list entry did not skip: %s\n", k)
	}
	for _, k := range slices.Sorted(maps.Keys(running)) {
		ok = false
		_, _ = fmt.Fprintf(w, "DID NOT END %s\n%s\n", k, text(output[k]))
	}
	if passed == 0 {
		ok = false
		_, _ = fmt.Fprintln(w, "no test passed")
	}
	_, _ = fmt.Fprintf(w, "\n%d passed, %d failed, %d skipped (%d not allowed), %d build failures\n",
		passed, countTests(failed), len(skipped), len(unallowed), len(buildFailed))
	if len(unallowed) > 0 {
		_, _ = fmt.Fprintln(w, "A skipped test fails CI. Make it run, or add it to the allow-list with a reason.")
	}
	return ok
}

func hasFailedTest(failed []string, pkg string) bool {
	for _, k := range failed {
		if strings.HasPrefix(k, pkg+" ") {
			return true
		}
	}
	return false
}

func countTests(keys []string) int {
	n := 0
	for _, k := range keys {
		if strings.Contains(k, " ") {
			n++
		}
	}
	return n
}

func text(b *strings.Builder) string {
	if b == nil {
		return ""
	}
	return b.String()
}
