// Package keylock provides a mutex per key.
package keylock

import "sync"

// Locks is a set of mutexes by key. A key is kept only while a goroutine holds or waits for its mutex.
// The zero value is ready to use. Locks must not be copied after first use.
type Locks[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*refMutex
}

type refMutex struct {
	sync.Mutex
	// refs counts the goroutines that hold or wait for the mutex.
	refs int
}

// Lock locks the mutex of the key, and returns the function that unlocks it.
func (l *Locks[K]) Lock(key K) (unlock func()) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[K]*refMutex{}
	}
	m, ok := l.locks[key]
	if !ok {
		m = &refMutex{}
		l.locks[key] = m
	}
	m.refs++
	l.mu.Unlock()

	m.Lock()
	return func() {
		m.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		m.refs--
		if m.refs == 0 {
			delete(l.locks, key)
		}
	}
}
