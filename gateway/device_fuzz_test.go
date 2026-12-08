package gateway

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// parseSMSSubmit reads TPDUs a device sends; it must never panic, and seven-bit
// user data unpacks to septets.
func FuzzParseSMSSubmit(f *testing.F) {
	for _, h := range []string{
		"0105089199090005" + "7ff6" + "03aabbcc",
		"1105089199090005" + "7ff6" + "a7" + "03aabbcc",
		"0905089199090005" + "7ff6" + "01000000000000" + "03aabbcc",
		"1905089199090005" + "7ff6" + "62218090510300" + "03aabbcc",
		"2100048121430000" + "0a" + "e8329bfd4697d9ec37",
		"4100048121430000" + "09" + "050003010201d069",
		"010006d04f6a1000f601aa",
		"4100048121430000" + "01" + "05",
		"01",
	} {
		b, _ := hex.DecodeString(h)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, tpdu []byte) {
		s, err := parseSMSSubmit(tpdu)
		if err != nil {
			return
		}
		if dcsIsGSM7(s.DataCoding) {
			start := 0
			if s.UDHI {
				start = int(s.UserData[0]) + 1
			}
			for _, c := range s.UserData[start:] {
				if c > 0x7f {
					t.Fatalf("septet 0x%02x", c)
				}
			}
		}
		if _, err := smpp.ParseDeliver(buildMODeliverSM("99910000096", s)); err != nil {
			t.Fatalf("MO deliver_sm does not parse: %v", err)
		}
	})
}

// parseSubmitSM and buildSMSDeliver read engine submits; they must never
// panic, and an SMS-DELIVER fits one SMS.
func FuzzBuildSMSDeliver(f *testing.F) {
	f.Add(smpp.EncodeSubmitSM("99900050", 1, 1, "99910000096", 1, 1, 0x40, 0x7f, 0xf6, 1, []byte{0x02, 0x70, 0x00, 0x01}))
	f.Add(smpp.EncodeSubmitSM("OTA", 5, 0, "1", 1, 1, 0, 0, 0, 0, []byte("hellohello")))
	f.Add(smpp.EncodeSubmitSM("1", 1, 1, "2", 1, 1, 0x40, 0, 0, 0, []byte{0x05, 0, 3, 1, 2, 1, 'h', 'i'}))
	f.Add(append(smpp.EncodeSubmitSM("a", 0, 0, "b", 0, 0, 0, 0, 4, 0, nil), 0x04, 0x24, 0x00, 0x02, 0xaa, 0xbb))
	f.Add([]byte{0x00})
	f.Fuzz(func(t *testing.T, body []byte) {
		sm, err := parseSubmitSM(body)
		if err != nil {
			return
		}
		tpdu, err := buildSMSDeliver(sm, time.Unix(0, 0))
		if err != nil {
			return
		}
		if len(tpdu) > 1+12+2+7+1+maxTPUserData {
			t.Fatalf("SMS-DELIVER of %d octets", len(tpdu))
		}
	})
}
