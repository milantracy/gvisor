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

//go:build darwin

package hostfd

import (
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sync"
)

// MaxReadWriteIov is the maximum permitted size of a struct iovec array in a
// readv, writev, preadv, or pwritev host syscall.
const MaxReadWriteIov = 1024 // IOV_MAX

// MaxSendRecvMsgIov is the maximum permitted size of a struct iovec array in a
// sendmsg or recvmsg host syscall.
const MaxSendRecvMsgIov = 1024 // IOV_MAX

// darwin has no preadv2 or pwritev2. iovecsSyscall uses readv, preadv,
// writev or pwritev, and supports no flags.
const (
	sysPreadv2  = unix.SYS_READV
	sysPwritev2 = unix.SYS_WRITEV
)

// The host I/O goes through a buffer of the Sentry, and not directly to the
// memory of the caller. That memory can be a mapping of the file of the
// I/O itself (application memory that is a mapping of a file, or two files
// of one MemoryFile). XNU does not return from a write to a file if a page
// of the source is a shared mapping of a page that the write changes, and
// the process then cannot end.

// bounceSize is the size of the buffer, and the largest size of one host
// read or write.
const bounceSize = 1 << 20

var bouncePool = sync.Pool{
	New: func() any {
		b := make([]byte, bounceSize)
		return &b
	},
}

// readBlock reads into dst with read(2), or with pread(2) if offset is not -1.
func readBlock(fd int32, dst safemem.Block, offset int64) (uintptr, unix.Errno) {
	return bounced(false /* write */, fd, []safemem.Block{dst}, offset)
}

// writeBlock writes from src with write(2), or with pwrite(2) if offset is
// not -1.
func writeBlock(fd int32, src safemem.Block, offset int64) (uintptr, unix.Errno) {
	return bounced(true /* write */, fd, []safemem.Block{src}, offset)
}

// iovecsSyscall reads into iovs if sysno is SYS_READV, or writes from iovs if
// sysno is SYS_WRITEV. If offset is not -1, the I/O is at that offset.
func iovecsSyscall(sysno uintptr, fd int32, iovs []unix.Iovec, offset int64, flags uint32) (uintptr, unix.Errno) {
	if flags != 0 {
		return 0, unix.EOPNOTSUPP
	}
	if sysno != unix.SYS_READV && sysno != unix.SYS_WRITEV {
		return 0, unix.ENOSYS
	}
	blocks := make([]safemem.Block, len(iovs))
	for i, iov := range iovs {
		blocks[i] = safemem.BlockFromUnsafePointer(unsafe.Pointer(iov.Base), int(iov.Len))
	}
	return bounced(sysno == unix.SYS_WRITEV, fd, blocks, offset)
}

// bounced reads into blocks, or writes from blocks, through a buffer. Each
// round is one host system call for at most bounceSize bytes. A round that
// moves fewer bytes than it asked for is the last one.
func bounced(write bool, fd int32, blocks []safemem.Block, offset int64) (uintptr, unix.Errno) {
	bp := bouncePool.Get().(*[]byte)
	defer bouncePool.Put(bp)
	buf := *bp
	var total uintptr
	for len(blocks) > 0 {
		// want is the count of bytes of this round.
		want := 0
		fault := false
		for i := 0; i < len(blocks) && want < len(buf); i++ {
			n := blocks[i].Len()
			if n > len(buf)-want {
				n = len(buf) - want
			}
			if write {
				m, err := safemem.Copy(safemem.BlockFromSafeSlice(buf[want:want+n]), blocks[i])
				want += m
				if err != nil {
					fault = true
					break
				}
				continue
			}
			want += n
		}
		if want == 0 {
			if fault && total == 0 {
				return 0, unix.EFAULT
			}
			return total, 0
		}
		var (
			n   int
			err error
		)
		cur := offset
		if offset != -1 {
			cur = offset + int64(total)
		}
		switch {
		case write && offset == -1:
			n, err = unix.Write(int(fd), buf[:want])
		case write:
			n, err = unix.Pwrite(int(fd), buf[:want], cur)
		case offset == -1:
			n, err = unix.Read(int(fd), buf[:want])
		default:
			n, err = unix.Pread(int(fd), buf[:want], cur)
		}
		if err != nil {
			if total > 0 {
				return total, 0
			}
			return 0, err.(unix.Errno)
		}
		if !write {
			for done := 0; done < n; {
				m, err := safemem.Copy(blocks[0], safemem.BlockFromSafeSlice(buf[done:n]))
				done += m
				if err != nil {
					if total == 0 && done == 0 {
						return 0, unix.EFAULT
					}
					return total + uintptr(done), 0
				}
				blocks[0] = blocks[0].DropFirst(m)
				if blocks[0].Len() == 0 {
					blocks = blocks[1:]
				}
			}
		} else {
			for left := n; left > 0; {
				m := blocks[0].Len()
				if m > left {
					m = left
				}
				blocks[0] = blocks[0].DropFirst(m)
				left -= m
				if blocks[0].Len() == 0 {
					blocks = blocks[1:]
				}
			}
		}
		total += uintptr(n)
		if n < want || fault {
			break
		}
		for len(blocks) > 0 && blocks[0].Len() == 0 {
			blocks = blocks[1:]
		}
	}
	return total, 0
}
