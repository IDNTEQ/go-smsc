package gateway

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testSecretBox seals pool passwords in tests.
var testSecretBox = mustSecretBox([]byte("test-secret-key-of-thirty-two-bytes!"))

func mustSecretBox(key []byte) *SecretBox {
	b, err := NewSecretBox(key)
	if err != nil {
		panic(err)
	}
	return b
}

func TestSecretBox_SealOpen(t *testing.T) {
	sealed := testSecretBox.Seal("pool-secret", "pool:a")
	if strings.Contains(sealed, "pool-secret") {
		t.Fatal("sealed value contains the plain text")
	}
	if again := testSecretBox.Seal("pool-secret", "pool:a"); again == sealed {
		t.Error("two seals of the same value are equal (nonce reused)")
	}
	got, err := testSecretBox.Open(sealed, "pool:a")
	if err != nil || got != "pool-secret" {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := testSecretBox.Open(sealed, "pool:b"); err == nil {
		t.Error("opened under another context")
	}
	other := mustSecretBox([]byte("another-secret-key-of-32-bytes-or-more"))
	if _, err := other.Open(sealed, "pool:a"); err == nil {
		t.Error("opened with another key")
	}
	if _, err := testSecretBox.Open("not base64 !", "pool:a"); err == nil {
		t.Error("opened garbage")
	}
	if _, err := NewSecretBox([]byte("short")); err == nil {
		t.Error("short key accepted")
	}
}

func TestConfig_SecretBox(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	write := func(key string) Config {
		if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
			t.Fatal(err)
		}
		return Config{SecretKeyFile: path}
	}
	box, err := write("  0123456789abcdef0123456789abcdef\n").SecretBox()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := mustSecretBox([]byte("0123456789abcdef0123456789abcdef")).Open(box.Seal("pw", "c"), "c"); err != nil || got != "pw" {
		t.Errorf("white space is part of the key: %q %v", got, err)
	}
	if _, err := write("too short").SecretBox(); err == nil {
		t.Error("short key accepted")
	}
	if _, err := (Config{SecretKeyFile: filepath.Join(dir, "missing")}).SecretBox(); err == nil || !strings.Contains(err.Error(), "openssl") {
		t.Errorf("missing key file: %v", err)
	}
	if box, err := (Config{}).SecretBox(); box != nil || err != nil {
		t.Errorf("no key: %v %v", box, err)
	}
}

// All gateways of a database must have the same key.
func TestSecretBox_Check(t *testing.T) {
	store := openTestStore(t)
	for range 2 {
		if err := testSecretBox.Check(store); err != nil {
			t.Fatal(err)
		}
	}
	if err := mustSecretBox([]byte("another-secret-key-of-32-bytes-or-more")).Check(store); err == nil {
		t.Error("another key is accepted")
	}
	var none *SecretBox
	if err := none.Check(store); err != nil {
		t.Errorf("without a key: %v", err)
	}
}

// rawPoolRecord returns the stored bytes of a pool configuration.
func rawPoolRecord(t *testing.T, store *MessageStore, name string) []byte {
	t.Helper()
	var raw []byte
	_ = store.ScanPrefix("pool:"+name, func(_ string, data []byte) error {
		raw = append([]byte(nil), data...)
		return nil
	})
	if raw == nil {
		t.Fatalf("no record for pool %s", name)
	}
	return raw
}

func TestRouteConfig_PoolPasswordSealed(t *testing.T) {
	store := openTestStore(t)
	rc := NewRouteConfigStore(store, testSecretBox)
	if err := rc.SavePoolConfig(&SouthboundPoolConfig{Name: "p1", Host: "h", Port: 2775, Password: "pool-secret-1"}); err != nil {
		t.Fatal(err)
	}
	if err := rc.SavePoolConfig(&SouthboundPoolConfig{Name: "p2", Host: "h", Port: 2775, PasswordEnv: "P2_PASSWORD"}); err != nil {
		t.Fatal(err)
	}
	raw := rawPoolRecord(t, store, "p1")
	if bytes.Contains(raw, []byte("pool-secret-1")) || !bytes.Contains(raw, []byte(`"password_sealed"`)) {
		t.Fatalf("stored record: %s", raw)
	}
	configs, err := rc.LoadAllPoolConfigs()
	if err != nil || len(configs) != 2 {
		t.Fatalf("load: %d %v", len(configs), err)
	}
	for _, c := range configs {
		switch c.Name {
		case "p1":
			if c.Password != "pool-secret-1" {
				t.Errorf("p1 password %q", c.Password)
			}
		case "p2":
			if c.Password != "" || c.PasswordEnv != "P2_PASSWORD" {
				t.Errorf("p2 %+v", c)
			}
		}
	}

	// Another key: the pool with a sealed password is left out and named.
	other := NewRouteConfigStore(store, mustSecretBox([]byte("another-secret-key-of-32-bytes-or-more")))
	configs, err = other.LoadAllPoolConfigs()
	if len(configs) != 1 || configs[0].Name != "p2" || err == nil || !strings.Contains(err.Error(), "pool p1") {
		t.Errorf("other key: %d configs, %v", len(configs), err)
	}

	// No key: a password cannot be stored.
	if err := NewRouteConfigStore(store, nil).SavePoolConfig(&SouthboundPoolConfig{Name: "p3", Password: "x"}); err == nil {
		t.Error("stored a password without a key")
	}
}

func TestRouteConfig_PlainPasswordRecordLeftOut(t *testing.T) {
	store := openTestStore(t)
	rc := NewRouteConfigStore(store, testSecretBox)
	// A record as stored before passwords were sealed.
	if err := store.SetJSON("pool:old", map[string]any{"name": "old", "host": "h", "port": 2775, "password": "plain"}); err != nil {
		t.Fatal(err)
	}
	if err := rc.SavePoolConfig(&SouthboundPoolConfig{Name: "new", Host: "h", Port: 2775, Password: "sealed"}); err != nil {
		t.Fatal(err)
	}
	configs, err := rc.LoadAllPoolConfigs()
	if len(configs) != 1 || configs[0].Name != "new" || err == nil || !strings.Contains(err.Error(), "pool old") {
		t.Fatalf("load: %d configs, %v", len(configs), err)
	}
	// Creating the pool again replaces the record.
	if err := rc.SavePoolConfig(&SouthboundPoolConfig{Name: "old", Host: "h", Port: 2775, Password: "plain"}); err != nil {
		t.Fatal(err)
	}
	if configs, err = rc.LoadAllPoolConfigs(); err != nil || len(configs) != 2 {
		t.Errorf("after creating again: %d configs, %v", len(configs), err)
	}
}
