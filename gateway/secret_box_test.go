package gateway

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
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

func TestConfig_SecretKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, []byte("  0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := Config{SecretKeyFile: path, DataDir: dir}.SecretKey()
	if err != nil || string(key) != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("key %q %v", key, err)
	}
	if err := os.WriteFile(path, []byte("too short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Config{SecretKeyFile: path}).SecretKey(); err == nil {
		t.Error("short key accepted")
	}
	if _, err := (Config{SecretKeyFile: filepath.Join(dir, "missing")}).SecretKey(); err == nil {
		t.Error("missing key file accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, secretKeyName)); err == nil {
		t.Error("a key was made in the data directory although GW_SECRET_KEY_FILE is set")
	}
}

func TestConfig_SecretKeyMadeInDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	cfg := Config{DataDir: dir}
	key, err := cfg.SecretKey()
	if err != nil || len(key) != 64 {
		t.Fatalf("key %q %v", key, err)
	}
	st, err := os.Stat(filepath.Join(dir, secretKeyName))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want 0600", st.Mode().Perm())
	}
	again, err := cfg.SecretKey()
	if err != nil || !bytes.Equal(again, key) {
		t.Errorf("second start: another key (%v)", err)
	}
	if _, err := NewSecretBox(key); err != nil {
		t.Errorf("made key unusable: %v", err)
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
