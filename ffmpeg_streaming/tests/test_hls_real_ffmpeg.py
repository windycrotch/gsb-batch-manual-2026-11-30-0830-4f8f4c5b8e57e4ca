import os
import re
import shutil
import subprocess
import tempfile
import unittest

import ffmpeg_streaming
from ffmpeg_streaming import Bitrate, Formats, Representation, Size


def _find_real_ffmpeg():
    """
    Look for a genuine ffmpeg binary.

    The lifecycle tests deliberately use a fake executable to exercise the
    failure branches; this module is the counterpart that checks the real
    command still produces valid HLS.  It is skipped when no ffmpeg is
    installed so a developer without one is not blocked.
    """
    env_bin = os.environ.get("FFMPEG_BIN")
    if env_bin and os.path.isfile(env_bin):
        return env_bin

    found = shutil.which("ffmpeg")
    if found:
        return found

    try:
        import imageio_ffmpeg  # optional convenience dependency

        candidate = imageio_ffmpeg.get_ffmpeg_exe()
        if candidate and os.path.isfile(candidate):
            return candidate
    except Exception:
        pass

    return None


REAL_FFMPEG = _find_real_ffmpeg()


@unittest.skipIf(REAL_FFMPEG is None, "no real ffmpeg binary available")
class TestRealFfmpegHLS(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp_dir = tempfile.mkdtemp(prefix="hls_real_")
        # A small real video (~4 s) generated once for the whole class.
        cls.src_video = os.path.join(cls.tmp_dir, "source.mp4")
        result = subprocess.run(
            [
                REAL_FFMPEG, "-y", "-f", "lavfi", "-i",
                "testsrc=size=320x180:rate=15", "-t", "6", "-pix_fmt", "yuv420p",
                cls.src_video,
            ],
            capture_output=True,
        )
        if result.returncode != 0:
            shutil.rmtree(cls.tmp_dir, ignore_errors=True)
            raise unittest.SkipTest("could not generate a test video with ffmpeg")

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp_dir, ignore_errors=True)

    def setUp(self):
        self.out_dir = tempfile.mkdtemp(prefix="pack_", dir=self.tmp_dir)
        self.output = os.path.join(self.out_dir, "stream.m3u8")

    def _hls(self, key=None, period=0, gop=30, hls_time=2):
        video = ffmpeg_streaming.input(self.src_video)
        hls = video.hls(Formats.h264(g=gop, keyint_min=gop, sc_threshold=0))
        hls.representations(
            Representation(Size(320, 180), Bitrate(200 * 1024)),
            Representation(Size(256, 144), Bitrate(100 * 1024)),
        )
        hls.options["hls_time"] = hls_time
        if key is not None:
            hls.encryption(key, "https://cdn.example.com/" + os.path.basename(key), period)
        return hls

    def test_real_hls_pack_is_playable_and_key_info_is_cleaned(self):
        key = os.path.join(self.out_dir, "enc.key")
        hls = self._hls(key=key)
        key_info = hls.options["hls_key_info_file"]

        hls.output(self.output, ffmpeg_bin=REAL_FFMPEG)

        self.assertFalse(os.path.exists(key_info))
        self.assertTrue(os.path.isfile(os.path.join(self.out_dir, "stream_180p.m3u8")))
        with open(self.output, encoding="utf-8") as fp:
            master = fp.read()
        self.assertIn("stream_180p.m3u8", master)
        self.assertIn("stream_144p.m3u8", master)
        with open(os.path.join(self.out_dir, "stream_180p.m3u8"), encoding="utf-8") as fp:
            media = fp.read()
        self.assertIn("#EXT-X-KEY:METHOD=AES-128", media)

    def test_real_key_rotation_files_match_manifest(self):
        key = os.path.join(self.out_dir, "enc.key")
        hls = self._hls(key=key, period=1)
        key_info = hls.options["hls_key_info_file"]

        hls.output(self.output, ffmpeg_bin=REAL_FFMPEG)

        self.assertFalse(os.path.exists(key_info))
        with open(os.path.join(self.out_dir, "stream_180p.m3u8"), encoding="utf-8") as fp:
            media = fp.read()

        uris = set(re.findall(r'URI="([^"]+)"', media))
        self.assertGreater(len(uris), 1, "rotation did not produce multiple keys")

        referenced_files = {uri.rsplit("/", 1)[-1] for uri in uris}
        for rep in ("180", "144"):
            with open(os.path.join(self.out_dir, "stream_%sp.m3u8" % rep), encoding="utf-8") as fp:
                referenced_files |= {
                    uri.rsplit("/", 1)[-1] for uri in re.findall(r'URI="([^"]+)"', fp.read())
                }
        key_files = {
            name
            for name in os.listdir(self.out_dir)
            if name == "enc.key" or name.startswith("enc.key-")
        }
        # Every key file on disk is referenced, and every reference has a file.
        self.assertEqual(key_files, referenced_files)

    def test_real_rotation_repeated_runs_are_stable(self):
        """
        Rewriting the key info file while ffmpeg is actively re-reading it is
        the fragile path on Windows.  Run several rotations in a row and make
        sure every run finishes and leaves keys consistent with its manifest.
        """
        for attempt in range(3):
            out_dir = tempfile.mkdtemp(prefix="repeat_", dir=self.tmp_dir)
            output = os.path.join(out_dir, "stream.m3u8")
            key = os.path.join(out_dir, "enc.key")

            hls = self._hls(key=key, period=1)
            key_info = hls.options["hls_key_info_file"]
            hls.output(output, ffmpeg_bin=REAL_FFMPEG, timeout=120)

            self.assertFalse(os.path.exists(key_info), "attempt %d left key info" % attempt)
            referenced = set()
            for rep in ("180", "144"):
                with open(os.path.join(out_dir, "stream_%sp.m3u8" % rep), encoding="utf-8") as fp:
                    referenced |= {
                        uri.rsplit("/", 1)[-1] for uri in re.findall(r'URI="([^"]+)"', fp.read())
                    }
            on_disk = {
                name
                for name in os.listdir(out_dir)
                if name == "enc.key" or name.startswith("enc.key-")
            }
            self.assertEqual(on_disk, referenced, "attempt %d key/manifest mismatch" % attempt)

    def test_real_timeout_leaves_no_rotated_keys_or_playlists(self):
        """
        A run killed mid-way (timeout) must remove its own half-written
        playlists and rotated key files, keeping only the configured base key.
        """
        # A high resolution keeps ffmpeg busy long enough to hit the timeout.
        key = os.path.join(self.out_dir, "enc.key")
        video = ffmpeg_streaming.input(self.src_video)
        hls = video.hls(Formats.h264(g=15, keyint_min=15, sc_threshold=0))
        hls.representations(Representation(Size(1280, 720), Bitrate(3000 * 1024)))
        hls.encryption(key, "https://cdn.example.com/enc.key", 1)
        hls.options["hls_time"] = 1
        key_info = hls.options["hls_key_info_file"]

        with self.assertRaises(RuntimeError):
            hls.output(self.output, ffmpeg_bin=REAL_FFMPEG, timeout=0.2)

        self.assertFalse(os.path.exists(key_info))
        self.assertEqual(
            [n for n in os.listdir(self.out_dir) if n.endswith(".m3u8")], []
        )
        self.assertEqual(
            [n for n in os.listdir(self.out_dir) if n.startswith("enc.key-")], []
        )
        self.assertTrue(os.path.isfile(key))

    def test_real_rerun_after_failure_has_no_stale_tiers(self):
        first_dir = os.path.join(self.tmp_dir, "first")
        os.makedirs(first_dir, exist_ok=True)
        first_out = os.path.join(first_dir, "stream.m3u8")
        stale_sub = os.path.join(first_dir, "stream_360p.m3u8")
        stale_seg = os.path.join(first_dir, "stream_360p_0000.ts")

        # Leftovers of an earlier attempt: a stale master, a sub playlist that
        # references the *old* key address, and a segment.
        with open(stale_sub, "w") as fp:
            fp.write(
                '#EXTM3U\n'
                '#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.com/old.key"\n'
                '#EXTINF:2.0,\nstream_360p_0000.ts\n#EXT-X-ENDLIST\n'
            )
        with open(stale_seg, "w") as fp:
            fp.write("stale")
        with open(first_out, "w") as fp:
            fp.write("#EXTM3U\nstream_360p.m3u8\n")

        key = os.path.join(first_dir, "new.key")
        hls = self._hls(key=key)
        hls.output(first_out, ffmpeg_bin=REAL_FFMPEG)

        with open(first_out, encoding="utf-8") as fp:
            master = fp.read()
        self.assertIn("stream_180p.m3u8", master)
        self.assertNotIn("360p", master)
        self.assertFalse(os.path.exists(stale_sub))
        self.assertFalse(os.path.exists(stale_seg))

        with open(os.path.join(first_dir, "stream_180p.m3u8"), encoding="utf-8") as fp:
            media = fp.read()
        self.assertNotIn("old.key", media)
        self.assertIn("new.key", media)


if __name__ == "__main__":
    unittest.main()
