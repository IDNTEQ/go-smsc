package sbi

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRPData_NetToMSRoundTrip(t *testing.T) {
	tpdu := mustHex(t, "040b919999000000f0000062211201000000"+"03"+"c8329b")
	b, err := EncodeRPData(RPDataNetToMS, 7, "99990000001", 1, 1, "", 0, 0, tpdu)
	if err != nil {
		t.Fatal(err)
	}
	// MTI, MR, RP-OA (length 7: TOA 0x91 and 6 octets for 11 digits), RP-DA empty, RP-UD
	if b[0] != 0x01 || b[1] != 7 || b[2] != 7 || b[3] != 0x91 || b[10] != 0x00 || int(b[11]) != len(tpdu) {
		t.Fatalf("encoding % x", b)
	}
	if !bytes.Equal(b[4:10], mustHex(t, "9999000000f1")) {
		t.Fatalf("RP-OA digits % x", b[4:10])
	}
	m, err := DecodeRP(b)
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsData() || m.MR != 7 || m.OA != "99990000001" || m.OATON != 1 || m.OANPI != 1 || m.DA != "" || !bytes.Equal(m.UserData, tpdu) {
		t.Fatalf("decoded %+v", m)
	}
}

func TestRPData_MSToNet(t *testing.T) {
	// From a handset: RP-OA empty, RP-DA = SC address 99990000001.
	b := mustHex(t, "0003"+"00"+"07919999000000f1"+"05"+"0100038121")
	m, err := DecodeRP(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.MTI != RPDataMSToNet || m.MR != 3 || m.OA != "" || m.DA != "99990000001" || len(m.UserData) != 5 {
		t.Fatalf("decoded %+v", m)
	}
}

func TestRPAckAndError(t *testing.T) {
	report := mustHex(t, "0000")
	ack, err := EncodeRPAck(RPAckMSToNet, 9, report)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ack, mustHex(t, "0209410200"+"00")) {
		t.Fatalf("RP-ACK % x", ack)
	}
	m, err := DecodeRP(ack)
	if err != nil || !m.IsAck() || m.MR != 9 || !bytes.Equal(m.UserData, report) {
		t.Fatalf("RP-ACK %+v %v", m, err)
	}
	bare, _ := EncodeRPAck(RPAckNetToMS, 1, nil)
	if !bytes.Equal(bare, []byte{3, 1}) {
		t.Fatalf("bare RP-ACK % x", bare)
	}
	e, err := EncodeRPError(RPErrorMSToNet, 4, 22, nil, mustHex(t, "00d3"))
	if err != nil {
		t.Fatal(err)
	}
	m, err = DecodeRP(e)
	if err != nil || !m.IsError() || m.Cause != 22 || m.Diagnostic != nil || !bytes.Equal(m.UserData, mustHex(t, "00d3")) {
		t.Fatalf("RP-ERROR %+v %v", m, err)
	}
	e, _ = EncodeRPError(RPErrorNetToMS, 4, 111, []byte{5}, nil)
	if m, err = DecodeRP(e); err != nil || m.Cause != 111 || !bytes.Equal(m.Diagnostic, []byte{5}) {
		t.Fatalf("RP-ERROR with diagnostic %+v %v", m, err)
	}
	if m, err = DecodeRP([]byte{RPSMMA, 2}); err != nil || m.MTI != RPSMMA {
		t.Fatalf("RP-SMMA %+v %v", m, err)
	}
}

func TestRP_Malformed(t *testing.T) {
	for _, h := range []string{
		"", "01", "f101", // short, spare bits
		"0107", "01070791", // truncated addresses
		"0107" + "0291" + "00",               // RP-DA but no user data
		"010700" + "00" + "05aa",             // user data shorter than its length
		"0204" + "4105aa",                    // RP-User-Data shorter
		"0204" + "42",                        // unknown IE
		"0404" + "00",                        // RP-Cause length 0
		"0404" + "03016f00",                  // RP-Cause length 3
		"0603aa",                             // RP-SMMA with content
		"0700",                               // reserved MTI
		"0107" + "0391" + "f1" + "00" + "00", // filler before the last digit
	} {
		if m, err := DecodeRP(mustHex(t, h)); err == nil {
			t.Errorf("%s decoded: %+v", h, m)
		}
	}
}

func TestCP_WrapUnwrap(t *testing.T) {
	rp := mustHex(t, "0209")
	cp, err := EncodeCPData(3, rp)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cp, mustHex(t, "3901020209")) || !IsCP(cp) {
		t.Fatalf("CP-DATA % x", cp)
	}
	got, wrapped, ti, err := UnwrapRPDU(cp)
	if err != nil || !wrapped || ti != 3 || !bytes.Equal(got, rp) {
		t.Fatalf("unwrap: % x %v %d %v", got, wrapped, ti, err)
	}
	got, wrapped, _, err = UnwrapRPDU(rp)
	if err != nil || wrapped || !bytes.Equal(got, rp) {
		t.Fatalf("plain RPDU: % x %v %v", got, wrapped, err)
	}
	if _, _, _, err := UnwrapRPDU(mustHex(t, "8904")); err == nil {
		t.Error("a CP-ACK has no RPDU")
	}
	if m, err := DecodeCP(mustHex(t, "891051")); err != nil || m.Type != CPError || m.Cause != 0x51 || m.TI != 8 {
		t.Errorf("CP-ERROR %+v %v", m, err)
	}
	for _, h := range []string{"0901", "090103aa", "8920", "890400", "8910"} {
		if _, err := DecodeCP(mustHex(t, h)); err == nil {
			t.Errorf("%s decoded", h)
		}
	}
}

// DecodeRP and UnwrapRPDU take payloads from peers: never panic, and what
// decodes encodes back to the same octets.
func FuzzDecodeRP(f *testing.F) {
	for _, h := range []string{
		"0107" + "07919999000000f1" + "00" + "0400000000",
		"0003" + "00" + "07919999000000f1" + "05" + "0100038121",
		"0209410200d5", "0404" + "0116" + "410200d3", "0504" + "026f05", "0601", "3901020209",
	} {
		b, _ := hex.DecodeString(h)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		rpdu, _, _, err := UnwrapRPDU(b)
		if err != nil {
			return
		}
		m, err := DecodeRP(rpdu)
		if err != nil {
			return
		}
		var again []byte
		switch {
		case m.IsData():
			again, err = EncodeRPData(m.MTI, m.MR, m.OA, m.OATON, m.OANPI, m.DA, m.DATON, m.DANPI, m.UserData)
		case m.IsAck():
			again, err = EncodeRPAck(m.MTI, m.MR, m.UserData)
		case m.IsError():
			again, err = EncodeRPError(m.MTI, m.MR, m.Cause, m.Diagnostic, m.UserData)
		default:
			return
		}
		if err != nil {
			t.Fatalf("decoded %+v does not encode: %v", m, err)
		}
		m2, err := DecodeRP(again)
		if err != nil || m2.MR != m.MR || m2.OA != m.OA || m2.DA != m.DA || m2.Cause != m.Cause || !bytes.Equal(m2.UserData, m.UserData) {
			t.Fatalf("round trip %+v -> % x -> %+v %v", m, again, m2, err)
		}
	})
}
