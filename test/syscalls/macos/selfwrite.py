#!/usr/bin/env python3
# Copyright 2026 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Write to a file from a mapping of the same file.

Run this program in a container whose root has the default overlay. On
macOS, a host write whose source is a shared mapping of a page that the
write changes does not return, and the process cannot end. The Sentry must
thus not give such memory to a host write or read. If this program prints
its last line, the Sentry does not.
"""
import mmap
import os

fd = os.open("/root/selfwrite.bin", os.O_RDWR | os.O_CREAT, 0o600)
size = 8 << 20
os.ftruncate(fd, size)
m = mmap.mmap(fd, size)
for i in range(0, size, 4096):
    m[i] = i >> 12 & 0xff
mv = memoryview(m)
L = 512 << 10
calls = 0
# The source and the destination next to each other.
for s in (0x1000, 0x2000, 0x3000, 0x4000, 0x5000, 0x6000, 0x7000, 0x8000):
    want = bytes(mv[s:s + L])
    assert os.pwrite(fd, mv[s:s + L], s + L) == L
    assert bytes(mv[s + L:s + 2 * L]) == want
    calls += 1
# The destination over the source, and equal to the source.
for s in (0x100000, 0x201000, 0x302000, 0x403000):
    assert os.pwrite(fd, mv[s:s + L], s + L // 2) == L
    assert os.pwrite(fd, mv[s:s + L], s) == L
    calls += 2
# A read into the mapping.
os.lseek(fd, 0x500000, 0)
assert os.readv(fd, [mv[0x503000:0x503000 + L]]) == L
os.unlink("/root/selfwrite.bin")
print("selfwrite ok:", calls + 1, "calls")
