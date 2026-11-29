"""
ffmpeg_streaming.process
~~~~~~~~~~~~

Run FFmpeg commands and monitor FFmpeg


:copyright: (c) 2020 by Amin Yazdanpanah.
:website: https://www.aminyazdanpanah.com
:email: contact@aminyazdanpanah.com
:license: MIT, see LICENSE for more details.
"""

import os
import shlex
import signal
import subprocess
import threading
import logging
import time

from ffmpeg_streaming._hls_helper import HLSKeyInfoFile
from ffmpeg_streaming._utiles import get_time, time_left


def _p_open(commands, **options):
    """
    @TODO: add documentation
    """
    logging.info("ffmpeg running command: {}".format(commands))
    if os.name == 'nt':
        # Own process group so a timeout can terminate ffmpeg and its children.
        options.setdefault('creationflags', subprocess.CREATE_NEW_PROCESS_GROUP)
    else:
        options.setdefault('start_new_session', True)
    try:
        return subprocess.Popen(shlex.split(commands), **options)
    except OSError as exc:
        logging.error("Failed to start ffmpeg: {}".format(exc))
        raise RuntimeError('ffmpeg failed to execute command: ', str(exc))


def _terminate_tree(process) -> None:
    """
    Terminate ``process`` and any children it spawned (wrapper scripts such as
    a fake ffmpeg batch file spawn the real work as a child).
    """
    if process.poll() is not None:
        # Reap an already-finished child so it does not linger as a zombie.
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            pass
        return

    if os.name == 'nt':
        try:
            subprocess.run(
                ['taskkill', '/F', '/T', '/PID', str(process.pid)],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=15,
            )
        except (OSError, subprocess.SubprocessError):
            pass
    else:
        # The child was started in its own session (see ``_p_open``), so the
        # whole process group can be signalled at once.
        try:
            os.killpg(os.getpgid(process.pid), signal.SIGTERM)
        except OSError:
            pass

    if process.poll() is None:
        try:
            process.terminate()
        except OSError:
            pass

    try:
        process.wait(timeout=10)
    except subprocess.TimeoutExpired:
        if os.name != 'nt':
            try:
                os.killpg(os.getpgid(process.pid), signal.SIGKILL)
            except OSError:
                pass
        try:
            process.kill()
        except OSError:
            pass
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            logging.error("ffmpeg process did not exit after being killed")


class Process(object):
    # Kept for backwards compatibility; every instance stores its own values so
    # that concurrent packaging tasks never read each other's output.
    out = None
    err = None

    def __init__(self, media, commands: str, monitor: callable = None, **options):
        """
        @TODO: add documentation
        """
        self.is_monitor = False
        self.input = options.pop('input', None)
        self.timeout = options.pop('timeout', None)
        self.out = None
        self.err = None
        self._thread_error = None
        default_proc_opts = {
            'stdin': None,
            'stdout': subprocess.PIPE,
            'stderr': subprocess.STDOUT,
            'universal_newlines': False
        }
        default_proc_opts.update(options)
        options.update(default_proc_opts)
        if callable(monitor) or isinstance(getattr(media, 'key_rotation', None), HLSKeyInfoFile):
            self.is_monitor = True
            options.update({
                'stdin': subprocess.PIPE,
                'universal_newlines': True
            })

        self.process = _p_open(commands, **options)
        self.media = media
        self.monitor = monitor

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_val, exc_tb):
        _terminate_tree(self.process)

    def _monitor(self):
        """
        @TODO: add documentation
        """
        duration = 1
        _time = 0
        log = []
        start_time = time.time()

        try:
            while True:
                line = self.process.stdout.readline().strip()
                if line == '' and self.process.poll() is not None:
                    break

                if line != '':
                    log += [line]

                key_rotation = getattr(self.media, 'key_rotation', None)
                if isinstance(key_rotation, HLSKeyInfoFile):
                    key_rotation.rotate_key(line)

                if callable(self.monitor):
                    duration = get_time('Duration: ', line, duration)
                    _time = get_time('time=', line, _time)
                    self.monitor(line, duration, _time, time_left(start_time, _time, duration), self.process)
        except BaseException as exc:  # surface callback/stream errors to the caller
            self._thread_error = exc
            logging.exception("Error while monitoring ffmpeg output")
            _terminate_tree(self.process)
        finally:
            self.out = log

    def _thread_mon(self):
        """
        @TODO: add documentation
        """
        thread = threading.Thread(target=self._monitor)
        thread.start()

        thread.join(self.timeout)
        if thread.is_alive():
            _terminate_tree(self.process)
            thread.join(10)
            if thread.is_alive():
                logging.error("monitor thread did not stop after ffmpeg was terminated")
            error = 'Timeout! exceeded the timeout of {} seconds.'.format(str(self.timeout))
            logging.error(error)
            raise RuntimeError(error)

        if self._thread_error is not None:
            raise RuntimeError('ffmpeg failed to execute command: {}'.format(self._thread_error))

    def _failure_message(self):
        if self.err:
            return str(self.err)
        if self.out:
            return str(self.out)
        return 'ffmpeg was terminated with exit code {}'.format(self.process.returncode)

    def run(self):
        """
        @TODO: add documentation
        """
        if self.is_monitor:
            self._thread_mon()
        else:
            try:
                self.out, self.err = self.process.communicate(self.input, self.timeout)
            except subprocess.TimeoutExpired:
                _terminate_tree(self.process)
                self.out, self.err = self.process.communicate()
                error = 'Timeout! exceeded the timeout of {} seconds.'.format(str(self.timeout))
                logging.error(error)
                raise RuntimeError(error)

        # A monitor callback may stop reading before ffmpeg exits; make sure no
        # orphan process is left behind and that the exit status is meaningful.
        if self.process.poll() is None:
            _terminate_tree(self.process)

        if self.process.poll():
            error = self._failure_message()
            logging.error('ffmpeg failed to execute command: {}'.format(error))
            raise RuntimeError('ffmpeg failed to execute command: ', error)

        logging.info("ffmpeg executed command successfully")

        return self.out, self.err
