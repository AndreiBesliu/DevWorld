package cameras

import (
	"sync"
	"time"
)

// The lockout's limits (§8.2): 3 refused logins block the next ones for
// 60 s, so that the hub never locks the camera's account itself (cameras
// lock theirs after about 5).
const (
	maxLoginFailures = 3
	lockoutPause     = 60 * time.Second
)

// lockout counts the logins that each key (a camera's normalised host and
// port) refused. It counts each refused attempt at the camera, not each
// operation: one ONVIF login tries several methods. It is safe for
// concurrent use.
type lockout struct {
	now func() time.Time

	mu   sync.Mutex
	keys map[string]*lockState
}

type lockState struct {
	failures int
	until    time.Time
	busy     sync.Mutex // serialises the logins of the key
}

func newLockout(now func() time.Time) *lockout {
	return &lockout{now: now, keys: map[string]*lockState{}}
}

// state is key's state, created when missing.
func (l *lockout) state(key string) *lockState {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.keys[key]
	if st == nil {
		st = &lockState{}
		l.keys[key] = st
	}
	return st
}

// check is a *LockedError while key is paused, else nil.
func (l *lockout) check(key string) error {
	st := l.state(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	if left := st.until.Sub(l.now()); left > 0 {
		return &LockedError{RetryAfter: left}
	}
	return nil
}

// refused counts a login that key's camera refused, and reports whether
// the key is now paused: the caller then stops trying.
func (l *lockout) refused(key string) bool {
	st := l.state(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	if st.until.After(l.now()) {
		return true
	}
	st.failures++
	if st.failures >= maxLoginFailures {
		st.failures = 0
		st.until = l.now().Add(lockoutPause)
		return true
	}
	return false
}

// ok forgets key's refusals after a login that worked.
func (l *lockout) ok(key string) {
	st := l.state(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	st.failures = 0
}

// login runs try under key's lockout, one login of the key at a time: a
// *LockedError without trying while the key is paused. try's clients
// report each refusal with refused (Service.client does).
func (l *lockout) login(key string, try func() error) error {
	st := l.state(key)
	st.busy.Lock()
	defer st.busy.Unlock()
	if err := l.check(key); err != nil {
		return err
	}
	err := classify(try())
	if err == nil {
		l.ok(key)
	}
	return err
}
