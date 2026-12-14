package gateway

import (
	"strings"
	"testing"
)

func TestValidateRefusesBlacklistFile(t *testing.T) {
	for _, v := range []string{"/etc/smscgw/blacklist.txt", ""} {
		t.Setenv("GW_BLACKLIST_FILE", v)
		err := LoadConfig().Validate()
		if err == nil {
			t.Fatalf("GW_BLACKLIST_FILE=%q: the gateway would start", v)
		}
		for _, want := range []string{"GW_BLACKLIST_FILE", "Filters page", "filters.numbers"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("GW_BLACKLIST_FILE=%q: error %q does not name %q", v, err, want)
			}
		}
	}
}

func TestValidateWithoutRemovedEnv(t *testing.T) {
	if err := (Config{Mode: "lab", AuditRetentionDays: 1}).Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
