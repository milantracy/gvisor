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

// filewrite-hang: a write to a file from a shared mapping of the same file
// does not return on macOS, if one page is in the source and in the range
// that the write changes.
//
// WARNING: in the mode "samepage" this program does not end, and SIGKILL
// does not remove its process. The process stays, with no memory and no CPU
// use, until the Mac starts again. Seen on macOS 26.6.2 (25G83), Apple M2
// Max, APFS.
//
// The program needs no Hypervisor.framework and no entitlement.
//
// Usage: filewrite-hang samepage|near|disjoint [FILE]
//   samepage: the last 16 KiB page of the source is the first page of the
//     destination. No byte is in the two ranges. Does not return.
//   near: 64 KiB between the source and the destination. Returns.
//   disjoint: the destination is in the other half of the file. Returns.

#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#define FILE_SIZE (64 << 20)
#define LEN (512 << 10)

int main(int argc, char** argv) {
  if (argc < 2 || (strcmp(argv[1], "samepage") != 0 && strcmp(argv[1], "near") != 0 && strcmp(argv[1], "disjoint") != 0)) {
    fprintf(stderr, "usage: %s samepage|near|disjoint [FILE]\n", argv[0]);
    return 1;
  }
  const char* mode = argv[1];
  const char* path = argc > 2 ? argv[2] : "filewrite-hang.tmp";
  int fd = open(path, O_RDWR | O_CREAT | O_TRUNC, 0600);
  if (fd < 0 || ftruncate(fd, FILE_SIZE) != 0) {
    perror(path);
    return 1;
  }
  unlink(path);
  char* map = mmap(NULL, FILE_SIZE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
  if (map == MAP_FAILED) {
    perror("mmap");
    return 1;
  }
  // The source starts 4 KiB after a 16 KiB boundary, so it ends 4 KiB
  // after one too.
  off_t src = 0x101000;
  off_t dst = src + LEN;
  if (strcmp(mode, "near") == 0) dst += 0x10000;
  if (strcmp(mode, "disjoint") == 0) dst += FILE_SIZE / 2;
  printf("%s: pwrite(fd, map + %#llx, %#x, %#llx)\n", mode, (long long)src, LEN, (long long)dst);
  fflush(stdout);
  ssize_t n = pwrite(fd, map + src, LEN, dst);
  printf("pwrite returned %zd\n", n);
  return 0;
}
