"""
ffmpeg_streaming.media
~~~~~~~~~~~~

Media object to build a stream objects


:copyright: (c) 2020 by Amin Yazdanpanah.
:website: https://www.aminyazdanpanah.com
:email: contact@aminyazdanpanah.com
:license: MIT, see LICENSE for more details.
"""
import abc
import os
import shutil
import tempfile
import atexit
import asyncio
import copy

from ._clouds import CloudManager
from ._command_builder import command_builder
from ._format import Format
from ._hls_helper import HLSKeyInfoFile, HLSMasterPlaylist
from ._locking import OutputPathLock
from ._process import Process
from ._reperesentation import Representation, AutoRep
from ._utiles import mkdir, rm, get_path_info
from .ffprobe import FFProbe


class Save(abc.ABC):
    def __init__(self, media, _format: Format, **options):
        """
        @TODO: add documentation
        """
        atexit.register(self.finish_up)

        self.output_ = ''
        self.key = None
        self.media = media
        self.format = _format
        self.options = options
        self.pipe = None
        self.output_temp = False
        self._output_lock = None
        self._run_attempted = False
        self._session_active = False
        self._finish_up_done = False

    def finish_up(self):
        """
        @TODO: add documentation
        """
        if not self._session_active:
            self.cleanup_session()

        if self._finish_up_done:
            return
        self._finish_up_done = True

        if self.media.input_temp:
            rm(self.media.input)
        if self.output_temp:
            self.clouds.transfer('upload_directory', os.path.dirname(self.output_))
            if self.output:
                shutil.move(os.path.dirname(self.output_), os.path.dirname(str(self.output)))
            else:
                shutil.rmtree(os.path.dirname(str(self.output_)), ignore_errors=True)

    def cleanup_session(self):
        """
        Per-run cleanup hook.  It must be safe to call more than once and it
        must only touch resources owned by this task.
        """
        pass

    def cleanup_failed_run(self):
        """
        Cleanup hook for a run that did not complete.  It runs while the
        output lock is still held, so no other task can race with it.
        """
        self.cleanup_session()

    def cleanup_success(self):
        """
        Cleanup hook for a run that completed.  Runs while the output lock is
        still held.
        """
        self.cleanup_session()

    def prepare_output(self):
        """
        Per-run preparation hook, executed after the output lock is acquired
        and before any playlist is written.
        """
        pass

    def _lock_directory(self) -> str:
        """
        The directory two packaging tasks must not share, or ``None`` when the
        format does not need output isolation.
        """
        return None

    def _acquire_output_lock(self) -> OutputPathLock:
        directory = self._lock_directory()
        if directory is None:
            return None
        lock = OutputPathLock(directory)
        lock.acquire()
        return lock

    def _release_output_lock(self):
        if self._output_lock is not None:
            try:
                self._output_lock.release()
            finally:
                self._output_lock = None

    @abc.abstractmethod
    def set_up(self):
        pass

    def __getattr__(self, name):
        def method(*args, **kwargs):
            if name in ['save', 'package']:
                self.output(*args, **kwargs)
            else:
                raise AttributeError("The object has no attribute {}".format(name))

        return method

    def output(self, output: str = None, clouds: CloudManager = None,
               run_command: bool = True, ffmpeg_bin: str = 'ffmpeg', monitor: callable = None, **options):
        """
        @TODO: add documentation
        """
        if output is None and clouds is None:
            self.output_ = self.media.input
        elif clouds is not None:
            self.output_temp = True
            setattr(self, 'clouds', clouds)
            setattr(self, 'output', output)
            if clouds.filename is None:
                clouds.filename = os.path.basename(output if output is not None else self.media.input)
            self.output_ = os.path.join(tempfile.mkdtemp(prefix='ffmpeg_streaming_'), clouds.filename)
        else:
            mkdir(os.path.dirname(output))
            self.output_ = output

        self._output_lock = None
        self._session_active = False
        self._run_attempted = False
        succeeded = False
        try:
            try:
                self._output_lock = self._acquire_output_lock()
            except BaseException:
                # Another task owns this directory.  Do not touch anything in
                # it, but still remove the temporary key info file this task
                # created for itself.
                self.cleanup_session()
                raise

            # A task that cannot take the directory lock must not touch any
            # file in that directory: cleanup is gated on owning the lock.
            self._session_active = True
            self.prepare_output()
            self.set_up()

            if run_command:
                self._run_attempted = True
                self.run(ffmpeg_bin, monitor, **options)
            succeeded = True
        finally:
            try:
                if self._session_active:
                    self._session_active = False
                    if not succeeded:
                        # Failed, timed out or was terminated: drop this run's
                        # half-written manifests and temporary key info file.
                        self.cleanup_failed_run()
                    elif self._run_attempted:
                        # A real run completed; only run-scoped temporaries go.
                        self.cleanup_success()
                    # With run_command=False nothing was packaged, so the key
                    # info file is kept for a manual ffmpeg invocation and is
                    # removed by ``finish_up`` at the latest.
            finally:
                self._release_output_lock()

    def probe(self, ffprobe_bin='ffprobe') -> FFProbe:
        """
        @TODO: add documentation
        """
        return FFProbe(self.media.input, ffprobe_bin)

    def _run(self, ffmpeg_bin, monitor: callable = None, **options):
        """
        @TODO: add documentation
        """
        with Process(self, command_builder(ffmpeg_bin, self), monitor, **options) as process:
            self.pipe, err = process.run()

    async def async_run(self, ffmpeg_bin, monitor: callable = None, **options):
        """
        @TODO: add documentation
        """
        self._run(ffmpeg_bin, monitor, **options)

    def run(self, ffmpeg_bin, monitor: callable = None, **options):
        """
        @TODO: add documentation
        """
        if async_run := options.pop('async_run', True):
            asyncio.run(self.async_run(ffmpeg_bin, monitor, **options))
        else:
            self._run(ffmpeg_bin, monitor, **options)


class Streaming(Save, abc.ABC):
    def __init__(self, media, _format: Format, **options):
        """
        @TODO: add documentation
        """
        self.reps = list
        super(Streaming, self).__init__(media, _format, **options)

    def representations(self, *reps: Representation):
        self.reps = list(reps)

    def auto_generate_representations(self, heights=None, bitrate=None, ffprobe_bin='ffprobe', include_original=True,
                                      ascending_sort=False):
        """
        @TODO: add documentation
        """
        probe = self.probe(ffprobe_bin)
        self.reps = AutoRep(probe.video_size, probe.bitrate, self.format, heights, bitrate, include_original)

        if ascending_sort:
            self.reps = sorted(self.reps, key=lambda rep: rep.bitrate.overall_)

    def add_filter(self, *_filter: str):
        """
        @TODO: add documentation
        """
        _filters = self.options.pop('filter_complex', None)
        _filters = (
            f'{_filters},' + ",".join(list(_filter))
            if _filters is not None
            else ",".join(list(_filter))
        )

        self.options.update({'filter_complex': _filters})

    def watermarking(self, path, _filter='overlay=10:10'):
        """
        @TODO: add documentation
        """
        self.media.inputs.input(path)
        self.add_filter(_filter)


class DASH(Streaming):
    def set_up(self):
        pass

    def generate_hls_playlist(self):
        self.options.update({'hls_playlist': 1})


class HLS(Streaming):
    KEY_INFO_FILE_PATH = None
    PERIODIC_RE_KEY_FLAG = 'periodic_rekey'
    MASTER_PLAYLIST_IS_SAVED = False

    # Artifacts produced for one output base name.  They are removed before a
    # run so that a re-run can never expose playlists/segments of an earlier
    # attempt.
    OUTPUT_ARTIFACT_EXTENSIONS = ('.m3u8', '.ts', '.m4s', '.mp4', '.vtt')

    def __init__(self, media, _format: Format, **options):
        self.KEY_INFO_FILE_PATH = None
        self.MASTER_PLAYLIST_IS_SAVED = False
        self._key_info_file = None
        self._master_playlist_path = None
        super(HLS, self).__init__(media, _format, **options)

    def _lock_directory(self) -> str:
        """
        HLS writes the master and per-representation playlists into one
        directory; two tasks targeting it concurrently would overwrite each
        other, so the directory is locked for the duration of a run.
        """
        if self.output_:
            return os.path.dirname(os.path.abspath(self.output_))

        # output() without a path derives "<input base>.m3u8" next to the
        # source file.
        if isinstance(self.media.input, str):
            return os.path.dirname(os.path.abspath(self.media.input))
        return None

    def _master_playlist_files(self):
        """
        Paths the master playlist of this task may occupy.

        ``HLSMasterPlaylist.generate`` derives it from the output path's base
        name, so ``stream.m3u8`` and an explicit ``output('stream')`` both map
        to ``<dir>/stream.m3u8``.
        """
        if not self.output_:
            return []
        dirname, name = get_path_info(self.output_)
        return [os.path.join(dirname, name + '.m3u8')]

    def set_up(self):
        """
        @TODO: add documentation
        """
        if not self.MASTER_PLAYLIST_IS_SAVED:
            self.save_master_playlist()

    def encryption(self, path: str, url: str, key_rotation_period: int = 0, needle: str = ".ts' for writing", length: int = 16):
        """
        @TODO: add documentation
        """
        try:
            key_rotation_period = int(key_rotation_period)
        except (TypeError, ValueError):
            raise ValueError("The key rotation period must be an integer.")

        # Re-configuring encryption replaces the previous key info file of this
        # task; do not leak the temporary file of the earlier configuration.
        if self._key_info_file is not None:
            self._key_info_file.cleanup()

        with tempfile.NamedTemporaryFile(mode='w', suffix='_py_ff_vi_st.tmp', delete=False) as key_info:
            self.KEY_INFO_FILE_PATH = key_info.name

        key_info_file = HLSKeyInfoFile(self.KEY_INFO_FILE_PATH, path, url, key_rotation_period, needle, length)
        self._key_info_file = key_info_file
        self.options.update({'hls_key_info_file': str(key_info_file)})

        if key_rotation_period > 0:
            setattr(self, 'key_rotation', key_info_file)
            self.flags(HLS.PERIODIC_RE_KEY_FLAG)
        else:
            # A previous configuration with rotation must not keep rotating.
            if 'key_rotation' in self.__dict__:
                delattr(self, 'key_rotation')

    def fragmented_mp4(self):
        """
        @TODO: add documentation
        """
        self.options.update({'hls_segment_type': 'fmp4'})

    def save_master_playlist(self, path=None):
        """
        @TODO: add documentation
        """
        if path is not None:
            self.MASTER_PLAYLIST_IS_SAVED = True
            self._master_playlist_path = path

        HLSMasterPlaylist.generate(self, path)

    def prepare_output(self):
        """
        Start every run from a clean state: drop playlists/segments left by a
        previous attempt, regenerate the key info file of this task and reset
        the rotation state.

        The caller holds the output lock at this point, so no other task can
        be writing into the same directory.
        """
        explicit_master = self._master_playlist_path
        self.MASTER_PLAYLIST_IS_SAVED = False
        self.remove_stale_outputs()

        if self._key_info_file is not None:
            # Keys rotated by a previous run of this same task are now stale:
            # their playlists were just removed.
            self._key_info_file.remove_rotated_keys()
            self._key_info_file.reset()
            self._key_info_file.generate()
            self.options['hls_key_info_file'] = self._key_info_file.key_info_file_path
        else:
            self.options.pop('hls_key_info_file', None)

        # An explicitly requested master playlist location is part of the
        # task's current configuration; rewrite it from the current reps.
        if explicit_master is not None:
            self.save_master_playlist(explicit_master)

    def cleanup_session(self):
        """
        Remove the temporary key info file produced by this task.  Safe to
        call repeatedly and only touches files owned by this task, so ending
        one task never affects another concurrent task.
        """
        if self._key_info_file is not None:
            self._key_info_file.cleanup()

    def cleanup_failed_run(self):
        """
        Remove the half-written playlists of this run so the next attempt
        starts clean.  Only artifacts derived from this task's output name are
        touched; the configured base key is left alone but this run's rotated
        keys are removed together with the playlists that referenced them.
        """
        self.remove_stale_outputs()
        if self._key_info_file is not None:
            self._key_info_file.remove_rotated_keys()
        self.cleanup_session()

    def cleanup_success(self):
        """
        The run completed: drop the temporary key info file and any rotated key
        file this task wrote but no playlist references, then remove the key
        info file.  Only this task's own files are considered, so concurrent
        tasks are unaffected.
        """
        if self._key_info_file is not None:
            self._key_info_file.prune_unreferenced_keys(self._playlist_paths())
        self.cleanup_session()

    def _playlist_paths(self) -> list:
        """
        Paths of the playlists this task may have written: the master playlist
        and every ``<name>_*.m3u8`` media playlist in the output directory.

        Scanning the directory (instead of deriving names from ``self.reps``)
        also covers auto-generated representations, whose iterable is not
        materialised.  The output directory is locked for this run, so any
        matching file belongs to this task.
        """
        if not self.output_:
            return []

        paths = list(self._master_playlist_files())
        dirname, name = get_path_info(self.output_)
        prefix = name + '_'
        try:
            entries = os.listdir(dirname or '.')
        except OSError:
            return paths

        for entry in entries:
            if entry.startswith(prefix) and entry.lower().endswith('.m3u8'):
                paths.append(os.path.join(dirname, entry))
        return paths

    def remove_stale_outputs(self):
        """
        Delete artifacts whose name derives from the current output base name
        (master/sub playlists, segments, init sections and subtitles).
        """
        if not self.output_:
            return

        dirname, name = get_path_info(self.output_)
        if not name:
            return

        protected = self._protected_paths()

        # Master playlist: written to output_ directly, or - when output() was
        # called without a path - derived from the input file's base name.
        for master in self._master_playlist_files():
            if os.path.abspath(master) in protected:
                continue
            try:
                os.remove(master)
            except OSError:
                pass

        if self._master_playlist_path is not None:
            try:
                os.remove(self._master_playlist_path)
            except OSError:
                pass

        prefix = name + '_'
        try:
            entries = os.listdir(dirname or '.')
        except OSError:
            return

        for entry in entries:
            if not entry.startswith(prefix):
                continue
            if not entry.lower().endswith(self.OUTPUT_ARTIFACT_EXTENSIONS):
                continue
            path = os.path.abspath(os.path.join(dirname, entry))
            if path in protected:
                continue
            try:
                os.remove(path)
            except OSError:
                pass

    def _protected_paths(self) -> set:
        """
        Source media files must never be removed by cleanup, even when HLS is
        asked to write next to them (``output()`` without an output path
        derives the playlists' base name from the input file).

        ``InputOption.input_`` is read directly: iterating the options dict
        would consume it and change the generated command.
        """
        protected = set()
        inputs = getattr(getattr(self.media, 'inputs', None), 'inputs', []) or []
        for _input in inputs:
            value = getattr(_input, 'input_', None)
            if isinstance(value, str):
                protected.add(os.path.abspath(value))
        return protected

    def flags(self, *flags: str):
        """
        @TODO: add documentation
        """
        hls_flags = self.options.pop('hls_flags', None)
        hls_flags = (
            f'{hls_flags}+' + "+".join(list(flags))
            if hls_flags is not None
            else "+".join(list(flags))
        )

        self.options.update({'hls_flags': hls_flags})

    def finish_up(self):
        """
        Interval cleanup that is also registered with ``atexit``.  Run-scoped
        resources are cleaned by ``output`` itself, so a task that already
        finished (successfully or not) does not delete a later task's files.
        """
        super(HLS, self).finish_up()


class Stream2File(Save):
    """
    @TODO: add documentation
    """
    def set_up(self):
        pass


class Media(object):
    def __init__(self, _inputs):
        """
        @TODO: add documentation
        """
        self.inputs = _inputs

        first_input = dict(copy.copy(_inputs.inputs[0]))
        self.input = first_input.get('i')
        self.input_temp = first_input.get('is_tmp', False)

    def hls(self, _format: Format, **hls_options):
        """
        @TODO: add documentation
        """
        return HLS(self, _format, **hls_options)

    def dash(self, _format: Format, **dash_options):
        """
        @TODO: add documentation
        """
        return DASH(self, _format, **dash_options)

    def stream2file(self, _format: Format, **options):
        """
        @TODO: add documentation
        """
        return Stream2File(self, _format, **options)
