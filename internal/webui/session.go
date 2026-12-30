package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Session lifetimes: a session ends after idleTimeout without a request and
// at maxAge no matter what. Sessions live in memory; a restart ends them.
const (
	idleTimeout = time.Hour
	maxAge      = 12 * time.Hour
	maxSessions = 100
)

type session struct {
	created, used time.Time
	flash         string
}

// sessions maps the hash of a session ID to its state, so neither a memory
// dump nor a timing difference reveals a usable ID.
type sessions struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[[sha256.Size]byte]*session
}

func newSessions(now func() time.Time) *sessions {
	return &sessions{now: now, m: map[[sha256.Size]byte]*session{}}
}

func (s *sessions) expired(e *session) bool {
	now := s.now()
	return now.Sub(e.used) > idleTimeout || now.Sub(e.created) > maxAge
}

// create starts a session and returns its ID. When full, it drops the
// session unused for longest.
func (s *sessions) create() string {
	id := rand.Text() + rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest [sha256.Size]byte
	var oldestUsed time.Time
	for h, e := range s.m {
		if s.expired(e) {
			delete(s.m, h)
		} else if oldestUsed.IsZero() || e.used.Before(oldestUsed) {
			oldest, oldestUsed = h, e.used
		}
	}
	if len(s.m) >= maxSessions {
		delete(s.m, oldest)
	}
	now := s.now()
	s.m[sha256.Sum256([]byte(id))] = &session{created: now, used: now}
	return id
}

// touch reports whether id is a live session. Automatic requests, such as
// status polling, pass keepAlive false so an open tab still times out.
func (s *sessions) touch(id string, keepAlive bool) bool {
	h := sha256.Sum256([]byte(id))
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[h]
	if !ok {
		return false
	}
	if s.expired(e) {
		delete(s.m, h)
		return false
	}
	if keepAlive {
		e.used = s.now()
	}
	return true
}

func (s *sessions) end(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sha256.Sum256([]byte(id)))
}

func (s *sessions) setFlash(id, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[sha256.Sum256([]byte(id))]; ok {
		e.flash = msg
	}
}

// takeFlash returns the message for the next page, once.
func (s *sessions) takeFlash(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[sha256.Sum256([]byte(id))]
	if !ok {
		return ""
	}
	msg := e.flash
	e.flash = ""
	return msg
}

// Login attempts: a client gets maxFailures wrong tokens per failureWindow.
const (
	maxFailures   = 10
	failureWindow = 10 * time.Minute
	maxClients    = 10000
)

type failures struct {
	count int
	since time.Time
}

// loginLimiter counts wrong tokens per client address.
type loginLimiter struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[string]failures
}

func newLoginLimiter(now func() time.Time) *loginLimiter {
	return &loginLimiter{now: now, m: map[string]failures{}}
}

func (l *loginLimiter) blocked(client string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.m[client]
	return f.count >= maxFailures && l.now().Sub(f.since) < failureWindow
}

func (l *loginLimiter) fail(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.m) >= maxClients { // bound memory under a distributed flood
		for c, f := range l.m {
			if now.Sub(f.since) >= failureWindow {
				delete(l.m, c)
			}
		}
		if len(l.m) >= maxClients {
			clear(l.m)
		}
	}
	f := l.m[client]
	if now.Sub(f.since) >= failureWindow {
		f = failures{since: now}
	}
	f.count++
	l.m[client] = f
}

// clientAddr is the address of the browser. Behind a reverse proxy, which
// connects from a loopback or private address, it is the last entry of
// X-Forwarded-For: the one the proxy itself appended. IPv6 clients are
// grouped by /64, the smallest block a customer is assigned.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 && (peer.IsLoopback() || peer.IsPrivate()) {
		all := strings.Split(xff[len(xff)-1], ",")
		if a, err := netip.ParseAddr(strings.TrimSpace(all[len(all)-1])); err == nil {
			peer = a.Unmap()
		}
	}
	if peer.Is6() {
		if p, err := peer.Prefix(64); err == nil {
			return p.String()
		}
	}
	return peer.String()
}
