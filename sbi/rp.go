package sbi

import (
	"errors"
	"fmt"
	"strings"
)

// SMS relay layer (TS 24.011 clause 7.3, 8.2) and control layer (clause 7.2,
// 8.1) messages. The binary part of an SMS transfer operation carries one
// relay layer message (RPDU), on its own or inside a CP-DATA.

// RP message type indicators (TS 24.011 8.2.2): ms->n are even, n->ms odd.
const (
	RPDataMSToNet  = 0x00
	RPDataNetToMS  = 0x01
	RPAckMSToNet   = 0x02
	RPAckNetToMS   = 0x03
	RPErrorMSToNet = 0x04
	RPErrorNetToMS = 0x05
	RPSMMA         = 0x06
)

// rpUserDataIEI is the IEI of RP-User-Data in RP-ACK and RP-ERROR (8.2.5.3).
const rpUserDataIEI = 0x41

// maxRPUserData is the largest TPDU in RP-User-Data, in octets (TS 24.011
// 8.2.5.3, figure 8.7: 232; the element with its length octet is 233).
const maxRPUserData = 232

// ErrRPDU marks a relay or control layer message that does not decode.
var ErrRPDU = errors.New("malformed RPDU")

func rpErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrRPDU, fmt.Sprintf(format, a...))
}

// RPMessage is a decoded relay layer message.
type RPMessage struct {
	MTI byte // RP-MTI
	MR  byte // RP-Message Reference
	// RP-DATA only. The addresses are digits, with their type of number and
	// numbering plan; an empty address has OA/DA == "".
	OA, DA       string
	OATON, OANPI byte
	DATON, DANPI byte
	// RP-ERROR only: RP-Cause value (bits 1-7) and the diagnostic field, if any.
	Cause      byte
	Diagnostic []byte
	// UserData is the TPDU: RP-User-Data of RP-DATA, or the optional
	// RP-User-Data of RP-ACK and RP-ERROR (nil when absent).
	UserData []byte
}

// IsAck reports whether m is an RP-ACK in either direction.
func (m *RPMessage) IsAck() bool { return m.MTI == RPAckMSToNet || m.MTI == RPAckNetToMS }

// IsError reports whether m is an RP-ERROR in either direction.
func (m *RPMessage) IsError() bool { return m.MTI == RPErrorMSToNet || m.MTI == RPErrorNetToMS }

// IsData reports whether m is an RP-DATA in either direction.
func (m *RPMessage) IsData() bool { return m.MTI == RPDataMSToNet || m.MTI == RPDataNetToMS }

// EncodeRPData builds an RP-DATA. Network to MS (TS 24.011 7.3.1.1): oa is
// the service centre address, da is empty. MS to network (7.3.1.2): oa is
// empty, da is the service centre address.
func EncodeRPData(mti, mr byte, oa string, oaTON, oaNPI byte, da string, daTON, daNPI byte, tpdu []byte) ([]byte, error) {
	if mti != RPDataMSToNet && mti != RPDataNetToMS {
		return nil, fmt.Errorf("RP-MTI %d is not RP-DATA", mti)
	}
	if len(tpdu) > maxRPUserData {
		return nil, fmt.Errorf("TPDU of %d octets is longer than %d", len(tpdu), maxRPUserData)
	}
	oaf, err := encodeRPAddress(oa, oaTON, oaNPI)
	if err != nil {
		return nil, fmt.Errorf("RP-OA: %w", err)
	}
	daf, err := encodeRPAddress(da, daTON, daNPI)
	if err != nil {
		return nil, fmt.Errorf("RP-DA: %w", err)
	}
	out := make([]byte, 0, 3+len(oaf)+len(daf)+len(tpdu))
	out = append(out, mti, mr)
	out = append(out, oaf...)
	out = append(out, daf...)
	out = append(out, byte(len(tpdu)))
	return append(out, tpdu...), nil
}

// EncodeRPAck builds an RP-ACK (TS 24.011 7.3.3) with optional RP-User-Data.
func EncodeRPAck(mti, mr byte, tpdu []byte) ([]byte, error) {
	if mti != RPAckMSToNet && mti != RPAckNetToMS {
		return nil, fmt.Errorf("RP-MTI %d is not RP-ACK", mti)
	}
	out := []byte{mti, mr}
	return appendRPUserData(out, tpdu)
}

// EncodeRPError builds an RP-ERROR (TS 24.011 7.3.4) with a cause, an
// optional diagnostic and optional RP-User-Data.
func EncodeRPError(mti, mr, cause byte, diagnostic, tpdu []byte) ([]byte, error) {
	if mti != RPErrorMSToNet && mti != RPErrorNetToMS {
		return nil, fmt.Errorf("RP-MTI %d is not RP-ERROR", mti)
	}
	if len(diagnostic) > 1 {
		return nil, errors.New("RP-Cause diagnostic longer than one octet")
	}
	out := []byte{mti, mr, byte(1 + len(diagnostic)), cause & 0x7F}
	out = append(out, diagnostic...)
	return appendRPUserData(out, tpdu)
}

func appendRPUserData(out, tpdu []byte) ([]byte, error) {
	if tpdu == nil {
		return out, nil
	}
	if len(tpdu) > maxRPUserData {
		return nil, fmt.Errorf("RP-User-Data of %d octets is longer than %d", len(tpdu), maxRPUserData)
	}
	out = append(out, rpUserDataIEI, byte(len(tpdu)))
	return append(out, tpdu...), nil
}

// DecodeRP decodes a relay layer message of any type.
func DecodeRP(b []byte) (*RPMessage, error) {
	if len(b) < 2 {
		return nil, rpErr("%d octets", len(b))
	}
	if b[0]&0xF8 != 0 {
		return nil, rpErr("spare bits set in RP-MTI octet 0x%02X", b[0])
	}
	m := &RPMessage{MTI: b[0] & 0x07, MR: b[1]}
	rest := b[2:]
	switch m.MTI {
	case RPDataMSToNet, RPDataNetToMS:
		var err error
		var n int
		if m.OA, m.OATON, m.OANPI, n, err = decodeRPAddress(rest); err != nil {
			return nil, rpErr("RP-OA: %v", err)
		}
		rest = rest[n:]
		if m.DA, m.DATON, m.DANPI, n, err = decodeRPAddress(rest); err != nil {
			return nil, rpErr("RP-DA: %v", err)
		}
		rest = rest[n:]
		if len(rest) < 1 {
			return nil, rpErr("RP-User-Data missing")
		}
		l := int(rest[0])
		if l > maxRPUserData || len(rest) != 1+l {
			return nil, rpErr("RP-User-Data length %d with %d octets", l, len(rest)-1)
		}
		m.UserData = append([]byte{}, rest[1:]...)
		return m, nil
	case RPAckMSToNet, RPAckNetToMS:
		ud, err := decodeOptionalRPUserData(rest)
		if err != nil {
			return nil, err
		}
		m.UserData = ud
		return m, nil
	case RPErrorMSToNet, RPErrorNetToMS:
		if len(rest) < 2 {
			return nil, rpErr("RP-Cause missing")
		}
		l := int(rest[0])
		if l < 1 || l > 2 || len(rest) < 1+l {
			return nil, rpErr("RP-Cause length %d", l)
		}
		m.Cause = rest[1] & 0x7F
		if l == 2 {
			m.Diagnostic = []byte{rest[2]}
		}
		ud, err := decodeOptionalRPUserData(rest[1+l:])
		if err != nil {
			return nil, err
		}
		m.UserData = ud
		return m, nil
	case RPSMMA:
		if len(rest) != 0 {
			return nil, rpErr("RP-SMMA with %d extra octets", len(rest))
		}
		return m, nil
	}
	return nil, rpErr("RP-MTI %d is reserved", m.MTI)
}

func decodeOptionalRPUserData(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if b[0] != rpUserDataIEI || len(b) < 2 {
		return nil, rpErr("unexpected IE 0x%02X", b[0])
	}
	l := int(b[1])
	if l > maxRPUserData || len(b) != 2+l {
		return nil, rpErr("RP-User-Data length %d with %d octets", l, len(b)-2)
	}
	return append([]byte{}, b[2:]...), nil
}

const rpDigits = "0123456789*#abc"

// encodeRPAddress encodes an RP-OA / RP-DA (TS 24.011 8.2.5.1, 8.2.5.2: the
// called party BCD number of TS 24.008 10.5.4.7 without the IEI). An empty
// address is the one-octet length 0.
func encodeRPAddress(addr string, ton, npi byte) ([]byte, error) {
	addr = strings.TrimPrefix(addr, "+")
	if addr == "" {
		return []byte{0}, nil
	}
	if len(addr) > 20 {
		return nil, errors.New("more than 20 digits")
	}
	out := []byte{byte(1 + (len(addr)+1)/2), 0x80 | (ton&0x07)<<4 | npi&0x0F}
	for i := 0; i < len(addr); i += 2 {
		lo := strings.IndexByte(rpDigits, addr[i])
		hi := 0x0F
		if i+1 < len(addr) {
			hi = strings.IndexByte(rpDigits, addr[i+1])
		}
		if lo < 0 || hi < 0 {
			return nil, fmt.Errorf("address %q has a character that is not a digit", addr)
		}
		out = append(out, byte(hi)<<4|byte(lo))
	}
	return out, nil
}

// decodeRPAddress reads an RP address element; n is its length in octets.
func decodeRPAddress(b []byte) (addr string, ton, npi byte, n int, err error) {
	if len(b) < 1 {
		return "", 0, 0, 0, errors.New("missing")
	}
	l := int(b[0])
	if l == 0 {
		return "", 0, 0, 1, nil
	}
	if l > 11 || len(b) < 1+l {
		return "", 0, 0, 0, fmt.Errorf("length %d", l)
	}
	toa := b[1]
	ton, npi = (toa>>4)&0x07, toa&0x0F
	var sb strings.Builder
	digits := b[2 : 1+l]
	for i, o := range digits {
		for k, d := range []byte{o & 0x0F, o >> 4} {
			if d == 0x0F {
				if k == 0 || i != len(digits)-1 {
					// a filler is only allowed as the last half octet
					return "", 0, 0, 0, errors.New("filler before the last digit")
				}
				continue
			}
			sb.WriteByte(rpDigits[d])
		}
	}
	return sb.String(), ton, npi, 1 + l, nil
}

// Control layer (TS 24.011 7.2, 8.1).
const (
	cpPD        = 0x09 // protocol discriminator "SMS messages" (TS 24.007 11.2.3.1.1)
	CPData      = 0x01
	CPAck       = 0x04
	CPError     = 0x10
	maxCPUserDa = 248
)

// CPMessage is a decoded control layer message.
type CPMessage struct {
	TI   byte // transaction identifier: bits 5-8 of octet 1 (TI flag and value)
	Type byte // CPData, CPAck or CPError
	// RPDU of a CP-DATA.
	RPDU []byte
	// Cause of a CP-ERROR.
	Cause byte
}

// IsCP reports whether b starts like a control layer message rather than a
// relay layer one: an RPDU's first octet is 0x00 to 0x07, a CP message's has
// protocol discriminator 9 in its low half.
func IsCP(b []byte) bool { return len(b) >= 2 && b[0]&0x0F == cpPD }

// DecodeCP decodes a control layer message.
func DecodeCP(b []byte) (*CPMessage, error) {
	if !IsCP(b) {
		return nil, rpErr("not a CP message")
	}
	m := &CPMessage{TI: b[0] >> 4, Type: b[1]}
	switch m.Type {
	case CPData:
		if len(b) < 3 || int(b[2]) > maxCPUserDa || len(b) != 3+int(b[2]) {
			return nil, rpErr("CP-User-Data length")
		}
		m.RPDU = append([]byte{}, b[3:]...)
	case CPAck:
		if len(b) != 2 {
			return nil, rpErr("CP-ACK with %d octets", len(b))
		}
	case CPError:
		if len(b) != 3 {
			return nil, rpErr("CP-ERROR with %d octets", len(b))
		}
		m.Cause = b[2]
	default:
		return nil, rpErr("CP message type 0x%02X", m.Type)
	}
	return m, nil
}

// EncodeCPData wraps an RPDU in a CP-DATA with transaction identifier ti
// (bits 5-8 of the first octet).
func EncodeCPData(ti byte, rpdu []byte) ([]byte, error) {
	if len(rpdu) > maxCPUserDa {
		return nil, fmt.Errorf("RPDU of %d octets is longer than %d", len(rpdu), maxCPUserDa)
	}
	out := []byte{ti<<4 | cpPD, CPData, byte(len(rpdu))}
	return append(out, rpdu...), nil
}

// UnwrapRPDU returns the RPDU of an SMS payload: the payload itself, or the
// CP-User-Data of a CP-DATA. wrapped reports a CP-DATA (with its TI). A CP-ACK
// or CP-ERROR carries no RPDU and is an error here.
func UnwrapRPDU(payload []byte) (rpdu []byte, wrapped bool, ti byte, err error) {
	if !IsCP(payload) {
		return payload, false, 0, nil
	}
	cp, err := DecodeCP(payload)
	if err != nil {
		return nil, true, 0, err
	}
	if cp.Type != CPData {
		return nil, true, cp.TI, rpErr("CP message type 0x%02X carries no RPDU", cp.Type)
	}
	return cp.RPDU, true, cp.TI, nil
}
