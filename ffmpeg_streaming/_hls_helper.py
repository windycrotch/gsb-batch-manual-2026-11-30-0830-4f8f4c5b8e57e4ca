"""
ffmpeg_streaming.media
~~~~~~~~~~~~

HLS helper


:copyright: (c) 2020 by Amin Yazdanpanah.
:website: https://www.aminyazdanpanah.com
:email: contact@aminyazdanpanah.com
:license: MIT, see LICENSE for more details.
"""
import os
import re
import time
import uuid
from secrets import token_bytes, token_hex

from ffmpeg_streaming._utiles import mkdir, get_path_info

# FFmpeg keeps the key info file open for a moment while reading it; on
# Windows a replace fails with a sharing violation until it closes the handle.
_ATOMIC_WRITE_TIMEOUT = 5.0
_ATOMIC_WRITE_RETRY_DELAY = 0.01

_KEY_URI_PATTERN = re.compile(r'URI="([^"]+)"')


def _atomic_write(path: str, data: bytes) -> None:
    """
    Write ``data`` to ``path`` so that a concurrent reader never observes a
    truncated or half-written file.

    Key files are written once and never reopened by FFmpeg, so a temp file +
    atomic replace is the right tool; the retry covers Windows sharing
    violations if a reader briefly holds the old file.
    """
    tmp_path = '{}.{}.tmp'.format(path, uuid.uuid4().hex)
    try:
        with open(tmp_path, 'wb') as tmp:
            tmp.write(data)
            tmp.flush()
            os.fsync(tmp.fileno())

        deadline = time.monotonic() + _ATOMIC_WRITE_TIMEOUT
        while True:
            try:
                os.replace(tmp_path, path)
                return
            except PermissionError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(_ATOMIC_WRITE_RETRY_DELAY)
    finally:
        try:
            os.remove(tmp_path)
        except OSError:
            pass


def _in_place_write(path: str, data: bytes) -> None:
    """
    Rewrite an existing, fixed-size file without truncating it.

    FFmpeg keeps the key info file open and re-reads it at every segment
    boundary.  On Windows both an atomic replace and a truncating write fail
    while FFmpeg holds the handle (``Permission denied`` / a half-written file
    is read as "no key URI specified").  Overwriting the existing bytes in
    place keeps the same handle valid and, because the key info content has a
    constant length once rotation begins, never leaves a partial file visible.
    """
    with open(path, 'r+b', buffering=0) as target:
        target.seek(0)
        target.write(data)
        # Fixed-length content means no truncation is needed; guard anyway.
        target.truncate(len(data))


def _key_info_content(url: str, key_path: str, digest: str) -> bytes:
    return "\n".join([url, key_path, digest]).encode('utf-8')


class HLSKeyInfoFile:
    def __init__(self, key_info_file_path: str, path: str, url: str, period: int = 0, needle: str = '', length: int = 16):
        """
        @TODO: add documentation
        """
        self.needle = needle
        self.period = period
        self.segments = []
        self.rotated = []
        self.length = length
        self.url = self.c_url = url
        self.path = self.c_path = path
        mkdir(os.path.dirname(path))
        self.key_info_file_path = key_info_file_path
        self._key_info_written = False

    def __str__(self):
        """
        @TODO: add documentation
        """
        self.generate()
        return self.key_info_file_path

    def reset(self):
        """
        Restore the base key path/url and forget the rotation state, so a
        re-run of the same task starts from a clean, deterministic state.
        """
        self.segments = []
        self.rotated = []
        self.path = self.c_path
        self.url = self.c_url
        self._key_info_written = False

    def generate(self):
        """
        @TODO: add documentation
        """
        self.generate_key()
        self.update_key_info_file()

    def generate_key(self):
        """
        @TODO: add documentation
        """
        _atomic_write(self.path, token_bytes(self.length))

    def update_key_info_file(self):
        """
        Write the key info file FFmpeg reads.

        On POSIX the file is replaced atomically even while ffmpeg holds it
        open (a reader keeps seeing the old inode until it reopens).  On
        Windows an atomic replace fails with a sharing violation while ffmpeg
        is reading, so the existing file is overwritten in place instead.  The
        content length is constant for a given configuration (url and path each
        gain one fixed-width UUID suffix when rotating), so an in-place rewrite
        never leaves a truncated file behind.
        """
        content = _key_info_content(self.url, self.path, token_hex(self.length))

        if self._key_info_written:
            if os.name == 'nt':
                _in_place_write(self.key_info_file_path, content)
            else:
                _atomic_write(self.key_info_file_path, content)
        else:
            _atomic_write(self.key_info_file_path, content)
            self._key_info_written = True

    def cleanup(self):
        """
        Remove the temporary key info file created for this task.  Rotated key
        files themselves are served content and are intentionally kept.
        """
        try:
            os.remove(self.key_info_file_path)
        except OSError:
            pass
        self._key_info_written = False

    def update_suffix(self):
        """
        @TODO: add documentation
        """
        unique = uuid.uuid4()
        self.rotated.append(str(unique))
        self.path = f'{self.c_path}-{str(unique)}'
        self.url = f'{self.c_url}-{str(unique)}'

    def prune_unreferenced_keys(self, playlist_paths) -> None:
        """
        Remove rotated key files this task wrote but that no media playlist
        references.

        Rotation writes a new key whenever the period elapses, so the last key
        of a run is usually never referenced by any segment.  Keeping it would
        leave an orphan key file behind and break "every key file matches a
        manifest reference".  The base key (``c_path``) is always kept: a
        playlist without an EXT-X-KEY tag, or a not-yet-written playlist, still
        legitimately uses it.

        Nothing is removed unless at least one playlist could actually be read,
        so an unexpected playlist layout can never delete a key that is in use.
        """
        if not self.rotated:
            return

        referenced = set()
        read_any = False
        for playlist in playlist_paths:
            try:
                with open(playlist, encoding='utf-8', errors='ignore') as fp:
                    content = fp.read()
            except OSError:
                continue
            read_any = True
            for uri in _KEY_URI_PATTERN.findall(content):
                referenced.add(os.path.basename(uri))

        if not read_any or not referenced:
            # Without any observable key reference there is nothing to align
            # against; keep every key rather than guess.
            return

        for suffix in list(self.rotated):
            key_path = '{}-{}'.format(self.c_path, suffix)
            if os.path.basename(key_path) in referenced:
                continue
            try:
                os.remove(key_path)
            except OSError:
                pass

    def remove_rotated_keys(self) -> None:
        """
        Remove every rotated key file this task wrote.  Used when a run failed
        and its playlists are dropped, so no key file outlives the manifest
        that referenced it.  The base key stays (it is the user's configured
        key path and is rewritten on the next attempt).
        """
        for suffix in list(self.rotated):
            try:
                os.remove('{}-{}'.format(self.c_path, suffix))
            except OSError:
                pass
        self.rotated = []

    def rotate_key(self, line: str):
        """
        @TODO: add documentation
        """
        if self.needle in line and line not in self.segments:
            self.segments.append(line)
            if self.period > 0 and len(self.segments) % self.period == 0:
                self.update_suffix()
                self.generate()

def sub_info(rep, sub_path) -> list:
    """
    Returns the subtitle information to be added to manifest.

    Parameters
    ----------
    rep : Representation
    sub_path : subtitle manifest file name
    """
    tag = '#EXT-X-MEDIA:'
    info = [
        'TYPE=SUBTITLES',
        'GROUP-ID="subs"',
        'NAME="subtitles"',
        f'URI="{sub_path}' + '"',
    ]

    return [tag + ",".join(info)]

def stream_info(rep, sub_exists) -> list:
    """
    @TODO: add documentation
    """
    tag = '#EXT-X-STREAM-INF:'
    info = [
        f'BANDWIDTH={rep.bitrate.calc_overall}',
        f'RESOLUTION={rep.size}',
        f'NAME="{rep.size.height}"'
    ]
    if sub_exists:
        info.append('SUBTITLES="subs"')
    custom = rep.options.pop('stream_info', [])

    return [tag + ",".join(info + custom)]


class HLSMasterPlaylist:
    def __init__(self, media):
        """
        @TODO: add documentation
        """
        self.media = media

    @classmethod
    def generate(cls, media, path=None):
        if path is None:
            path = "{}.m3u8".format(os.path.join(*get_path_info(media.output_)))
        with open(path, 'w', encoding='utf-8') as playlist:
            playlist.write(cls(media)._content())

    def _content(self) -> str:
        """
        @TODO: add documentation
        """
        content = ['#EXTM3U'] + self._get_version() + self.media.options.get('description', [])

        for rep in self.media.reps:
            if sub_exists := os.path.isfile(
                os.path.dirname(self.media.output_) + '/' + self.sub_path(rep)[0]
            ):
                content += sub_info(rep,self.sub_path(rep)[0]) + stream_info(rep,sub_exists) + self.stream_path(rep)
            else:
                content += stream_info(rep,sub_exists) + self.stream_path(rep)

        return "\n".join(content)

    def _get_version(self) -> list:
        """
        @TODO: add documentation
        """
        version = "7" if self.media.options.get('hls_segment_type', '') == 'fmp4' else "3"
        return [f'#EXT-X-VERSION:{version}']

    def stream_path(self, rep):
        """
        @TODO: add documentation
        """
        _, name = get_path_info(self.media.output_)
        return ["{}_{}p.m3u8".format(name, rep.size.height)]

    def sub_path(self, rep):
        """
        Returns the subtitles maifest file name.

        Parameters
        ----------
        rep : Representation
        """
        _, name = get_path_info(self.media.output_)
        return ["{}_{}p_vtt.m3u8".format(name, rep.size.height)]
