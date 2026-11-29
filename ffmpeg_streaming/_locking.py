"""
ffmpeg_streaming.locking
~~~~~~~~~~~~

A small cross-process lock that guards an output directory.

Only one packaging task may write into an output directory at a time.  The
lock is implemented with an exclusively-created lock file inside the directory
so that two Python processes targeting the same directory cannot silently
overwrite each other.  The directory must be writable anyway (that is where
the playlists go), so no extra permission is required.

A process-local registry is used in addition to the file lock because Windows
file locking semantics are not guaranteed to conflict between two handles owned
by the same process (two threads of the same process must still fail fast).

:copyright: (c) 2020 by Amin Yazdanpanah.
:website: https://www.aminyazdanpanah.com
:email: contact@aminyazdanpanah.com
:license: MIT, see LICENSE for more details.
"""
import ctypes
import errno
import os
import threading
import time
import uuid

LOCK_FILE_NAME = '.ffmpeg_streaming.lock'
LOCK_TOKEN_GRACE_SECONDS = 5

_LOCAL_LOCKS_GUARD = threading.Lock()
_LOCAL_LOCKS = {}


def _local_lock_for(key: str) -> threading.Lock:
    with _LOCAL_LOCKS_GUARD:
        lock = _LOCAL_LOCKS.get(key)
        if lock is None:
            lock = threading.Lock()
            _LOCAL_LOCKS[key] = lock
        return lock


def _pid_is_alive(pid: int) -> bool:
    """
    Best-effort check whether ``pid`` still belongs to a running process.
    """
    if pid <= 0:
        return False

    if os.name == 'nt':
        try:
            process_query_limited_information = 0x1000
            kernel32 = ctypes.windll.kernel32
            handle = kernel32.OpenProcess(process_query_limited_information, False, pid)
            if handle:
                kernel32.CloseHandle(handle)
                return True

            # ERROR_ACCESS_DENIED means the process exists but cannot be opened.
            return kernel32.GetLastError() == 5
        except Exception:
            # If the platform refuses to tell us, assume the lock is live.
            return True

    try:
        os.kill(pid, 0)
    except OSError as exc:
        return exc.errno == errno.EPERM
    return True


def _read_token(path: str):
    try:
        with open(path, 'r', encoding='ascii', errors='ignore') as lock_file:
            token = lock_file.read().strip()
    except OSError:
        return None

    return token or None


def _split_token(token):
    if token is None:
        return None, None

    pid_part = token.split(':', 1)[0]
    try:
        return int(pid_part), token
    except ValueError:
        return None, token


class OutputPathLock(object):
    """
    Non-blocking exclusive lock for an output directory.

    ``acquire`` raises :class:`RuntimeError` when another task (thread or
    process) currently owns the path.  ``release`` is idempotent.
    """

    def __init__(self, directory: str):
        self.path = os.path.abspath(directory)
        self.lock_path = os.path.join(self.path, LOCK_FILE_NAME)
        self._local_lock = _local_lock_for(os.path.normcase(self.path))
        self._local_held = False
        self._held = False
        self._token = None

    def acquire(self):
        if not self._local_lock.acquire(False):
            raise RuntimeError(
                "Another packaging task is already writing to '{}'".format(self.path)
            )
        self._local_held = True

        try:
            os.makedirs(self.path, exist_ok=True)

            for attempt in range(2):
                try:
                    fd = os.open(self.lock_path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
                except FileExistsError:
                    if attempt == 0 and self._remove_stale_lock():
                        continue
                    raise RuntimeError(
                        "Another packaging task is already writing to '{}' "
                        "(lock file: '{}')".format(self.path, self.lock_path)
                    )

                token = '{}:{}'.format(os.getpid(), uuid.uuid4().hex)
                try:
                    os.write(fd, token.encode('ascii'))
                finally:
                    os.close(fd)

                self._token = token
                self._held = True
                return self
        except BaseException:
            self._release_local()
            raise

        raise RuntimeError("Unable to acquire the output lock for '{}'".format(self.path))

    def _remove_stale_lock(self) -> bool:
        """
        Remove a lock file whose owner is no longer running.

        The stale file is first atomically renamed aside, so a fresh lock
        created by another process between the liveness check and the removal
        can never be deleted by mistake.
        """
        token = _read_token(self.lock_path)
        pid, token = _split_token(token)

        if token is None:
            # A lock file that is empty or unparsable was most likely left by a
            # process killed between creating and writing it.  Give a live
            # creator a few seconds to finish writing before treating it as
            # stale.
            try:
                age = time.time() - os.path.getmtime(self.lock_path)
            except OSError:
                return False
            if age < LOCK_TOKEN_GRACE_SECONDS:
                return False
        elif pid is None or pid == os.getpid() or _pid_is_alive(pid):
            return False

        quarantine = '{}.stale-{}'.format(self.lock_path, uuid.uuid4().hex)
        try:
            os.rename(self.lock_path, quarantine)
        except OSError:
            return False

        try:
            if _read_token(quarantine) == token:
                os.remove(quarantine)
                return True

            # Somebody replaced the stale lock in the meantime; put it back.
            try:
                os.rename(quarantine, self.lock_path)
            except OSError:
                pass
            return False
        except OSError:
            return False
        finally:
            try:
                os.remove(quarantine)
            except OSError:
                pass

    def _release_local(self):
        if self._local_held:
            self._local_held = False
            self._local_lock.release()

    def release(self):
        if not self._held:
            self._release_local()
            return

        self._held = False
        try:
            if _read_token(self.lock_path) == self._token:
                os.remove(self.lock_path)
        except OSError:
            pass
        finally:
            self._release_local()

    def __enter__(self):
        return self.acquire()

    def __exit__(self, exc_type, exc_val, exc_tb):
        self.release()


__all__ = ['OutputPathLock']
