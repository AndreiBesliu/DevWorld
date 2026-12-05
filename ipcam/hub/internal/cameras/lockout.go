package cameras

import (
	"sync"
	"time"
)

// The lockout's limits (§8.2): 3 refused logins block the next ones for
// 60 s, so that the hub never locks the camera's account itself.
const (
	maxLoginFailures = 3
	lockoutPause     = 60 * time.Second
)

// lockout counts the refused logins of each key (a camera id, or a host
// before the camera is added). It is safe for concurrent use.
type lockout struct {
	now func() time.Time

	mu   sync.Mutex
	keys map[string]*lockState
}

type lockState struct {
	failures int
	until    time.Time
}

func newLockout(now func() time.Time) *lockout {
	return &lockout{now: now, keys: map[string]*lockState{}}
}

// check is a *LockedError while key is paused, else nil.
func (l *lockout) check(key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.keys[key]
	if st == nil {
		return nil
	}
	if left := st.until.Sub(l.now()); left > 0 {
		return &LockedError{RetryAfter: left}
	}
	return nil
}

// fail counts a refused login of key; the third starts the pause.
func (l *lockout) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.keys[key]
	if st == nil {
		st = &lockState{}
		l.keys[key] = st
	}
	st.failures++
	if st.failures >= maxLoginFailures {
		st.failures = 0
		st.until = l.now().Add(lockoutPause)
	}
}

// ok forgets key's refusals after a login that worked.
func (l *lockout) ok(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.keys, key)
}

// login runs try under key's lockout: a *LockedError without trying while
// the key is paused, and try's refusal counted.
func (l *lockout) login(key string, try func() error) error {
	if err := l.check(key); err != nil {
		return err
	}
	err := classify(try())
	switch {
	case err == nil:
		l.ok(key)
	case isAuth(err):
		l.fail(key)
	}
	return err
}
