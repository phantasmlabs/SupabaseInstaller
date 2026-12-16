"""Bounded streaming format for detached PG17 volumes. No archive links or metadata."""
import os
import stat
import struct
import sys

mode, root = sys.argv[1:]
os.chdir(root)
header = struct.Struct("!HQ")
src, dst = sys.stdin.buffer, sys.stdout.buffer


def require(ok):
    if not ok:
        raise ValueError("invalid detached replica")


def copy(source, target, n):
    while n:
        chunk = source.read(min(n, 256 * 1024))
        require(chunk)
        target.write(chunk)
        n -= len(chunk)


def check():
    with open("PG_VERSION", "rb") as f:
        require(f.read(4) == b"17\n")
    require(os.path.isfile("global/pg_control") and not os.listdir("pg_tblspc"))
    require(not any(os.path.lexists(p) for p in ("postmaster.pid", "recovery.signal")))


def emit(parent):
    with os.scandir(parent or ".") as entries:
        for entry in entries:
            path = os.path.join(parent, entry.name)
            name = os.fsencode(path)
            st = entry.stat(follow_symlinks=False)
            require(len(name) <= 4096 and st.st_dev == os.stat(".").st_dev)
            if stat.S_ISDIR(st.st_mode):
                dst.write(header.pack(len(name), 0) + name)
                emit(path)
            else:
                require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1)
                with open(path, "rb", opener=lambda p, flags: os.open(p, flags | os.O_NOFOLLOW)) as f:
                    require(os.fstat(f.fileno()).st_ino == st.st_ino)
                    dst.write(header.pack(len(name), st.st_size + 1) + name)
                    copy(f, dst, st.st_size)


if mode == "export":
    check()
    emit("")
    dst.write(header.pack(0, 0))
else:
    require(mode == "import" and not os.listdir("."))
    os.umask(0o077)
    while True:
        length, size = header.unpack(src.read(header.size))
        if length == 0:
            require(size == 0 and not src.read(1))
            break
        require(length <= 4096)
        name = src.read(length)
        require(len(name) == length and not any(p in (b"", b".", b"..") for p in name.split(b"/")))
        if size == 0:
            os.mkdir(name, 0o700)
        else:
            with open(name, "xb") as f:
                copy(src, f, size - 1)
    check()
