// Package sessionstore keeps sessions in process memory with server-side expiry.
//
// The store only issues IDs itself: a signed cookie naming an unknown or expired
// ID yields a fresh session, so a planted or pre-authentication ID never becomes
// authenticated, and a deleted ID is never re-created.
package sessionstore

import (
	"container/list"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"maps"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gorilla/securecookie"
	gsessions "github.com/gorilla/sessions"
)

// ErrSessionGone reports a save for a session that logout, regeneration or
// expiry removed after the request loaded it.
var ErrSessionGone = errors.New("session no longer exists")

// authenticatedKey marks a session as signed in; sessions without it are
// anonymous ceremony holders and subject to the anonymous TTL and cap.
const authenticatedKey = "logged_in"

type entry struct {
	values   map[any]any
	expires  time.Time
	anonElem *list.Element // non-nil while the entry is anonymous
}

func (e *entry) expired(now time.Time) bool { return !e.expires.After(now) }

// Store wraps state so the sweep goroutine, which holds only state, does not
// keep a discarded Store reachable.
type Store struct{ *state }

type state struct {
	mu       sync.RWMutex
	entries  map[string]*entry
	anonFIFO *list.List // anonymous IDs, oldest first
	maxAnon  int
	anonTTL  time.Duration
	codecs   []securecookie.Codec
	options  gsessions.Options
	now      func() time.Time
}

var _ sessions.Store = (*Store)(nil)

func NewStore(secret []byte, anonTTL time.Duration, maxAnon int) *Store {
	s := &Store{&state{
		entries:  make(map[string]*entry),
		anonFIFO: list.New(),
		maxAnon:  maxAnon,
		anonTTL:  anonTTL,
		codecs:   securecookie.CodecsFromPairs(secret),
		options:  gsessions.Options{Path: "/", MaxAge: 86400},
		now:      time.Now,
	}}
	stop := make(chan struct{})
	runtime.AddCleanup(s, func(stop chan struct{}) { close(stop) }, stop)
	go sweep(s.state, stop)
	return s
}

func sweep(st *state, stop <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			st.mu.Lock()
			st.removeExpired(st.now())
			st.mu.Unlock()
		case <-stop:
			return
		}
	}
}

func (st *state) removeExpired(now time.Time) {
	for id, e := range st.entries {
		if e.expired(now) {
			st.remove(id)
		}
	}
}

func (st *state) remove(id string) {
	if e, ok := st.entries[id]; ok {
		if e.anonElem != nil {
			st.anonFIFO.Remove(e.anonElem)
		}
		delete(st.entries, id)
	}
}

func (s *Store) Options(options sessions.Options) {
	s.options = *options.ToGorillaOptions()
	for _, codec := range s.codecs {
		if sc, ok := codec.(*securecookie.SecureCookie); ok {
			sc.MaxAge(s.options.MaxAge)
		}
	}
}

func (s *Store) Get(r *http.Request, name string) (*gsessions.Session, error) {
	return gsessions.GetRegistry(r).Get(s, name)
}

// New returns a nil error for undecodable cookies: they are routine after a
// secret rotation and only mean "no session".
func (s *Store) New(r *http.Request, name string) (*gsessions.Session, error) {
	session := gsessions.NewSession(s, name)
	options := s.options
	session.Options = &options
	session.IsNew = true
	cookie, err := r.Cookie(name)
	if err != nil {
		return session, nil
	}
	var id string
	if securecookie.DecodeMulti(name, cookie.Value, &id, s.codecs...) != nil {
		return session, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[id]
	if !ok || e.expired(s.now()) {
		return session, nil
	}
	session.ID = id
	session.Values = maps.Clone(e.values)
	session.IsNew = false
	return session, nil
}

func (s *Store) Save(_ *http.Request, w http.ResponseWriter, session *gsessions.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session.Options.MaxAge < 0 || len(session.Values) == 0 {
		s.remove(session.ID)
		session.ID = ""
		expired := *session.Options
		expired.MaxAge = -1
		http.SetCookie(w, gsessions.NewCookie(session.Name(), "", &expired))
		return nil
	}
	now := s.now()
	anonymous := session.Values[authenticatedKey] != true
	if session.ID == "" {
		e := &entry{values: maps.Clone(session.Values), expires: now.Add(time.Duration(session.Options.MaxAge) * time.Second)}
		session.ID = newID()
		s.entries[session.ID] = e
		if anonymous {
			s.admitAnonymous(session.ID, e, now)
		}
	} else {
		e, ok := s.entries[session.ID]
		if !ok || e.expired(now) {
			s.remove(session.ID)
			return ErrSessionGone
		}
		e.values = maps.Clone(session.Values)
		switch {
		case anonymous && e.anonElem == nil:
			s.admitAnonymous(session.ID, e, now)
		case !anonymous && e.anonElem != nil:
			s.anonFIFO.Remove(e.anonElem)
			e.anonElem = nil
		}
	}
	encoded, err := securecookie.EncodeMulti(session.Name(), session.ID, s.codecs...)
	if err != nil {
		return err
	}
	http.SetCookie(w, gsessions.NewCookie(session.Name(), encoded, session.Options))
	return nil
}

// admitAnonymous applies the anonymous lifetime and cap to an entry already in
// entries, evicting the oldest anonymous entry when the cap is reached.
// Authenticated entries are never evicted.
func (st *state) admitAnonymous(id string, e *entry, now time.Time) {
	if st.anonFIFO.Len() >= st.maxAnon {
		st.remove(st.anonFIFO.Front().Value.(string))
	}
	e.anonElem = st.anonFIFO.PushBack(id)
	if limit := now.Add(st.anonTTL); e.expires.After(limit) {
		e.expires = limit
	}
}

// Take removes and returns one value of a live session without writing a
// cookie, so concurrent requests carrying the same ID consume it at most once.
func (s *Store) Take(id string, key any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok || e.expired(s.now()) {
		return nil, false
	}
	value, ok := e.values[key]
	delete(e.values, key)
	return value, ok
}

// Regenerate drops the session's server entry and leaves it empty with no ID;
// the next Save issues a fresh ID.
func (s *Store) Regenerate(session *gsessions.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(session.ID)
	session.ID = ""
	session.Values = map[any]any{}
}

func newID() string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails since Go 1.24
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
}
