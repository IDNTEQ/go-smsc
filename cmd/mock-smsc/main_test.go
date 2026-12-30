package main

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	o, err := parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := o.smsc; c.RespDelayMs != 2000 || c.DLRDelayMs != 2000 || c.DLRSuccessRate != 1 || c.EnableMO {
		t.Fatalf("defaults: %+v", c)
	}

	o, err = parse([]string{"-response-after-delivery=false", "-delay", "50ms", "-dlr-success-rate", "0.5", "-mo-payload", "000B0A", "-mo-delay", "25ms"})
	if err != nil {
		t.Fatal(err)
	}
	if c := o.smsc; c.RespDelayMs != 0 || c.DLRDelayMs != 50 || c.DLRSuccessRate != 0.5 || !c.EnableMO || c.MODelayMs != 25 || len(c.MOPayload) != 3 {
		t.Fatalf("options: %+v", c)
	}
}

func TestParse_RefusesWhatItCannotDo(t *testing.T) {
	for _, args := range []string{"-delay 0s", "-dlr-success-rate 0", "-dlr-success-rate 1.5", "-dlr-success-rate NaN", "-mo-delay 0s", "-mo-payload xyz", "extra"} {
		if _, err := parse(strings.Fields(args)); err == nil {
			t.Errorf("%s: no error", args)
		}
	}
}
