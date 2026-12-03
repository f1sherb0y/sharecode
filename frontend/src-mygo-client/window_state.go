package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// WindowPlacement stores the client window's normal position/size plus its
// maximized and hidden state across launches and crash recoveries.
type WindowPlacement struct {
	X         int32 `json:"x"`
	Y         int32 `json:"y"`
	Width     int32 `json:"width"`
	Height    int32 `json:"height"`
	Maximized bool  `json:"maximized"`
	Hidden    bool  `json:"hidden"`
}

func (p WindowPlacement) valid() bool {
	return p.Width >= minWindowWidth && p.Height >= minWindowHeight
}

func stateDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, applicationID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}

func windowStatePath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "window-state.json"), nil
}

func loadWindowPlacement() (WindowPlacement, bool) {
	path, err := windowStatePath()
	if err != nil {
		return WindowPlacement{}, false
	}
	return readWindowPlacement(path)
}

func readWindowPlacement(path string) (WindowPlacement, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WindowPlacement{}, false
	}
	var p WindowPlacement
	if err := json.Unmarshal(raw, &p); err != nil || !p.valid() {
		return WindowPlacement{}, false
	}
	return p, true
}

func writeWindowPlacement(path string, p WindowPlacement) error {
	if !p.valid() {
		return nil
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// placementSaver debounces window placement writes during drags/resizes while
// allowing immediate flushes on hide/show, shortcut moves, and shutdown.
type placementSaver struct {
	path    string
	mu      sync.Mutex
	pending *WindowPlacement
	timer   *time.Timer
}

func newPlacementSaver() *placementSaver {
	path, err := windowStatePath()
	if err != nil {
		return nil
	}
	return &placementSaver{path: path}
}

func (s *placementSaver) schedule(p WindowPlacement, immediate bool) {
	if s == nil || !p.valid() {
		return
	}
	s.mu.Lock()
	cp := p
	s.pending = &cp
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if immediate {
		s.mu.Unlock()
		s.flush()
		return
	}
	s.timer = time.AfterFunc(150*time.Millisecond, s.flush)
	s.mu.Unlock()
}

func (s *placementSaver) flush() {
	if s == nil {
		return
	}
	s.mu.Lock()
	p := s.pending
	s.pending = nil
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	path := s.path
	s.mu.Unlock()
	if p != nil {
		_ = writeWindowPlacement(path, *p)
	}
}

// clampPlacement keeps a restored window reachable inside the current desktop
// work area (for example after a secondary monitor was unplugged).
func clampPlacement(p WindowPlacement, left, top, right, bottom int32) WindowPlacement {
	areaW := right - left
	areaH := bottom - top
	if areaW <= 0 || areaH <= 0 {
		return p
	}
	if p.Width > areaW {
		p.Width = max(int32(minWindowWidth), areaW)
	}
	if p.Height > areaH {
		p.Height = max(int32(minWindowHeight), areaH)
	}
	if p.X+p.Width > right {
		p.X = right - p.Width
	}
	if p.X < left {
		p.X = left
	}
	if p.Y+p.Height > bottom {
		p.Y = bottom - p.Height
	}
	if p.Y < top {
		p.Y = top
	}
	return p
}

// crashBudget tracks recent crash restarts to prevent an infinite restart loop
// if the binary or environment is persistently broken.
const (
	watchdogMaxRestarts = 5
	watchdogWindow      = 60 * time.Second
)

var watchdogDelays = []time.Duration{
	2 * time.Second,
	3 * time.Second,
	5 * time.Second,
	8 * time.Second,
	12 * time.Second,
}

func nextWatchdogRestart(history []int64, now time.Time) (updated []int64, delay time.Duration, ok bool) {
	cutoff := now.Add(-watchdogWindow).UnixMilli()
	for _, ts := range history {
		if ts >= cutoff && ts <= now.UnixMilli() {
			updated = append(updated, ts)
		}
	}
	if len(updated) >= watchdogMaxRestarts {
		return updated, 0, false
	}
	idx := len(updated)
	if idx >= len(watchdogDelays) {
		idx = len(watchdogDelays) - 1
	}
	updated = append(updated, now.UnixMilli())
	return updated, watchdogDelays[idx], true
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}
