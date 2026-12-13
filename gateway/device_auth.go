package gateway

import (
	"net"
	"sync"
	"time"
)

// authGlobalFactor sets the global budget of failed device authentications
// per window: this many times the per-address limit.
const authGlobalFactor = 100

// authLimiter counts failed device authentications in fixed windows (one
// minute), per remote address (IPv6 per /64) and in total. An address with
// perAddr failures in the window is refused; once the window holds global
// failures in total, every address is refused until the window ends. Memory is
// strictly bounded: an address is only recorded with a failure, so the table
// never holds more than global entries, and the next window starts with an
// empty table (no scan). It has its own lock, apart from the gateway's.
//
// A limiter of newAddrLimiter never refuses every address: once the window
// holds global failures, further addresses are simply not recorded until the
// window ends, so failures from many addresses cannot lock everyone out.
type authLimiter struct {
	perAddr, global int
	window          time.Duration
	blockAll        bool // refuse every address once global is reached

	mu    sync.Mutex
	start time.Time
	fails map[string]int
	total int
}

func newAuthLimiter(perAddr, global int, window time.Duration) *authLimiter {
	return &authLimiter{perAddr: perAddr, global: global, window: window, blockAll: true, fails: map[string]int{}}
}

// newAddrLimiter is a limiter per address only, with at most maxAddrs
// addresses recorded in a window.
func newAddrLimiter(perAddr, maxAddrs int, window time.Duration) *authLimiter {
	return &authLimiter{perAddr: perAddr, global: maxAddrs, window: window, fails: map[string]int{}}
}

// authKey is the address an authentication failure counts against.
func authKey(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func (l *authLimiter) rollLocked(now time.Time) {
	if now.Sub(l.start) >= l.window {
		l.start, l.fails, l.total = now, map[string]int{}, 0
	}
}

// blocked reports whether ip may not try to authenticate now.
func (l *authLimiter) blocked(ip net.IP, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked(now)
	return (l.blockAll && l.total >= l.global) || l.fails[authKey(ip)] >= l.perAddr
}

// failed records a failed authentication from ip and reports whether ip has
// just reached the limit (it is refused from now until the window ends).
func (l *authLimiter) failed(ip net.IP, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked(now)
	if l.total >= l.global {
		return false
	}
	k := authKey(ip)
	l.total++
	l.fails[k]++
	return l.fails[k] == l.perAddr
}
