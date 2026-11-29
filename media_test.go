package main

import "testing"

func resetMedia() {
	mediaResetAll()
}

func TestImgIDsMatchRemove(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"a"}, 1, 1))
	wallImages = append(wallImages, makeWallImage([]string{"b"}, 2, 2))
	mediaMu.Unlock()
	out, code := cmdImg([]string{"remove", "1"})
	if code != 0 {
		t.Fatalf("remove code=%d out=%q", code, out)
	}
	imgs, _ := currentMediaCopy()
	if len(imgs) != 1 || imgs[0].X != 2 {
		t.Fatalf("remove wrong element: %+v", imgs)
	}
}

func TestImgRemoveNoArgDoesNotPanic(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	out, code := cmdImg([]string{"remove"})
	if code == 0 || out == "" {
		t.Fatalf("expected usage error, got code=%d out=%q", code, out)
	}
}

func TestImgRemoveAll(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"a"}, 1, 1))
	mediaMu.Unlock()
	out, code := cmdImg([]string{"remove", "all"})
	imgs, _ := currentMediaCopy()
	if code != 0 || len(imgs) != 0 {
		t.Fatalf("remove all failed: code=%d out=%q n=%d", code, out, len(imgs))
	}
}

func TestVideoStopAll(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	mediaMu.Lock()
	videos = []Video{{X: 1, Y: 1, Playing: true}, {X: 2, Y: 2, Playing: true}}
	mediaMu.Unlock()
	out, code := cmdVideo([]string{"stop"})
	if code != 0 {
		t.Fatalf("stop code=%d out=%q", code, out)
	}
	_, vs := currentMediaCopy()
	for i, v := range vs {
		if v.Playing {
			t.Fatalf("video %d still playing", i)
		}
	}
}

func TestVideoRemoveNoArgDoesNotPanic(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	out, code := cmdVideo([]string{"remove"})
	if code == 0 || out == "" {
		t.Fatalf("expected usage error, got code=%d out=%q", code, out)
	}
}

func TestVideoRemoveAll(t *testing.T) {
	resetMedia()
	t.Cleanup(resetMedia)
	mediaMu.Lock()
	videos = []Video{{X: 1, Y: 1}, {X: 2, Y: 2}}
	mediaMu.Unlock()
	out, code := cmdVideo([]string{"remove", "all"})
	_, vs := currentMediaCopy()
	if code != 0 || len(vs) != 0 {
		t.Fatalf("remove all failed: code=%d out=%q n=%d", code, out, len(vs))
	}
}
