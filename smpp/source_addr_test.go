package smpp

import "testing"

func TestSourceAddress(t *testing.T) {
	for _, tc := range []struct {
		in, addr string
		ton, npi byte
	}{
		{"357", "357", TONInternational, NPIISDN},
		{"99900050", "99900050", TONInternational, NPIISDN},
		{"+447700900123", "447700900123", TONInternational, NPIISDN},
		{"MyBank", "MyBank", TONAlphanumeric, NPIUnknown},
		{"OTA 1", "OTA 1", TONAlphanumeric, NPIUnknown},
		{"+", "+", TONAlphanumeric, NPIUnknown},
		{"12A4", "12A4", TONAlphanumeric, NPIUnknown},
		{"", "", TONUnknown, NPIUnknown},
	} {
		addr, ton, npi := SourceAddress(tc.in)
		if addr != tc.addr || ton != tc.ton || npi != tc.npi {
			t.Errorf("SourceAddress(%q) = %q %d %d, want %q %d %d", tc.in, addr, ton, npi, tc.addr, tc.ton, tc.npi)
		}
	}
}
