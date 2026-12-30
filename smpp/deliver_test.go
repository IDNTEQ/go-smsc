package smpp

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func tlv(tag Tag, v []byte) []byte {
	b := make([]byte, 4+len(v))
	binary.BigEndian.PutUint16(b, uint16(tag))
	binary.BigEndian.PutUint16(b[2:], uint16(len(v)))
	copy(b[4:], v)
	return b
}

// receiptBody builds a deliver_sm receipt like the lab's SS7 gateway sends for
// an OTA message: PID 7F, DCS F6, the report in vendor TLV 0x1400.
func receiptBody(id string, report []byte) []byte {
	text := []byte("id:" + id + " sub:001 dlvrd:001 submit date:2612080900 done date:2612080900 stat:DELIVRD err:000 text:")
	var b bytes.Buffer
	b.WriteString("\x00")                   // service_type
	b.Write([]byte{0x01, 0x01})             // source ton/npi
	b.WriteString("99910000099\x00")        // source_addr
	b.Write([]byte{0x00, 0x00})             // dest ton/npi
	b.WriteString("99900050\x00")           // destination_addr
	b.Write([]byte{0x04, 0x7f, 0x00})       // esm_class, protocol_id, priority
	b.WriteString("\x00\x00")               // schedule, validity
	b.Write([]byte{0x00, 0x00, 0xf6, 0x00}) // registered, replace, data_coding, default msg
	b.WriteByte(byte(len(text)))
	b.Write(text)
	b.Write(tlv(TagReceiptedMessageID, append([]byte(id), 0)))
	b.Write(tlv(TagMessageState, []byte{2}))
	b.Write(tlv(0x1400, report))
	return b.Bytes()
}

var testReport, _ = hex.DecodeString("40077ff629027100002412b00011")

func TestParseDeliverReceiptWithVendorTLV(t *testing.T) {
	d, err := ParseDeliver(receiptBody("A1", testReport))
	if err != nil {
		t.Fatal(err)
	}
	if d.SourceAddr != "99910000099" || d.DestAddr != "99900050" {
		t.Fatalf("addresses %q %q", d.SourceAddr, d.DestAddr)
	}
	if d.ESMClass != 0x04 || d.ProtocolID != 0x7f || d.DataCoding != 0xf6 {
		t.Fatalf("esm %02x pid %02x dcs %02x", d.ESMClass, d.ProtocolID, d.DataCoding)
	}
	if !bytes.Equal(d.TLVs[0x1400], testReport) {
		t.Fatalf("TLV 0x1400 = %x", d.TLVs[0x1400])
	}
	if got := d.ReceiptMessageID(); got != "A1" {
		t.Fatalf("receipt id %q", got)
	}
}

func TestRewriteReceiptIDKeepsEverythingElse(t *testing.T) {
	in := receiptBody("SMSC-77", testReport)
	out, err := RewriteReceiptID(in, "SMSC-77", "gw-000000001")
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseDeliver(out)
	if err != nil {
		t.Fatal(err)
	}
	if r := ParseDLRReceipt(string(d.Payload)); r == nil || r.MessageID != "gw-000000001" || r.Status != "DELIVRD" {
		t.Fatalf("receipt text %q", d.Payload)
	}
	if got := d.ReceiptMessageID(); got != "gw-000000001" {
		t.Fatalf("receipted_message_id %q", got)
	}
	if !bytes.Equal(d.TLVs[0x1400], testReport) || d.ProtocolID != 0x7f || d.DataCoding != 0xf6 {
		t.Fatalf("report/pid/dcs changed: %x %02x %02x", d.TLVs[0x1400], d.ProtocolID, d.DataCoding)
	}
	// TLV order preserved: 0x001E, 0x0427, 0x1400.
	tl := out[len(out)-(4+len("gw-000000001")+1)-(4+1)-(4+len(testReport)):]
	if binary.BigEndian.Uint16(tl) != uint16(TagReceiptedMessageID) {
		t.Fatalf("TLV order changed: % x", tl[:8])
	}
	// Unrelated id: nothing but the text changes, and only if it matches.
	same, err := RewriteReceiptID(in, "other", "x")
	if err != nil || !bytes.Equal(same, in) {
		t.Fatalf("rewrite with a foreign id changed the body")
	}
}

func TestParseDeliverMessagePayload(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("\x00\x01\x0199910000099\x00\x00\x0012345\x00")
	b.Write([]byte{0x40, 0x7f, 0x00})
	b.WriteString("\x00\x00")
	b.Write([]byte{0x00, 0x00, 0xf6, 0x00, 0x00}) // sm_length 0
	b.Write(tlv(TagMessagePayload, []byte{0x02, 0x71, 0x00, 0xaa}))
	d, err := ParseDeliver(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(d.Payload, []byte{0x02, 0x71, 0x00, 0xaa}) || d.ESMClass != 0x40 {
		t.Fatalf("payload %x esm %02x", d.Payload, d.ESMClass)
	}
}

func TestParseDeliverTruncated(t *testing.T) {
	full := receiptBody("A1", testReport)
	for _, n := range []int{0, 5, 20, 40} {
		if _, err := ParseDeliver(full[:n]); err == nil {
			t.Fatalf("no error for %d bytes", n)
		}
	}
	// A truncated TLV is an error too.
	if _, err := ParseDeliver(full[:len(full)-3]); err == nil {
		t.Fatal("no error for a truncated TLV")
	}
}

func TestStatusErrorTransient(t *testing.T) {
	if (&StatusError{Status: 0x45}).Transient() {
		t.Fatal("0x45 must be permanent")
	}
	if !(&StatusError{Status: StatusThrottled}).Transient() {
		t.Fatal("throttled must be transient")
	}
}

// A receipt whose text is in message_payload gets the new id there too, with
// or without a receipted_message_id.
func TestRewriteReceiptIDInMessagePayload(t *testing.T) {
	text := "id:SMSC-1 sub:001 dlvrd:001 stat:DELIVRD err:000 text:id:SMSC-1"
	var b bytes.Buffer
	b.WriteString("\x00\x01\x0199910000099\x00\x00\x0012345\x00")
	b.Write([]byte{0x04, 0x00, 0x00})
	b.WriteString("\x00\x00")
	b.Write([]byte{0x00, 0x00, 0x00, 0x00, 0x00}) // sm_length 0
	b.Write(tlv(TagMessagePayload, []byte(text)))
	b.Write(tlv(Tag(0x1400), []byte{1, 2}))
	out, err := RewriteReceiptID(b.Bytes(), "SMSC-1", "GW-1234567")
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseDeliver(out)
	if err != nil {
		t.Fatal(err)
	}
	if d.ReceiptMessageID() != "GW-1234567" || string(d.Payload) != "id:GW-1234567"+text[len("id:SMSC-1"):] {
		t.Errorf("payload %q", d.Payload)
	}
	if !bytes.Equal(d.TLVs[0x1400], []byte{1, 2}) {
		t.Errorf("TLV after the payload: % x", d.TLVs[0x1400])
	}
}
