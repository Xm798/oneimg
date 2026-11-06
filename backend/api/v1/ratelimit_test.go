package v1

import (
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func smallLimiter() *rateLimiter {
	return newRateLimiter([]ratePolicy{
		{name: "login", limit: 2, duration: time.Hour, max: 3, overflowLimit: 2},
		{name: "register", limit: 1, duration: time.Hour, max: 3, overflowLimit: 0},
		{name: "bearer", limit: 2, duration: time.Hour, max: 3, overflowLimit: 1},
	})
}

func TestRateLimiterExpiryAndLiveWindows(t *testing.T) {
	l := smallLimiter()
	for i := range 3 {
		l.allow("register", strconv.Itoa(i))
	}
	if ok, _ := l.allow("register", "0"); ok {
		t.Fatal("live window reset")
	}
	table := l.policies["register"].table
	table.windows["0"] = rateWindow{Count: 1, Reset: time.Now().Add(-time.Second)}
	if ok, _ := l.allow("register", "newcomer"); ok {
		t.Fatal("full table rescanned within a second")
	}
	table.lastCleanup = time.Now().Add(-time.Second)
	if ok, _ := l.allow("register", "newcomer"); !ok {
		t.Fatal("expired window not reclaimed")
	}
	table.windows["old"] = rateWindow{Reset: time.Now().Add(-time.Second)}
	table.lastCleanup = time.Now().Add(-time.Minute)
	l.allow("register", "newcomer")
	if _, exists := table.windows["old"]; exists {
		t.Fatal("periodic cleanup did not run")
	}
}

func TestFullRegisterTableDoesNotBlockLoginOrBearer(t *testing.T) {
	l := smallLimiter()
	for i := range 10 {
		l.allow("register", "attacker-"+strconv.Itoa(i))
	}
	if ok, _ := l.allow("register", "fresh"); ok {
		t.Fatal("register overflow should be exhausted")
	}
	if ok, _ := l.allow("login", "fresh"); !ok {
		t.Fatal("full register table blocked login")
	}
	if ok, _ := l.allow("bearer", "token:1"); !ok {
		t.Fatal("full register table blocked bearer")
	}
}

func TestFullTableUsesOverflowThen429(t *testing.T) {
	l := smallLimiter()
	for i := range 3 {
		if ok, _ := l.allow("login", "ip-"+strconv.Itoa(i)); !ok {
			t.Fatal("early rejection")
		}
	}
	for i := range 2 {
		if ok, _ := l.allow("login", "late-"+strconv.Itoa(i)); !ok {
			t.Fatalf("overflow request %d rejected", i)
		}
	}
	ok, retry := l.allow("login", "late-x")
	if ok || retry <= 0 {
		t.Fatalf("overflow not exhausted: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.allow("login", "ip-0"); !ok {
		t.Fatal("existing identity lost its own window")
	}
}

func TestIPv6KeyedBySlash56(t *testing.T) {
	key := func(remote string) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/", nil)
		c.Request.RemoteAddr = remote
		return rateIPKey(c)
	}
	a, b, other := key("[2001:db8:0:ff::1]:1"), key("[2001:db8:0:1::1]:1"), key("[2001:db8:0:100::1]:1")
	if a != b || a == other {
		t.Fatalf("%s %s %s", a, b, other)
	}
	if got := key("[::ffff:192.0.2.1]:1"); got != "192.0.2.1" {
		t.Fatal(got)
	}
}

func TestUnknownPolicyPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	(&Server{limiter: smallLimiter()}).limitByIP("no-such-policy")
}
