package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestWindowPlacementRoundTripAndClamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "window-state.json")
	want := WindowPlacement{X: 240, Y: 120, Width: 960, Height: 640, Maximized: false, Hidden: true}
	if err := writeWindowPlacement(path, want); err != nil {
		t.Fatal(err)
	}
	got, ok := readWindowPlacement(path)
	if !ok || got != want {
		t.Fatalf("got %+v ok=%v, want %+v", got, ok, want)
	}
	// Off-screen monitor position is clamped back into the active work area.
	clamped := clampPlacement(WindowPlacement{X: 2800, Y: 900, Width: 1100, Height: 760}, 0, 0, 1920, 1040)
	if clamped.X != 820 || clamped.Y != 280 || clamped.Width != 1100 || clamped.Height != 760 {
		t.Fatalf("unexpected clamped placement: %+v", clamped)
	}
	// Smaller screen shrinks oversize dimensions without dropping below minimums.
	small := clampPlacement(WindowPlacement{X: -100, Y: -50, Width: 1400, Height: 900}, 0, 0, 1280, 720)
	if small.X != 0 || small.Y != 0 || small.Width != 1280 || small.Height != 720 {
		t.Fatalf("unexpected small-screen placement: %+v", small)
	}
}

func TestWatchdogRestartBackoffAndCircuitBreaker(t *testing.T) {
	base := time.Unix(10000, 0)
	var history []int64
	wantDelays := []time.Duration{2 * time.Second, 3 * time.Second, 5 * time.Second, 8 * time.Second, 12 * time.Second}
	for i, want := range wantDelays {
		var delay time.Duration
		var ok bool
		history, delay, ok = nextWatchdogRestart(history, base.Add(time.Duration(i)*time.Second))
		if !ok || delay != want {
			t.Fatalf("restart %d: ok=%v delay=%v, want ok=true delay=%v", i+1, ok, delay, want)
		}
	}
	// 6th crash within 60s trips the circuit breaker.
	if _, _, ok := nextWatchdogRestart(history, base.Add(10*time.Second)); ok {
		t.Fatal("circuit breaker did not stop crash loop")
	}
	// Once the 60s window passes, restarts recover cleanly back to 2s.
	history, delay, ok := nextWatchdogRestart(history, base.Add(70*time.Second))
	if !ok || delay != 2*time.Second || len(history) != 1 {
		t.Fatalf("post-window recovery failed: ok=%v delay=%v len=%d", ok, delay, len(history))
	}
}
