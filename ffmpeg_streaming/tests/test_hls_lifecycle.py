import os
import shutil
import stat
import sys
import tempfile
import textwrap
import time
import unittest

import ffmpeg_streaming
from ffmpeg_streaming import Bitrate, Formats, Representation, Size


def _write_executable(path: str, body: str) -> str:
    """
    Create a small "ffmpeg" stand-in for failure/timeout branches.

    On POSIX it is a shell script; on Windows a .cmd batch file is used because
    ``shlex.split`` + ``Popen`` without ``shell=True`` executes it directly.
    """
    if os.name == 'nt':
        path += '.cmd'
        script = '@echo off\r\n' + body.replace('\n', '\r\n')
    else:
        script = '#!/bin/sh\n' + body

    with open(path, 'w', newline='') as fp:
        fp.write(script)

    if os.name != 'nt':
        os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    return path


def _touch_playlist_from_args(arguments) -> str:
    """
    Emit a fragment of an HLS run script: locate the last .m3u8 argument and
    write a minimal media playlist next to it, mirroring what ffmpeg does.
    """
    if os.name == 'nt':
        return textwrap.dedent(
            """
            :loop
            if "%~1"=="" goto done
            set LAST=%~1
            shift
            goto loop
            :done
            echo #EXTM3U>"%LAST%"
            exit /b 0
            """
        )
    return textwrap.dedent(
        """
        for arg in "$@"; do last="$arg"; done
        printf '#EXTM3U\\n' > "$last"
        exit 0
        """
    )


def _sh_quote(value: str) -> str:
    return "'" + value.replace("'", "'\\''") + "'"


def _streaming_script(segments=4, final_exit=0, pause=0, key_uris=None):
    """
    A richer fake ffmpeg that emits ``Opening '<seg>.ts' for writing`` lines
    (the default rotation needle) and then writes the playlist.

    ``pause`` delays the exit (in seconds, rounded up) so a run can be held
    open while another task tries to use the same directory.  ``key_uris``
    emits ``#EXT-X-KEY`` tags into the playlist, mirroring how real ffmpeg
    records each rotated key (pass a list of URIs).
    """
    lines = []
    for index in range(segments):
        lines.append("Opening '{}.ts' for writing".format(index))
    body = "\n".join(lines)
    if os.name == 'nt':
        body = "\n".join("echo " + line for line in lines)

    if pause:
        if os.name == 'nt':
            body += "\nping -n {} 127.0.0.1 >nul".format(int(pause) + 1)
        else:
            body += "\nsleep {}".format(pause)

    playlist_lines = []
    if key_uris:
        playlist_lines = ['#EXT-X-KEY:METHOD=AES-128,URI="{}"'.format(uri) for uri in key_uris]

    if os.name == 'nt':
        writes = "".join(
            'echo {}>>"%LAST%"\r\n'.format(line.replace('%', '%%')) for line in playlist_lines
        )
        return textwrap.dedent(
            """
            :loop
            if "%~1"=="" goto done
            set LAST=%~1
            shift
            goto loop
            :done
            {body}
            echo #EXTM3U>"%LAST%"
            {writes}
            exit /b {exit_code}
            """
        ).format(body=body, writes=writes, exit_code=final_exit)

    writes = "".join(
        'printf \'%s\\n\' ' + _sh_quote(line) + ' >> "$last"\n'
        for line in playlist_lines
    )
    return textwrap.dedent(
        """
        for arg in "$@"; do last="$arg"; done
        {body}
        printf '#EXTM3U\\n' > "$last"
        {writes}
        exit {exit_code}
        """
    ).format(body=body, writes=writes, exit_code=final_exit)


class TestHLSLifecycle(unittest.TestCase):
    def setUp(self):
        self.tmp_dir = tempfile.mkdtemp(prefix="hls_life_")
        self.src_video = os.path.join(
            os.path.dirname(os.path.abspath(__file__)), "files", "test.mp4"
        )
        self.output = os.path.join(self.tmp_dir, "stream.m3u8")

    def tearDown(self):
        shutil.rmtree(self.tmp_dir, ignore_errors=True)

    # ------------------------------------------------------------------ helpers
    def _new_hls(self, encrypted=False, period=0, key_name="enc.key"):
        video = ffmpeg_streaming.input(self.src_video)
        hls = video.hls(Formats.h264())
        hls.representations(
            Representation(Size(1280, 720), Bitrate(2048 * 1024)),
            Representation(Size(854, 480), Bitrate(1024 * 1024)),
        )
        if encrypted:
            hls.encryption(
                os.path.join(self.tmp_dir, key_name),
                "https://cdn.example.com/" + key_name,
                period,
            )
        return hls

    def _fake_ffmpeg(self, body, name="ffmpeg"):
        return _write_executable(os.path.join(self.tmp_dir, name), body)

    def _leftover_tmp_key_info(self):
        return [
            entry
            for entry in os.listdir(tempfile.gettempdir())
            if entry.endswith("_py_ff_vi_st.tmp")
        ]

    def _key_info_path(self, hls):
        return hls.options.get("hls_key_info_file")

    # -------------------------------------------------------------------- tests
    def test_success_writes_playlists_and_removes_key_info(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)
        self.assertTrue(os.path.isfile(key_info))

        hls.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_touch_playlist_from_args(None)))

        self.assertTrue(os.path.isfile(self.output))
        self.assertFalse(os.path.exists(key_info))
        manifest = open(self.output, encoding="utf-8").read()
        self.assertIn("stream_720p.m3u8", manifest)
        self.assertIn("stream_480p.m3u8", manifest)
        self.assertTrue(os.path.isfile(os.path.join(self.tmp_dir, "enc.key")))

    def test_nonzero_exit_cleans_key_info_and_leaves_no_manifest(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)
        failing = self._fake_ffmpeg("@exit /b 3\n" if os.name != 'nt' else "echo boom\nexit /b 3\n")

        with self.assertRaises(RuntimeError):
            hls.output(self.output, ffmpeg_bin=failing)

        self.assertFalse(os.path.exists(key_info))
        self.assertFalse(os.path.exists(self.output))
        self.assertEqual(
            [n for n in os.listdir(self.tmp_dir) if n.endswith(".m3u8")], []
        )

    def test_timeout_cleans_key_info_and_process(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)
        if os.name == 'nt':
            slow = self._fake_ffmpeg("ping -n 30 127.0.0.1 >nul\nexit /b 0\n")
        else:
            slow = self._fake_ffmpeg("sleep 30\nexit 0\n")

        started = time.time()
        with self.assertRaises(RuntimeError):
            hls.output(self.output, ffmpeg_bin=slow, timeout=1)
        self.assertLess(time.time() - started, 20)
        self.assertFalse(os.path.exists(key_info))

    def test_rerun_after_failure_only_contains_current_reps(self):
        # First attempt: three reps including a 360p tier, fails halfway.
        failing = self._fake_ffmpeg("exit /b 1\n" if os.name == 'nt' else "exit 1\n")

        hls_first = self._new_hls(encrypted=True, key_name="first.key")
        hls_first.representations(
            Representation(Size(640, 360), Bitrate(512 * 1024)),
            Representation(Size(1280, 720), Bitrate(2048 * 1024)),
        )
        stale_sub = os.path.join(self.tmp_dir, "stream_360p.m3u8")
        # Simulate a half-finished previous packaging that left files behind.
        with open(stale_sub, "w") as fp:
            fp.write("#EXTM3U\n")
        with open(self.output, "w") as fp:
            fp.write("#EXTM3U\nstream_360p.m3u8\n")

        with self.assertRaises(RuntimeError):
            hls_first.output(self.output, ffmpeg_bin=failing)
        self.assertFalse(os.path.exists(stale_sub))

        # Second attempt: two reps, a different key address.  It succeeds.
        hls_second = self._new_hls(encrypted=True, key_name="second.key")
        hls_second.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_touch_playlist_from_args(None)))

        manifest = open(self.output, encoding="utf-8").read()
        self.assertIn("stream_720p.m3u8", manifest)
        self.assertIn("stream_480p.m3u8", manifest)
        self.assertNotIn("stream_360p.m3u8", manifest)

        key_info = self._key_info_path(hls_second)
        # The key info file itself is short-lived; the key address is consulted
        # before the run.
        self.assertFalse(os.path.exists(key_info))

    def test_same_object_reruns_do_not_accumulate_rotated_keys(self):
        hls = self._new_hls(encrypted=True, period=1)
        rotation = hls._key_info_file

        # First run rotates keys; the fake manifest references only the base key
        # while the rotation itself produced more than one key file.
        hls.output(
            self.output,
            ffmpeg_bin=self._fake_ffmpeg(
                _streaming_script(segments=3, key_uris=["https://cdn.example.com/enc.key"])
            ),
        )
        # The successful run prunes any rotated key its manifest did not use.
        self.assertEqual(
            {n for n in os.listdir(self.tmp_dir) if n.startswith("enc.key-")}, set()
        )
        self.assertTrue(os.path.isfile(rotation.c_path))

        # A second run must also leave only its own (here: base) key.
        hls.output(
            self.output,
            ffmpeg_bin=self._fake_ffmpeg(
                _streaming_script(segments=2, key_uris=["https://cdn.example.com/enc.key"])
            ),
        )
        self.assertEqual(
            {n for n in os.listdir(self.tmp_dir) if n.startswith("enc.key-")}, set()
        )
        self.assertTrue(os.path.isfile(rotation.c_path))

    def test_rerun_reuses_new_key_address(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)
        body = _touch_playlist_from_args(None)

        key_paths = []
        for _ in range(2):
            hls.output(self.output, ffmpeg_bin=self._fake_ffmpeg(body))
            key_paths.append(hls._key_info_file.path)
            self.assertFalse(os.path.exists(key_info))

        self.assertEqual(key_paths, [hls._key_info_file.c_path] * 2)
        self.assertTrue(os.path.isfile(hls._key_info_file.c_path))
        self.assertEqual(
            [n for n in os.listdir(self.tmp_dir) if n.startswith("enc.key")],
            ["enc.key"],
        )

    def test_rotation_writes_each_key_and_updates_key_info(self):
        hls = self._new_hls(encrypted=True, period=1)
        key_info = self._key_info_path(hls)
        rotation = hls._key_info_file

        snapshots = []
        segment_lines = []

        def monitor(line, duration, time_, time_left_, process):
            # Called after Process.rotate_key(line), i.e. the key info file
            # already reflects this segment's rotation.
            if ".ts' for writing" not in line:
                return
            segment_lines.append(line)
            with open(key_info) as fp:
                snapshots.append(fp.readline().strip())

        hls.output(
            self.output,
            ffmpeg_bin=self._fake_ffmpeg(_streaming_script(segments=4)),
            monitor=monitor,
        )

        # 4 segments, period 1 -> a fresh key for every segment.
        self.assertEqual(len(segment_lines), 4)
        self.assertEqual(len(set(snapshots)), 4)
        self.assertTrue(all(url.startswith("https://cdn.example.com/enc.key") for url in snapshots))

        # Every key the rotation reported exists; no key references vanish.
        for url in snapshots:
            if url == rotation.c_url:
                expected_path = rotation.c_path
            else:
                suffix = url[len(rotation.c_url) + 1:]
                expected_path = "{}-{}".format(rotation.c_path, suffix)
            self.assertTrue(os.path.isfile(expected_path), expected_path)

        # The temporary key info file is gone after the run, the served keys stay.
        self.assertFalse(os.path.exists(key_info))
        key_files = sorted(n for n in os.listdir(self.tmp_dir) if n.startswith("enc.key"))
        self.assertEqual(len(key_files), 1 + len(set(snapshots) - {rotation.c_url}))

    def test_prune_removes_only_unreferenced_rotated_keys(self):
        hls = self._new_hls(encrypted=True, period=1)
        rotation = hls._key_info_file

        rotation.reset()
        rotation.generate()                      # base key
        rotation.update_suffix()
        rotation.generate()                      # rotated key 1 (referenced)
        rotation.update_suffix()
        rotation.generate()                      # rotated key 2 (orphan)

        referenced, orphan = rotation.rotated[0], rotation.rotated[1]
        playlist = os.path.join(self.tmp_dir, "stream_360p.m3u8")
        with open(playlist, "w") as fp:
            fp.write(
                '#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI="{}-{}"\n'.format(rotation.c_url, referenced)
            )

        rotation.prune_unreferenced_keys([playlist])

        self.assertTrue(os.path.isfile(rotation.c_path))
        self.assertTrue(os.path.isfile("{}-{}".format(rotation.c_path, referenced)))
        self.assertFalse(os.path.isfile("{}-{}".format(rotation.c_path, orphan)))

    def test_rotation_ignores_non_positive_period(self):
        hls = self._new_hls(encrypted=True, period=0)
        self.assertNotIn("key_rotation", hls.__dict__)

        rotation = hls._key_info_file
        url_before = rotation.url
        rotation.rotate_key("Opening '0.ts' for writing")
        self.assertEqual(rotation.url, url_before)
        self.assertNotIn("key_rotation", hls.__dict__)

    def test_caller_termination_cleans_key_info(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)

        if os.name == 'nt':
            body = "echo Duration: 00:00:10\nping -n 4 127.0.0.1 >nul\nexit /b 0\n"
        else:
            body = "echo Duration: 00:00:10\nsleep 3\nexit 0\n"
        slow = self._fake_ffmpeg(body)

        def monitor(line, duration, time_, time_left_, process):
            process.terminate()

        with self.assertRaises(RuntimeError):
            hls.output(self.output, ffmpeg_bin=slow, monitor=monitor, timeout=30)

        self.assertFalse(os.path.exists(key_info))
        self.assertFalse(os.path.exists(self.output))

    def test_two_tasks_in_same_process_do_not_delete_each_others_key_info(self):
        first = self._new_hls(encrypted=True, key_name="first.key")
        second = self._new_hls(encrypted=True, key_name="second.key")

        first_info = self._key_info_path(first)
        second_info = self._key_info_path(second)
        self.assertNotEqual(first_info, second_info)

        # Simulate the first task finishing a real run; it cleans its own
        # temporary key info file but must not touch the second task's.
        first.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_touch_playlist_from_args(None)))

        self.assertFalse(os.path.exists(first_info))
        self.assertTrue(os.path.exists(second_info))

    def test_run_command_false_keeps_key_info_until_finish_up(self):
        hls = self._new_hls(encrypted=True)
        key_info = self._key_info_path(hls)

        # Callers using run_command=False run ffmpeg themselves, so the key
        # info file must still exist afterwards.
        hls.output(self.output, run_command=False)
        self.assertTrue(os.path.exists(key_info))
        self.assertTrue(os.path.isfile(self.output))

        hls.finish_up()
        self.assertFalse(os.path.exists(key_info))

    def test_parallel_different_directories_are_isolated(self):
        import threading

        results = {}
        barrier = threading.Barrier(2, timeout=30)

        def run(name):
            out_dir = os.path.join(self.tmp_dir, name)
            os.makedirs(out_dir)
            video = ffmpeg_streaming.input(self.src_video)
            hls = video.hls(Formats.h264())
            hls.representations(Representation(Size(640, 360), Bitrate(512 * 1024)))
            hls.encryption(
                os.path.join(out_dir, name + ".key"),
                "https://cdn.example.com/" + name + ".key",
                0,
            )
            key_info = self._key_info_path(hls)
            captured = {}

            def monitor(line, duration, time_, time_left_, process):
                if "key_info" not in captured:
                    captured["key_info"] = open(key_info).read()

            try:
                barrier.wait()
                hls.output(
                    os.path.join(out_dir, "stream.m3u8"),
                    ffmpeg_bin=self._fake_ffmpeg(_streaming_script(segments=2), name="ffmpeg_" + name),
                    monitor=monitor,
                )
                results[name] = (
                    open(os.path.join(out_dir, "stream.m3u8")).read(),
                    captured.get("key_info", ""),
                )
            except Exception as exc:  # pragma: no cover - diagnostic
                results[name] = exc

        threads = [threading.Thread(target=run, args=(n,)) for n in ("a", "b")]
        for t in threads:
            t.start()
        for t in threads:
            t.join(90)

        for name in ("a", "b"):
            self.assertIsInstance(results[name], tuple, "task %s failed: %r" % (name, results[name]))

        manifest_a, key_info_a = results["a"]
        manifest_b, key_info_b = results["b"]
        self.assertIn("stream_360p.m3u8", manifest_a)
        self.assertIn("stream_360p.m3u8", manifest_b)
        # Each task's key info file points at its own key file/URL only.
        self.assertIn(os.path.join(self.tmp_dir, "a", "a.key"), key_info_a)
        self.assertIn("https://cdn.example.com/a.key", key_info_a)
        self.assertNotIn("b.key", key_info_a)
        self.assertIn(os.path.join(self.tmp_dir, "b", "b.key"), key_info_b)
        self.assertNotIn("a.key", key_info_b)

    def test_parallel_same_directory_one_fails(self):
        import threading

        outcomes = []

        def hold(name):
            hls = self._new_hls(encrypted=True, key_name="%s.key" % name)
            try:
                hls.output(
                    self.output,
                    ffmpeg_bin=self._fake_ffmpeg(_streaming_script(segments=1, pause=4), name="ffmpeg_holder"),
                    monitor=lambda *a: None,
                    timeout=30,
                )
                outcomes.append("ok")
            except RuntimeError:
                outcomes.append("failed")

        def contender(name):
            hls = self._new_hls(encrypted=True, key_name="%s.key" % name)
            try:
                hls.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_streaming_script(segments=1), name="ffmpeg_other"))
                outcomes.append("ok")
            except RuntimeError:
                outcomes.append("failed")

        holder = threading.Thread(target=hold, args=("holder",))
        holder.start()

        # The lock is scoped to the output directory; wait until the holder
        # has really taken it.
        lock_file = os.path.join(os.path.abspath(self.tmp_dir), ".ffmpeg_streaming.lock")
        deadline = time.time() + 30
        while not os.path.exists(lock_file) and time.time() < deadline:
            time.sleep(0.05)
        self.assertTrue(os.path.exists(lock_file), "holder never acquired the lock")

        other = threading.Thread(target=contender, args=("other",))
        other.start()
        other.join(60)
        holder.join(90)

        self.assertEqual(sorted(outcomes), ["failed", "ok"])
        self.assertTrue(os.path.isfile(self.output))

    def test_rerun_manifest_uses_only_current_key_address(self):
        # A previous, failed attempt wrote a sub playlist pointing at old.key.
        stale_sub = os.path.join(self.tmp_dir, "stream_720p.m3u8")
        with open(stale_sub, "w") as fp:
            fp.write('#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.com/old.key"\n')

        hls = self._new_hls(encrypted=True, key_name="new.key")
        hls.output(
            self.output,
            ffmpeg_bin=self._fake_ffmpeg(
                _streaming_script(
                    segments=1,
                    key_uris=["https://cdn.example.com/new.key"],
                )
            ),
        )

        # The stale sub playlist is gone, and any sub playlist the new run
        # wrote points only at the current key address.
        self.assertFalse(os.path.exists(stale_sub))
        written = [
            name
            for name in os.listdir(self.tmp_dir)
            if name.startswith("stream_") and name.endswith(".m3u8")
        ]
        self.assertTrue(written)
        for name in written:
            with open(os.path.join(self.tmp_dir, name), encoding="utf-8") as fp:
                media = fp.read()
            self.assertIn("new.key", media, name)
            self.assertNotIn("old.key", media, name)

    def test_stale_output_of_removed_rep_not_referenced(self):
        # A previous run set up a 360p tier; the next run must not reference it
        # even if its sub playlist file survived.
        stale = os.path.join(self.tmp_dir, "stream_360p.m3u8")
        with open(stale, "w") as fp:
            fp.write("#EXTM3U\n")
        with open(os.path.join(self.tmp_dir, "stream_360p_vtt.m3u8"), "w") as fp:
            fp.write("#EXTM3U\n")

        hls = self._new_hls()
        hls.output(self.output, run_command=False)
        manifest = open(self.output, encoding="utf-8").read()
        self.assertNotIn("360p", manifest)
        self.assertNotIn("subs", manifest)

    def test_lock_is_released_after_success_and_failure(self):
        lock_file = os.path.join(os.path.abspath(self.tmp_dir), ".ffmpeg_streaming.lock")
        self.assertFalse(os.path.exists(lock_file))

        hls = self._new_hls()
        hls.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_touch_playlist_from_args(None)))
        self.assertFalse(os.path.exists(lock_file))

        failing = self._fake_ffmpeg("exit /b 2\n" if os.name == 'nt' else "exit 2\n")
        with self.assertRaises(RuntimeError):
            hls.output(self.output, ffmpeg_bin=failing)
        self.assertFalse(os.path.exists(lock_file))

        # The directory is usable again for the same task.
        hls.output(self.output, ffmpeg_bin=self._fake_ffmpeg(_touch_playlist_from_args(None)))
        self.assertTrue(os.path.isfile(self.output))

    def test_parallel_same_directory_across_processes_one_fails(self):
        """
        Two separate Python processes packaging into the same directory: the
        second one must fail because of the on-disk lock, not silently
        overwrite the first manifest.
        """
        import subprocess
        import textwrap as _textwrap

        worker = os.path.join(self.tmp_dir, "worker.py")
        with open(worker, "w", encoding="utf-8") as fp:
            fp.write(
                _textwrap.dedent(
                    """
                    import os, sys, time
                    import ffmpeg_streaming
                    from ffmpeg_streaming import Bitrate, Formats, Representation, Size

                    out_dir, fake, tag = sys.argv[1], sys.argv[2], sys.argv[3]
                    os.makedirs(out_dir, exist_ok=True)
                    video = ffmpeg_streaming.input(sys.argv[4])
                    hls = video.hls(Formats.h264())
                    hls.representations(Representation(Size(640, 360), Bitrate(512 * 1024)))
                    hls.encryption(os.path.join(out_dir, tag + '.key'), 'https://cdn.example.com/' + tag + '.key', 0)
                    try:
                        hls.output(os.path.join(out_dir, 'stream.m3u8'), ffmpeg_bin=fake, timeout=60)
                        print('OK')
                    except RuntimeError:
                        print('FAILED')
                    """
                )
            )

        repo_root = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
        env = dict(os.environ)
        env["PYTHONPATH"] = repo_root + os.pathsep + env.get("PYTHONPATH", "")

        holder_fake = self._fake_ffmpeg(_streaming_script(segments=1, pause=6), name="ffmpeg_holder")
        other_fake = self._fake_ffmpeg(_streaming_script(segments=1), name="ffmpeg_other")

        holder = subprocess.Popen(
            [sys.executable, worker, self.tmp_dir, holder_fake, "holder", self.src_video],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env,
        )
        lock_file = os.path.join(os.path.abspath(self.tmp_dir), ".ffmpeg_streaming.lock")
        deadline = time.time() + 60
        while not os.path.exists(lock_file) and time.time() < deadline and holder.poll() is None:
            time.sleep(0.05)
        self.assertTrue(os.path.exists(lock_file), "holder process never acquired the lock")

        other = subprocess.run(
            [sys.executable, worker, self.tmp_dir, other_fake, "other", self.src_video],
            capture_output=True, text=True, env=env, timeout=120,
        )
        holder_out, holder_err = holder.communicate(timeout=120)

        self.assertEqual(other.stdout.strip()[-6:], "FAILED", other.stderr)
        self.assertEqual(holder_out.strip()[-2:], "OK", holder_err)
        self.assertFalse(os.path.exists(lock_file))
        self.assertTrue(os.path.isfile(self.output))


if __name__ == "__main__":
    unittest.main()
