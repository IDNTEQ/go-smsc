package smpp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Deliver is a deliver_sm PDU received from an SMSC: the fields a handler
// routes on, plus the complete body so that a gateway can pass the PDU on
// unchanged (protocol_id, data_coding, UDHI and every TLV, including vendor
// TLVs such as an SMS-DELIVER-REPORT carried in a receipt).
type Deliver struct {
	SourceAddr string
	DestAddr   string
	ESMClass   byte
	ProtocolID byte
	DataCoding byte
	// Payload is short_message, or the message_payload TLV when
	// short_message is empty.
	Payload []byte
	// TLVs are the optional parameters (empty if there are none).
	TLVs TLVSet
	// Body is the deliver_sm body as received.
	Body []byte
}

// deliverLayout holds the offsets of the variable parts of a deliver_sm body.
type deliverLayout struct {
	esmClass, protocolID, dataCoding int // offsets of these octets
	smLength                         int // offset of sm_length
	tlvStart                         int // offset of the first TLV (== len(body) if none)
}

func parseDeliverLayout(body []byte) (deliverLayout, error) {
	var l deliverLayout
	off := 0
	skipCStr := func(name string) error {
		end := -1
		for i := off; i < len(body); i++ {
			if body[i] == 0 {
				end = i
				break
			}
		}
		if end < 0 {
			return fmt.Errorf("deliver_sm: %s not terminated", name)
		}
		off = end + 1
		return nil
	}
	need := func(n int, name string) error {
		if off+n > len(body) {
			return fmt.Errorf("deliver_sm: truncated at %s", name)
		}
		return nil
	}
	if err := skipCStr("service_type"); err != nil {
		return l, err
	}
	if err := need(2, "source_addr_ton/npi"); err != nil {
		return l, err
	}
	off += 2
	if err := skipCStr("source_addr"); err != nil {
		return l, err
	}
	if err := need(2, "dest_addr_ton/npi"); err != nil {
		return l, err
	}
	off += 2
	if err := skipCStr("destination_addr"); err != nil {
		return l, err
	}
	if err := need(3, "esm_class"); err != nil {
		return l, err
	}
	l.esmClass, l.protocolID = off, off+1
	off += 3 // esm_class, protocol_id, priority_flag
	if err := skipCStr("schedule_delivery_time"); err != nil {
		return l, err
	}
	if err := skipCStr("validity_period"); err != nil {
		return l, err
	}
	if err := need(5, "registered_delivery..sm_length"); err != nil {
		return l, err
	}
	l.dataCoding = off + 2 // registered_delivery, replace_if_present_flag, data_coding
	l.smLength = off + 4   // sm_default_msg_id, sm_length
	off += 5
	smLen := int(body[l.smLength])
	if err := need(smLen, "short_message"); err != nil {
		return l, err
	}
	l.tlvStart = off + smLen
	return l, nil
}

// ParseDeliver parses a deliver_sm body, including its TLVs.
func ParseDeliver(body []byte) (*Deliver, error) {
	l, err := parseDeliverLayout(body)
	if err != nil {
		return nil, err
	}
	d := &Deliver{Body: body}
	_, off := ReadCString(body, 0) // service_type
	off += 2                       // source_addr_ton, source_addr_npi
	d.SourceAddr, off = ReadCString(body, off)
	off += 2 // dest_addr_ton, dest_addr_npi
	d.DestAddr, _ = ReadCString(body, off)
	d.ESMClass = body[l.esmClass]
	d.ProtocolID = body[l.protocolID]
	d.DataCoding = body[l.dataCoding]
	smLen := int(body[l.smLength])
	if smLen > 0 {
		d.Payload = append([]byte(nil), body[l.smLength+1:l.smLength+1+smLen]...)
	}
	d.TLVs, err = DecodeTLVs(body[l.tlvStart:])
	if err != nil {
		return nil, fmt.Errorf("deliver_sm TLVs: %w", err)
	}
	if len(d.Payload) == 0 {
		if mp, ok := d.TLVs[TagMessagePayload]; ok {
			d.Payload = append([]byte(nil), mp...)
		}
	}
	return d, nil
}

// RewriteReceiptID returns a copy of a delivery receipt body in which the
// message id oldID is replaced by newID: in the receipt text ("id:<oldID>"; in
// short_message, or in the message_payload TLV when short_message is empty) and
// in the receipted_message_id TLV. Every other field and TLV, and the
// order of the TLVs, is kept byte for byte.
func RewriteReceiptID(body []byte, oldID, newID string) ([]byte, error) {
	l, err := parseDeliverLayout(body)
	if err != nil {
		return nil, err
	}
	smLen := int(body[l.smLength])
	sm := body[l.smLength+1 : l.smLength+1+smLen]
	newSM := []byte(strings.Replace(string(sm), "id:"+oldID, "id:"+newID, 1))
	if len(newSM) > 254 {
		return nil, fmt.Errorf("receipt text too long after rewrite (%d bytes)", len(newSM))
	}

	out := make([]byte, 0, len(body)+len(newID)*2)
	out = append(out, body[:l.smLength]...)
	out = append(out, byte(len(newSM)))
	out = append(out, newSM...)

	tlvs := body[l.tlvStart:]
	for off := 0; off < len(tlvs); {
		if off+tlvHeaderLen > len(tlvs) {
			return nil, fmt.Errorf("truncated TLV header at offset %d", off)
		}
		tag := Tag(binary.BigEndian.Uint16(tlvs[off:]))
		n := int(binary.BigEndian.Uint16(tlvs[off+2:]))
		if off+tlvHeaderLen+n > len(tlvs) {
			return nil, fmt.Errorf("truncated TLV 0x%04X", uint16(tag))
		}
		val := tlvs[off+tlvHeaderLen : off+tlvHeaderLen+n]
		switch {
		case tag == TagReceiptedMessageID && strings.TrimRight(string(val), "\x00") == oldID:
			out = AppendTLV(out, tag, append([]byte(newID), 0)) // C-octet string
		case tag == TagMessagePayload && smLen == 0:
			v := bytes.Replace(val, []byte("id:"+oldID), []byte("id:"+newID), 1)
			if len(v) > math.MaxUint16 {
				return nil, fmt.Errorf("receipt text too long after rewrite (%d bytes)", len(v))
			}
			out = AppendTLV(out, tag, v)
		default:
			out = append(out, tlvs[off:off+tlvHeaderLen+n]...)
		}
		off += tlvHeaderLen + n
	}
	return out, nil
}

// ReceiptMessageID returns the id a delivery receipt refers to: the
// receipted_message_id TLV if present, else the "id:" field of the text.
func (d *Deliver) ReceiptMessageID() string {
	if v, ok := d.TLVs[TagReceiptedMessageID]; ok {
		if id := strings.TrimRight(string(v), "\x00"); id != "" {
			return id
		}
	}
	if r := ParseDLRReceipt(string(d.Payload)); r != nil {
		return r.MessageID
	}
	return ""
}

// StatusError is a negative SMPP response (command_status != 0).
type StatusError struct {
	Command string
	Status  uint32
	// TLVs are the optional parameters of the response (SMPP 5.0).
	TLVs TLVSet
	// ConnectionLost: the connection broke before the response came. Status is
	// StatusSysErr then.
	ConnectionLost bool
}

func (e *StatusError) Error() string {
	if e.ConnectionLost {
		return e.Command + ": connection lost before the response"
	}
	msg := fmt.Sprintf("%s failed with status 0x%08X", e.Command, e.Status)
	if text, ok := e.TLVs.GetString(TagAdditionalStatusInfoText); ok && text != "" {
		msg += ": " + text
	}
	return msg
}

// Transient reports whether the SMSC is likely to accept the same PDU later:
// throttling, a full queue, or a temporary system error.
func (e *StatusError) Transient() bool {
	switch e.Status {
	case StatusThrottled, StatusMsgQFull, StatusSysErr:
		return true
	}
	return false
}

// Alert is an alert_notification: a handset can be reached again.
type Alert struct {
	SourceAddr string // the handset
	ESMEAddr   string
	// Available is false if ms_availability_status says denied or unavailable.
	Available bool
}

// ParseAlert parses an alert_notification body and its availability status.
func ParseAlert(body []byte) (*Alert, error) {
	off := 0
	addr := func() (string, error) {
		off += 2 // TON, NPI
		if off >= len(body) {
			return "", fmt.Errorf("alert_notification: truncated")
		}
		n := bytes.IndexByte(body[off:], 0)
		if n < 0 {
			return "", fmt.Errorf("alert_notification: address not terminated")
		}
		v := string(body[off : off+n])
		off += n + 1
		return v, nil
	}
	src, err := addr()
	if err != nil {
		return nil, err
	}
	esme, err := addr()
	if err != nil {
		return nil, err
	}
	tlvs, err := DecodeTLVs(body[off:])
	if err != nil {
		return nil, fmt.Errorf("alert_notification TLVs: %w", err)
	}
	st, given := tlvs.GetUint8(TagMSAvailabilityStatus)
	return &Alert{SourceAddr: src, ESMEAddr: esme, Available: !given || st == 0}, nil
}

// SubmitTLVs returns the optional parameters of a submit_sm body.
func SubmitTLVs(body []byte) (TLVSet, error) {
	l, err := parseDeliverLayout(body) // same layout as deliver_sm
	if err != nil {
		return nil, err
	}
	return DecodeTLVs(body[l.tlvStart:])
}

// AppendTLV returns a copy of a submit_sm or deliver_sm body with one more
// optional parameter at its end.
func AppendTLV(body []byte, tag Tag, value []byte) []byte {
	out := make([]byte, 0, len(body)+tlvHeaderLen+len(value))
	out = append(out, body...)
	out = binary.BigEndian.AppendUint16(out, uint16(tag))
	out = binary.BigEndian.AppendUint16(out, uint16(len(value)))
	return append(out, value...)
}

// parseSubmitRespTLVs returns the optional parameters of a submit_sm_resp
// (nil if there are none or the body is malformed).
func parseSubmitRespTLVs(body []byte) TLVSet {
	n := bytes.IndexByte(body, 0) // message_id
	if n < 0 || n+1 == len(body) {
		return nil
	}
	tlvs, err := DecodeTLVs(body[n+1:])
	if err != nil {
		return nil
	}
	return tlvs
}

// ValidityEnd returns when the validity_period of a submit_sm body ends. The
// second value is false if there is none or it cannot be read.
func ValidityEnd(body []byte, now time.Time) (time.Time, bool) {
	l, err := parseDeliverLayout(body)
	if err != nil {
		return time.Time{}, false
	}
	_, off := ReadCString(body, l.esmClass+3) // schedule_delivery_time
	v, _ := ReadCString(body, off)
	return parseTime(v, now)
}

// FormatTime writes t as an absolute SMPP time in UTC.
func FormatTime(t time.Time) string {
	t = t.UTC()
	return t.Format("060102150405") + strconv.Itoa(t.Nanosecond()/1e8) + "00+"
}

// parseTime reads an SMPP time "YYMMDDhhmmsstnnp" (3.4 section 7.1.1): relative
// to now if p is R, else absolute at nn quarter hours from UTC.
func parseTime(v string, now time.Time) (time.Time, bool) {
	if len(v) != 16 {
		return time.Time{}, false
	}
	var n [6]int
	for i := range 6 {
		d, err := strconv.ParseUint(v[2*i:2*i+2], 10, 8)
		if err != nil {
			return time.Time{}, false
		}
		n[i] = int(d)
	}
	if v[15] == 'R' {
		return now.AddDate(n[0], n[1], n[2]).Add(time.Duration(n[3])*time.Hour +
			time.Duration(n[4])*time.Minute + time.Duration(n[5])*time.Second), true
	}
	quarters, err := strconv.ParseUint(v[13:15], 10, 8)
	if err != nil || (v[15] != '+' && v[15] != '-') {
		return time.Time{}, false
	}
	offset := time.Duration(quarters) * 15 * time.Minute
	if v[15] == '-' {
		offset = -offset
	}
	return time.Date(2000+n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, time.UTC).Add(-offset), true
}
