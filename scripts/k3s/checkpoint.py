"""Private, single-operation journal for local K3s changes.

The digest detects corruption, not authorization. Always compare the recorded
identity to the live cluster and request before performing any side effects.
"""
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import stat
import secrets
import time


_RECORD = "checkpoint.json"
_PENDING = ".checkpoint.tmp"
_LEADER = "controller.lock"
_LIMIT = 8 * 1024 * 1024
_FIXED = ("operation", "identity", "name", "namespace", "plan", "before")


def _encode(value):
    try:
        return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
    except (TypeError, RecursionError) as error:
        raise ValueError("unsupported checkpoint data") from error


def _record(data):
    if not isinstance(data, dict) or not data:
        raise ValueError("expected a nonempty checkpoint object")
    return _encode({"version": 1, "data": data, "sha256": hashlib.sha256(_encode(data)).hexdigest()}) + b"\n"


def _binding(data):
    return _encode({key: data[key] for key in _FIXED if key in data})


def _private_file(info):
    if (not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600
            or info.st_nlink != 1 or info.st_uid != os.geteuid()):
        raise ValueError("expected an owner-only 0600 checkpoint file")


class _Journal:
    def __init__(self, path, fd):
        self.path = path
        self.fd = fd
        self.leader_fd = None
        self.leader_epoch = None

    def controller_pin(self):
        """Prove that the very same local controller is still waiting for this transaction."""
        self._check()
        if self.leader_epoch is None:
            return None
        fd = self.leader_fd
        _private_file(os.fstat(fd))
        if not os.path.samestat(os.fstat(fd), os.stat(_LEADER, dir_fd=self.fd, follow_symlinks=False)):
            raise ValueError("controller lock replaced")
        try:
            fcntl.flock(fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError:
            if self.leader_epoch == os.pread(fd, 65, 0) and len(self.leader_epoch) == 64:
                return self.leader_epoch.decode("ascii")
        raise ValueError("controller stopped or replaced")

    def _check(self):
        if self.fd is None:
            raise ValueError("checkpoint lock is no longer held")
        info = os.fstat(self.fd)
        if (info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700
                or not os.path.samestat(info, self.path.lstat())):
            raise ValueError("expected a private, unchanged 0700 state directory")

    def read(self):
        self._check()
        try:
            fd = os.open(_RECORD, os.O_NOFOLLOW | os.O_RDONLY | os.O_NONBLOCK, dir_fd=self.fd)
        except FileNotFoundError:
            return None
        with os.fdopen(fd, "rb") as stream:
            _private_file(os.fstat(fd))
            raw = stream.read(_LIMIT + 1)
        if len(raw) > _LIMIT:
            raise ValueError("oversized checkpoint")
        try:
            data = json.loads(raw)["data"]
        except (KeyError, TypeError, RecursionError, ValueError) as error:
            raise ValueError("invalid checkpoint") from error
        if raw != _record(data):
            raise ValueError("checkpoint integrity check failed")
        return data

    def write(self, data):
        if getattr(self, "preview", False):
            raise ValueError("read-only runtime preview")
        raw = _record(data)
        if len(raw) > _LIMIT:
            raise ValueError("oversized checkpoint")
        if json.loads(raw)["data"] != data:
            raise ValueError("expected lossless JSON checkpoint data")
        previous = self.read()
        if previous is not None and _binding(previous) != _binding(data):
            raise ValueError("cannot replace an operation, its plan or original state")
        fd = os.open(_PENDING, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=self.fd)
        try:
            with os.fdopen(fd, "wb") as out:
                os.fchmod(fd, 0o600)
                out.write(raw)
                out.flush()
                os.fsync(fd)
            self._check()
            os.replace(_PENDING, _RECORD, src_dir_fd=self.fd, dst_dir_fd=self.fd)
        except BaseException:
            os.unlink(_PENDING, dir_fd=self.fd)
            raise
        os.fsync(self.fd)


@contextmanager
def locked(path, *, blocking=False, reader_journal=False, runtime=False):
    """Lock one private directory without waiting by default. Its parent must already exist."""
    path = Path(path).absolute()
    try:
        path.mkdir(mode=0o700)
    except FileExistsError:
        pass
    else:
        parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(parent)
        finally:
            os.close(parent)
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    state = _Journal(path, fd)
    try:
        until = time.monotonic() + (8 if runtime else 0)
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | (0 if blocking else fcntl.LOCK_NB))
                break
            except BlockingIOError as error:
                if time.monotonic() >= until:
                    raise RuntimeBusy("another operation holds the checkpoint lock") from error
                time.sleep(.05)
        state._check()
        names = set(os.listdir(fd))
        if reader_journal and _LEADER in names:
            state.leader_fd = os.open(_LEADER, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
            _private_file(os.fstat(state.leader_fd))
            try:
                fcntl.flock(state.leader_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as error:
                if not runtime:
                    raise RuntimeBusy("a controller owns this journal") from error
                state.leader_epoch = os.pread(state.leader_fd, 65, 0)
                state.controller_pin()
            names.remove(_LEADER)
        if reader_journal and "readers" in names:
            child=os.stat("readers",dir_fd=fd,follow_symlinks=False)
            if stat.S_ISDIR(child.st_mode) and child.st_uid==os.geteuid() and stat.S_IMODE(child.st_mode)==0o700:
                names.remove("readers")
        if names - {_RECORD, _PENDING}:
            raise ValueError("use a dedicated directory for each operation")
        # A process may have died after flushing but before atomic replacement.
        # Only the renamed record committed; never promote a temporary file.
        if _PENDING in names:
            _private_file(os.stat(_PENDING, dir_fd=fd, follow_symlinks=False))
            os.unlink(_PENDING, dir_fd=fd)
        yield state
    finally:
        state.fd = None
        if state.leader_fd is not None:
            os.close(state.leader_fd)
        os.close(fd)


@contextmanager
def controller(path):
    """Keep the leadership lock for life. Hold the directory lease only during a tick."""
    with locked(path, reader_journal=True) as state:
        if state.leader_fd is None:
            state.leader_fd = os.open(_LEADER, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                                      0o600, dir_fd=state.fd)
            fcntl.flock(state.leader_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        fd = state.leader_fd
        _private_file(os.fstat(fd))
        epoch = secrets.token_hex(32).encode()
        if os.pwrite(fd, epoch, 0) != len(epoch):
            raise OSError("incomplete controller epoch")
        os.ftruncate(fd, len(epoch))
        os.fsync(fd)
        os.fsync(state.fd)
        state.epoch = epoch
        fcntl.flock(state.fd, fcntl.LOCK_UN)
        yield state


@contextmanager
def controller_tick(state):
    # A separate file description per thread prevents a reader tick from
    # unlocking an in-flight election. A release never steals an existing tick.
    state._check()
    fd = os.open(state.path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise RuntimeBusy("runtime maintenance") from error
        leader = os.fstat(state.leader_fd)
        _private_file(leader)
        if (not os.path.samestat(os.fstat(fd), os.fstat(state.fd))
                or not os.path.samestat(leader, os.stat(_LEADER, dir_fd=fd, follow_symlinks=False))
                or os.pread(state.leader_fd, 65, 0) != state.epoch):
            raise ValueError("controller binding changed")
        root = state.read() or {}
        if unresolved(root):
            raise ValueError("runtime state needs reconciliation")
        yield
    finally:
        os.close(fd)


def unresolved(root):
    return (root.get("runtimeScaling") or root.get("runtimeMaintenance")
            or root.get("runtimeRelease",{}).get("phase") not in (None,"complete","reverted"))

def snapshot(path):
    """Read the last committed record without waiting for an ongoing rollout."""
    path = Path(path).absolute()
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        return _Journal(path, fd).read()
    finally:
        os.close(fd)


class RuntimeBusy(ValueError):
    """Only the nonblocking runtime lease was busy. No data was accessed under it."""


@contextmanager
def runtime_preview(path):
    """Read-only planning never pauses elections or renews the controller."""
    with runtime_reader(path):
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        state = _Journal(Path(path),fd)
        state.preview = True
        try:
            state._check()
            if _LEADER in os.listdir(fd):
                state.leader_fd = os.open(_LEADER, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
                _private_file(os.fstat(state.leader_fd))
                try:
                    fcntl.flock(state.leader_fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
                except BlockingIOError:
                    state.leader_epoch = os.pread(state.leader_fd, 65, 0)
                    state.controller_pin()
                else:
                    fcntl.flock(state.leader_fd, fcntl.LOCK_UN)
            yield state
        finally:
            if state.leader_fd is not None:
                os.close(state.leader_fd)
            state.fd = None
            os.close(fd)


@contextmanager
def runtime_reader(path):
    """Backup and placement hold a shared lease against the upgrade writer."""
    path = Path(path).absolute()
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        journal = _Journal(path, fd)
        try:
            fcntl.flock(fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise RuntimeBusy("runtime operation in progress") from error
        root = journal.read() or {}
        ha = root.get("evolution", {}).get("ha", root)
        if unresolved(root):
            raise ValueError("runtime state needs reconciliation")
        if "realtimePair" in ha and ha["realtimePair"]["phase"] not in ("maintenance","paired"):
            raise ValueError("Realtime handoff needs reconciliation")
        yield
    finally:
        os.close(fd)
