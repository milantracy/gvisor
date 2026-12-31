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

// Binary hello is the application of the first container that runs under
// the Sentry at EL1. It uses files, threads, memory and time.
package main

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
)

func main() {
	var u syscall.Utsname
	syscall.Uname(&u)
	b := make([]byte, 0, 65)
	for _, c := range u.Release {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	fmt.Printf("hello from a container: pid %d, kernel release %s, %d CPUs\n", os.Getpid(), b, runtime.NumCPU())

	entries, _ := os.ReadDir("/")
	for _, e := range entries {
		fmt.Printf("  /%s\n", e.Name())
	}
	if err := os.WriteFile("/tmp/file", []byte("data in the overlay"), 0o644); err != nil {
		fmt.Println("write:", err)
	}
	data, err := os.ReadFile("/tmp/file")
	fmt.Printf("read back: %q %v\n", data, err)

	// Threads and memory.
	start := time.Now()
	var wg sync.WaitGroup
	sums := make([]uint64, 8)
	for i := range sums {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]uint64, 1<<20)
			for k := range buf {
				buf[k] = uint64(k * (i + 1))
			}
			for _, v := range buf {
				sums[i] += v
			}
		}()
	}
	wg.Wait()
	fmt.Printf("8 goroutines: sums[7] = %d, %v\n", sums[7], time.Since(start).Round(time.Millisecond))

	// System calls.
	start = time.Now()
	const n = 200000
	for i := 0; i < n; i++ {
		syscall.Getppid()
	}
	fmt.Printf("getppid: %d ns for each call\n", time.Since(start).Nanoseconds()/n)
	if len(os.Args) > 1 && os.Args[1] == "fail" {
		os.Exit(7)
	}
}
