package sync

import (
	"crypto/rand"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// Snapshots is the sender's side of debounced pull: the one item most recently announced with a ref,
// kept so a peer can fetch it. It holds at most ONE item (the latest; a newer announcement frees the
// older at once, because only the latest copy is meaningful), for at most ttl, and releases the memory by
// timer, so clipboard data is not kept for something nobody asked for.
type Snapshots struct {
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	cur   *snapshot
	timer *time.Timer
}

type snapshot struct {
	token wire.Token
	item  clipboard.Item
	until time.Time
}

// NewSnapshots returns an empty store whose snapshots live for ttl.
func NewSnapshots(ttl time.Duration) *Snapshots {
	return &Snapshots{ttl: ttl, now: time.Now}
}

// Put stores a private copy of item as the announced snapshot and returns its token, freeing whatever
// was announced before.
func (s *Snapshots) Put(item clipboard.Item) wire.Token {
	var tok wire.Token
	if _, err := rand.Read(tok[:]); err != nil {
		panic("clipshare: no randomness available: " + err.Error()) // same stance as a nonce: never continue without
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.dropLocked()
	s.cur = &snapshot{
		token: tok,
		item:  clipboard.Item{Data: append([]byte(nil), item.Data...), Format: item.Format},
		until: s.now().Add(s.ttl),
	}

	cur := s.cur
	s.timer = time.AfterFunc(s.ttl, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cur == cur {
			s.dropLocked()
		}
	})

	return tok
}

// Get returns the announced item if token names the current, unexpired snapshot.
func (s *Snapshots) Get(token wire.Token) (clipboard.Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cur == nil || s.cur.token != token {
		return clipboard.Item{}, false
	}
	if !s.now().Before(s.cur.until) {
		s.dropLocked()
		return clipboard.Item{}, false
	}

	return s.cur.item, true
}

// Held reports how many snapshots are held (0 or 1).
func (s *Snapshots) Held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return 0
	}
	return 1
}

func (s *Snapshots) dropLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.cur = nil
}
