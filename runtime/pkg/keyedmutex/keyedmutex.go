// Package keyedmutex provides a set of mutexes keyed by an arbitrary comparable key.
package keyedmutex

import "sync"

// Mutex 按 key 加锁的互斥锁集合
type Mutex[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*sync.Mutex
}

// Lock 锁定 key 对应的互斥锁，返回解锁函数。
func (m *Mutex[K]) Lock(key K) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[K]*sync.Mutex)
	}
	mu := m.locks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		m.locks[key] = mu
	}
	m.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}
