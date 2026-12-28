package v1

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"oneimg/backend/database"
	"oneimg/backend/middlewares"
	"oneimg/backend/models"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

// loginFixture runs the real login route on a manual clock: waits advance the
// clock and are recorded instead of sleeping.
type loginFixture struct {
	t      *testing.T
	server *Server
	engine *gin.Engine
	clock  time.Time
	waits  []time.Duration
	nextIP int
}

func newLoginFixture(t *testing.T) *loginFixture {
	t.Helper()
	server, user := setupTestServer(t, 0)
	hash, err := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().DB.Model(&user).Update("password", string(hash)).Error; err != nil {
		t.Fatal(err)
	}
	f := &loginFixture{t: t, server: server, engine: gin.New(), clock: time.Now()}
	server.limiter.now = func() time.Time { return f.clock }
	server.loginDelay.sleep = func(_ context.Context, d time.Duration) error {
		f.waits = append(f.waits, d)
		f.clock = f.clock.Add(d)
		return nil
	}
	f.engine.Use(middlewares.SessionMiddleware(server.services.Config), RequestIDMiddleware())
	server.Register(f.engine)
	return f
}

// login sends every attempt from a new address, so the per-IP limit never applies.
func (f *loginFixture) login(username, password string) *httptest.ResponseRecorder {
	f.nextIP++
	w := httptest.NewRecorder()
	r := loginRequest(f.t.Context(), "/api/v1/auth/login", username, password)
	r.RemoteAddr = fmt.Sprintf("10.0.%d.%d:1234", f.nextIP/256, f.nextIP%256)
	f.engine.ServeHTTP(w, r)
	return w
}

func loginRequest(ctx context.Context, url, username, password string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func (f *loginFixture) spendBudget(username string) {
	for f.server.limiter.remaining(loginUserPolicy, loginDelayKey(username)) > 0 {
		f.server.loginDelay.recordFailure(loginDelayKey(username))
	}
}

func TestDistributedLoginFailuresSlowDownWithoutRefusal(t *testing.T) {
	f := newLoginFixture(t)
	progression := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	// "nobody" does not exist; both names must be answered and delayed identically.
	var bodies []string
	for _, username := range []string{"tester", "nobody"} {
		f.waits = nil
		for range 30 {
			if w := f.login(username, "wrong"); w.Code != http.StatusUnauthorized {
				t.Fatal(username, w.Code, w.Body.String())
			}
		}
		if len(f.waits) != 0 {
			t.Fatalf("%s delayed within the budget: %v", username, f.waits)
		}
		for range progression {
			w := f.login(username, "wrong")
			if w.Code != http.StatusUnauthorized || w.Header().Get("Retry-After") != "" {
				t.Fatal(username, w.Code, w.Header())
			}
			body, _, _ := strings.Cut(w.Body.String(), `"request_id"`)
			bodies = append(bodies, body)
		}
		if !slices.Equal(f.waits, progression) {
			t.Fatalf("%s waits = %v, want %v", username, f.waits, progression)
		}
	}
	if len(slices.Compact(bodies)) != 1 {
		t.Fatalf("responses differ by username: %q", bodies)
	}
}

func TestCorrectPasswordSucceedsUnderAttack(t *testing.T) {
	f := newLoginFixture(t)
	f.spendBudget("tester")
	for range 2 {
		if w := f.login("tester", "right-password"); w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	// Success neither spends nor restores the budget.
	if want := []time.Duration{loginDelayBase, loginDelayBase}; !slices.Equal(f.waits, want) {
		t.Fatalf("waits = %v, want %v", f.waits, want)
	}
	f.waits = nil
	if w := f.login(" TESTER ", "wrong"); w.Code != http.StatusUnauthorized || len(f.waits) != 1 {
		t.Fatal("spelling variants must share one budget", w.Code, f.waits)
	}
	if f.login("someone-else", "wrong"); len(f.waits) != 1 {
		t.Fatal("another account was delayed", f.waits)
	}
	f.waits = nil
	f.clock = f.clock.Add(15 * time.Minute)
	if w := f.login("tester", "right-password"); w.Code != http.StatusOK || len(f.waits) != 0 {
		t.Fatal("window did not expire", w.Code, f.waits)
	}
}

func TestLoginProceedsWhenWaitingSlotsAreFull(t *testing.T) {
	f := newLoginFixture(t)
	f.spendBudget("tester")
	for range maxDelayedLogins {
		f.server.loginDelay.slots <- struct{}{}
	}
	if w := f.login("tester", "right-password"); w.Code != http.StatusOK || len(f.waits) != 0 {
		t.Fatal(w.Code, w.Body.String(), f.waits)
	}
	<-f.server.loginDelay.slots
	if w := f.login("tester", "right-password"); w.Code != http.StatusOK || len(f.waits) != 1 {
		t.Fatal(w.Code, w.Body.String(), f.waits)
	}
	if len(f.server.loginDelay.slots) != maxDelayedLogins-1 {
		t.Fatal("waiting slot not released")
	}
}

func TestLoginDelayTableIsBounded(t *testing.T) {
	l := newRateLimiter([]ratePolicy{{name: loginUserPolicy, limit: 3, duration: time.Hour, max: 2, overflowLimit: 4}})
	d := newLoginDelay(l)
	for i := range 6 {
		d.recordFailure("name-" + strconv.Itoa(i))
	}
	if size := len(l.policies[loginUserPolicy].table.windows); size != 2 {
		t.Fatalf("table holds %d windows", size)
	}
	if got := l.remaining(loginUserPolicy, "never-seen"); got != 0 {
		t.Fatalf("overflow budget remaining = %d, want 0", got)
	}
	if got := l.remaining(loginUserPolicy, "name-0"); got != 2 {
		t.Fatalf("tracked name remaining = %d, want 2", got)
	}
}

func TestDelayedLoginEndsWhenClientDisconnects(t *testing.T) {
	f := newLoginFixture(t)
	f.spendBudget("tester")
	logged := captureLog(t)
	entered := make(chan struct{})
	f.server.loginDelay.sleep = func(ctx context.Context, _ time.Duration) error {
		close(entered)
		return sleepContext(ctx, time.Hour)
	}
	finished := make(chan int, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		f.server.login(c)
		finished <- c.Writer.Status()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := loginRequest(ctx, server.URL, "tester", "wrong")
	request.RequestURI = ""
	go func() {
		if response, err := server.Client().Do(request); err == nil {
			response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case status := <-finished:
		t.Fatalf("login was not delayed: status %d", status)
	}
	cancel()
	select {
	case status := <-finished:
		if status != statusClientClosedRequest {
			t.Fatalf("status = %d", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("wait outlived the client")
	}
	if len(f.server.loginDelay.slots) != 0 {
		t.Fatal("waiting slot not released")
	}
	if got := f.server.limiter.remaining(loginUserPolicy, loginDelayKey("tester")); got != 0 {
		t.Fatalf("abandoned attempt was counted: remaining = %d", got)
	}
	if strings.Contains(logged.String(), "internal error") {
		t.Fatal(logged.String())
	}
}

func TestDatabaseFailureIsNotCountedAsLoginFailure(t *testing.T) {
	f := newLoginFixture(t)
	captureLog(t)
	if err := database.GetDB().DB.Migrator().DropTable(&models.User{}); err != nil {
		t.Fatal(err)
	}
	if w := f.login("tester", "right-password"); w.Code != http.StatusInternalServerError {
		t.Fatal(w.Code)
	}
	if got := f.server.limiter.remaining(loginUserPolicy, loginDelayKey("tester")); got != 30 {
		t.Fatalf("remaining = %d, want 30", got)
	}
}
