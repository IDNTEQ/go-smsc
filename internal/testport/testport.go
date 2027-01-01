// Package testport finds ports for servers that a test starts.
package testport

import (
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"testing"
)

var (
	mu   sync.Mutex
	used = map[int]bool{}
)

// Free returns a port of 127.0.0.1 that nobody listens on. It is below the ports
// that the system gives to outgoing connections (from 32768 on Linux), or one of
// these could take it before the server starts.
func Free(t testing.TB) int {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	for range 1000 {
		port := 10000 + rand.IntN(20000)
		if used[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = ln.Close()
		used[port] = true
		return port
	}
	t.Fatal("no free port")
	return 0
}
