package smpp

import "strings"

// SMPP 3.4 5.2.5 and 5.2.6 values for the TON and NPI of an address.
const (
	TONUnknown       byte = 0x00
	TONInternational byte = 0x01
	TONAlphanumeric  byte = 0x05
	NPIUnknown       byte = 0x00
	NPIISDN          byte = 0x01
)

// SourceAddress returns the source_addr, source_addr_ton and source_addr_npi for
// a sender address. The SMSC puts them into the TP-OA of the SMS-DELIVER, so a
// number must not go out as text: a handset shows an alphanumeric sender as a
// name that cannot be answered, and a SIM card sends its proof of receipt to
// the TP-OA.
//
//   - "+" and digits: an international number, sent without the "+" (TON 1, NPI 1)
//   - digits only: an international number (TON 1, NPI 1)
//   - empty: TON 0, NPI 0, for the SMSC to fill in its default
//   - anything else: an alphanumeric sender (TON 5, NPI 0)
func SourceAddress(addr string) (string, byte, byte) {
	if addr == "" {
		return "", TONUnknown, NPIUnknown
	}
	if digits := strings.TrimPrefix(addr, "+"); digits != "" && strings.Trim(digits, "0123456789") == "" {
		return digits, TONInternational, NPIISDN
	}
	return addr, TONAlphanumeric, NPIUnknown
}
