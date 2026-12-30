package gateway

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// routeAllTo makes sub the only next hop: pool "south" behind a catch-all MT
// route, as the bootstrap file or the admin API would.
func routeAllTo(t *testing.T, r *Router, sub Submitter) {
	t.Helper()
	pm := NewPoolManager(r.HandleDeliver, r.logger)
	r.SetPoolManager(pm)
	if err := pm.AddSubmitter("south", sub); err != nil {
		t.Fatal(err)
	}
	r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "south"}}}})
}

// testAccounts returns an account store with the given "system_id:password"
// clients. The passwords have the cheapest bcrypt hash: the usual one is slow
// under -race.
func testAccounts(t *testing.T, store *MessageStore, clients ...string) *ConnectionConfigStore {
	t.Helper()
	cs := NewConnectionConfigStore(store)
	for _, c := range clients {
		id, password, _ := strings.Cut(c, ":")
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.Put(&ConnectionConfig{SystemID: id, Password: string(hash), Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	return cs
}
