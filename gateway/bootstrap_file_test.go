package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBootstrapFile(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "b.json")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bf, err := LoadBootstrapFile(write(`{"pools":[{"name":"sim","host":"127.0.0.1","port":2775,"system_id":"a","password":"b"}],
		"mt_routes":[{"prefix":"99910000098","pools":[{"name":"sim"}]},{"prefix":"*","pools":[{"name":"net"}]}]}`), []string{"net"})
	if err != nil {
		t.Fatal(err)
	}
	if bf.Pools[0].Connections != 1 || bf.MTRoutes[0].Strategy != "failover" {
		t.Fatalf("defaults not applied: %+v %+v", bf.Pools[0], bf.MTRoutes[0])
	}
	if _, err := LoadBootstrapFile(write(`{"mt_routes":[{"prefix":"*","pools":[{"name":"nope"}]}]}`), nil); err == nil || !strings.Contains(err.Error(), "unknown pool") {
		t.Fatalf("unknown pool accepted: %v", err)
	}
	if _, err := LoadBootstrapFile(write(`{"pools":[{"name":"x"}]}`), nil); err == nil {
		t.Fatal("pool without host accepted")
	}
}
