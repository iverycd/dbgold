package session

import (
	"fmt"
	"net"
	"sync"
	"time"
)

const DefaultIPSCooldown = 30 * time.Second

// HostPool is per-Connector / DSN-instance IPS state (XG-CONN-P08 §2.1).
type HostPool struct {
	mu       sync.Mutex
	rr       int
	failAt   map[string]time.Time
	cooldown time.Duration
	now      func() time.Time // test hook
}

// NewHostPool creates an instance-level IPS pool.
func NewHostPool(cooldown time.Duration) *HostPool {
	if cooldown <= 0 {
		cooldown = DefaultIPSCooldown
	}
	return &HostPool{
		failAt:   make(map[string]time.Time),
		cooldown: cooldown,
		now:      time.Now,
	}
}

func hostPortKey(host string, port int) string {
	return net.JoinHostPort(host, fmt.Sprintf("%d", port))
}

// PickOrder returns hostnames to try for one Connect (RR start + cooldown filter).
// forced is true when every host was cooling and the full list is retried.
func (p *HostPool) PickOrder(hosts []string, port int) (order []string, start int, forced bool) {
	if p == nil || len(hosts) == 0 {
		return append([]string(nil), hosts...), 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(hosts)
	start = p.rr % n
	p.rr = (p.rr + 1) % n
	now := p.now()

	var cool []string
	for i := 0; i < n; i++ {
		h := hosts[(start+i)%n]
		key := hostPortKey(h, port)
		if t, ok := p.failAt[key]; ok && now.Sub(t) < p.cooldown {
			continue
		}
		cool = append(cool, h)
	}
	if len(cool) == 0 {
		forced = true
		for i := 0; i < n; i++ {
			cool = append(cool, hosts[(start+i)%n])
		}
	}
	return cool, start, forced
}

// MarkFail records a network/timeout/protocol failure for host:port.
func (p *HostPool) MarkFail(host string, port int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failAt == nil {
		p.failAt = make(map[string]time.Time)
	}
	p.failAt[hostPortKey(host, port)] = p.now()
}

// MarkOK clears cooldown for host:port after a successful connect.
func (p *HostPool) MarkOK(host string, port int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.failAt, hostPortKey(host, port))
}

// Cooling reports whether host:port is currently in cooldown (for tests).
func (p *HostPool) Cooling(host string, port int) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.failAt[hostPortKey(host, port)]
	return ok && p.now().Sub(t) < p.cooldown
}
