package smpp

import (
	"bytes"
	"testing"
)

// DecodePDU sees whatever a peer sends; it must never panic, and a decoded
// PDU must encode back to the same bytes.
func FuzzDecodePDU(f *testing.F) {
	f.Add(EncodePDU(&PDU{CommandID: CmdEnquireLink, SequenceNumber: 1}))
	f.Add(EncodePDU(&PDU{CommandID: CmdDeliverSM, SequenceNumber: 7,
		Body: buildDeliverSMBody("31612345678", "1234", 0x40, []byte{0x02, 0x70, 0x00, 0x01})}))
	f.Add([]byte{0, 0, 0, 8, 0, 0, 0, 0x15, 0, 0, 0, 0, 0, 0, 0, 1}) // command_length below the header
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0x04})             // truncated, huge length
	f.Add([]byte{0, 2, 0, 1, 0, 0, 0, 0x05, 0, 0, 0, 0, 0, 0, 0, 1}) // command_length MaxPDULength+1
	f.Fuzz(func(t *testing.T, data []byte) {
		pdu, err := DecodePDU(data)
		if err != nil {
			return
		}
		if pdu.CommandLength > MaxPDULength {
			t.Fatalf("command_length %d past the cap decoded", pdu.CommandLength)
		}
		if int(pdu.CommandLength) < pduHeaderLen {
			return // the readers reject these before decoding
		}
		if got := EncodePDU(pdu); !bytes.Equal(got, data[:pdu.CommandLength]) {
			t.Fatalf("re-encoded PDU differs:\n in  %x\n out %x", data[:pdu.CommandLength], got)
		}
	})
}

// ParseDeliver and ParseDeliverSM read deliver_sm bodies from the SMSC; they
// must never panic on a malformed body.
func FuzzParseDeliver(f *testing.F) {
	f.Add(buildDeliverSMBody("31612345678", "1234", 0x40, []byte{0x02, 0x70, 0x00, 0x01}))
	f.Add(buildDeliverSMBody("", "", 0x04, []byte("id:1 sub:001 dlvrd:001 stat:DELIVRD err:000")))
	f.Add(append(buildDeliverSMBody("a", "b", 0, nil), 0x04, 0x24, 0x00, 0x02, 0xAA, 0xBB)) // message_payload TLV
	f.Add([]byte{0x00})
	f.Fuzz(func(t *testing.T, body []byte) {
		if d, err := ParseDeliver(body); err == nil && d == nil {
			t.Fatal("nil deliver without an error")
		}
		_, _, _, _ = ParseDeliverSM(body)
	})
}
