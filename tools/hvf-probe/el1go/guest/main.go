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

// Binary guest is the test program of the el1go probe. The probe runs it
// at guest EL1 as a static linux/arm64 program.
package main

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
)

func main() {
	fmt.Printf("hello from %s/%s, %s, NumCPU %d\n", runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU())

	// Goroutines on several threads, with channels, a mutex and
	// allocation.
	const workers, rounds = 8, 20000
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total uint64
	)
	in, out := make(chan []byte, workers), make(chan [32]byte, workers)
	start := time.Now()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range in {
				out <- sha256.Sum256(b)
			}
		}()
	}
	go func() {
		for i := 0; i < rounds; i++ {
			b := make([]byte, 4096)
			b[0], b[1] = byte(i), byte(i>>8)
			in <- b
		}
		close(in)
	}()
	for i := 0; i < rounds; i++ {
		s := <-out
		mu.Lock()
		total += uint64(s[0])
		mu.Unlock()
	}
	wg.Wait()
	fmt.Printf("workers: %d hashes in %v, checksum %d\n", rounds, time.Since(start), total)

	// The garbage collector.
	var keep [][]byte
	for i := 0; i < 2000; i++ {
		keep = append(keep, make([]byte, 64<<10))
		if len(keep) > 100 {
			keep = keep[50:]
		}
	}
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("gc: %d cycles, heap %d KiB, sys %d KiB\n", ms.NumGC, ms.HeapAlloc>>10, ms.Sys>>10)

	// Timers and sleep.
	start = time.Now()
	tick := time.NewTicker(2 * time.Millisecond)
	for i := 0; i < 25; i++ {
		<-tick.C
	}
	tick.Stop()
	time.Sleep(10 * time.Millisecond)
	fmt.Printf("timers: 25 ticks of 2 ms and a sleep of 10 ms took %v\n", time.Since(start))

	// The cost of a host service call.
	const calls = 200000
	start = time.Now()
	for i := 0; i < calls; i++ {
		syscall.Getpid()
	}
	fmt.Printf("getpid: %d ns for each call\n", time.Since(start).Nanoseconds()/calls)

	// Code with no system call, for comparison with the host.
	start = time.Now()
	h := [32]byte{}
	for i := 0; i < 200000; i++ {
		h = sha256.Sum256(h[:])
	}
	fmt.Printf("cpu: 200000 hashes in %v, %x\n", time.Since(start), h[:4])
	fmt.Printf("goroutines %d, done\n", runtime.NumGoroutine())
}
