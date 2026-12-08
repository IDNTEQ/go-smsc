package gateway

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// SMS TPDU codec for the device gateway (3GPP TS 23.040 9.2, TS 23.038 4):
// an SMS-DELIVER built from an engine's submit_sm, and an SMS-SUBMIT from a
// device turned into the fields of an MO deliver_sm.

// maxTPUserData is the largest TP-UD of one SMS, in octets.
const maxTPUserData = 140

// submitSM is the part of a submit_sm body the device gateway uses.
type submitSM struct {
	SourceTON, SourceNPI byte
	SourceAddr           string
	DestTON, DestNPI     byte
	DestAddr             string
	ESMClass             byte
	ProtocolID           byte
	RegisteredDelivery   byte
	DataCoding           byte
	// UserData is short_message, or message_payload when short_message is empty.
	UserData []byte
}

// UDHI reports whether esm_class says the user data starts with a header.
func (s *submitSM) UDHI() bool { return s.ESMClass&0x40 != 0 }

// errBadSubmit marks a submit_sm body that does not parse.
var errBadSubmit = errors.New("malformed submit_sm")

// parseSubmitSM parses a submit_sm body (SMPP 3.4 4.4.1) including its TLVs.
func parseSubmitSM(body []byte) (*submitSM, error) {
	r := byteReader{b: body}
	s := &submitSM{}
	r.cstring(6) // service_type
	s.SourceTON, s.SourceNPI = r.byte(), r.byte()
	s.SourceAddr = r.cstring(21)
	s.DestTON, s.DestNPI = r.byte(), r.byte()
	s.DestAddr = r.cstring(21)
	s.ESMClass, s.ProtocolID = r.byte(), r.byte()
	r.byte()      // priority_flag
	r.cstring(17) // schedule_delivery_time
	r.cstring(17) // validity_period
	s.RegisteredDelivery = r.byte()
	r.byte() // replace_if_present_flag
	s.DataCoding = r.byte()
	r.byte() // sm_default_msg_id
	smLen := int(r.byte())
	sm := r.bytes(smLen)
	if r.err != nil {
		return nil, fmt.Errorf("%w: %v", errBadSubmit, r.err)
	}
	tlvs, err := smpp.DecodeTLVs(body[r.off:])
	if err != nil {
		return nil, fmt.Errorf("%w: TLVs: %v", errBadSubmit, err)
	}
	s.UserData = append([]byte(nil), sm...)
	if len(s.UserData) == 0 {
		if mp, ok := tlvs[smpp.TagMessagePayload]; ok {
			s.UserData = append([]byte(nil), mp...)
		}
	}
	return s, nil
}

// byteReader reads SMPP fields with bounds checks; the first error sticks.
type byteReader struct {
	b   []byte
	off int
	err error
}

func (r *byteReader) byte() byte {
	if r.err != nil {
		return 0
	}
	if r.off >= len(r.b) {
		r.err = fmt.Errorf("truncated at offset %d", r.off)
		return 0
	}
	v := r.b[r.off]
	r.off++
	return v
}

func (r *byteReader) bytes(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || r.off+n > len(r.b) {
		r.err = fmt.Errorf("truncated at offset %d (need %d octets)", r.off, n)
		return nil
	}
	v := r.b[r.off : r.off+n]
	r.off += n
	return v
}

// cstring reads a C-octet string of at most max characters.
func (r *byteReader) cstring(max int) string {
	if r.err != nil {
		return ""
	}
	end := bytes.IndexByte(r.b[r.off:], 0)
	if end < 0 {
		r.err = fmt.Errorf("unterminated string at offset %d", r.off)
		return ""
	}
	if end > max {
		r.err = fmt.Errorf("string at offset %d longer than %d", r.off, max)
		return ""
	}
	v := string(r.b[r.off : r.off+end])
	r.off += end + 1
	return v
}

// dcsIsGSM7 reports whether a TP-DCS (TS 23.038 4) means the GSM 7-bit
// default alphabet, uncompressed.
func dcsIsGSM7(dcs byte) bool {
	switch dcs >> 4 {
	case 0x0, 0x1, 0x2, 0x3, 0x4, 0x5, 0x6, 0x7: // general data coding, automatic deletion
		return dcs&0x20 == 0 && dcs&0x0C == 0x00
	case 0xC, 0xD: // message waiting, discard / store, GSM 7-bit
		return true
	case 0xF: // data coding / message class
		return dcs&0x04 == 0
	}
	return false
}

// errMsgTooLong marks user data that does not fit one SMS.
var errMsgTooLong = errors.New("user data longer than one SMS")

// errBadDataCoding marks an SMPP data_coding the device route does not
// carry (ESME_RINVDCS).
var errBadDataCoding = errors.New("data_coding not supported")

// mtCoding maps an SMPP data_coding (SMPP 3.4 5.2.19) and the text after the
// UDH to the TP-DCS and text of an SMS-DELIVER. gsm7 means the text is GSM
// 7-bit, one septet per octet, to be packed.
//
//	0x00 SMSC default      TP-DCS 0x00, the text is GSM 7-bit septets
//	0x01 IA5, 0x03 Latin-1 TP-DCS 0x00 after conversion to GSM 7-bit, or
//	                       0x08 (UCS2) if a character has no GSM 7-bit form
//	0x02, 0x04 octets      TP-DCS 0x04
//	0x08 UCS2              TP-DCS 0x08
//	0x10-0x1F, 0xC0-0xFF   the GSM coding groups (general data coding with a
//	                       message class, message waiting, data coding /
//	                       message class, e.g. 0x16 or 0xF6 for SIM data
//	                       download): copied as TP-DCS unchanged
//
// Anything else (other national alphabets, compressed or reserved groups) is
// refused.
func mtCoding(dc byte, text []byte) (dcs byte, out []byte, gsm7 bool, err error) {
	switch {
	case dc == smpp.DataCodingDefault:
		return 0x00, text, true, nil
	case dc == smpp.DataCodingIA5 || dc == smpp.DataCodingLatin1:
		var s string
		if dc == smpp.DataCodingIA5 {
			for _, c := range text {
				if c > 0x7F {
					return 0, nil, false, fmt.Errorf("%w: IA5 data with octet 0x%02X", errBadSubmit, c)
				}
			}
			s, err = smpp.DecodeIA5(text)
		} else {
			s, err = smpp.DecodeLatin1(text)
		}
		if err != nil {
			return 0, nil, false, fmt.Errorf("%w: %v", errBadSubmit, err)
		}
		if packed, n, err := smpp.EncodeGSM7(s); err == nil {
			septets, err := unpackSeptets(packed, 0, n)
			if err != nil {
				return 0, nil, false, err
			}
			return 0x00, septets, true, nil
		}
		ucs2, err := smpp.EncodeUCS2(s)
		if err != nil {
			return 0, nil, false, fmt.Errorf("%w: %v", errBadSubmit, err)
		}
		return 0x08, ucs2, false, nil
	case dc == 0x02 || dc == smpp.DataCodingBinary:
		return 0x04, text, false, nil
	case dc == smpp.DataCodingUCS2:
		return 0x08, text, false, nil
	case dc >= 0x10 && dc <= 0x1F && dc&0x0C != 0x0C, dc >= 0xC0:
		return dc, text, dcsIsGSM7(dc), nil
	}
	return 0, nil, false, fmt.Errorf("%w: 0x%02X", errBadDataCoding, dc)
}

// moDataCoding maps the TP-DCS of an SMS-SUBMIT to the deliver_sm
// data_coding: the general data coding group without a message class
// (0x00-0x0F, uncompressed) becomes 0x00, 0x04 or 0x08 by its alphabet; every
// other value is copied (the same GSM coding groups as mtCoding).
func moDataCoding(dcs byte) byte {
	if dcs <= 0x0F {
		switch dcs & 0x0C {
		case 0x00:
			return smpp.DataCodingDefault
		case 0x04:
			return smpp.DataCodingBinary
		case 0x08:
			return smpp.DataCodingUCS2
		}
	}
	return dcs
}

// splitUDH splits SMPP user data into the UDH (with its length octet) and
// the rest.
func splitUDH(data []byte, udhi bool) (hdr, rest []byte, err error) {
	if !udhi {
		return nil, data, nil
	}
	if len(data) == 0 || int(data[0])+1 > len(data) {
		return nil, nil, fmt.Errorf("%w: UDH length past the data", errBadSubmit)
	}
	n := int(data[0]) + 1
	return data[:n], data[n:], nil
}

// buildSMSDeliver builds the SMS-DELIVER TPDU (TS 23.040 9.2.2.1) for a
// submit_sm: TP-OA from source_addr, TP-PID, TP-DCS mapped from data_coding
// (mtCoding), TP-UDHI from esm_class, TP-MMS set, TP-SCTS = now (UTC).
// Seven-bit text is packed after the UDH and its fill bits.
func buildSMSDeliver(s *submitSM, now time.Time) ([]byte, error) {
	oa, err := encodeAddress(s.SourceAddr, s.SourceTON, s.SourceNPI)
	if err != nil {
		return nil, err
	}
	hdr, text, err := splitUDH(s.UserData, s.UDHI())
	if err != nil {
		return nil, err
	}
	dcs, text, gsm7, err := mtCoding(s.DataCoding, text)
	if err != nil {
		return nil, err
	}
	udl, ud, err := encodeUserData(hdr, text, gsm7)
	if err != nil {
		return nil, err
	}
	first := byte(0x04) // TP-MTI SMS-DELIVER, TP-MMS: no more messages
	if s.UDHI() {
		first |= 0x40
	}
	out := make([]byte, 0, 1+len(oa)+2+7+1+len(ud))
	out = append(out, first)
	out = append(out, oa...)
	out = append(out, s.ProtocolID, dcs)
	out = append(out, encodeSCTS(now)...)
	out = append(out, udl)
	out = append(out, ud...)
	return out, nil
}

// encodeUserData returns TP-UDL and TP-UD for a UDH (or nil) and the text.
func encodeUserData(hdr, text []byte, gsm7 bool) (byte, []byte, error) {
	if !gsm7 {
		n := len(hdr) + len(text)
		if n > maxTPUserData {
			return 0, nil, fmt.Errorf("%w: %d octets", errMsgTooLong, n)
		}
		return byte(n), append(append(make([]byte, 0, n), hdr...), text...), nil
	}
	hdrLen := len(hdr)
	septets := text
	for _, c := range septets {
		if c > 0x7F {
			return 0, nil, fmt.Errorf("%w: seven-bit data with octet 0x%02X", errBadSubmit, c)
		}
	}
	fill := (7 - (hdrLen*8)%7) % 7
	hdrSeptets := (hdrLen*8 + fill) / 7
	udl := hdrSeptets + len(septets)
	packed := packSeptets(septets, fill)
	if hdrLen+len(packed) > maxTPUserData || udl > 160 {
		return 0, nil, fmt.Errorf("%w: %d septets", errMsgTooLong, udl)
	}
	ud := make([]byte, 0, hdrLen+len(packed))
	ud = append(ud, hdr...)
	ud = append(ud, packed...)
	return byte(udl), ud, nil
}

// packSeptets packs septets LSB first, starting after fill bits. With fill
// bits and no septets it still returns the octet holding the fill bits.
func packSeptets(septets []byte, fill int) []byte {
	if len(septets) == 0 && fill == 0 {
		return nil
	}
	out := make([]byte, (fill+7*len(septets)+7)/8)
	bit := fill
	for _, s := range septets {
		s &= 0x7F
		i, sh := bit/8, uint(bit%8)
		out[i] |= s << sh
		if sh > 1 {
			out[i+1] |= s >> (8 - sh)
		}
		bit += 7
	}
	return out
}

// unpackSeptets reads n septets LSB first, starting after fill bits.
func unpackSeptets(data []byte, fill, n int) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	if (fill+7*n+7)/8 > len(data) {
		return nil, fmt.Errorf("seven-bit data too short for %d septets", n)
	}
	out := make([]byte, n)
	bit := fill
	for k := range n {
		i, sh := bit/8, uint(bit%8)
		v := data[i] >> sh
		if sh > 1 {
			v |= data[i+1] << (8 - sh)
		}
		out[k] = v & 0x7F
		bit += 7
	}
	return out, nil
}

// encodeSCTS encodes a time stamp (TS 23.040 9.2.3.11) in UTC.
func encodeSCTS(t time.Time) []byte {
	t = t.UTC()
	swap := func(v int) byte { return byte(v%10)<<4 | byte(v/10%10) }
	return []byte{swap(t.Year() % 100), swap(int(t.Month())), swap(t.Day()),
		swap(t.Hour()), swap(t.Minute()), swap(t.Second()), 0x00}
}

const bcdDigits = "0123456789*#abc"

// encodeAddress encodes an address field (TS 23.040 9.1.2.5). Digits (and
// * # a b c) are semi-octets; TON 5 or any other character is alphanumeric,
// GSM 7-bit packed. A source of decimal digits only with TON 5 (as OTA
// platforms often send their short code) becomes an international number,
// as ss7-gateway builds TP-OA: the card answers a PoR by SMS-SUBMIT to TP-OA,
// and an alphanumeric TP-DA cannot be routed back.
func encodeAddress(addr string, ton, npi byte) ([]byte, error) {
	if ton == 5 && addr != "" && strings.Trim(addr, "0123456789") == "" {
		ton, npi = 1, 1
	}
	numeric := ton != 5
	for _, c := range addr {
		if !strings.ContainsRune(bcdDigits, c) {
			numeric = false
		}
	}
	if !numeric {
		packed, septets, err := smpp.EncodeGSM7(addr)
		if err != nil || septets > 11 {
			return nil, fmt.Errorf("%w: address %q is not a valid alphanumeric address", errBadSubmit, addr)
		}
		out := []byte{byte((septets*7 + 3) / 4), 0xD0} // TON alphanumeric, NPI unknown
		return append(out, packed...), nil
	}
	if len(addr) > 20 {
		return nil, fmt.Errorf("%w: address longer than 20 digits", errBadSubmit)
	}
	out := []byte{byte(len(addr)), 0x80 | (ton&0x07)<<4 | npi&0x0F}
	for i := 0; i < len(addr); i += 2 {
		lo := byte(strings.IndexByte(bcdDigits, addr[i]))
		hi := byte(0x0F)
		if i+1 < len(addr) {
			hi = byte(strings.IndexByte(bcdDigits, addr[i+1]))
		}
		out = append(out, hi<<4|lo)
	}
	return out, nil
}

// decodeAddress reads an address field; it returns the address, TON, NPI
// and the field's length in octets.
func decodeAddress(b []byte) (addr string, ton, npi byte, n int, err error) {
	if len(b) < 2 {
		return "", 0, 0, 0, errors.New("address truncated")
	}
	digits := int(b[0])
	if digits > 20 {
		return "", 0, 0, 0, fmt.Errorf("address length %d", digits)
	}
	octets := (digits + 1) / 2
	if len(b) < 2+octets {
		return "", 0, 0, 0, errors.New("address truncated")
	}
	toa := b[1]
	ton, npi = (toa>>4)&0x07, toa&0x0F
	val := b[2 : 2+octets]
	if ton == 5 {
		septets := digits * 4 / 7
		s, derr := smpp.DecodeGSM7(val, septets)
		if derr != nil {
			return "", 0, 0, 0, derr
		}
		return s, ton, npi, 2 + octets, nil
	}
	var sb strings.Builder
	for i := range digits {
		v := val[i/2]
		if i%2 == 1 {
			v >>= 4
		}
		v &= 0x0F
		if v == 0x0F {
			break
		}
		sb.WriteByte(bcdDigits[v])
	}
	return sb.String(), ton, npi, 2 + octets, nil
}

// smsSubmit is a parsed SMS-SUBMIT TPDU.
type smsSubmit struct {
	DestAddr   string
	DestTON    byte
	DestNPI    byte
	UDHI       bool
	SRR        bool
	ProtocolID byte
	DataCoding byte
	// UserData is the TP-UD with seven-bit text unpacked to one septet per
	// octet after the UDH (the SMPP convention).
	UserData []byte
}

// errBadTPDU marks a TPDU that does not parse.
var errBadTPDU = errors.New("malformed TPDU")

// parseSMSSubmit parses an SMS-SUBMIT (TS 23.040 9.2.2.2) with any TP-VPF.
func parseSMSSubmit(t []byte) (*smsSubmit, error) {
	bad := func(format string, a ...any) (*smsSubmit, error) {
		return nil, fmt.Errorf("%w: %s", errBadTPDU, fmt.Sprintf(format, a...))
	}
	if len(t) < 2 {
		return bad("too short")
	}
	first := t[0]
	if first&0x03 != 0x01 {
		return bad("TP-MTI %d is not SMS-SUBMIT", first&0x03)
	}
	s := &smsSubmit{UDHI: first&0x40 != 0, SRR: first&0x20 != 0}
	off := 2 // first octet, TP-MR
	addr, ton, npi, n, err := decodeAddress(t[off:])
	if err != nil {
		return bad("TP-DA: %v", err)
	}
	s.DestAddr, s.DestTON, s.DestNPI = addr, ton, npi
	off += n
	if len(t) < off+2 {
		return bad("truncated at TP-PID")
	}
	s.ProtocolID, s.DataCoding = t[off], t[off+1]
	off += 2
	switch (first >> 3) & 0x03 { // TP-VPF
	case 0x02: // relative
		off++
	case 0x01, 0x03: // enhanced, absolute
		off += 7
	}
	if len(t) < off+1 {
		return bad("truncated at TP-UDL")
	}
	udl := int(t[off])
	off++
	ud := t[off:]
	if !dcsIsGSM7(s.DataCoding) {
		if udl > maxTPUserData || len(ud) != udl {
			return bad("TP-UDL %d with %d octets of TP-UD", udl, len(ud))
		}
		s.UserData = append([]byte(nil), ud...)
		return s, nil
	}
	if udl > 160 || len(ud) != (udl*7+7)/8 {
		return bad("TP-UDL %d septets with %d octets of TP-UD", udl, len(ud))
	}
	hdrLen := 0
	if s.UDHI {
		if len(ud) == 0 || int(ud[0])+1 > len(ud) {
			return bad("UDH length past the data")
		}
		hdrLen = int(ud[0]) + 1
	}
	fill := (7 - (hdrLen*8)%7) % 7
	hdrSeptets := (hdrLen*8 + fill) / 7
	if hdrSeptets > udl {
		return bad("UDH longer than TP-UDL")
	}
	septets, err := unpackSeptets(ud[hdrLen:], fill, udl-hdrSeptets)
	if err != nil {
		return bad("%v", err)
	}
	s.UserData = append(append([]byte(nil), ud[:hdrLen]...), septets...)
	return s, nil
}

// buildMODeliverSM builds the deliver_sm body for an SMS-SUBMIT from a
// device: source_addr = the device MSISDN (TON 1, NPI 1), destination_addr =
// TP-DA, esm_class 0x40 with TP-UDHI, protocol_id, data_coding, the user data
// in short_message or, past 254 octets, in message_payload.
func buildMODeliverSM(msisdn string, s *smsSubmit) []byte {
	var b bytes.Buffer
	b.WriteByte(0)         // service_type
	b.Write([]byte{1, 1})  // source_addr_ton, source_addr_npi
	b.WriteString(msisdn)  // source_addr
	b.WriteByte(0)         //
	b.WriteByte(s.DestTON) // dest_addr_ton
	b.WriteByte(s.DestNPI) // dest_addr_npi
	b.WriteString(s.DestAddr)
	b.WriteByte(0)
	esm := byte(0x00)
	if s.UDHI {
		esm = 0x40
	}
	b.Write([]byte{esm, s.ProtocolID, 0}) // esm_class, protocol_id, priority_flag
	b.Write([]byte{0, 0})                 // schedule_delivery_time, validity_period
	b.Write([]byte{0, 0, moDataCoding(s.DataCoding), 0})
	if len(s.UserData) > 254 {
		b.WriteByte(0)
		var h [4]byte
		binary.BigEndian.PutUint16(h[0:], uint16(smpp.TagMessagePayload))
		binary.BigEndian.PutUint16(h[2:], uint16(len(s.UserData)))
		b.Write(h[:])
	} else {
		b.WriteByte(byte(len(s.UserData)))
	}
	b.Write(s.UserData)
	return b.Bytes()
}

// receiptOutcome is the final state of a device MT.
type receiptOutcome struct {
	Delivered bool
	Err       int    // receipt err (RP-cause, 998 timeout, 999 offline)
	Report    []byte // SMS-DELIVER-REPORT, if any
}

// buildDeviceReceipt builds the delivery receipt deliver_sm body for a
// device MT, like ss7-gateway's: esm_class 0x04, source_addr = the device
// MSISDN (TON 1, NPI 1), destination_addr = the submit's source_addr, the
// receipt text, receipted_message_id, message_state and, with a report,
// vendor TLV 0x1400 = the SMS-DELIVER-REPORT. Dates are UTC.
func buildDeviceReceipt(msgID, msisdn string, s *submitSM, submitted, done time.Time, o receiptOutcome) []byte {
	stat, dlvrd, state := "UNDELIV", "000", byte(5)
	if o.Delivered {
		stat, dlvrd, state = "DELIVRD", "001", 2
	}
	const dateFmt = "0601021504"
	text := fmt.Sprintf("id:%s sub:001 dlvrd:%s submit date:%s done date:%s stat:%s err:%03d text:",
		msgID, dlvrd, submitted.UTC().Format(dateFmt), done.UTC().Format(dateFmt), stat, o.Err%1000)

	var b bytes.Buffer
	b.WriteByte(0)        // service_type
	b.Write([]byte{1, 1}) // source_addr_ton, source_addr_npi
	b.WriteString(msisdn)
	b.WriteByte(0)
	b.Write([]byte{s.SourceTON, s.SourceNPI})
	b.WriteString(s.SourceAddr)
	b.WriteByte(0)
	b.Write([]byte{0x04, 0x00, 0x00}) // esm_class, protocol_id, priority_flag
	b.Write([]byte{0, 0})             // schedule_delivery_time, validity_period
	b.Write([]byte{0, 0, 0, 0})       // registered_delivery, replace_if_present, data_coding, sm_default_msg_id
	b.WriteByte(byte(len(text)))
	b.WriteString(text)
	put := func(tag smpp.Tag, v []byte) {
		var h [4]byte
		binary.BigEndian.PutUint16(h[0:], uint16(tag))
		binary.BigEndian.PutUint16(h[2:], uint16(len(v)))
		b.Write(h[:])
		b.Write(v)
	}
	put(smpp.TagReceiptedMessageID, append([]byte(msgID), 0))
	put(smpp.TagMessageState, []byte{state})
	if len(o.Report) > 0 {
		put(tagDeliverReport, o.Report)
	}
	return b.Bytes()
}

// tagDeliverReport is the vendor TLV carrying the SMS-DELIVER-REPORT TPDU on
// a receipt (as ss7-gateway sends it).
const tagDeliverReport smpp.Tag = 0x1400

// wantsReceipt applies registered_delivery bits 0-1 (SMPP 3.4 5.2.17).
func wantsReceipt(registeredDelivery byte, delivered bool) bool {
	switch registeredDelivery & 0x03 {
	case 1:
		return true
	case 2:
		return !delivered
	case 3: // SMPP 5.0: success only
		return delivered
	}
	return false
}
