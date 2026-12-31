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

// Binary signals is a test program of the el1go probe. It runs at guest EL1
// and uses signals and faults in the ways that the Sentry does.
package main

import (
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var failed bool

func check(name string, ok bool, detail string) {
	result := "ok"
	if !ok {
		result = "FAIL"
		failed = true
	}
	fmt.Printf("%-10s %s: %s\n", name, result, detail)
}

// fault does op and returns the address of the fault that it caused.
func fault(op func()) (addr uintptr, msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
			if e, ok := r.(interface{ Addr() uintptr }); ok {
				addr = e.Addr()
			}
		}
	}()
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)
	op()
	return 0, ""
}

var sink byte

//go:noinline
func load(p unsafe.Pointer) { sink = *(*byte)(p) }

//go:noinline
func store(p unsafe.Pointer) { *(*byte)(p) = 1 }

//go:noinline
func floatWork() float64 {
	x := 1.0
	for k := 1; k < 2000; k++ {
		x = math.Sqrt(x*float64(k)) + 0.5
	}
	return x
}

func main() {
	// Preemption. The loops have no call, so the runtime can stop them
	// with a signal only. A garbage collection must stop all goroutines.
	var stop atomic.Bool
	var spins [3]uint64
	var wg sync.WaitGroup
	for i := range spins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := uint64(0)
			for !stop.Load() {
				n++
			}
			spins[i] = n
		}()
	}
	start := time.Now()
	for i := 0; i < 200; i++ {
		runtime.GC()
	}
	d := time.Since(start)
	stop.Store(true)
	wg.Wait()
	check("preempt", true, fmt.Sprintf("200 garbage collections with 3 goroutines in loops with no call: %v", d))

	// Floating-point and vector registers must not change when a signal
	// handler runs.
	stop.Store(false)
	var bad atomic.Int64
	var rounds atomic.Int64
	want := sha256.Sum256(make([]byte, 4096))
	wantFloat := floatWork()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4096)
			for !stop.Load() {
				if floatWork() != wantFloat || sha256.Sum256(buf) != want {
					bad.Add(1)
				}
				rounds.Add(1)
			}
		}()
	}
	for i := 0; i < 300; i++ {
		runtime.GC()
	}
	stop.Store(true)
	wg.Wait()
	check("fpstate", bad.Load() == 0 && rounds.Load() > 0, fmt.Sprintf("%d rounds of float and SHA-256 work during 300 garbage collections, %d wrong", rounds.Load(), bad.Load()))

	// A nil pointer.
	_, msg := fault(func() { load(nil) })
	check("nil", msg != "", msg)

	// A page with no access, as safecopy sees for a bad address.
	const page = 16384
	mem, err := syscall.Mmap(-1, 0, 3*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	base := unsafe.Pointer(&mem[0])
	mem[page+5] = 7
	if err := syscall.Mprotect(mem[page:2*page], syscall.PROT_NONE); err != nil {
		panic(err)
	}
	target := unsafe.Add(base, page+5)
	addr, msg := fault(func() { load(target) })
	check("prot-none", addr == uintptr(target), fmt.Sprintf("load: fault address %#x, want %#x", addr, uintptr(target)))

	// A read-only page: a load works, a store faults.
	if err := syscall.Mprotect(mem[page:2*page], syscall.PROT_READ); err != nil {
		panic(err)
	}
	addr, _ = fault(func() { load(target) })
	check("read-only", addr == 0 && sink == 7, fmt.Sprintf("load: value %d", sink))
	addr, _ = fault(func() { store(target) })
	check("read-only", addr == uintptr(target), fmt.Sprintf("store: fault address %#x", addr))
	mem[0], mem[2*page] = 1, 1 // The pages on each side still work.

	// The text of the program is read-only.
	text := unsafe.Pointer(**(**uintptr)(unsafe.Pointer(&[]func(){main}[0])))
	addr, _ = fault(func() { store(text) })
	check("text", addr == uintptr(text), fmt.Sprintf("store to the program text: fault address %#x", addr))

	// An address that is not in the guest.
	far := unsafe.Pointer(uintptr(0x7f0000001000))
	addr, _ = fault(func() { load(far) })
	check("far", addr == uintptr(far), fmt.Sprintf("load: fault address %#x", addr))

	// Many faults.
	if err := syscall.Mprotect(mem[page:2*page], syscall.PROT_NONE); err != nil {
		panic(err)
	}
	const n = 20000
	start = time.Now()
	ok := true
	for i := 0; i < n; i++ {
		if addr, _ := fault(func() { load(target) }); addr != uintptr(target) {
			ok = false
		}
	}
	d = time.Since(start)
	check("faults", ok, fmt.Sprintf("%d faults with recover: %.1f µs for each", n, float64(d.Microseconds())/n))

	if failed {
		os.Exit(1)
	}
	fmt.Println("done")
}
