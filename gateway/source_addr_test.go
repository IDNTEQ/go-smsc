package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/mocksmsc"
	"github.com/idnteq/go-smsc/smpp"
)

// TestPoolManager_SourceAddrTONNPI checks the source_addr_ton and
// source_addr_npi of a pool's own submit_sm: a number goes out as an
// international number, text as alphanumeric, and the configuration can set
// either one.
func TestPoolManager_SourceAddrTONNPI(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	srv := mocksmsc.NewServer(mocksmsc.Config{Port: port, DLRDelayMs: 60000, DLRSuccessRate: 1.0}, zaptest.NewLogger(t))
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	u8 := func(v uint8) *uint8 { return &v }
	pm := NewPoolManager(newTestHandler(), zaptest.NewLogger(t))
	defer pm.Close()
	for i, tc := range []struct {
		source   string
		ton, npi *uint8
		wantAddr string
		wantTON  byte
		wantNPI  byte
	}{
		{"357", nil, nil, "357", 1, 1},
		{"+447700900123", nil, nil, "447700900123", 1, 1},
		{"MyBank", nil, nil, "MyBank", 5, 0},
		{"357", u8(2), u8(9), "357", 2, 9},
		{"MyBank", nil, u8(1), "MyBank", 5, 1},
	} {
		name := fmt.Sprintf("p%d", i)
		if err := pm.Add(context.Background(), &SouthboundPoolConfig{Name: name, Host: "127.0.0.1", Port: port,
			SystemID: "test", Password: "test", SourceAddr: tc.source, SourceAddrTON: tc.ton, SourceAddrNPI: tc.npi,
			Connections: 1}); err != nil {
			t.Fatalf("add %s: %v", name, err)
		}
		pool, _ := pm.Get(name)
		resp, err := pool.Submit(&smpp.SubmitRequest{MSISDN: "99910000096", DestTON: 1, DestNPI: 1, Payload: []byte("hi")})
		if err != nil || resp.Error != nil {
			t.Fatalf("%s: submit: %v %+v", name, err, resp)
		}
		m := srv.Store().Get(resp.MessageID)
		if m == nil {
			t.Fatalf("%s: message %s not stored", name, resp.MessageID)
		}
		if m.SourceAddr != tc.wantAddr || m.SourceTON != tc.wantTON || m.SourceNPI != tc.wantNPI {
			t.Errorf("source %q: sent %q TON %d NPI %d, want %q TON %d NPI %d", tc.source,
				m.SourceAddr, m.SourceTON, m.SourceNPI, tc.wantAddr, tc.wantTON, tc.wantNPI)
		}
	}
}

func TestPoolConfig_SourceAddrJSON(t *testing.T) {
	var cfg SouthboundPoolConfig
	if err := json.Unmarshal([]byte(`{"source_addr":"357","source_addr_ton":2,"source_addr_npi":1}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if addr, ton, npi := cfg.source(); addr != "357" || ton != 2 || npi != 1 {
		t.Fatalf("source %q TON %d NPI %d", addr, ton, npi)
	}
	if err := json.Unmarshal([]byte(`{"source_addr_ton":256}`), &cfg); err == nil {
		t.Fatal("TON 256 accepted")
	}
}

// TestBuildSubmitSMBody_SourceTONNPI: the REST API's submit_sm sends a
// numeric "from" as an international number and text as alphanumeric.
func TestBuildSubmitSMBody_SourceTONNPI(t *testing.T) {
	for _, tc := range []struct {
		from, addr string
		ton, npi   byte
	}{
		{"357", "357", 1, 1},
		{"+447700900123", "447700900123", 1, 1},
		{"SENDER", "SENDER", 5, 0},
		{"", "", 0, 0},
	} {
		body := BuildSubmitSMBody(tc.from, "99910000096", []byte("hi"))
		// service_type is empty: body[0] is its terminator.
		if body[1] != tc.ton || body[2] != tc.npi {
			t.Errorf("from %q: TON %d NPI %d, want %d %d", tc.from, body[1], body[2], tc.ton, tc.npi)
		}
		if src, _ := ParseSubmitSMAddresses(body); src != tc.addr {
			t.Errorf("from %q: source_addr %q, want %q", tc.from, src, tc.addr)
		}
	}
}

func TestParseAddrByte(t *testing.T) {
	if v, err := ParseAddrByte("TON", ""); v != nil || err != nil {
		t.Fatalf("empty: %v %v", v, err)
	}
	if v, err := ParseAddrByte("TON", "2"); err != nil || *v != 2 {
		t.Fatalf("2: %v %v", v, err)
	}
	for _, bad := range []string{"256", "-1", "x"} {
		if _, err := ParseAddrByte("TON", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
