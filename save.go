package main

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---- RAMAP saveformat ----
// + door x,y,open(8*n) + grid w*h byte

const rmapMagic = "RAMAP"
const rmapVersion = 0x04
const worldVersion = 0x05

const (
	chunkEggClaimed = 1
	chunkExplored   = 2
	chunkShards     = 3
	chunkFOV        = 4
	chunkWallStyle  = 5
	chunkMinimap    = 6
	chunkEggIndices = 7
	chunkMedia      = 8
)

type savedImage struct {
	X, Y, W, H int
	Lines      []string
	Colors     [][]uint32
}

type savedVideo struct {
	X, Y    int
	Frames  []savedImage
	SpeedMS int64
	FPS     int
}

type savedMedia struct {
	Images []savedImage
	Videos []savedVideo
}

func appendChunk(buf []byte, typ byte, payload []byte) []byte {
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(len(payload)))
	buf = append(buf, typ)
	buf = append(buf, size[:]...)
	return append(buf, payload...)
}

func linesToRunes(lines []string) [][]rune {
	out := make([][]rune, len(lines))
	for i, line := range lines {
		out[i] = []rune(line)
	}
	return out
}

// snapshotMediaForFloor encodes the media set belonging to floor f. The live
// (current) floor's set is read from the globals; any other floor's set is read
// from the parked floorMedia maps.
func snapshotMediaForFloor(f, liveFloor int) ([]byte, error) {
	imgs, vids := mediaForFloor(f, liveFloor)
	return encodeMediaState(imgs, vids)
}

func encodeMediaState(imgs []WallImage, vids []Video) ([]byte, error) {
	snap := savedMedia{}
	for _, im := range imgs {
		snap.Images = append(snap.Images, savedImage{X: im.X, Y: im.Y, W: im.W, H: im.H, Lines: im.Lines, Colors: im.Colors})
	}
	for _, v := range vids {
		sv := savedVideo{X: v.X, Y: v.Y, SpeedMS: v.Speed.Milliseconds(), FPS: v.FPS}
		for _, f := range v.Frames {
			sv.Frames = append(sv.Frames, savedImage{X: f.X, Y: f.Y, W: f.W, H: f.H, Lines: f.Lines, Colors: f.Colors})
		}
		snap.Videos = append(snap.Videos, sv)
	}
	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(snap); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// decodeMediaState strictly decodes a media blob. Any structural problem is an
// error: callers must not silently fall back to partial media.
func decodeMediaState(data []byte) (*floorMediaState, error) {
	var snap savedMedia
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&snap); err != nil {
		return nil, fmt.Errorf("media data is corrupt: %v", err)
	}
	st := &floorMediaState{}
	for i, im := range snap.Images {
		wi, err := mediaImageFromSaved(im)
		if err != nil {
			return nil, fmt.Errorf("wall image #%d: %v", i+1, err)
		}
		st.Images = append(st.Images, wi)
	}
	for i, sv := range snap.Videos {
		if len(sv.Frames) == 0 {
			return nil, fmt.Errorf("video #%d has no frames", i+1)
		}
		if sv.SpeedMS < 0 {
			return nil, fmt.Errorf("video #%d has negative speed", i+1)
		}
		// Restored videos are stopped and hold no audio process.
		v := Video{X: sv.X, Y: sv.Y, Speed: time.Duration(sv.SpeedMS) * time.Millisecond, FPS: sv.FPS}
		for j, f := range sv.Frames {
			wi, err := mediaImageFromSaved(f)
			if err != nil {
				return nil, fmt.Errorf("video #%d frame #%d: %v", i+1, j+1, err)
			}
			v.Frames = append(v.Frames, wi)
		}
		st.Videos = append(st.Videos, v)
	}
	return st, nil
}

func mediaImageFromSaved(im savedImage) (WallImage, error) {
	if im.W < 0 || im.H < 0 {
		return WallImage{}, fmt.Errorf("negative size %dx%d", im.W, im.H)
	}
	if im.H != len(im.Lines) {
		return WallImage{}, fmt.Errorf("height %d does not match %d lines", im.H, len(im.Lines))
	}
	if im.H > 0 && len(im.Colors) != 0 && len(im.Colors) != im.H {
		return WallImage{}, fmt.Errorf("colour rows %d do not match height %d", len(im.Colors), im.H)
	}
	for r, line := range im.Lines {
		if len(line) > im.W && im.W > 0 {
			return WallImage{}, fmt.Errorf("line %d is wider than declared width %d", r, im.W)
		}
		if len(im.Colors) == im.H && len(im.Colors[r]) != im.W && im.W > 0 {
			return WallImage{}, fmt.Errorf("colour row %d width does not match %d", r, im.W)
		}
	}
	return WallImage{X: im.X, Y: im.Y, W: im.W, H: im.H, Lines: im.Lines, Runes: linesToRunes(im.Lines), Colors: im.Colors}, nil
}

func saveHeaderSize(doorCount int) int {
	return 70 + 9*doorCount
}

func writeFloat64(b []byte, off int, v float64) {
	binary.LittleEndian.PutUint64(b[off:], math.Float64bits(v))
}

func readFloat64(b []byte, off int) float64 {
	return math.Float64frombits(binary.LittleEndian.Uint64(b[off:]))
}

func savePath(name string) (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("HOME directory not found")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "world"
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.Contains(name, "/") || strings.Contains(name, "..") {
		return "", fmt.Errorf("save name must not contain a path or ..; only ~/ is allowed")
	}
	if !strings.HasSuffix(name, ".rmap") {
		name += ".rmap"
	}
	return filepath.Join(home, name), nil
}

func cmdSave(args []string) (string, int) {
	if gameMap.infinite {
		return "Infinite worlds cannot be saved as RAMAP v0x04; switch to a finite world first", 1
	}
	p, err := savePath(joinArgs(args))
	if err != nil {
		return err.Error(), 1
	}
	if worldMode {
		return writeWorldSave(p)
	}
	return writeRAMAPV4(p)
}

func writeRAMAPV4(p string) (string, int) {
	return writeRAMAPV4WithMedia(p, currentFloor, currentFloor)
}

// writeRAMAPV4WithMedia writes a single-floor RAMAP v4 save. The media chunk
// carries the media set belonging to floor mediaFloor; liveFloor identifies
// which floor currently owns the globals (it may differ during a "level save"
// of another floor).
func writeRAMAPV4WithMedia(p string, mediaFloor, liveFloor int) (string, int) {
	grid := append([]byte{}, gameMap.grid...)
	hs := saveHeaderSize(len(doors))
	buf := make([]byte, hs+len(grid))
	copy(buf, rmapMagic)
	buf[5] = rmapVersion
	binary.LittleEndian.PutUint64(buf[6:], uint64(gameMap.seed))
	binary.LittleEndian.PutUint32(buf[14:], uint32(gameMap.width))
	binary.LittleEndian.PutUint32(buf[18:], uint32(gameMap.height))
	binary.LittleEndian.PutUint32(buf[22:], uint32(currentFloor))
	writeFloat64(buf, 26, player.x)
	writeFloat64(buf, 34, player.y)
	writeFloat64(buf, 42, player.angle)
	writeFloat64(buf, 50, player.pitch)
	writeFloat64(buf, 58, player.camHeight)
	binary.LittleEndian.PutUint32(buf[66:], uint32(len(doors)))
	for i, d := range doors {
		off := 70 + i*9
		binary.LittleEndian.PutUint32(buf[off:], uint32(d.X))
		binary.LittleEndian.PutUint32(buf[off+4:], uint32(d.Y))
		if d.Open {
			buf[off+8] = 1
		}
	}
	copy(buf[hs:], grid)
	if len(gameMap.eggClaimed) == len(grid) {
		buf = appendChunk(buf, chunkEggClaimed, gameMap.eggClaimed)
	}
	if len(gameMap.explored) == len(grid) {
		buf = appendChunk(buf, chunkExplored, gameMap.explored)
	}
	shardBytes := make([]byte, len(shards))
	for i, got := range shards {
		if got {
			shardBytes[i] = 1
		}
	}
	buf = appendChunk(buf, chunkShards, shardBytes)
	fov := make([]byte, 8)
	writeFloat64(fov, 0, settings.FOV)
	buf = appendChunk(buf, chunkFOV, fov)
	style := make([]byte, 4)
	binary.LittleEndian.PutUint32(style, uint32(wallStyle))
	buf = appendChunk(buf, chunkWallStyle, style)
	mini := []byte{0}
	if settings.showMinimap {
		mini[0] = 1
	}
	buf = appendChunk(buf, chunkMinimap, mini)
	if len(gameMap.egg) == len(grid) {
		eggs := make([]byte, 4*len(grid))
		for i, v := range gameMap.egg {
			binary.LittleEndian.PutUint32(eggs[i*4:], uint32(v))
		}
		buf = appendChunk(buf, chunkEggIndices, eggs)
	}
	if media, err := snapshotMediaForFloor(mediaFloor, liveFloor); err != nil {
		return "Save failed: " + err.Error(), 1
	} else if len(media) > 0 {
		buf = appendChunk(buf, chunkMedia, media)
	}
	if err := os.WriteFile(p, buf, 0644); err != nil {
		return "Save failed: " + err.Error(), 1
	}
	return fmt.Sprintf("Saved %s (%.2f MB, RAMAP %dx%d floor%d seed%d doors%d shards%d/%d)",
		p, float64(len(buf))/1024/1024, gameMap.width, gameMap.height, currentFloor, gameMap.seed, len(doors), shardProgress(), shardCount), 0
}

func cmdLoad(args []string) (string, int) {
	p, err := savePath(joinArgs(args))
	if err != nil {
		return err.Error(), 1
	}
	return loadSaveFromPath(p)
}

func cmdRename(args []string) (string, int) {
	if len(args) < 2 {
		return "Usage: rename <old save> <new save>", 1
	}
	oldPath, err := savePath(args[0])
	if err != nil {
		return err.Error(), 1
	}
	newPath, err := savePath(args[1])
	if err != nil {
		return err.Error(), 1
	}
	if oldPath == newPath {
		return "Old and new save names are identical", 1
	}
	if _, err := os.Stat(oldPath); err != nil {
		return "Save not found: " + args[0], 1
	}
	if _, err := os.Stat(newPath); err == nil {
		return "Target save already exists: " + args[1], 1
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		return "Rename failed: " + err.Error(), 1
	}
	return fmt.Sprintf("Renamed to %s", filepath.Base(newPath)), 0
}

func resolveStartupSavePath(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", fmt.Errorf("-s needs a save path")
	}
	home := os.Getenv("HOME")
	if strings.HasPrefix(arg, "~/") {
		arg = filepath.Join(home, arg[2:])
	}
	if filepath.IsAbs(arg) {
		if _, err := os.Stat(arg); err == nil {
			return arg, nil
		}
		if !strings.HasSuffix(arg, ".rmap") {
			if _, err := os.Stat(arg + ".rmap"); err == nil {
				return arg + ".rmap", nil
			}
		}
		return "", fmt.Errorf("save not found: %s", arg)
	}
	cands := []string{arg}
	if !strings.HasSuffix(arg, ".rmap") {
		cands = append(cands, arg+".rmap")
	}
	if home != "" && !strings.Contains(arg, "/") {
		cands = append(cands, filepath.Join(home, arg))
		if !strings.HasSuffix(arg, ".rmap") {
			cands = append(cands, filepath.Join(home, arg+".rmap"))
		}
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			abs, _ := filepath.Abs(c)
			return abs, nil
		}
	}
	return "", fmt.Errorf("save not found: %s", arg)
}

func loadSaveFromPath(p string) (string, int) {
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Sprintf("Cannot read %s", p), 1
	}
	if len(data) < 22 || string(data[:5]) != rmapMagic {
		return fmt.Sprintf("%s is not a valid save (missing RAMAP header)", filepath.Base(p)), 1
	}
	ver := data[5]
	if ver == worldVersion {
		return loadWorldSave(data)
	}
	m := &Map{}
	m.seed = int64(binary.LittleEndian.Uint64(data[6:14]))
	m.width = int(binary.LittleEndian.Uint32(data[14:18]))
	m.height = int(binary.LittleEndian.Uint32(data[18:22]))
	if m.width < 7 || m.height < 7 || m.width > 20000 || m.height > 20000 {
		return "Invalid save dimensions; refused to load", 1
	}
	want := m.width * m.height
	var loadedDoors []Door
	var loadedFloor = 1
	loadedShards := [shardCount]bool{}
	var loadedMedia *floorMediaState
	loadedFOV := settings.FOV
	loadedMinimap := settings.showMinimap
	loadedStyle := wallStyle
	switch ver {
	case rmapVersion, 0x02:
		doorCount := int(binary.LittleEndian.Uint32(data[66:70]))
		hs := saveHeaderSize(doorCount)
		if hs+want > len(data) {
			return fmt.Sprintf("Incomplete save (expected at least %d bytes, got %d)", hs+want, len(data)), 1
		}
		if ver == 0x02 && hs+want != len(data) {
			return fmt.Sprintf("Incomplete save (expected %d bytes, got %d)", hs+want, len(data)), 1
		}
		loadedFloor = int(binary.LittleEndian.Uint32(data[22:26]))
		loadedDoors = make([]Door, 0, doorCount)
		for i := 0; i < doorCount; i++ {
			off := 70 + i*9
			d := Door{
				X:    int(binary.LittleEndian.Uint32(data[off:])),
				Y:    int(binary.LittleEndian.Uint32(data[off+4:])),
				Open: data[off+8] != 0,
			}
			loadedDoors = append(loadedDoors, d)
		}
		m.grid = append([]byte{}, data[hs:hs+want]...)
		player.x = readFloat64(data, 26)
		player.y = readFloat64(data, 34)
		player.angle = readFloat64(data, 42)
		player.pitch = readFloat64(data, 50)
		player.camHeight = readFloat64(data, 58)
		m.fillEggs(rand.New(rand.NewSource(m.seed)))
		if ver == rmapVersion {
			off := hs + want
			for off+5 <= len(data) {
				typ := data[off]
				n := int(binary.LittleEndian.Uint32(data[off+1 : off+5]))
				off += 5
				if n < 0 || off+n > len(data) {
					return fmt.Sprintf("%s has a truncated chunk; refused to load", filepath.Base(p)), 1
				}
				payload := data[off : off+n]
				off += n
				switch typ {
				case chunkEggClaimed:
					if len(payload) == want {
						m.eggClaimed = append([]byte{}, payload...)
					}
				case chunkExplored:
					if len(payload) == want {
						m.explored = append([]byte{}, payload...)
					}
				case chunkShards:
					for i, b := range payload {
						if i < len(loadedShards) {
							loadedShards[i] = b != 0
						}
					}
				case chunkFOV:
					if len(payload) >= 8 {
						loadedFOV = readFloat64(payload, 0)
					}
				case chunkWallStyle:
					if len(payload) >= 4 {
						style := int(binary.LittleEndian.Uint32(payload))
						if style >= 0 && style < len(wallPalettes) {
							loadedStyle = style
						}
					}
				case chunkMinimap:
					if len(payload) > 0 {
						loadedMinimap = payload[0] != 0
					}
				case chunkEggIndices:
					if len(payload) == 4*want {
						m.egg = make([]int, want)
						for i := range m.egg {
							m.egg[i] = int(binary.LittleEndian.Uint32(payload[i*4:]))
						}
					}
				case chunkMedia:
					st, err := decodeMediaState(payload)
					if err != nil {
						return fmt.Sprintf("%s has corrupt media data; refused to load", filepath.Base(p)), 1
					}
					loadedMedia = st
				}
			}
		}
	case 0x01:
		if 22+want != len(data) {
			return fmt.Sprintf("Incomplete save (expected %d bytes, got %d)", 22+want, len(data)), 1
		}
		m.grid = append([]byte{}, data[22:]...)
		player.x = 1.5
		player.y = 1.5
		m.fillEggs(rand.New(rand.NewSource(m.seed)))
	default:
		return "Unsupported save version", 1
	}
	m.stairX, m.stairY = -1, -1
	for i, c := range m.grid {
		if c == 'S' {
			m.stairX, m.stairY = i%m.width, i/m.width
			break
		}
	}
	if len(m.explored) != len(m.grid) {
		m.explored = make([]byte, len(m.grid))
	}
	if len(m.eggClaimed) != len(m.grid) {
		m.eggClaimed = make([]byte, len(m.grid))
	}
	m.startX, m.startY = int(player.x), int(player.y)

	// Commit. Everything above validated; nothing is mutated until here, so a
	// corrupt save leaves the current world, shards and media untouched.
	shards = loadedShards
	settings.FOV, settings.showMinimap = loadedFOV, loadedMinimap
	wallStyle = loadedStyle
	gameMap = *m
	worldMode = false
	doors = loadedDoors
	currentFloor = loadedFloor
	openMode = false
	if loadedMedia != nil {
		mediaReplaceAll(loadedMedia.Images, loadedMedia.Videos)
	} else {
		mediaReplaceAll(nil, nil)
	}
	fmtStr := "Loaded %s (%dx%d floor%d, seed %d)"
	if m.width == 200 {
		fmtStr = "Loaded %s (flat %dx%d)"
	}
	return fmt.Sprintf(fmtStr, filepath.Base(p), m.width, m.height, currentFloor, m.seed), 0
}

func joinArgs(args []string) string {
	return strings.Join(args, " ")
}

func cmdFile(args []string) (string, int) {
	if len(args) < 1 {
		return "Usage: file <path>", 1
	}
	p := strings.Join(args, " ")
	f, err := os.Open(p)
	if err != nil {
		return "File not found: " + p, 1
	}
	defer f.Close()
	head := make([]byte, 22)
	n, _ := f.Read(head)
	if n >= 5 && string(head[:5]) == rmapMagic {
		if n >= 22 {
			if head[5] == worldVersion {
				return "Game save (RAMAP world): multiple floors", 0
			}
			w := binary.LittleEndian.Uint32(head[14:18])
			h := binary.LittleEndian.Uint32(head[18:22])
			return fmt.Sprintf("Game save (RAMAP): %dx%d", w, h), 0
		}
		return "Game save (RAMAP)", 0
	}
	if n >= 4 && head[0] == 0x7f && string(head[1:4]) == "ELF" {
		return "ELF executable (not a game save)", 0
	}
	return "Unknown file (not a game save)", 0
}
