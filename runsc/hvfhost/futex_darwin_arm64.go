// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin && arm64

package hvfhost

import (
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sync"
)

// parker lets a thread wait in the kernel of the host until a second thread
// wakes it. A Go channel is not used: all goroutines of this program are
// locked to their threads, and the Go scheduler needs a third thread to
// wake such a goroutine.
type parker struct {
	// state is 1 if a wake came that no park took.
	state uint32
}

// park waits for a wake, for at most ns nanoseconds (0: no limit). It can
// return with no wake.
func (p *parker) park(ns uint64) {
	if atomic.CompareAndSwapUint32(&p.state, 1, 0) {
		return
	}
	osSyncWait(&p.state, 0, false, ns)
	atomic.StoreUint32(&p.state, 0)
}

func (p *parker) unpark() {
	if atomic.SwapUint32(&p.state, 1) == 0 {
		osSyncWake(&p.state, false, false)
	}
}

// futex. The key is the guest-physical address of the word, so that two
// mappings of one page have one key.

var (
	futexMu sync.Mutex
	// waiters is the list of the threads that wait. Guarded by futexMu.
	waiters *gthread
)

// loadWord reads the word of the program at guest-physical address ipa.
func loadWord(ipa uint64) (v uint32, ok bool) {
	defer catchFault(&ok)
	if ipa < ramSize {
		ramReuse(ipa)
	}
	return atomic.LoadUint32(word32(ipa)), true
}

// futexKey returns the key of the word at va.
func futexKey(va uint64) (uint64, bool) {
	if va&3 != 0 {
		return 0, false
	}
	ipa, ok := uptrIPA(va, false)
	if !ok || ipa > windowEnd-4 {
		return 0, false
	}
	return ipa, true
}

func (t *gthread) futexWait(addr uint64, val uint32, timeout uint64) int64 {
	key, ok := futexKey(addr)
	if !ok {
		return lEFAULT
	}
	limit := timeout != 0
	var left uint64
	if limit {
		var b [16]byte
		if !copyIn(timeout, b[:]) {
			return lEFAULT
		}
		sec, nsec := le.Uint64(b[:]), le.Uint64(b[8:])
		if int64(sec) < 0 || nsec >= 1e9 {
			return lEINVAL
		}
		left = min(sec, 1<<32)*1e9 + nsec
	}
	if inWindow(key) {
		// Memory of a host file: a process of the host can be the one
		// that wakes this thread. Wait in slices, because a signal for
		// the thread can come immediately before the wait starts.
		if v, ok := loadWord(key); !ok {
			return lEFAULT
		} else if v != val {
			return lEAGAIN
		}
		for {
			if t.sigReady() {
				return lEINTR
			}
			slice := uint64(5000000)
			if limit {
				slice = min(slice, left)
				if slice == 0 {
					return lETIMEDOUT
				}
			}
			e := osSyncWait(word32(key), val, true, slice)
			if v, ok := loadWord(key); e == 0 || !ok || v != val {
				return 0
			}
			if e == unix.ETIMEDOUT && limit {
				left -= slice
			}
		}
	}
	futexMu.Lock()
	if v, ok := loadWord(key); !ok || v != val {
		futexMu.Unlock()
		if !ok {
			return lEFAULT
		}
		return lEAGAIN
	}
	t.futexKey = key
	t.futexWoken.Store(false)
	t.futexNext = waiters
	waiters = t
	futexMu.Unlock()

	ret := int64(lEINTR)
	var deadline time.Time
	if limit {
		deadline = time.Now().Add(time.Duration(left))
	}
	for !t.futexWoken.Load() && !t.sigReady() {
		ns := uint64(0)
		if limit {
			d := time.Until(deadline)
			if d <= 0 {
				ret = lETIMEDOUT
				break
			}
			ns = uint64(d)
		}
		t.parker.park(ns)
	}
	futexMu.Lock()
	if t.futexWoken.Load() {
		ret = 0
	} else {
		for p := &waiters; *p != nil; p = &(*p).futexNext {
			if *p == t {
				*p = t.futexNext
				break
			}
		}
	}
	t.futexNext = nil
	futexMu.Unlock()
	return ret
}

func futexWake(addr uint64, n uint32) int64 {
	key, ok := futexKey(addr)
	if !ok {
		return lEFAULT
	}
	if inWindow(key) {
		if osSyncWake(word32(key), true, n > 1) {
			return 1
		}
		return 0
	}
	woke := int64(0)
	futexMu.Lock()
	for p := &waiters; *p != nil && uint32(woke) < n; {
		w := *p
		if w.futexKey == key {
			*p = w.futexNext
			w.futexWoken.Store(true)
			w.parker.unpark()
			woke++
		} else {
			p = &w.futexNext
		}
	}
	futexMu.Unlock()
	return woke
}

// sleep waits for d, or until a signal for the thread comes.
func (t *gthread) sleep(d time.Duration) {
	deadline := time.Now().Add(d)
	for !t.sigReady() {
		left := time.Until(deadline)
		if left <= 0 {
			return
		}
		t.parker.park(uint64(left))
	}
}
