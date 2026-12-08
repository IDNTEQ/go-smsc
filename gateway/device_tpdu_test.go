package gateway

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 2026-12-08 09:15:30 UTC as TP-SCTS.
var testSCTSTime = time.Date(2026, 12, 8, 9, 15, 30, 0, time.UTC)

const testSCTS = "62 21 80 90 51 03 00"

func submitBody(src string, srcTON, srcNPI byte, dst string, esm, pid, dcs, rd byte, sm []byte) []byte {
	return smpp.EncodeSubmitSM(src, srcTON, srcNPI, dst, 1, 1, esm, pid, dcs, rd, sm)
}

func TestBuildSMSDeliver_OTA8bit(t *testing.T) {
	packet := mustHex(t, "027000002815060303b00011")
	sm, err := parseSubmitSM(submitBody("99900050", 1, 1, "99910000096", 0x40, 0x7f, 0xf6, 1, packet))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	want := mustHex(t, "44 08 91 99 09 00 05 7f f6"+testSCTS+"0c 027000002815060303b00011")
	if !bytes.Equal(got, want) {
		t.Fatalf("SMS-DELIVER\n got %x\nwant %x", got, want)
	}
}

func TestBuildSMSDeliver_7bitPacked(t *testing.T) {
	sm, err := parseSubmitSM(submitBody("OTA", 5, 0, "99910000096", 0, 0, 0, 0, []byte("hellohello")))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	// Alphanumeric TP-OA "OTA": 6 semi-octets, TOA D0, packed 4F 6A 10.
	want := mustHex(t, "04 06 d0 4f 6a 10 00 00"+testSCTS+"0a e8329bfd4697d9ec37")
	if !bytes.Equal(got, want) {
		t.Fatalf("SMS-DELIVER\n got %x\nwant %x", got, want)
	}
}

// TestBuildSMSDeliver_DigitSenderTON5: an all-digit source_addr with TON 5
// (the OTA platform's short code) goes out as an international number, as
// ss7-gateway sends it, so the card can address its PoR SMS-SUBMIT to it.
func TestBuildSMSDeliver_DigitSenderTON5(t *testing.T) {
	sm, err := parseSubmitSM(submitBody("99900060", 5, 0, "99910000096", 0, 0x7f, 0xf6, 0, []byte{0x02, 0x70, 0x00}))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	want := mustHex(t, "04 08 91 99 09 00 06 7f f6"+testSCTS+"03 027000")
	if !bytes.Equal(got, want) {
		t.Fatalf("SMS-DELIVER\n got %x\nwant %x", got, want)
	}
}

func TestBuildSMSDeliver_7bitWithUDH(t *testing.T) {
	ud := append(mustHex(t, "050003010201"), "hi"...)
	sm, err := parseSubmitSM(submitBody("99900050", 1, 1, "99910000096", 0x40, 0, 0xf0, 1, ud))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	// UDH 6 octets + 1 fill bit = 7 septets, then "hi": TP-UDL 9.
	want := mustHex(t, "44 08 91 99 09 00 05 00 f0"+testSCTS+"09 050003010201 d0 69")
	if !bytes.Equal(got, want) {
		t.Fatalf("SMS-DELIVER\n got %x\nwant %x", got, want)
	}
}

func TestBuildSMSDeliver_MessagePayload(t *testing.T) {
	body := submitBody("1", 1, 1, "2", 0, 0x7f, 0xf6, 1, nil)
	body = append(body, 0x04, 0x24, 0x00, 0x02, 0xaa, 0xbb)
	sm, err := parseSubmitSM(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sm.UserData, []byte{0xaa, 0xbb}) {
		t.Fatalf("message_payload not used: %x", sm.UserData)
	}
}

func TestBuildSMSDeliver_Limits(t *testing.T) {
	cases := []struct {
		name string
		dcs  byte
		ud   []byte
		ok   bool
	}{
		{"8-bit 140 octets", 0xf6, bytes.Repeat([]byte{1}, 140), true},
		{"8-bit 141 octets", 0xf6, bytes.Repeat([]byte{1}, 141), false},
		{"7-bit 160 septets", 0x00, bytes.Repeat([]byte{'a'}, 160), true},
		{"7-bit 161 septets", 0x00, bytes.Repeat([]byte{'a'}, 161), false},
		{"UCS2 140 octets", 0x08, bytes.Repeat([]byte{0}, 140), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := submitBody("1", 1, 1, "2", 0, 0, c.dcs, 0, nil)
			body = append(body, 0x04, 0x24, 0, byte(len(c.ud)))
			body = append(body, c.ud...)
			sm, err := parseSubmitSM(body)
			if err != nil {
				t.Fatal(err)
			}
			_, err = buildSMSDeliver(sm, testSCTSTime)
			if c.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !c.ok && !errors.Is(err, errMsgTooLong) {
				t.Fatalf("want errMsgTooLong, got %v", err)
			}
		})
	}
}

func TestBuildSMSDeliver_Malformed(t *testing.T) {
	// Seven-bit data with an octet above 0x7F.
	sm, _ := parseSubmitSM(submitBody("1", 1, 1, "2", 0, 0, 0, 0, []byte{0x41, 0x80}))
	if _, err := buildSMSDeliver(sm, testSCTSTime); !errors.Is(err, errBadSubmit) {
		t.Fatalf("octet 0x80 in 7-bit data: %v", err)
	}
	// UDH length past the data.
	sm, _ = parseSubmitSM(submitBody("1", 1, 1, "2", 0x40, 0, 0, 0, []byte{0x09, 0x00}))
	if _, err := buildSMSDeliver(sm, testSCTSTime); !errors.Is(err, errBadSubmit) {
		t.Fatalf("UDH past the data: %v", err)
	}
	good := submitBody("1", 1, 1, "2", 0, 0, 0, 0, []byte("x"))
	for _, b := range [][]byte{nil, good[:5], good[:len(good)-1], []byte("\x00\x01\x01" + strings.Repeat("9", 30) + "\x00")} {
		if _, err := parseSubmitSM(b); !errors.Is(err, errBadSubmit) {
			t.Fatalf("parseSubmitSM(%x): %v", b, err)
		}
	}
}

func TestDCSIsGSM7(t *testing.T) {
	for dcs, want := range map[byte]bool{0x00: true, 0x01: true, 0x04: false, 0x08: false, 0x10: true,
		0x20: false, 0x24: false, 0xC0: true, 0xD1: true, 0xE0: false, 0xF0: true, 0xF2: true, 0xF6: false} {
		if got := dcsIsGSM7(dcs); got != want {
			t.Errorf("dcsIsGSM7(%02X) = %v", dcs, got)
		}
	}
}

func TestParseSMSSubmit_VPF(t *testing.T) {
	da := "05 08 91 99 09 00 05 7f f6"
	cases := map[string]string{
		"none":     "01 " + da + " 03 aabbcc",
		"relative": "11 " + da + " a7 03 aabbcc",
		"enhanced": "09 " + da + " 01000000000000 03 aabbcc",
		"absolute": "19 " + da + testSCTS + " 03 aabbcc",
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := parseSMSSubmit(mustHex(t, h))
			if err != nil {
				t.Fatal(err)
			}
			if s.DestAddr != "99900050" || s.DestTON != 1 || s.DestNPI != 1 || s.ProtocolID != 0x7f ||
				s.DataCoding != 0xf6 || !bytes.Equal(s.UserData, []byte{0xaa, 0xbb, 0xcc}) || s.UDHI {
				t.Fatalf("parsed %+v", s)
			}
		})
	}
}

func TestParseSMSSubmit_7bit(t *testing.T) {
	s, err := parseSMSSubmit(mustHex(t, "21 00 04 81 2143 00 00 0a e8329bfd4697d9ec37"))
	if err != nil {
		t.Fatal(err)
	}
	if string(s.UserData) != "hellohello" || !s.SRR || s.DestAddr != "1234" || s.DestTON != 0 {
		t.Fatalf("parsed %+v", s)
	}
	s, err = parseSMSSubmit(mustHex(t, "41 00 04 81 2143 00 00 09 050003010201 d0 69"))
	if err != nil {
		t.Fatal(err)
	}
	if want := append(mustHex(t, "050003010201"), "hi"...); !bytes.Equal(s.UserData, want) || !s.UDHI {
		t.Fatalf("user data %x, want %x", s.UserData, want)
	}
	// Only a UDH: TP-UDL 7 septets are the header and its fill bit.
	s, err = parseSMSSubmit(mustHex(t, "41 00 04 81 2143 00 00 07 050003010201 00"))
	if err != nil || !bytes.Equal(s.UserData, mustHex(t, "050003010201")) {
		t.Fatalf("UDH-only: %v %+v", err, s)
	}
	// An alphanumeric TP-DA.
	s, err = parseSMSSubmit(mustHex(t, "01 00 06 d0 4f6a10 00 f6 01 aa"))
	if err != nil {
		t.Fatal(err)
	}
	if s.DestAddr != "OTA" || s.DestTON != 5 {
		t.Fatalf("alphanumeric TP-DA %+v", s)
	}
}

func TestParseSMSSubmit_Malformed(t *testing.T) {
	for _, h := range []string{
		"",
		"00 05 08 91 99 09 00 05 7f f6 03 aabbcc", // TP-MTI SMS-DELIVER
		"01 05",                                 // no TP-DA
		"01 05 08 91 9909",                      // TP-DA truncated
		"01 05 08 91 99 09 00 05 7f",            // no TP-DCS
		"01 05 08 91 99 09 00 05 7f f6",         // no TP-UDL
		"01 05 08 91 99 09 00 05 7f f6 03 aabb", // TP-UD shorter than TP-UDL
		"19 05 08 91 99 09 00 05 7f f6 0102 03", // absolute TP-VP truncated
		"01 05 08 91 99 09 00 05 7f f6 8d" + strings.Repeat("00", 141), // 141 octets
		"41 00 04 81 2143 00 00 02 0900",                               // UDH past the data
		"01 00 04 81 2143 00 00 a1" + strings.Repeat("00", 141),        // 161 septets
		"01 00 19 81 00",                                  // TP-DA of 25 digits
		"41 00 04 81 2143 00 00 01 05",                    // UDH longer than TP-UDL
		"01 00 04 81 2143 00 04 03 aabbccdd",              // TP-UD longer than TP-UDL
		"01 00 04 81 2143 00 00 0a e8329bfd4697d9ec37 00", // trailing octet
		"01 00 04 81 2143 00 00 0a e8329bfd4697d9ec",      // missing octet
	} {
		if _, err := parseSMSSubmit(mustHex(t, h)); !errors.Is(err, errBadTPDU) {
			t.Errorf("parseSMSSubmit(%s): %v", h, err)
		}
	}
}

func TestBuildMODeliverSM(t *testing.T) {
	s := &smsSubmit{DestAddr: "99900050", DestTON: 1, DestNPI: 1, UDHI: true, ProtocolID: 0x7f, DataCoding: 0xf6,
		UserData: mustHex(t, "027100000e0a000000000000000000000000")}
	d, err := smpp.ParseDeliver(buildMODeliverSM("99910000096", s))
	if err != nil {
		t.Fatal(err)
	}
	if d.SourceAddr != "99910000096" || d.DestAddr != "99900050" || d.ESMClass != 0x40 || d.ProtocolID != 0x7f ||
		d.DataCoding != 0xf6 || !bytes.Equal(d.Payload, s.UserData) || smpp.IsDLR(d.ESMClass) {
		t.Fatalf("MO deliver_sm %+v", d)
	}
	s.UserData = bytes.Repeat([]byte{'a'}, 300) // past short_message: message_payload
	d, err = smpp.ParseDeliver(buildMODeliverSM("1", s))
	if err != nil || !bytes.Equal(d.Payload, s.UserData) || len(d.TLVs[smpp.TagMessagePayload]) != 300 {
		t.Fatalf("message_payload MO: %v", err)
	}
}

// TestDeviceReceipt_MatchesOTAReceiptShape: the device gateway's receipt has
// what the OTA engine already takes from ss7-gateway (the fake SMSC's
// receipt in passthrough_test.go): esm_class 0x04, the handset as source,
// the id in the text and in receipted_message_id, the report in TLV 0x1400,
// and the router can rewrite its id.
func TestDeviceReceipt_MatchesOTAReceiptShape(t *testing.T) {
	report := mustHex(t, "40077ff629027100002412b00011")
	sm := &submitSM{SourceAddr: "99900050", SourceTON: 1, SourceNPI: 1, RegisteredDelivery: 1}
	ours, err := smpp.ParseDeliver(buildDeviceReceipt("dev-1", "99910000096", sm, testSCTSTime, testSCTSTime,
		receiptOutcome{Delivered: true, Report: report}))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := smpp.ParseDeliver(receipt("99910000096", "99900050", "dev-1", "DELIVRD", report))
	if err != nil {
		t.Fatal(err)
	}
	if ours.ESMClass != ref.ESMClass || ours.SourceAddr != ref.SourceAddr || ours.DestAddr != ref.DestAddr ||
		ours.ReceiptMessageID() != ref.ReceiptMessageID() || !bytes.Equal(ours.TLVs[0x1400], ref.TLVs[0x1400]) {
		t.Fatalf("receipt differs from the reference:\n ours %+v\n ref  %+v", ours, ref)
	}
	r := smpp.ParseDLRReceipt(string(ours.Payload))
	if r == nil || r.Status != "DELIVRD" || r.ErrorCode != "000" || r.MessageID != "dev-1" {
		t.Fatalf("receipt text %q", ours.Payload)
	}
	if !strings.Contains(string(ours.Payload), "dlvrd:001 submit date:2612080915 done date:2612080915") {
		t.Fatalf("receipt text %q", ours.Payload)
	}
	if st := ours.TLVs[smpp.TagMessageState]; !bytes.Equal(st, []byte{2}) {
		t.Fatalf("message_state %x", st)
	}
	body, err := smpp.RewriteReceiptID(ours.Body, "dev-1", "GW-7")
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := smpp.ParseDeliver(body); d.ReceiptMessageID() != "GW-7" || !bytes.Equal(d.TLVs[0x1400], report) {
		t.Fatalf("rewritten receipt %+v", d)
	}

	for _, c := range []struct {
		o    receiptOutcome
		text string
	}{
		{receiptOutcome{Err: 111, Report: []byte{0x00, 0xd5, 0x00}}, "dlvrd:000"},
		{receiptOutcome{Err: errDeviceTimeout}, "stat:UNDELIV err:998"},
		{receiptOutcome{Err: errDeviceOffline}, "stat:UNDELIV err:999"},
	} {
		d, err := smpp.ParseDeliver(buildDeviceReceipt("dev-2", "1", sm, testSCTSTime, testSCTSTime, c.o))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(d.Payload), c.text) || !bytes.Equal(d.TLVs[smpp.TagMessageState], []byte{5}) {
			t.Fatalf("failure receipt %q state %x", d.Payload, d.TLVs[smpp.TagMessageState])
		}
		if _, has := d.TLVs[0x1400]; has != (len(c.o.Report) > 0) {
			t.Fatalf("TLV 0x1400 present=%v for %+v", has, c.o)
		}
	}
}

func TestWantsReceipt(t *testing.T) {
	for _, c := range []struct {
		rd        byte
		delivered bool
		want      bool
	}{{0, true, false}, {0, false, false}, {1, true, true}, {1, false, true}, {2, true, false},
		{2, false, true}, {3, true, true}, {3, false, false}, {0x11, true, true}} {
		if got := wantsReceipt(c.rd, c.delivered); got != c.want {
			t.Errorf("wantsReceipt(%d, %v) = %v", c.rd, c.delivered, got)
		}
	}
}

func TestSeptetPacking_RoundTrip(t *testing.T) {
	for fill := 0; fill < 7; fill++ {
		for n := 0; n <= 20; n++ {
			in := make([]byte, n)
			for i := range in {
				in[i] = byte(i*37+fill) & 0x7f
			}
			out, err := unpackSeptets(packSeptets(in, fill), fill, n)
			if err != nil || !bytes.Equal(out, in) {
				t.Fatalf("fill %d n %d: %x -> %x (%v)", fill, n, in, out, err)
			}
		}
	}
}

// TestBuildSMSDeliver_7bitUDHOnly: a GSM 7-bit MT with a UDH and no text
// still carries the fill bits: TP-UDL 7 septets in 7 octets.
func TestBuildSMSDeliver_7bitUDHOnly(t *testing.T) {
	sm, err := parseSubmitSM(submitBody("99900050", 1, 1, "99910000096", 0x40, 0, 0x00, 1, mustHex(t, "050003010201")))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	want := mustHex(t, "44 08 91 99 09 00 05 00 00"+testSCTS+"07 050003010201 00")
	if !bytes.Equal(got, want) {
		t.Fatalf("SMS-DELIVER\n got %x\nwant %x", got, want)
	}
	// The MO parser reads the same user data back.
	if s, err := parseSMSSubmit(mustHex(t, "41 00 04 81 2143 00 00 07 050003010201 00")); err != nil ||
		!bytes.Equal(s.UserData, mustHex(t, "050003010201")) {
		t.Fatalf("parse: %v %+v", err, s)
	}
}

// TestMTCoding: SMPP data_coding to TP-DCS, with alphabet conversion.
func TestMTCoding(t *testing.T) {
	cases := []struct {
		name string
		dc   byte
		in   []byte
		dcs  byte
		out  []byte
		gsm7 bool
	}{
		{"default", 0x00, []byte("hi"), 0x00, []byte("hi"), true},
		{"IA5 to GSM", 0x01, []byte("hi@"), 0x00, []byte{'h', 'i', 0x00}, true},
		{"IA5 extension", 0x01, []byte("["), 0x00, []byte{0x1b, 0x3c}, true},
		{"IA5 to UCS2", 0x01, []byte("a`"), 0x08, mustHex(t, "00610060"), false},
		{"Latin-1 to GSM", 0x03, []byte{'e', 0xe9}, 0x00, []byte{'e', 0x05}, true},
		{"Latin-1 to UCS2", 0x03, []byte{0xea}, 0x08, mustHex(t, "00ea"), false},
		{"octets 0x02", 0x02, []byte{0xff}, 0x04, []byte{0xff}, false},
		{"octets 0x04", 0x04, []byte{0xff}, 0x04, []byte{0xff}, false},
		{"UCS2", 0x08, mustHex(t, "0041"), 0x08, mustHex(t, "0041"), false},
		{"8-bit class 2", 0x16, []byte{0xff}, 0x16, []byte{0xff}, false},
		{"7-bit class 0", 0x10, []byte("a"), 0x10, []byte("a"), true},
		{"data coding/class 8-bit class 2", 0xf6, []byte{0xff}, 0xf6, []byte{0xff}, false},
		{"data coding/class 7-bit", 0xf0, []byte("a"), 0xf0, []byte("a"), true},
		{"MWI store UCS2", 0xe0, mustHex(t, "0041"), 0xe0, mustHex(t, "0041"), false},
	}
	for _, c := range cases {
		dcs, out, gsm7, err := mtCoding(c.dc, c.in)
		if err != nil || dcs != c.dcs || !bytes.Equal(out, c.out) || gsm7 != c.gsm7 {
			t.Errorf("%s: dcs %02x out %x gsm7 %v err %v", c.name, dcs, out, gsm7, err)
		}
	}
	for _, dc := range []byte{0x05, 0x06, 0x07, 0x09, 0x0a, 0x0d, 0x0e, 0x0f, 0x1c, 0x1f, 0x20, 0x3f, 0x40, 0xbf} {
		if _, _, _, err := mtCoding(dc, []byte("a")); !errors.Is(err, errBadDataCoding) {
			t.Errorf("data_coding %02x: %v", dc, err)
		}
	}
	if _, _, _, err := mtCoding(0x01, []byte{0x80}); !errors.Is(err, errBadSubmit) {
		t.Errorf("IA5 octet 0x80: %v", err)
	}

	// A whole SMS-DELIVER: IA5 "hello" goes out packed with TP-DCS 0x00.
	sm, err := parseSubmitSM(submitBody("99900050", 1, 1, "99910000096", 0, 0, 0x01, 1, []byte("hello")))
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildSMSDeliver(sm, testSCTSTime)
	if err != nil {
		t.Fatal(err)
	}
	if want := mustHex(t, "04 08 91 99 09 00 05 00 00"+testSCTS+"05 e8329bfd06"); !bytes.Equal(got, want) {
		t.Fatalf("IA5 SMS-DELIVER\n got %x\nwant %x", got, want)
	}
}

// TestBuildSMSDeliver_OTACodings: what ota-platform sends (UDHI, PID 7F,
// data_coding F6, 16 or 04) goes out byte for byte.
func TestBuildSMSDeliver_OTACodings(t *testing.T) {
	packet := mustHex(t, "027000002815060303b00011")
	for _, dc := range []byte{0xf6, 0x16, 0x04} {
		sm, err := parseSubmitSM(submitBody("99900050", 1, 1, "99910000096", 0x40, 0x7f, dc, 1, packet))
		if err != nil {
			t.Fatal(err)
		}
		got, err := buildSMSDeliver(sm, testSCTSTime)
		if err != nil {
			t.Fatal(err)
		}
		want := append(mustHex(t, "44 08 91 99 09 00 05 7f"), dc)
		want = append(want, mustHex(t, testSCTS+"0c 027000002815060303b00011")...)
		if !bytes.Equal(got, want) {
			t.Fatalf("data_coding %02x\n got %x\nwant %x", dc, got, want)
		}
	}
}

func TestMODataCoding(t *testing.T) {
	for in, want := range map[byte]byte{0x00: 0x00, 0x01: 0x00, 0x03: 0x00, 0x04: 0x04, 0x05: 0x04, 0x08: 0x08,
		0x0a: 0x08, 0x0c: 0x0c, 0x16: 0x16, 0x24: 0x24, 0xf6: 0xf6, 0xf2: 0xf2} {
		if got := moDataCoding(in); got != want {
			t.Errorf("moDataCoding(%02x) = %02x, want %02x", in, got, want)
		}
	}
}
