package live

import (
	"testing"
	"time"
)

func keyAU(seq uint64) AccessUnit { return AccessUnit{Seq: seq, Key: true, NALUs: [][]byte{{0x65}}} }
func deltaAU(seq uint64) AccessUnit { return AccessUnit{Seq: seq, NALUs: [][]byte{{0x41}}} }

func recv(t *testing.T, ch <-chan AccessUnit) AccessUnit {
	t.Helper()
	select {
	case au, ok := <-ch:
		if !ok {
			t.Fatal("the subscription closed")
		}
		return au
	case <-time.After(5 * time.Second):
		t.Fatal("no access unit within 5 s")
	}
	return AccessUnit{}
}

func waitClosed(t *testing.T, ch <-chan AccessUnit) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("the subscription is still open after 5 s")
		}
	}
}

// TestGOP_SubscribeStartsAtLastKey: the cache is the last GOP, and the next
// access unit arrives live, once, right after it.
func TestGOP_SubscribeStartsAtLastKey(t *testing.T) {
	g := newGOP()
	g.push(deltaAU(1)) // before any key frame: dropped
	g.push(keyAU(2))
	g.push(deltaAU(3))
	g.push(keyAU(4))
	g.push(deltaAU(5))
	cached, live, cancel := g.subscribe()
	defer cancel()
	if len(cached) != 2 || cached[0].Seq != 4 || cached[1].Seq != 5 {
		t.Fatalf("cached %+v; want 4 and 5", cached)
	}
	g.push(deltaAU(6))
	if au := recv(t, live); au.Seq != 6 {
		t.Fatalf("first live access unit %d; want 6", au.Seq)
	}
}

// TestGOP_SlowSubscriberDoesNotStall: a subscriber that never reads neither
// blocks the pushes nor the other subscribers, and resumes at a key frame.
func TestGOP_SlowSubscriberDoesNotStall(t *testing.T) {
	g := newGOP()
	_, slow, cancelSlow := g.subscribe()
	defer cancelSlow()
	_, fast, cancelFast := g.subscribe()
	defer cancelFast()
	done := make(chan []uint64)
	go func() {
		var got []uint64
		g.push(keyAU(0))
		got = append(got, (<-fast).Seq)
		for i := uint64(1); i <= subscriberBuffer+50; i++ {
			g.push(deltaAU(i))
			got = append(got, (<-fast).Seq)
		}
		done <- got
	}()
	select {
	case got := <-done:
		for i, seq := range got {
			if seq != uint64(i) {
				t.Fatalf("the reading subscriber got %d at %d", seq, i)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a slow subscriber stalled the pushes or the other subscriber")
	}
	for i := range uint64(subscriberBuffer) {
		if au := recv(t, slow); au.Seq != i {
			t.Fatalf("queued access unit %d is %d", i, au.Seq)
		}
	}
	g.push(deltaAU(1000)) // still skipping: dropped
	g.push(keyAU(2000))
	if au := recv(t, slow); au.Seq != 2000 || !au.Key {
		t.Fatalf("after the gap %d (key %v); want the key frame 2000", au.Seq, au.Key)
	}
}

// TestGOP_ResetWaitsForTheNextKey: after a reset, the cache is empty and
// subscribers skip to the next key frame.
func TestGOP_ResetWaitsForTheNextKey(t *testing.T) {
	g := newGOP()
	g.push(keyAU(1))
	_, live, cancel := g.subscribe()
	defer cancel()
	g.reset()
	g.push(deltaAU(2))
	if cached, _, c := g.subscribe(); len(cached) != 0 {
		t.Fatalf("cached %+v after a reset", cached)
	} else {
		c()
	}
	g.push(keyAU(3))
	if au := recv(t, live); au.Seq != 3 {
		t.Fatalf("after the reset %d; want the key frame 3", au.Seq)
	}
}

// TestGOP_CloseEndsEverySubscription: close closes each channel, keeps the
// last GOP, and a cancel after it is harmless.
func TestGOP_CloseEndsEverySubscription(t *testing.T) {
	g := newGOP()
	g.push(keyAU(7))
	_, a, cancelA := g.subscribe()
	g.close()
	waitClosed(t, a)
	cancelA()
	cancelA()
	cached, live, cancel := g.subscribe()
	defer cancel()
	if len(cached) != 1 || cached[0].Seq != 7 {
		t.Errorf("cached %+v after close; want the last GOP", cached)
	}
	waitClosed(t, live)
	g.push(keyAU(8)) // must not panic
}

// TestGOP_DropsAGOPThatNeverEnds: the cache is bounded.
func TestGOP_DropsAGOPThatNeverEnds(t *testing.T) {
	g := newGOP()
	g.push(keyAU(0))
	for i := uint64(1); i <= maxGOPFrames; i++ {
		g.push(deltaAU(i))
	}
	if cached, _, cancel := g.subscribe(); len(cached) != 0 {
		t.Fatalf("a GOP of %d access units is still cached", len(cached))
	} else {
		cancel()
	}
}
