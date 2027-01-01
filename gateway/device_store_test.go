package gateway

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDeviceStore_TokenHashedOnly(t *testing.T) {
	ms := openTestStore(t)
	ds, err := NewDeviceStore(ms)
	if err != nil {
		t.Fatal(err)
	}
	d, token, err := ds.Create(DeviceSpec{Name: "card 96", MSISDN: "+99910000096", ICCID: "89999010000000000996F"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "dvt_") || len(token) != 4+43 {
		t.Fatalf("token format %q", token)
	}
	if d.MSISDN != "99910000096" || d.ICCID != "89999010000000000996" || !d.Tunnel {
		t.Fatalf("device %+v", d)
	}
	if d.TokenSHA256 != HashDeviceToken(token) {
		t.Fatal("stored hash is not the token's SHA-256")
	}
	// Nothing in the store holds the token itself.
	_ = ms.ScanPrefix("", func(key string, data []byte) error {
		if bytes.Contains(data, []byte(token)) || strings.Contains(key, token) {
			t.Fatalf("token stored in %q", key)
		}
		return nil
	})
	if got, err := ds.Authenticate(token, time.Now()); err != nil || got.ID != d.ID {
		t.Fatalf("authenticate: %v", err)
	}
	for _, bad := range []string{"", "dvt_x", token + "x", strings.TrimPrefix(token, "dvt_")} {
		if _, err := ds.Authenticate(bad, time.Now()); err == nil {
			t.Fatalf("token %q accepted", bad)
		}
	}
	for _, d := range ds.List() {
		if d.TokenSHA256 != "" {
			t.Fatal("List exposes the token hash")
		}
	}

	// Reload from the store.
	ds2, err := NewDeviceStore(ms)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := ds2.ByMSISDN("+99910000096"); !ok || got.ID != d.ID {
		t.Fatal("device not reloaded")
	}

	// Revoked: the token stops working.
	if _, err := ds2.Delete(d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ds2.Authenticate(token, time.Now()); err == nil {
		t.Fatal("revoked token accepted")
	}
	if _, err := ds2.Delete(d.ID); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestDeviceStore_ExpiryAndScope(t *testing.T) {
	ds, _ := NewDeviceStore(openTestStore(t))
	past := time.Now().Add(-time.Minute)
	off := false
	_, token, err := ds.Create(DeviceSpec{Name: "old", MSISDN: "1", ExpiresAt: &past, Tunnel: &off})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Authenticate(token, time.Now()); err == nil {
		t.Fatal("expired token accepted")
	}
	if _, _, err := ds.Create(DeviceSpec{Name: "dup", MSISDN: "+1"}); !errors.Is(err, ErrDeviceMSISDNTaken) {
		t.Fatalf("second device for an MSISDN: %v", err)
	}
	for _, spec := range []DeviceSpec{{MSISDN: "2"}, {Name: "x", MSISDN: "12ab"}, {Name: "x", MSISDN: "2", IMSI: "12"},
		{Name: "x", MSISDN: "2", ICCID: "89x"}, {Name: "x", MSISDN: "2", TokenSHA256: "abc"}} {
		if _, _, err := ds.Create(spec); err == nil {
			t.Fatalf("invalid spec accepted: %+v", spec)
		}
	}
}

func TestIdentityMismatch(t *testing.T) {
	d := &Device{ICCID: "89999010000000000996", IMSI: "001010000000096"}
	h := &deviceMsg{}
	h.Card.ICCID, h.Card.IMSI = "89999010000000000996f", "001010000000096"
	if msg := identityMismatch(d, h); msg != "" {
		t.Fatalf("matching card refused: %s", msg)
	}
	h.Card.ICCID = "89999010000000000997"
	if identityMismatch(d, h) == "" {
		t.Fatal("wrong ICCID accepted")
	}
	h.Card.ICCID = "89999010000000000996"
	h.Card.IMSI = "001010000000097"
	if identityMismatch(d, h) == "" {
		t.Fatal("wrong IMSI accepted")
	}
	if identityMismatch(&Device{}, &deviceMsg{}) != "" {
		t.Fatal("a token without ICCID/IMSI must accept any card")
	}
}

func TestDeviceStore_ApplyIdempotent(t *testing.T) {
	ds, _ := NewDeviceStore(openTestStore(t))
	h1 := HashDeviceToken("dvt_one")
	spec := DeviceSpec{Name: "lab 96", MSISDN: "99910000096", TokenSHA256: strings.ToUpper(h1)}
	d1, rep, err := ds.Apply(spec)
	if err != nil || rep != nil {
		t.Fatalf("first apply: %v %v", err, rep)
	}
	spec.Name = "lab card 96"
	d2, rep, err := ds.Apply(spec)
	if err != nil || rep != nil || d2.ID != d1.ID || d2.Name != "lab card 96" || len(ds.List()) != 1 {
		t.Fatalf("second apply: %v %+v", err, d2)
	}
	spec.TokenSHA256 = HashDeviceToken("dvt_two")
	d3, rep, err := ds.Apply(spec)
	if err != nil || rep == nil || rep.ID != d1.ID || d3.ID == d1.ID || len(ds.List()) != 1 {
		t.Fatalf("rotated token: %v %+v %+v", err, d3, rep)
	}
	if _, err := ds.Authenticate("dvt_one", time.Now()); err == nil {
		t.Fatal("replaced token still accepted")
	}
	if _, err := ds.Authenticate("dvt_two", time.Now()); err != nil {
		t.Fatal(err)
	}
}
