package main

import (
	"bytes"
	"fmt"
	"image"
	"image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type WallImage struct {
	X, Y   int
	Lines  []string
	W, H   int
	Runes  [][]rune
	Colors [][]uint32
}

type Video struct {
	X, Y    int
	Frames  []WallImage
	Speed   time.Duration
	Playing bool
	Start   time.Time
	FPS     int
	Audio   audioProcess
}

// floorMediaState is the media set belonging to one floor. The current
// floor's set lives in the package-level wallImages/videos slices; sets for
// the other visited floors are parked in floorMedia so that switching floors
// can never leak media from the previous floor onto the new one.
type floorMediaState struct {
	Images []WallImage
	Videos []Video
}

var (
	// mediaMu guards wallImages, videos and floorMedia. The render loop reads
	// the slices every frame while the command panel mutates them from another
	// goroutine; every access goes through this lock (or through a helper that
	// takes it) so readers never observe a half-updated slice.
	mediaMu    sync.RWMutex
	wallImages []WallImage
	videos     []Video
	floorMedia = map[int]*floorMediaState{}
)

// stopVideosLocked terminates the audio processes of vs and clears every
// playback reference. Caller must hold mediaMu for writing.
func stopVideosLocked(vs []Video) {
	for i := range vs {
		vs[i].Playing = false
		if vs[i].Audio != nil {
			audioKiller(vs[i].Audio)
			vs[i].Audio = nil
		}
	}
}

// mediaResetAll discards every media set (current floor and parked floors)
// and kills all audio processes. Used when a brand new world is created.
func mediaResetAll() {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	for _, st := range floorMedia {
		if st != nil {
			stopVideosLocked(st.Videos)
		}
	}
	wallImages, videos = nil, nil
	floorMedia = map[int]*floorMediaState{}
}

// mediaSwitchFloor parks the media of floor "from" and activates the media of
// floor "to". Videos on the outgoing floor are stopped and their audio
// processes terminated; when the player returns the media set is restored
// (videos come back stopped, without any audio process).
func mediaSwitchFloor(from, to int) {
	if from == to {
		return
	}
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	if len(wallImages) > 0 || len(videos) > 0 {
		floorMedia[from] = &floorMediaState{Images: wallImages, Videos: videos}
	} else {
		delete(floorMedia, from)
	}
	if st, ok := floorMedia[to]; ok && st != nil {
		wallImages, videos = st.Images, st.Videos
		delete(floorMedia, to)
	} else {
		wallImages, videos = nil, nil
	}
}

// mediaReplaceAll swaps the complete media set (used by save loading, which
// must replace rather than append). All previous playback is terminated.
func mediaReplaceAll(imgs []WallImage, vids []Video) {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	for _, st := range floorMedia {
		if st != nil {
			stopVideosLocked(st.Videos)
		}
	}
	floorMedia = map[int]*floorMediaState{}
	wallImages, videos = imgs, vids
}

// mediaReplaceWorld installs a full world's media: the current floor becomes
// live and every other floor is parked.
func mediaReplaceWorld(current int, perFloor map[int]*floorMediaState) {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	for _, st := range floorMedia {
		if st != nil {
			stopVideosLocked(st.Videos)
		}
	}
	floorMedia = map[int]*floorMediaState{}
	wallImages, videos = nil, nil
	for f, st := range perFloor {
		if st == nil {
			continue
		}
		if f == current {
			wallImages, videos = st.Images, st.Videos
			continue
		}
		floorMedia[f] = st
	}
}

// mediaReplaceFloor replaces the media set of a single floor.
func mediaReplaceFloor(f, current int, imgs []WallImage, vids []Video) {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	if f == current {
		stopVideosLocked(videos)
		delete(floorMedia, f)
		wallImages, videos = imgs, vids
		return
	}
	if st, ok := floorMedia[f]; ok && st != nil {
		stopVideosLocked(st.Videos)
	}
	floorMedia[f] = &floorMediaState{Images: imgs, Videos: vids}
}

// currentMediaCopy returns copies of the live current-floor media slices.
func currentMediaCopy() ([]WallImage, []Video) {
	mediaMu.RLock()
	defer mediaMu.RUnlock()
	return append([]WallImage(nil), wallImages...), append([]Video(nil), videos...)
}

// mediaForFloor returns a copy of the media set belonging to floor f.
func mediaForFloor(f, current int) ([]WallImage, []Video) {
	mediaMu.RLock()
	defer mediaMu.RUnlock()
	if f == current {
		return append([]WallImage(nil), wallImages...), append([]Video(nil), videos...)
	}
	if st, ok := floorMedia[f]; ok && st != nil {
		return append([]WallImage(nil), st.Images...), append([]Video(nil), st.Videos...)
	}
	return nil, nil
}

// stopAllPlayback stops every video in the live set and in parked floors,
// terminating all audio processes without dropping the media itself.
func stopAllPlayback() {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	for _, st := range floorMedia {
		if st != nil {
			stopVideosLocked(st.Videos)
		}
	}
}

// mediaShutdown is the exit path: stop every playback, terminate every audio
// process and drop all references.
func mediaShutdown() {
	mediaResetAll()
}

// mediaStoreSnapshot is a complete, detached copy of the media store: the live
// current-floor slices plus every parked floor set.
type mediaStoreSnapshot struct {
	images []WallImage
	videos []Video
	floors map[int]*floorMediaState
}

func snapshotMediaStore() mediaStoreSnapshot {
	mediaMu.RLock()
	defer mediaMu.RUnlock()
	s := mediaStoreSnapshot{
		images: append([]WallImage(nil), wallImages...),
		videos: append([]Video(nil), videos...),
		floors: make(map[int]*floorMediaState, len(floorMedia)),
	}
	for f, st := range floorMedia {
		if st == nil {
			s.floors[f] = nil
			continue
		}
		s.floors[f] = &floorMediaState{
			Images: append([]WallImage(nil), st.Images...),
			Videos: append([]Video(nil), st.Videos...),
		}
	}
	return s
}

// restoreMediaStore reinstalls a snapshot, terminating whatever playback is
// currently live or parked.
func restoreMediaStore(s mediaStoreSnapshot) {
	mediaMu.Lock()
	defer mediaMu.Unlock()
	stopVideosLocked(videos)
	for _, st := range floorMedia {
		if st != nil {
			stopVideosLocked(st.Videos)
		}
	}
	wallImages, videos = s.images, s.videos
	floorMedia = s.floors
	if floorMedia == nil {
		floorMedia = map[int]*floorMediaState{}
	}
}

func sanitizeArtPath(path string) (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("HOME directory not found")
	}
	full := path
	if !filepath.IsAbs(full) {
		full = filepath.Join(home, path)
	}
	full = filepath.Clean(full)
	rel, err := filepath.Rel(home, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("only files under ~/ are allowed")
	}
	return full, nil
}

func readArtFile(path string) ([]string, error) {
	full, err := sanitizeArtPath(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	raw := strings.Split(string(data), "\n")
	lines := make([]string, 0, len(raw))
	for _, l := range raw {
		l = strings.TrimRight(l, "\r")
		lines = append(lines, l)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

func readArtBytes(path string) ([]byte, error) {
	full, err := sanitizeArtPath(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func isRealImageExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp", ".webp":
		return true
	}
	return false
}

func asciiImage(img image.Image, maxCols int) ([]string, [][]uint32) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return []string{""}, [][]uint32{{0}}
	}
	if maxCols < 8 {
		maxCols = 8
	}
	if maxCols > w {
		maxCols = w
	}
	rows := int(float64(maxCols) * float64(h) / float64(w) * 0.5)
	if rows < 1 {
		rows = 1
	}
	if rows > 60 {
		rows = 60
		maxCols = int(float64(rows) * float64(w) / float64(h) * 2)
		if maxCols < 8 {
			maxCols = 8
		}
	}
	ramp := []rune(" .·:;!%#@")
	lines := make([]string, 0, rows)
	colors := make([][]uint32, 0, rows)
	for r := 0; r < rows; r++ {
		line := make([]rune, maxCols)
		colRow := make([]uint32, maxCols)
		for c := 0; c < maxCols; c++ {
			x0 := b.Min.X + c*w/maxCols
			x1 := b.Min.X + (c+1)*w/maxCols
			y0 := b.Min.Y + r*h/rows
			y1 := b.Min.Y + (r+1)*h/rows
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if y1 <= y0 {
				y1 = y0 + 1
			}
			var rs, gs, bs, n int64
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					cr, cg, cb, _ := img.At(x, y).RGBA()
					rs += int64(cr >> 8)
					gs += int64(cg >> 8)
					bs += int64(cb >> 8)
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			R := byte(rs / n)
			G := byte(gs / n)
			B := byte(bs / n)
			lum := (299*int(R) + 587*int(G) + 114*int(B)) / 1000
			idx := int(lum) * (len(ramp) - 1) / 255
			if idx >= len(ramp) {
				idx = len(ramp) - 1
			}
			line[c] = ramp[idx]
			colRow[c] = uint32(R)<<16 | uint32(G)<<8 | uint32(B)
		}
		lines = append(lines, string(line))
		colors = append(colors, colRow)
	}
	return lines, colors
}

func loadMediaFrames(path string) ([]WallImage, error) {
	data, err := readArtBytes(path)
	if err != nil {
		return nil, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot decode image %s: %v", path, err)
	}
	_ = cfg
	if format == "gif" {
		g, err := gif.DecodeAll(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("cannot decode GIF: %v", err)
		}
		if len(g.Image) == 0 {
			return nil, fmt.Errorf("GIF has no frames")
		}
		var frames []WallImage
		maxW, maxH := 0, 0
		var ascii [][]string
		var asciiCol [][][]uint32
		for _, f := range g.Image {
			a, col := asciiImage(f, 44)
			ascii = append(ascii, a)
			asciiCol = append(asciiCol, col)
			if len(a) > maxH {
				maxH = len(a)
			}
			for _, l := range a {
				if len(l) > maxW {
					maxW = len(l)
				}
			}
		}
		for fi, a := range ascii {
			pad := make([]string, maxH)
			padCol := make([][]uint32, maxH)
			for i, l := range a {
				pad[i] = l
				rc := asciiCol[fi][i]
				for len(pad[i]) < maxW {
					pad[i] += " "
				}
				rc2 := make([]uint32, maxW)
				copy(rc2, rc)
				for j := len(rc); j < maxW; j++ {
					rc2[j] = 0
				}
				padCol[i] = rc2
			}
			for i := len(a); i < maxH; i++ {
				pad[i] = strings.Repeat(" ", maxW)
				padCol[i] = make([]uint32, maxW)
			}
			frame := makeWallImage(pad, 0, 0)
			frame.Colors = padCol
			frames = append(frames, frame)
		}
		return frames, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot decode image: %v", err)
	}
	lines, col := asciiImage(img, 44)
	frame := makeWallImage(lines, 0, 0)
	frame.Colors = col
	return []WallImage{frame}, nil
}

func makeWallImage(lines []string, x, y int) WallImage {
	runes := make([][]rune, len(lines))
	w := 1
	for i, l := range lines {
		runes[i] = []rune(l)
		if len(runes[i]) > w {
			w = len(runes[i])
		}
	}
	return WallImage{X: x, Y: y, Lines: lines, Runes: runes, W: w, H: len(lines)}
}

func imgLinkAt(x, y int) (int, int, *WallImage) {
	mediaMu.RLock()
	defer mediaMu.RUnlock()
	for i := range videos {
		v := &videos[i]
		if v.X != x || v.Y != y || !v.Playing || len(v.Frames) == 0 {
			continue
		}
		idx := 0
		if v.Speed > 0 {
			idx = int(time.Since(v.Start)/v.Speed) % len(v.Frames)
		}
		// Return a copy so the render loop never aliases a slice that a
		// concurrent command may reallocate or shift under it.
		f := v.Frames[idx]
		return 1, i, &f
	}
	for i := range wallImages {
		if wallImages[i].X == x && wallImages[i].Y == y {
			im := wallImages[i]
			return 0, i, &im
		}
	}
	return -1, -1, nil
}

func mediaCell(img *WallImage, egg int, wx float64, y, ds, de int) (rune, uint32, bool) {
	if img != nil {
		if img.H > 0 && img.W > 0 {
			c := int(wx * float64(img.W))
			if c >= img.W {
				c = img.W - 1
			}
			rr := (y - ds) * img.H / (de - ds + 1)
			if rr >= img.H {
				rr = img.H - 1
			}
			var col uint32
			if rr < len(img.Colors) && c < len(img.Colors[rr]) {
				col = img.Colors[rr][c]
			}
			if rr < len(img.Runes) && c < len(img.Runes[rr]) {
				return img.Runes[rr][c], col, true
			}
			return ' ', col, true
		}
		return ' ', 0, true
	}
	if egg > 0 {
		pat := eggPatterns[egg]
		c := int(wx * 8)
		if c > 7 {
			c = 7
		}
		row := (y - ds) * 8 / (de - ds + 1)
		if row > 7 {
			row = 7
		}
		if ch := pat[row][c]; ch != ' ' {
			return ch, 0, true
		}
		return ' ', 0, false
	}
	return 0, 0, false
}

var egGlyphs = []rune{'&', ';', '~', '%', '/', '=', '$', '^', '!', '*', '?'}

var eggPatterns [][8][8]rune

func genEggPattern(rng *rand.Rand) [8][8]rune {
	for tries := 0; tries < 24; tries++ {
		p := genEggPatternOnce(rng)
		if eggFilled(p) > 0 {
			return p
		}
	}
	// fallback：soliddiamond
	glyph := egGlyphs[rng.Intn(len(egGlyphs))]
	return genFromPred(func(dx, dy float64) bool { return absF(dx)+absF(dy) <= 3.5 }, glyph)
}

func eggFilled(p [8][8]rune) int {
	n := 0
	for r := 0; r < 8; r++ {
		for c := 0; c < 8; c++ {
			if p[r][c] != ' ' {
				n++
			}
		}
	}
	return n
}

func genFromPred(pred func(dx, dy float64) bool, glyph rune) [8][8]rune {
	var p [8][8]rune
	for r := range p {
		for c := range p[r] {
			p[r][c] = ' '
		}
	}
	for r := 0; r < 8; r++ {
		for c := 0; c < 8; c++ {
			if pred(float64(c)-3.5, float64(r)-3.5) {
				p[r][c] = glyph
			}
		}
	}
	return p
}

func genEggPatternOnce(rng *rand.Rand) [8][8]rune {
	glyph := egGlyphs[rng.Intn(len(egGlyphs))]
	var pred func(dx, dy float64) bool
	fam := rng.Intn(11)
	k := 1.5 + rng.Float64()*2.2 // coresize 1.5~3.7
	k2 := 1.0 + rng.Float64()*1.5
	t := 1 + rng.Intn(2) // stripe/crossthickness

	switch fam {
	case 0: // soliddiamond
		pred = func(dx, dy float64) bool { return absF(dx)+absF(dy) <= k }
	case 1: // solidcircle
		pred = func(dx, dy float64) bool { return dx*dx+dy*dy <= k*k }
	case 2:
		pred = func(dx, dy float64) bool { return maxAbs(dx, dy) <= k }
	case 3: // largesquare frame
		pred = func(dx, dy float64) bool { return maxAbs(dx, dy) <= k && maxAbs(dx, dy) > k-2 }
	case 4: // cross
		pred = func(dx, dy float64) bool { return absF(dx) <= float64(t) || absF(dy) <= float64(t) }
	case 5: // diamond ring
		pred = func(dx, dy float64) bool {
			d := absF(dx) + absF(dy)
			return d <= k && d > k-1.5
		}
	case 6: // circle ring
		pred = func(dx, dy float64) bool {
			d := math.Sqrt(dx*dx + dy*dy)
			return d <= k && d > k-k2
		}
	case 7: // hourglass（narrow waist）
		pred = func(dx, dy float64) bool {
			return absF(dx) <= k-absF(dy)
		}
	case 8: // corner squares
		pred = func(dx, dy float64) bool { return absF(dx) >= k2 && absF(dy) >= k2 }
	case 9: // double square ring
		pred = func(dx, dy float64) bool {
			m := maxAbs(dx, dy)
			return m <= k && m > k-0.9
		}
	default:
		pred = func(dx, dy float64) bool { return absF(dx-dy) <= 1.1 || absF(dx+dy) <= 1.1 }
	}

	setEggDebug(fmt.Sprintf("fam=%d k=%.2f k2=%.2f t=%d glyph=%q", fam, k, k2, t, glyph))
	return genFromPred(pred, glyph)
}

var (
	eggDebugMu sync.Mutex
	eggDebug   string
)

func setEggDebug(s string) {
	eggDebugMu.Lock()
	eggDebug = s
	eggDebugMu.Unlock()
}

func getEggDebug() string {
	eggDebugMu.Lock()
	defer eggDebugMu.Unlock()
	return eggDebug
}

func absF(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func maxAbs(a, b float64) float64 {
	if absF(a) > absF(b) {
		return absF(a)
	}
	return absF(b)
}

// ---- command ----

func parseWallPos(args []string) (x, y int, ok bool) {
	if len(args) >= 2 {
		if ix, err1 := strconv.Atoi(args[len(args)-2]); err1 == nil {
			if iy, err2 := strconv.Atoi(args[len(args)-1]); err2 == nil {
				return ix, iy, true
			}
		}
	}
	if wx, wy, found := nearbyWallCell(); found {
		return wx, wy, true
	}
	return frontCell()
}

func homeMediaList(kind string) string {
	var exts []string
	if kind == "img" {
		exts = []string{".png", ".jpg", ".jpeg", ".gif"}
	} else {
		exts = []string{".gif", ".mp4"}
	}
	files := homeMediaFiles(exts...)
	if len(files) == 0 {
		return "(no " + kind + " files in ~: " + strings.Join(exts, " ") + ")"
	}
	return "~/ " + kind + " files:\n  " + strings.Join(files, "\n  ")
}

func homeMediaFiles(exts ...string) []string {
	home := os.Getenv("HOME")
	if home == "" {
		return nil
	}
	var found []string
	dir, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	for _, e := range dir {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		for _, want := range exts {
			if ext == want {
				found = append(found, name)
				break
			}
		}
	}
	return found
}

func cmdImg(args []string) (string, int) {
	if len(args) < 1 {
		return "Usage: img load <file> [x y] | list | remove <id>", 1
	}
	switch args[0] {
	case "load":
		if len(args) < 2 {
			return "Usage: img load <file> [x y]", 1
		}
		path := args[1]
		rest := args[2:]
		x, y, ok := parseWallPos(rest)
		if !ok {
			return "No wall position available", 1
		}
		var lines []string
		var colors [][]uint32
		note := "ASCII text art"
		if isRealImageExt(path) {
			frames, err := loadMediaFrames(path)
			if err != nil {
				return "Decode failed: " + err.Error(), 1
			}
			lines = frames[0].Lines
			colors = frames[0].Colors
			note = "Real image to color ASCII"
		} else {
			l, err := readArtFile(path)
			if err != nil {
				return "Read failed: " + err.Error(), 1
			}
			lines = l
		}
		im := makeWallImage(lines, x, y)
		im.Colors = colors
		mediaMu.Lock()
		wallImages = append(wallImages, im)
		n := len(wallImages)
		mediaMu.Unlock()
		return fmt.Sprintf("Image #%d placed on wall (%d,%d) (%s), size %dx%d", n, x, y, note, im.W, im.H), 0
	case "list":
		var out []string
		if s := homeMediaList("img"); s != "" {
			out = append(out, s)
		}
		imgs, _ := currentMediaCopy()
		if len(imgs) > 0 {
			out = append(out, "", "Images placed on walls:")
			for i, im := range imgs {
				out = append(out, fmt.Sprintf("#%d image (%d,%d) %dx%d", i+1, im.X, im.Y, im.W, im.H))
			}
		}
		if len(out) == 0 {
			return "No wall images and no image files under ~/", 0
		}
		return strings.Join(out, "\n"), 0
	case "remove":
		if len(args) < 2 {
			mediaMu.RLock()
			n := len(wallImages)
			mediaMu.RUnlock()
			return fmt.Sprintf("Usage: img remove <id|all> (currently %d)", n), 1
		}
		if args[1] == "all" {
			mediaMu.Lock()
			n := len(wallImages)
			wallImages = nil
			mediaMu.Unlock()
			return fmt.Sprintf("Removed all %d images", n), 0
		}
		id, err := strconv.Atoi(args[1])
		mediaMu.Lock()
		defer mediaMu.Unlock()
		if err != nil || id < 1 || id > len(wallImages) {
			if len(wallImages) == 0 {
				return "No wall images to remove", 1
			}
			return fmt.Sprintf("Invalid id (1-%d)", len(wallImages)), 1
		}
		wallImages = append(wallImages[:id-1], wallImages[id:]...)
		return fmt.Sprintf("Removed image #%d", id), 0
	}
	return "Unknown subcommand: " + args[0], 1
}

func cmdVideo(args []string) (string, int) {
	if len(args) < 1 {
		return "Usage: video play <file> [x y] | list | stop <id> | remove <id>", 1
	}
	switch args[0] {
	case "play":
		if len(args) < 2 {
			return "Usage: video play <file> [x y]", 1
		}
		path := args[1]
		rest := args[2:]
		x, y, ok := parseWallPos(rest)
		if !ok {
			return "No wall position available", 1
		}
		ext := strings.ToLower(filepath.Ext(path))
		var frames []WallImage
		var srate time.Duration = 150 * time.Millisecond
		src := ""
		fps := 0
		var audio audioProcess
		switch {
		case ext == ".mp4":
			f, f0, hasAudio0, err := decodeVideoFrames(avPath(path))
			if err != nil {
				return "mp4 failed: " + err.Error() + " (mp4 needs ffmpeg; .gif/.png or text frames also work)", 1
			}
			frames = f
			fps = f0
			srate = time.Second / time.Duration(fps)
			src = fmt.Sprintf("mp4 to color ASCII %dfps %d frames", fps, len(frames))
			if hasAudio0 {
				a, player := audioStarter(avPath(path))
				audio = a
				if player != "" {
					src += fmt.Sprintf(" + audio (%s)", player)
				} else {
					src += ", no audio player (ffplay/termux-media-player)"
				}
			}
			if len(frames) >= maxVideoFrames {
				src += " (too long; first 10 minutes only)"
			}
		case ext == ".gif":
			f, err := loadMediaFrames(path)
			if err != nil {
				return "Decode failed: " + err.Error(), 1
			}
			frames = f
			src = fmt.Sprintf("GIF animation %d frames", len(frames))
		case isRealImageExt(path):
			f, err := loadMediaFrames(path)
			if err != nil {
				return "Decode failed: " + err.Error(), 1
			}
			frames = []WallImage{f[0], f[0]}
			src = "Looping image"
		default:
			lines, err := readArtFile(path)
			if err != nil {
				return "Read failed: " + err.Error(), 1
			}
			f := splitFrames(lines)
			if len(f) == 0 {
				return "Empty or invalid video file (frames are separated by a --- line)", 1
			}
			frames = f
			src = "ASCII text frames"
		}
		v := Video{X: x, Y: y, Frames: frames, Speed: srate, Playing: true, Start: time.Now(), FPS: fps, Audio: audio}
		mediaMu.Lock()
		videos = append(videos, v)
		n := len(videos)
		mediaMu.Unlock()
		return fmt.Sprintf("Video #%d playing on wall (%d,%d) (%s, %s; use video stop)", n, x, y, src, srate.Round(time.Millisecond)), 0
	case "stop":
		mediaMu.Lock()
		defer mediaMu.Unlock()
		if len(args) < 2 {
			n := 0
			for i := range videos {
				if videos[i].Playing || videos[i].Audio != nil {
					n++
				}
				videos[i].Playing = false
				if videos[i].Audio != nil {
					audioKiller(videos[i].Audio)
					videos[i].Audio = nil
				}
			}
			if n == 0 {
				return "No videos playing", 0
			}
			return fmt.Sprintf("Stopped all %d videos (including audio)", n), 0
		}
		id, err := strconv.Atoi(args[1])
		if err != nil || id < 1 || id > len(videos) {
			if len(videos) == 0 {
				return "No videos to stop", 1
			}
			return fmt.Sprintf("Invalid id (1-%d)", len(videos)), 1
		}
		wasPlaying := videos[id-1].Playing || videos[id-1].Audio != nil
		videos[id-1].Playing = false
		if videos[id-1].Audio != nil {
			audioKiller(videos[id-1].Audio)
			videos[id-1].Audio = nil
		}
		if !wasPlaying {
			return fmt.Sprintf("Video #%d is already stopped", id), 0
		}
		return fmt.Sprintf("Stopped video #%d (including audio)", id), 0
	case "list":
		var out []string
		if s := homeMediaList("video"); s != "" {
			out = append(out, s)
			out = append(out, "(.gif/.mp4/.jpg/.png can be played; mp4 needs ffmpeg)")
		}
		_, vs := currentMediaCopy()
		if len(vs) > 0 {
			out = append(out, "", "Videos placed on walls:")
			for i, v := range vs {
				st := "stopped"
				if v.Playing {
					st = "playing"
				}
				aud := "silent"
				if v.Audio != nil {
					aud = "audio"
				}
				fpsS := ""
				if v.FPS > 0 {
					fpsS = fmt.Sprintf(" %dfps", v.FPS)
				}
				out = append(out, fmt.Sprintf("#%d video (%d,%d) %d frames%s %s %s", i+1, v.X, v.Y, len(v.Frames), fpsS, aud, st))
			}
		}
		if len(out) == 0 {
			return "No videos and no video files under ~/", 0
		}
		return strings.Join(out, "\n"), 0
	case "remove":
		if len(args) < 2 {
			mediaMu.RLock()
			n := len(videos)
			mediaMu.RUnlock()
			return fmt.Sprintf("Usage: video remove <id|all> (currently %d)", n), 1
		}
		mediaMu.Lock()
		defer mediaMu.Unlock()
		if args[1] == "all" {
			n := len(videos)
			stopVideosLocked(videos)
			videos = nil
			return fmt.Sprintf("Removed all %d videos (including audio)", n), 0
		}
		id, err := strconv.Atoi(args[1])
		if err != nil || id < 1 || id > len(videos) {
			if len(videos) == 0 {
				return "No videos to remove", 1
			}
			return fmt.Sprintf("Invalid id (1-%d)", len(videos)), 1
		}
		stopVideosLocked(videos[id-1 : id])
		videos = append(videos[:id-1], videos[id:]...)
		return fmt.Sprintf("Removed video #%d", id), 0
	}
	return "Unknown subcommand: " + args[0], 1
}

func splitFrames(lines []string) []WallImage {
	var frames []WallImage
	var cur []string
	flush := func() {
		nonEmpty := false
		for _, l := range cur {
			if strings.TrimSpace(l) != "" {
				nonEmpty = true
				break
			}
		}
		if nonEmpty {
			frames = append(frames, makeWallImage(cur, 0, 0))
		}
		cur = nil
	}
	for _, l := range lines {
		if strings.TrimSpace(l) == "---" {
			flush()
			continue
		}
		cur = append(cur, l)
	}
	flush()
	return frames
}
