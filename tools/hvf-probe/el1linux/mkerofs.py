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
"""Makes an EROFS image from a directory or from a tar file.

The image has no compression: each file is a sequence of full blocks
("flat plain" layout) and each inode has the extended form. The Sentry can
mount such an image as the root file system of a container, with no gofer.

Usage: mkerofs.py SOURCE IMAGE
SOURCE is a directory, or a tar file (for example from `docker export`).
"""

import os
import stat
import struct
import sys
import tarfile

BLOCK = 4096
MAGIC = 0xE0F5E1E2
FT = {stat.S_IFREG: 1, stat.S_IFDIR: 2, stat.S_IFCHR: 3, stat.S_IFBLK: 4,
      stat.S_IFIFO: 5, stat.S_IFSOCK: 6, stat.S_IFLNK: 7}


class Node:
    def __init__(self, mode, uid=0, gid=0, mtime=0, data=b""):
        self.mode, self.uid, self.gid, self.mtime = mode, uid, gid, int(mtime)
        self.data = data          # bytes, or a function that returns bytes
        self.size = 0
        self.children = {}        # name (bytes) -> Node, for a directory
        self.nid = None
        self.block = 0
        self.nlink = 1


def new_dir(mode=0o755):
    return Node(stat.S_IFDIR | mode)


def from_directory(path):
    def load(p):
        st = os.lstat(p)
        kind = stat.S_IFMT(st.st_mode)
        if kind not in FT or kind in (stat.S_IFCHR, stat.S_IFBLK, stat.S_IFSOCK):
            return None
        n = Node(st.st_mode, 0, 0, st.st_mtime)
        if kind == stat.S_IFLNK:
            n.data = os.readlink(p).encode()
        elif kind == stat.S_IFREG:
            n.data = lambda: open(p, "rb").read()
        elif kind == stat.S_IFDIR:
            for name in os.listdir(p):
                c = load(os.path.join(p, name))
                if c:
                    n.children[name.encode()] = c
        return n
    return load(path)


def from_tar(path):
    root = new_dir()
    tar = tarfile.open(path)

    def walk(parts, make):
        n = root
        for part in parts:
            c = n.children.get(part)
            if c is None or not stat.S_ISDIR(c.mode):
                if not make:
                    return None
                c = n.children[part] = new_dir()
            n = c
        return n

    for m in tar:
        parts = [p.encode() for p in m.name.split("/") if p not in ("", ".")]
        if not parts:
            continue
        parent = walk(parts[:-1], True)
        if m.isdir():
            old = parent.children.get(parts[-1])
            n = Node(stat.S_IFDIR | m.mode, m.uid, m.gid, m.mtime)
            if old is not None and stat.S_ISDIR(old.mode):
                n.children = old.children
        elif m.issym():
            n = Node(stat.S_IFLNK | 0o777, m.uid, m.gid, m.mtime, m.linkname.encode())
        elif m.islnk():
            target = [p.encode() for p in m.linkname.split("/") if p not in ("", ".")]
            d = walk(target[:-1], False)
            n = d.children.get(target[-1]) if d else None
            if n is None:
                continue
        elif m.isreg():
            n = Node(stat.S_IFREG | m.mode, m.uid, m.gid, m.mtime, tar.extractfile(m).read())
        elif m.isfifo():
            n = Node(stat.S_IFIFO | m.mode, m.uid, m.gid, m.mtime)
        else:
            continue
        parent.children[parts[-1]] = n
    return root


def dir_blocks(node, parent):
    """Returns the directory data of node: blocks of entries and names."""
    entries = [(b".", node), (b"..", parent)] + list(node.children.items())
    entries.sort(key=lambda e: e[0])
    blocks, cur, used = [], [], 0
    for name, child in entries:
        need = 12 + len(name)
        if used + need > BLOCK:
            blocks.append(cur)
            cur, used = [], 0
        cur.append((name, child))
        used += need
    blocks.append(cur)
    out = b""
    for i, blk in enumerate(blocks):
        off = 12 * len(blk)
        head, names = b"", b""
        for name, child in blk:
            head += struct.pack("<QHBB", child.nid, off + len(names), FT[stat.S_IFMT(child.mode)], 0)
            names += name
        data = head + names
        if i + 1 < len(blocks):
            data += bytes(BLOCK - len(data))
        out += data
    return out


def main():
    source, image = sys.argv[1:3]
    root = from_directory(source) if os.path.isdir(source) else from_tar(source)

    # Give each inode a number. An extended inode has 64 bytes, and the
    # number of an inode is its offset in the metadata area divided by 32.
    nodes, seen = [], set()

    def number(n):
        if id(n) in seen:
            n.nlink += 1
            return
        seen.add(id(n))
        n.nid = 2 * len(nodes)
        nodes.append(n)
        for name in sorted(n.children):
            number(n.children[name])
    number(root)
    for n in nodes:
        if stat.S_ISDIR(n.mode):
            n.nlink = 2 + sum(1 for c in n.children.values() if stat.S_ISDIR(c.mode))

    meta_blocks = (len(nodes) * 64 + BLOCK - 1) // BLOCK
    meta_addr = 1
    next_block = meta_addr + meta_blocks

    with open(image, "wb") as f:
        def place(n, parent):
            nonlocal next_block
            if stat.S_ISDIR(n.mode):
                data = dir_blocks(n, parent)
            else:
                data = n.data() if callable(n.data) else n.data
            n.size = len(data)
            if data:
                n.block = next_block
                f.seek(next_block * BLOCK)
                f.write(data)
                next_block += (len(data) + BLOCK - 1) // BLOCK
            n.data = None
        placed = set()

        def place_all(n, parent):
            if id(n) in placed:
                return
            placed.add(id(n))
            place(n, parent)
            for name in sorted(n.children):
                place_all(n.children[name], n)
        place_all(root, root)

        f.seek(meta_addr * BLOCK)
        for i, n in enumerate(nodes):
            # Format 1: extended inode, flat plain data.
            f.write(struct.pack("<HHHHQIIIIQII16x", 1, 0, n.mode, 0, n.size, n.block,
                                i + 1, n.uid, n.gid, n.mtime, 0, n.nlink))
        f.seek(1024)
        f.write(struct.pack("<IIIBBHQQIIII16s16sIHHH38x", MAGIC, 0, 0, 12, 0, root.nid,
                            len(nodes), 0, 0, next_block, meta_addr, 0, bytes(16),
                            b"el1linux", 0, 0, 0, 0))
        f.truncate(next_block * BLOCK)
    print("%s: %d inodes, %d blocks" % (image, len(nodes), next_block))


if __name__ == "__main__":
    main()
