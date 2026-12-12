package gateway

import (
	"errors"
	"testing"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A receipt or MO before SetServer is refused (NACK, so the SMSC sends it
// again) instead of crashing the deliver worker.
func TestHandleDeliverBeforeSetServer(t *testing.T) {
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{}, zap.NewNop())
	for _, d := range []*smpp.Deliver{
		{SourceAddr: "491700000001", DestAddr: "1234", Payload: []byte("mo")},
		{SourceAddr: "491700000001", DestAddr: "1234", ESMClass: 0x04,
			Payload: []byte("id:abc sub:001 dlvrd:001 submit date:2612121200 done date:2612121200 stat:DELIVRD err:000 text:")},
	} {
		if err := r.HandleDeliver(d); !errors.Is(err, errNoServer) {
			t.Fatalf("esm_class 0x%02X: got %v, want errNoServer", d.ESMClass, err)
		}
	}
}
