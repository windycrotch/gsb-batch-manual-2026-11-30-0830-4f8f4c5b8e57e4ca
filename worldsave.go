package main

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
)

type savedPlayerState struct {
	X, Y, Angle, Pitch, CamHeight float64
}

type savedSettingsState struct {
	FOV         float64
	ShowMinimap bool
}

type floorSaveData struct {
	Width, Height int
	Seed          int64
	Grid          []byte
	Egg           []int
	EggClaimed    []byte
	Explored      []byte
	Stairs        []Stair
	StairX        int
	StairY        int
	CoreX         int
	CoreY         int
	HasCore       bool
	StartX        int
	StartY        int
}

type worldSaveData struct {
	FloorCount   int
	DefaultSize  int
	CurrentFloor int
	CoreTaken    bool
	Floors       map[int]floorSaveData
	Doors        map[int][]Door
	Shards       []bool
	Player       savedPlayerState
	Settings     savedSettingsState
	WallStyle    int
	Media        []byte         // current-floor media (legacy field, still written)
	FloorMedia   map[int][]byte // per-floor media sets
}

func encodeFloor(m Map) floorSaveData {
	return floorSaveData{
		Width:      m.width,
		Height:     m.height,
		Seed:       m.seed,
		Grid:       append([]byte{}, m.grid...),
		Egg:        append([]int{}, m.egg...),
		EggClaimed: append([]byte{}, m.eggClaimed...),
		Explored:   append([]byte{}, m.explored...),
		Stairs:     append([]Stair{}, m.stairs...),
		StairX:     m.stairX,
		StairY:     m.stairY,
		CoreX:      m.coreX,
		CoreY:      m.coreY,
		HasCore:    m.hasCore,
		StartX:     m.startX,
		StartY:     m.startY,
	}
}

func decodeFloor(d floorSaveData) Map {
	m := Map{
		width:      d.Width,
		height:     d.Height,
		grid:       append([]byte{}, d.Grid...),
		seed:       d.Seed,
		egg:        append([]int{}, d.Egg...),
		eggClaimed: append([]byte{}, d.EggClaimed...),
		explored:   append([]byte{}, d.Explored...),
		stairX:     d.StairX,
		stairY:     d.StairY,
		stairs:     append([]Stair{}, d.Stairs...),
		coreX:      d.CoreX,
		coreY:      d.CoreY,
		hasCore:    d.HasCore,
		startX:     d.StartX,
		startY:     d.StartY,
	}
	if m.coreX == 0 && m.coreY == 0 && m.hasCore {
		m.coreX, m.coreY = -1, -1
	}
	return m
}

func writeWorldSave(p string) (string, int) {
	worldFloors[currentFloor] = gameMap
	floorDoors[currentFloor] = append([]Door{}, doors...)
	data := worldSaveData{
		FloorCount:   floorCount,
		DefaultSize:  defaultFloorSize,
		CurrentFloor: currentFloor,
		CoreTaken:    coreTaken,
		Floors:       make(map[int]floorSaveData),
		Doors:        make(map[int][]Door),
		Shards:       append([]bool{}, shards[:]...),
		Player:       savedPlayerState{X: player.x, Y: player.y, Angle: player.angle, Pitch: player.pitch, CamHeight: player.camHeight},
		Settings:     savedSettingsState{FOV: settings.FOV, ShowMinimap: settings.showMinimap},
		WallStyle:    wallStyle,
		FloorMedia:   make(map[int][]byte),
	}
	for f, m := range worldFloors {
		if m.infinite {
			continue
		}
		data.Floors[f] = encodeFloor(m)
		data.Doors[f] = append([]Door{}, floorDoors[f]...)
		blob, err := snapshotMediaForFloor(f, currentFloor)
		if err != nil {
			return "Save failed: " + err.Error(), 1
		}
		if len(blob) > 0 {
			data.FloorMedia[f] = blob
			if f == currentFloor {
				data.Media = blob
			}
		}
	}
	var body bytes.Buffer
	if err := gob.NewEncoder(&body).Encode(data); err != nil {
		return "Save failed: " + err.Error(), 1
	}
	buf := make([]byte, 22)
	copy(buf, rmapMagic)
	buf[5] = worldVersion
	binary.LittleEndian.PutUint64(buf[6:], uint64(gameMap.seed))
	buf = append(buf, body.Bytes()...)
	if err := writeFileAtomic(p, buf); err != nil {
		return "Save failed: " + err.Error(), 1
	}
	return fmt.Sprintf("Saved %s (RAMAP world v5: %d visited floors, floor %d)", filepath.Base(p), len(data.Floors), currentFloor), 0
}

func loadWorldSave(data []byte) (string, int) {
	if len(data) < 23 {
		return "Incomplete RAMAP world save", 1
	}
	var ws worldSaveData
	if err := gob.NewDecoder(bytes.NewReader(data[22:])).Decode(&ws); err != nil {
		return "Cannot decode RAMAP world save: " + err.Error(), 1
	}
	// Validate and decode everything before mutating any global state so a
	// corrupt save leaves the current world and its media untouched.
	loadedFloors := floorSaveDataToMap(ws.Floors)
	loadedDoorsMap := make(map[int][]Door, len(ws.Doors))
	for f, ds := range ws.Doors {
		loadedDoorsMap[f] = append([]Door{}, ds...)
	}
	loadedFloorCount := ws.FloorCount
	if loadedFloorCount < 1 {
		loadedFloorCount = 1
	}
	loadedDefaultSize := ws.DefaultSize
	if loadedDefaultSize < 7 {
		loadedDefaultSize = 200
	}
	loadedCurrent := ws.CurrentFloor
	if loadedCurrent < 1 {
		loadedCurrent = 1
	}
	loadedStyle := ws.WallStyle
	if loadedStyle < 0 || loadedStyle >= len(wallPalettes) {
		loadedStyle = 0
	}
	if _, ok := loadedFloors[loadedCurrent]; !ok {
		return "World save has no active floor", 1
	}

	// Media: decode the per-floor sets. Fall back to the single legacy Media
	// blob (current floor only) when FloorMedia is absent.
	perFloor := make(map[int]*floorMediaState, len(ws.FloorMedia))
	for f, blob := range ws.FloorMedia {
		if len(blob) == 0 {
			continue
		}
		st, err := decodeMediaState(blob)
		if err != nil {
			return fmt.Sprintf("World save has corrupt media data on floor %d; refused to load", f), 1
		}
		perFloor[f] = st
	}
	if len(perFloor) == 0 && len(ws.Media) > 0 {
		st, err := decodeMediaState(ws.Media)
		if err != nil {
			return "World save has corrupt media data; refused to load", 1
		}
		perFloor[loadedCurrent] = st
	}

	worldFloors = loadedFloors
	worldMode = true
	floorDoors = loadedDoorsMap
	floorCount = loadedFloorCount
	defaultFloorSize = loadedDefaultSize
	coreTaken = ws.CoreTaken
	currentFloor = loadedCurrent
	player.x, player.y = ws.Player.X, ws.Player.Y
	player.angle, player.pitch, player.camHeight = ws.Player.Angle, ws.Player.Pitch, ws.Player.CamHeight
	settings.FOV, settings.showMinimap = ws.Settings.FOV, ws.Settings.ShowMinimap
	wallStyle = loadedStyle
	for i := range shards {
		if i < len(ws.Shards) {
			shards[i] = ws.Shards[i]
		} else {
			shards[i] = false
		}
	}
	mediaReplaceWorld(currentFloor, perFloor)
	gameMap = worldFloors[currentFloor]
	doors = append([]Door{}, floorDoors[currentFloor]...)
	openMode = false
	return fmt.Sprintf("Loaded world (%d visited floors, floor %d)", len(worldFloors), currentFloor), 0
}

func floorSaveDataToMap(src map[int]floorSaveData) map[int]Map {
	out := make(map[int]Map, len(src))
	for f, d := range src {
		out[f] = decodeFloor(d)
	}
	return out
}

func saveSingleFloor(f int, name string) (string, int) {
	m, ok := worldFloors[f]
	if !ok {
		if f == currentFloor && gameMap.width > 0 {
			m = gameMap
		} else {
			return fmt.Sprintf("Floor %d has not been explored", f), 1
		}
	}
	p, err := savePath(name)
	if err != nil {
		return err.Error(), 1
	}
	oldMap, oldFloor, oldDoors := gameMap, currentFloor, doors
	defer func() { gameMap, currentFloor, doors = oldMap, oldFloor, oldDoors }()
	gameMap, currentFloor, doors = m, f, floorDoors[f]
	out, code := writeRAMAPV4WithMedia(p, f, oldFloor)
	if code == 0 {
		return fmt.Sprintf("Saved floor %d to %s", f, filepath.Base(p)), 0
	}
	return out, code
}

func loadSingleFloor(name string, f int) (string, int) {
	if f < 1 {
		return "Floor must be a positive integer", 1
	}
	p, err := savePath(name)
	if err != nil {
		return err.Error(), 1
	}
	oldMap, oldFloor, oldDoors := gameMap, currentFloor, doors
	oldWorldMode := worldMode
	oldPlayer, oldSettings, oldShards := player, settings, shards
	oldStyle, oldOpen, oldCore := wallStyle, openMode, coreTaken
	oldMedia := snapshotMediaStore()
	out, code := loadSaveFromPath(p)
	if code != 0 {
		return out, code
	}
	m, ds := gameMap, append([]Door{}, doors...)
	imgs, vids := currentMediaCopy()
	gameMap, currentFloor, doors, worldMode = oldMap, oldFloor, oldDoors, oldWorldMode
	player, settings, shards = oldPlayer, oldSettings, oldShards
	wallStyle, openMode, coreTaken = oldStyle, oldOpen, oldCore
	// loadSaveFromPath stopped playback and released audio processes; keep the
	// captured media consistent with that (stopped, silent) before restoring.
	stopVideosLocked(vids)
	// loadSaveFromPath replaced the whole media store with the single floor's
	// media; put the original store back, then bind the loaded media to f.
	restoreMediaStore(oldMedia)
	worldFloors[f] = m
	floorDoors[f] = ds
	mediaReplaceFloor(f, oldFloor, imgs, vids)
	if f == currentFloor {
		gameMap = m
		doors = append([]Door{}, ds...)
	}
	if f > floorCount {
		floorCount = f
	}
	return fmt.Sprintf("Loaded floor %d from %s (player state kept)", f, filepath.Base(p)), 0
}

func writeFileAtomic(p string, buf []byte) error {
	return os.WriteFile(p, buf, 0644)
}
