package keyedmutex

import (
	"testing"
	"time"
)

func TestMutexSerializesSameKey(t *testing.T) {
	var km Mutex[string]
	unlock := km.Lock("a")
	locked := make(chan func(), 1)
	go func() {
		locked <- km.Lock("a")
	}()
	select {
	case u := <-locked:
		u()
		t.Fatal("same key should block")
	case <-time.After(50 * time.Millisecond):
	}
	other := km.Lock("b")
	other()
	unlock()
	u := <-locked
	u()
}
