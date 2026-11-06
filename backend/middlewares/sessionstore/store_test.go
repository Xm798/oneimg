package sessionstore

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/securecookie"
	gsessions "github.com/gorilla/sessions"
)

const cookieName = "oneimg-session"

func testStore(t *testing.T, maxAnon int) *Store {
	t.Helper()
	s := NewStore([]byte("test-secret"), 5*time.Minute, maxAnon)
	s.options.MaxAge = 3600
	return s
}

// load runs one request carrying cookie and returns the session the store decoded.
func load(t *testing.T, s *Store, cookie *http.Cookie) (*gsessions.Session, *http.Request) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	gs, err := s.Get(r, cookieName)
	if err != nil {
		t.Fatal(err)
	}
	return gs, r
}

func save(t *testing.T, s *Store, r *http.Request, gs *gsessions.Session) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	if err := s.Save(r, w, gs); err != nil {
		t.Fatal(err)
	}
	return sessionCookie(w)
}

func sessionCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	return nil
}

func login(t *testing.T, s *Store) (*http.Cookie, string) {
	t.Helper()
	gs, r := load(t, s, nil)
	gs.Values["logged_in"] = true
	gs.Values["user_id"] = 1
	return save(t, s, r, gs), gs.ID
}

func TestStoreRoundTrip(t *testing.T) {
	s := testStore(t, 10)
	cookie, id := login(t, s)
	gs, _ := load(t, s, cookie)
	if gs.ID != id || gs.IsNew || gs.Values["user_id"] != 1 {
		t.Fatalf("%+v", gs)
	}
}

func TestStoreRejectsUnknownID(t *testing.T) {
	s := testStore(t, 10)
	planted, err := securecookie.EncodeMulti(cookieName, "attacker-chosen-id", s.codecs...)
	if err != nil {
		t.Fatal(err)
	}
	gs, r := load(t, s, &http.Cookie{Name: cookieName, Value: planted})
	if gs.ID != "" || !gs.IsNew {
		t.Fatalf("adopted unknown id %q", gs.ID)
	}
	gs.Values["logged_in"] = true
	save(t, s, r, gs)
	if gs.ID == "" || gs.ID == "attacker-chosen-id" {
		t.Fatalf("saved under %q", gs.ID)
	}
	if _, ok := s.entries["attacker-chosen-id"]; ok {
		t.Fatal("planted id created")
	}
}

func TestValuesAreCopied(t *testing.T) {
	s := testStore(t, 10)
	cookie, _ := login(t, s)
	gs, _ := load(t, s, cookie)
	gs.Values["user_id"] = 2
	again, _ := load(t, s, cookie)
	if again.Values["user_id"] != 1 {
		t.Fatal("unsaved mutation reached the store")
	}
}

func TestSaveAfterDeleteFails(t *testing.T) {
	s := testStore(t, 10)
	cookie, id := login(t, s)
	stale, r := load(t, s, cookie)
	logout, lr := load(t, s, cookie)
	logout.Options.MaxAge = -1
	save(t, s, lr, logout)

	stale.Values["username"] = "late write"
	w := httptest.NewRecorder()
	if err := s.Save(r, w, stale); err != ErrSessionGone {
		t.Fatalf("err = %v", err)
	}
	if sessionCookie(w) != nil {
		t.Fatal("cookie written for a gone session")
	}
	if _, ok := s.entries[id]; ok {
		t.Fatal("deleted session re-created")
	}
}

func TestEmptySaveDeletesWithoutCap(t *testing.T) {
	s := testStore(t, 2)
	cookie, id := login(t, s)
	for range 3 {
		gs, r := load(t, s, nil)
		gs.Values["ceremony"] = "x"
		save(t, s, r, gs)
	}
	gs, r := load(t, s, cookie)
	gs.Values = map[any]any{}
	expired := save(t, s, r, gs)
	if _, ok := s.entries[id]; ok || expired == nil || expired.MaxAge >= 0 {
		t.Fatalf("not deleted: %v", expired)
	}
}

func TestAnonymousCapEvictsOldestCeremonyOnly(t *testing.T) {
	s := testStore(t, 3)
	clock := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return clock }
	_, authID := login(t, s)
	var anon []string
	for range 4 {
		clock = clock.Add(time.Second)
		gs, r := load(t, s, nil)
		gs.Values["ceremony"] = "x"
		save(t, s, r, gs)
		anon = append(anon, gs.ID)
	}
	if _, ok := s.entries[anon[0]]; ok {
		t.Fatal("oldest anonymous entry kept")
	}
	for _, id := range append(anon[1:], authID) {
		if _, ok := s.entries[id]; !ok {
			t.Fatalf("%s evicted", id)
		}
	}
}

func TestSessionLeavingLoginIsCappedAsAnonymous(t *testing.T) {
	s := testStore(t, 1)
	clock := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return clock }
	ceremony, r := load(t, s, nil)
	ceremony.Values["ceremony"] = "x"
	save(t, s, r, ceremony)
	cookie, id := login(t, s)

	gs, r := load(t, s, cookie)
	delete(gs.Values, "logged_in")
	save(t, s, r, gs)
	if _, ok := s.entries[ceremony.ID]; ok || s.anonFIFO.Len() != 1 {
		t.Fatalf("anonymous cap exceeded: %d anonymous", s.anonFIFO.Len())
	}
	clock = clock.Add(5*time.Minute + time.Second)
	if gs, _ := load(t, s, cookie); gs.ID == id {
		t.Fatal("anonymous session kept the authenticated lifetime")
	}
}

func TestAnonymousTTLIsCeremonyTimeout(t *testing.T) {
	s := testStore(t, 10)
	clock := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return clock }
	authCookie, _ := login(t, s)
	gs, r := load(t, s, nil)
	gs.Values["ceremony"] = "x"
	anonCookie := save(t, s, r, gs)

	clock = clock.Add(5*time.Minute + time.Second)
	if gs, _ := load(t, s, anonCookie); gs.ID != "" {
		t.Fatal("anonymous session outlived the ceremony timeout")
	}
	if gs, _ := load(t, s, authCookie); gs.ID == "" {
		t.Fatal("authenticated session expired early")
	}
	clock = clock.Add(time.Hour)
	if gs, _ := load(t, s, authCookie); gs.ID != "" {
		t.Fatal("authenticated session outlived MaxAge")
	}
}

func TestSweepRemovesExpired(t *testing.T) {
	s := testStore(t, 10)
	clock := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return clock }
	login(t, s)
	gs, r := load(t, s, nil)
	gs.Values["ceremony"] = "x"
	save(t, s, r, gs)
	s.removeExpired(clock.Add(2 * time.Hour))
	if len(s.entries) != 0 || s.anonFIFO.Len() != 0 {
		t.Fatalf("%d entries, %d anonymous left", len(s.entries), s.anonFIFO.Len())
	}
}

func TestCeremonyTakeIsOnce(t *testing.T) {
	s := testStore(t, 10)
	gs, r := load(t, s, nil)
	gs.Values["ceremony"] = "challenge"
	save(t, s, r, gs)
	results := make(chan bool, 2)
	for range 2 {
		go func() { _, ok := s.Take(gs.ID, "ceremony"); results <- ok }()
	}
	if a, b := <-results, <-results; a == b {
		t.Fatalf("take results %v %v", a, b)
	}
}

func TestConcurrentRequestsOneSession(t *testing.T) {
	s := testStore(t, 10)
	cookie, id := login(t, s)
	done := make(chan struct{})
	for i := range 50 {
		go func() {
			defer func() { done <- struct{}{} }()
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.AddCookie(cookie)
			gs, _ := s.New(r, cookieName)
			gs.Values["n"] = i
			_ = s.Save(r, httptest.NewRecorder(), gs)
		}()
	}
	gs, r := load(t, s, cookie)
	gs.Options.MaxAge = -1
	save(t, s, r, gs)
	for range 50 {
		<-done
	}
	if _, ok := s.entries[id]; ok {
		t.Fatal("session survived logout")
	}
}
