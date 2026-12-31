package keylock

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

// refs returns the number of goroutines that hold or wait for the mutex of each key.
func (l *Locks[K]) refs() map[K]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	refs := make(map[K]int, len(l.locks))
	for key, m := range l.locks {
		refs[key] = m.refs
	}
	return refs
}

// lockAsync locks the key in a new goroutine and returns a channel that receives the unlock function once it holds the lock.
func lockAsync(l *Locks[string], key string) <-chan func() {
	locked := make(chan func(), 1)
	go func() { locked <- l.Lock(key) }()
	return locked
}

func TestLockExcludesTheSameKey(t *testing.T) {
	g := NewWithT(t)
	var l Locks[string]
	unlock := l.Lock("a")

	locked := lockAsync(&l, "a")

	g.Eventually(l.refs).Should(Equal(map[string]int{"a": 2}))
	g.Consistently(locked, 100*time.Millisecond).ShouldNot(Receive())
	unlock()
	var unlockSecond func()
	g.Eventually(locked).Should(Receive(&unlockSecond))
	unlockSecond()
}

func TestLockDoesNotExcludeOtherKeys(t *testing.T) {
	g := NewWithT(t)
	var l Locks[string]
	unlock := l.Lock("a")
	defer unlock()

	locked := lockAsync(&l, "b")

	var unlockOther func()
	g.Eventually(locked).Should(Receive(&unlockOther))
	unlockOther()
}

func TestLockRemovesUnusedKeys(t *testing.T) {
	g := NewWithT(t)
	var l Locks[string]
	unlock := l.Lock("a")
	locked := lockAsync(&l, "a")
	g.Eventually(l.refs).Should(Equal(map[string]int{"a": 2}))

	unlock()
	var unlockSecond func()
	g.Eventually(locked).Should(Receive(&unlockSecond))
	g.Expect(l.refs()).To(Equal(map[string]int{"a": 1}), "the key stays while the second goroutine holds it")
	unlockSecond()

	g.Expect(l.refs()).To(BeEmpty())
}

func TestLockSerializesManyGoroutines(t *testing.T) {
	g := NewWithT(t)
	var l Locks[string]
	var inside atomic.Int32
	var overlapped atomic.Bool
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			unlock := l.Lock("a")
			defer unlock()
			if inside.Add(1) > 1 {
				overlapped.Store(true)
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
		})
	}
	wg.Wait()

	g.Expect(overlapped.Load()).To(BeFalse())
	g.Expect(l.refs()).To(BeEmpty())
}
