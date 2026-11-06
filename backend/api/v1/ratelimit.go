package v1

import (
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type rateWindow struct {
	Count int
	Reset time.Time
}

// ratePolicy owns one table, so each purpose is limited independently.
// Once the table holds max identities, new identities share a single overflow
// window and get 429 only after it is spent.
type ratePolicy struct {
	name          string
	limit         int
	duration      time.Duration
	max           int
	overflowLimit int
	table         *rateTable
}

type rateTable struct {
	mu          sync.Mutex
	windows     map[string]rateWindow
	overflow    rateWindow
	lastCleanup time.Time
}

var defaultRatePolicies = []ratePolicy{
	{name: "login", limit: 10, duration: 5 * time.Minute, max: 20000, overflowLimit: 50},
	{name: "register", limit: 5, duration: time.Hour, max: 10000, overflowLimit: 10},
	{name: "passkey-login", limit: 10, duration: 5 * time.Minute, max: 20000, overflowLimit: 50},
	{name: "bearer", limit: 300, duration: time.Minute, max: 50000, overflowLimit: 600},
	{name: "upload", limit: 30, duration: time.Minute, max: 50000, overflowLimit: 60},
	{name: "avatar", limit: 10, duration: time.Minute, max: 50000, overflowLimit: 20},
	{name: "password-verify", limit: 5, duration: 5 * time.Minute, max: 50000, overflowLimit: 10},
}

type rateLimiter struct {
	policies map[string]*ratePolicy
}

func newRateLimiter(definitions []ratePolicy) *rateLimiter {
	l := &rateLimiter{policies: make(map[string]*ratePolicy, len(definitions))}
	tables := make([]*rateTable, 0, len(definitions))
	for _, definition := range definitions {
		policy := definition
		policy.table = &rateTable{windows: make(map[string]rateWindow)}
		l.policies[policy.name] = &policy
		tables = append(tables, policy.table)
	}
	stop := make(chan struct{})
	runtime.AddCleanup(l, func(stop chan struct{}) { close(stop) }, stop)
	go sweepRateTables(tables, stop)
	return l
}

// Holds the tables rather than the limiter, so the limiter stays collectable and AddCleanup stops this goroutine.
func sweepRateTables(tables []*rateTable, stop <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			for _, table := range tables {
				table.mu.Lock()
				table.cleanup(now)
				table.mu.Unlock()
			}
		case <-stop:
			return
		}
	}
}

// cleanup removes only fully expired windows: evicting a live window would let
// its owner reset their own counter.
func (table *rateTable) cleanup(now time.Time) {
	for identity, window := range table.windows {
		if !window.Reset.After(now) {
			delete(table.windows, identity)
		}
	}
	table.lastCleanup = now
}

func (l *rateLimiter) mustPolicy(name string) *ratePolicy {
	policy, ok := l.policies[name]
	if !ok {
		panic("unknown rate limit policy " + name)
	}
	return policy
}

func (l *rateLimiter) allow(name, identity string) (bool, time.Duration) {
	policy := l.mustPolicy(name)
	table := policy.table
	now := time.Now()
	table.mu.Lock()
	defer table.mu.Unlock()
	// A full table is rescanned at most once a second: under a flood every request
	// lands here, and a full scan per request would serialise them on the lock.
	sinceCleanup := now.Sub(table.lastCleanup)
	if sinceCleanup >= time.Minute || (len(table.windows) >= policy.max && sinceCleanup >= time.Second) {
		table.cleanup(now)
	}
	if window, exists := table.windows[identity]; exists || len(table.windows) < policy.max {
		allowed, updated, retry := charge(window, policy.limit, policy.duration, now)
		table.windows[identity] = updated
		return allowed, retry
	}
	allowed, updated, retry := charge(table.overflow, policy.overflowLimit, policy.duration, now)
	table.overflow = updated
	return allowed, retry
}

func charge(window rateWindow, limit int, duration time.Duration, now time.Time) (bool, rateWindow, time.Duration) {
	if !window.Reset.After(now) {
		window = rateWindow{Reset: now.Add(duration)}
	}
	if window.Count >= limit {
		return false, window, window.Reset.Sub(now)
	}
	window.Count++
	return true, window, window.Reset.Sub(now)
}

// rateIPKey groups IPv6 clients by /56, a common per-customer delegation, so one
// allocation cannot fill a table by rotating addresses.
func rateIPKey(c *gin.Context) string {
	addr, err := netip.ParseAddr(c.ClientIP())
	if err != nil {
		return "ip:invalid"
	}
	addr = addr.Unmap()
	if addr.Is6() {
		prefix, _ := addr.Prefix(56)
		return prefix.String()
	}
	return addr.String()
}

func (s *Server) limitByIP(name string) gin.HandlerFunc {
	s.limiter.mustPolicy(name)
	return func(c *gin.Context) { s.enforceRateLimit(c, name, rateIPKey(c)) }
}

func (s *Server) limitByPrincipal(name string) gin.HandlerFunc {
	s.limiter.mustPolicy(name)
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			c.Next()
			return
		}
		key := "user:" + itoa(principal.User.ID)
		if principal.IsToken() && principal.Token != nil {
			key = "token:" + strconv.FormatUint(uint64(principal.Token.ID), 10)
		}
		s.enforceRateLimit(c, name, key)
	}
}

func (s *Server) limitBearer(c *gin.Context) {
	principal, ok := principalFrom(c)
	if !ok || !principal.IsToken() || principal.Token == nil {
		c.Next()
		return
	}
	s.enforceRateLimit(c, "bearer", strconv.FormatUint(uint64(principal.Token.ID), 10))
}

func (s *Server) enforceRateLimit(c *gin.Context, policy, identity string) {
	allowed, retry := s.limiter.allow(policy, identity)
	if !allowed {
		seconds := int(retry.Seconds()) + 1
		c.Header("Retry-After", strconv.Itoa(seconds))
		writeProblem(c, http.StatusTooManyRequests, "rate_limit_exceeded", "请求过于频繁，请稍后重试")
		c.Abort()
		return
	}
	c.Next()
}
