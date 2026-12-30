package main

import (
	"os"
	"strings"
	"testing"
)

func run(t *testing.T, input string, allow map[string]*allowEntry) (bool, string) {
	t.Helper()
	var out strings.Builder
	ok := report(strings.NewReader(input), allow, &out)
	return ok, out.String()
}

const passLine = `{"Action":"pass","Package":"p","Test":"TestA"}` + "\n"

func TestReportPass(t *testing.T) {
	ok, out := run(t, passLine+`{"Action":"skip","Package":"q"}`+"\n", nil)
	if !ok {
		t.Fatalf("want ok, got:\n%s", out)
	}
}

func TestReportSkipFails(t *testing.T) {
	in := passLine + `{"Action":"output","Package":"p","Test":"TestB","Output":"no vectors\n"}` + "\n" +
		`{"Action":"skip","Package":"p","Test":"TestB"}` + "\n"
	ok, out := run(t, in, map[string]*allowEntry{})
	if ok || !strings.Contains(out, "SKIP NOT ALLOWED p TestB") || !strings.Contains(out, "no vectors") {
		t.Fatalf("want failure naming the skip, got ok=%v:\n%s", ok, out)
	}
	ok, out = run(t, in, map[string]*allowEntry{"p TestB": {reason: "needs hardware"}})
	if !ok || !strings.Contains(out, "allowed skip: p TestB (needs hardware)") {
		t.Fatalf("allow-listed skip: ok=%v:\n%s", ok, out)
	}
}

func TestReportFailures(t *testing.T) {
	for name, in := range map[string]string{
		"test":  passLine + `{"Action":"fail","Package":"p","Test":"TestC"}` + "\n" + `{"Action":"fail","Package":"p"}` + "\n",
		"pkg":   passLine + `{"Action":"fail","Package":"p"}` + "\n",
		"build": passLine + `{"Action":"build-fail","ImportPath":"p","Package":"p"}` + "\n",
		"empty": "",
		// go test was killed while a test, or a package, still ran.
		"unfinished test":    `{"Action":"start","Package":"p"}` + "\n" + passLine + `{"Action":"run","Package":"p","Test":"TestD"}` + "\n",
		"unfinished package": passLine + `{"Action":"start","Package":"q"}` + "\n",
	} {
		if ok, out := run(t, in, nil); ok {
			t.Errorf("%s: want failure, got ok:\n%s", name, out)
		}
	}
}

func TestReadAllowNeedsReason(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/allow.txt"
	write := func(s string) {
		t.Helper()
		if err := writeFile(path, s); err != nil {
			t.Fatal(err)
		}
	}
	write("# comment\n\np TestB  # needs hardware\n")
	a, err := readAllow(path)
	if err != nil || a["p TestB"] == nil || a["p TestB"].reason != "needs hardware" {
		t.Fatalf("parse: %v %+v", err, a)
	}
	write("p TestB\n")
	if _, err := readAllow(path); err == nil {
		t.Fatal("entry without a reason accepted")
	}
}

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o644) }
