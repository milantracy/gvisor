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
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
)

// trace is the file of HVF_TRACE, or nil.
var trace *os.File

func tracef(format string, args ...any) {
	if trace != nil {
		fmt.Fprintf(trace, format, args...)
	}
}

// printStats writes the counters of this program. It does so only with
// HVF_TRACE or HVF_STATS, because the standard error of this program is
// the standard error of the sandbox.
func printStats() {
	if trace == nil && os.Getenv("HVF_STATS") == "" {
		return
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "\n# host: %d exits, %d threads, %d MiB of guest RAM in use, %d areas\n",
		exitsTotal.Load(), threadsMade.Load(), poolUsed*pageSize>>20, len(vmas))
	fmt.Fprintf(&b, "# memory: %d pages given on the first access, %d TLB flushes\n", demandFaults.Load(), flushes.Load())
	off := ""
	if releaseOff.Load() {
		off = " (now off)"
	}
	fmt.Fprintf(&b, "# RAM: %d MiB given back to the host%s, %d MiB taken again\n",
		hpagesReleased.Load()*hpageSize>>20, off, hpagesRestored.Load()*hpageSize>>20)
	fmt.Fprintf(&b, "# signals: %d sent, %d handlers started; %d faults given to a handler; %d IRQs\n",
		signalsSent.Load(), signalsDelivered.Load(), faultsDelivered.Load(), irqsInjected.Load())
	fmt.Fprintf(&b, "# %d exits with an unknown reason, run again\n", unknownTotal.Load())
	fmt.Fprintf(&b, "# system calls (number: count):")
	kinds := 0
	for i := range sysCount {
		if n := sysCount[i].Load(); n != 0 {
			fmt.Fprintf(&b, " %d:%d", i, n)
			kinds++
		}
	}
	fmt.Fprintf(&b, "\n# %d different system calls\n# not implemented (returned ENOSYS):", kinds)
	for i := range sysUnknown {
		if n := sysUnknown[i].Load(); n != 0 {
			fmt.Fprintf(&b, " %d:%d", i, n)
		}
	}
	b.WriteByte('\n')
	os.Stderr.Write(b.Bytes())
}

// ELF.

var elfPhdrVA, elfPhnum uint64

// loadELF maps the segments of a static arm64 executable and returns its
// entry point.
func loadELF(path string) (uint64, error) {
	fd, err := unix.Open(path, unix.O_RDONLY, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, err
	}
	f, err := unix.Mmap(fd, 0, int(st.Size), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return 0, err
	}
	defer unix.Munmap(f)
	// The ELF header: type 16, machine 18, entry 24, phoff 32,
	// phentsize 54, phnum 56.
	if len(f) < 64 || string(f[:4]) != "\x7fELF" || le.Uint16(f[18:]) != 183 || le.Uint16(f[16:]) != 2 {
		return 0, fmt.Errorf("not a static arm64 ELF executable")
	}
	entry, phoff := le.Uint64(f[24:]), le.Uint64(f[32:])
	phentsize, phnum := uint64(le.Uint16(f[54:])), uint64(le.Uint16(f[56:]))
	if phentsize < 56 || phoff > uint64(len(f)) || phnum*phentsize > uint64(len(f))-phoff {
		return 0, fmt.Errorf("bad program headers")
	}
	for i := uint64(0); i < phnum; i++ {
		// A program header: type 0, flags 4, offset 8, vaddr 16,
		// filesz 32, memsz 40.
		p := f[phoff+i*phentsize:]
		typ, flags := le.Uint32(p[0:]), le.Uint32(p[4:])
		offset, vaddr, filesz, memsz := le.Uint64(p[8:]), le.Uint64(p[16:]), le.Uint64(p[32:]), le.Uint64(p[40:])
		if typ == 6 { // PT_PHDR
			elfPhdrVA = vaddr
		}
		if typ != 1 { // PT_LOAD
			continue
		}
		if offset > uint64(len(f)) || filesz > uint64(len(f))-offset || filesz > memsz || vaddr >= taskSize || memsz > taskSize-vaddr {
			return 0, fmt.Errorf("bad segment")
		}
		if elfPhdrVA == 0 && offset <= phoff && phoff < offset+filesz {
			elfPhdrVA = vaddr + phoff - offset
		}
		// ELF flags: 1 execute, 2 write, 4 read.
		prot := 0
		if flags&4 != 0 {
			prot |= protRead
		}
		if flags&2 != 0 {
			prot |= protWrite
		}
		if flags&1 != 0 {
			prot |= protExec
		}
		start, end := vaddr&^pageMask, roundUp(vaddr+memsz)
		mmMu.Lock()
		mapRegion(start, end, protRead|protWrite, nil, nil, 0)
		mmMu.Unlock()
		if !copyOut(vaddr, f[offset:offset+filesz]) {
			return 0, fmt.Errorf("cannot load a segment")
		}
		doMprotect(nil, start, end-start, prot)
		tracef("# segment %#x-%#x, access %d\n", start, end, prot)
	}
	elfPhnum = phnum
	return entry, nil
}

const (
	maxArgs = 64
	maxEnv  = 128
)

// isKqueue returns true if fd is a kqueue.
func isKqueue(fd int) bool {
	var ev [1]hostKevent
	n, _ := hostKeventCall(fd, nil, ev[:], &hostTimespec{})
	return n >= 0
}

// Main is the program: gvisor_hvf_host ELF [ARG...].
func Main() {
	// The program gets the files that this process got from its parent,
	// with the same numbers. This is the first step, before the Go
	// runtime opens a file. The Go runtime can have a kqueue already; the
	// parent gives none.
	//
	// HVF_FDS=N in the environment: the parent gives the files 3 to N-1,
	// and the program gets no other file. Without it, the program gets
	// all files with a number below 64.
	inherited := []int{0, 1, 2}
	if n, err := strconv.Atoi(os.Getenv("HVF_FDS")); err == nil {
		for fd := 3; fd < min(n, maxFDs); fd++ {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
				inherited = append(inherited, fd)
			}
		}
	} else {
		for fd := 3; fd < 64; fd++ {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil && !isKqueue(fd) {
				inherited = append(inherited, fd)
			}
		}
	}
	for _, fd := range inherited {
		fds[fd] = newFile(fdHost, fd)
	}
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: %s ELF [ARG...]\n", os.Args[0])
		os.Exit(2)
	}
	if len(os.Args)-1 > maxArgs {
		fmt.Fprintf(os.Stderr, "too many arguments\n")
		os.Exit(2)
	}
	if path := os.Getenv("HVF_TRACE"); path != "" {
		trace, _ = os.Create(path)
	}
	// Each thread of the program has a goroutine that is locked to a host
	// thread, and most of them wait in the host. The Go scheduler must
	// have a P for each one that does not wait.
	runtime.GOMAXPROCS(max(runtime.GOMAXPROCS(0), 64))
	debug.SetPanicOnFault(true)

	// SIGUSR1 stops a function of the host that waits. The Go runtime
	// must have a handler for it, with no SA_RESTART.
	signal.Notify(make(chan os.Signal, 1), unix.SIGUSR1)
	if !clearRestart(int(unix.SIGUSR1)) {
		die("cannot set the action of SIGUSR1")
	}
	// SIGTERM: print the counters and stop.
	term := make(chan os.Signal, 1)
	signal.Notify(term, unix.SIGTERM)
	go func() {
		<-term
		printStats()
		os.Exit(143)
	}()

	must(hvf.CreateVM(0))
	// Addresses of the host for all guest-physical addresses: the RAM,
	// then the window for host files.
	ipaBits, err := hvf.DefaultIPASize()
	if err != nil {
		ipaBits = 36
	}
	size := uint64(1) << min(ipaBits, 40)
	if size < ramSize {
		die("the guest-physical address space is too small")
	}
	if err := ramInit(size); err != nil {
		die(fmt.Sprintf("cannot reserve the memory of the guest: %v", err))
	}
	must(vmMap(0, ramSize, hvf.MemoryRead|hvf.MemoryWrite|hvf.MemoryExec))
	if os.Getpagesize() != hpageSize || os.Getenv("HVF_KEEP_RAM") != "" {
		releaseOff.Store(true)
	}
	releaseDebug = os.Getenv("HVF_RAM_DEBUG") != ""

	// The upper half: the vectors and the stub code, for EL1.
	mmMu.Lock()
	l1, l2, l3 := pageAlloc(), pageAlloc(), pageAlloc()
	vecPage, stubPage := pageAlloc(), pageAlloc()
	sysRoot = l1
	tableAt(l1)[0] = l2 | pteValid
	tableAt(l2)[0] = l3 | pteValid
	tableAt(l3)[0] = vecPage | pteAF | pteSH | pteRO | pteUXN | pteValid
	tableAt(l3)[1] = stubPage | pteAF | pteSH | pteRO | pteUXN | pteValid
	// Vectors: "hvc #(0x100+n); eret".
	vec := pageBytes(vecPage)
	for n := uint32(0); n < 16; n++ {
		le.PutUint32(vec[n*128:], 0xd4000002|(0x100+n)<<5)
		le.PutUint32(vec[n*128+4:], 0xd69f03e0)
	}
	stub := pageBytes(stubPage)
	le.PutUint32(stub[stubSigret:], 0xd2801168)   // mov x8, #139
	le.PutUint32(stub[stubSigret+4:], 0xd4000001) // svc #0
	le.PutUint32(stub[stubFlush:], 0xd508831f)    // tlbi vmalle1is
	le.PutUint32(stub[stubFlush+4:], 0xd5033b9f)  // dsb ish
	le.PutUint32(stub[stubFlush+8:], 0xd5033fdf)  // isb
	le.PutUint32(stub[stubFlush+12:], 0xd4000002|hvcFlushed<<5)
	ptRoot = pageAlloc()
	poolUsed = 0
	mmMu.Unlock()

	entry, err := loadELF(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
		os.Exit(1)
	}

	// The initial stack: argc, argv, envp, auxv.
	mmMu.Lock()
	mapRegion(stackTop-stackSize, stackTop, protRead|protWrite, nil, nil, 0)
	mmMu.Unlock()
	const strs = stackTop - 0x10000
	var init []uint64
	var rnd [16]byte
	rand.Read(rnd[:])
	copyOut(strs, rnd[:])
	str := uint64(strs + 16)
	put := func(s string) bool {
		if uint64(len(s))+1 > stackTop-16-str {
			return false
		}
		init = append(init, str)
		copyOut(str, append([]byte(s), 0))
		str += uint64(len(s)) + 1
		return true
	}
	init = append(init, uint64(len(os.Args)-1))
	for _, arg := range os.Args[1:] {
		if !put(arg) {
			die("the arguments are too long")
		}
	}
	init = append(init, 0) // The end of argv.
	// The environment of this process is the environment of the program.
	nenv := 0
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "HVF_") {
			continue // Settings of this layer.
		}
		if nenv == maxEnv || !put(e) {
			break
		}
		nenv++
	}
	init = append(init, 0) // The end of envp.
	auxv := []uint64{
		3, elfPhdrVA, // AT_PHDR
		4, 56, // AT_PHENT
		5, elfPhnum, // AT_PHNUM
		9, entry, // AT_ENTRY
		6, pageSize, // AT_PAGESZ
		16, hostHwcap(), // AT_HWCAP
		25, strs, // AT_RANDOM
		0, 0, // AT_NULL
	}
	auxvBytes := make([]byte, len(auxv)*8)
	for i, v := range auxv {
		le.PutUint64(auxvBytes[i*8:], v)
	}
	linuxFilesInit(auxvBytes)
	init = append(init, auxv...)
	sp := (strs - uint64(len(init))*8) &^ 0xf
	initBytes := make([]byte, len(init)*8)
	for i, v := range init {
		le.PutUint64(initBytes[i*8:], v)
	}
	if !copyOut(sp, initBytes) {
		die("cannot make the first stack")
	}

	confine()

	t := newThread()
	t.pc = entry
	t.cpsr = pstateEL1h
	t.sp = sp
	t.tid = tidAlloc()
	threadsMade.Store(1)
	go t.run()
	// The threads of the program stop this process with exit_group.
	select {}
}
