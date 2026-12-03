// Package nativewin implements the customer client's native Windows integration.
// Window methods must run on the HWND's owning UI thread. No method activates a
// window or generates input. Callbacks are marshalled through Options.Dispatch.
package nativewin

import "time"

type Action string

const (
	Hide         Action = "hide"
	ClickThrough Action = "clickThrough"
	Quit         Action = "quit"
	Pin          Action = "pin"
	Left         Action = "left"
	Up           Action = "up"
	Right        Action = "right"
	Down         Action = "down"
	OpacityDown  Action = "opacityDown"
	OpacityUp    Action = "opacityUp"
)

type StealthState struct {
	ClickThrough            bool `json:"clickThrough"`
	ScreenCaptureProtection bool `json:"screenCaptureProtection"`
	HideFromTaskbar         bool `json:"hideFromTaskbar"`
}
type HotkeyStatus struct {
	NativeListener     bool   `json:"nativeListener"`
	GlobalShortcut     bool   `json:"globalShortcut"`
	PermissionRequired bool   `json:"permissionRequired"`
	Error              string `json:"error,omitempty"`
}
type Options struct {
	// CustomWindowControls removes the native system-menu caption control from
	// an owned frameless HWND whose frontend draws its own window buttons.
	// In particular DWM otherwise draws a second close button on tool windows.
	CustomWindowControls bool
	// Dispatch must schedule on the HWND owner (mygo.RunOnMain). It may block;
	// keyboard-hook callbacks never call it directly.
	Dispatch   func(func())
	OnShortcut func(Action)
	OnError    func(error)
	// Native watchdog transitions are delivered on the UI thread.
	OnStealthChange func(StealthState)
	OnHotkeyStatus  func(HotkeyStatus)
	// OnPlacementChange fires on the UI thread when the window moves, resizes,
	// maximizes/restores, or hides/shows. immediate is true for discrete actions
	// (shortcut move, hide/show) that should flush to disk right away.
	OnPlacementChange func(p Placement, immediate bool)
	// MyGo's SetSkipTaskbar updates Explorer and remembers state across shell restarts.
	SetTaskbarHidden func(bool) error
}

// Placement captures a window's normal desktop bounds plus maximized/hidden state.
type Placement struct {
	X, Y, Width, Height int32
	Maximized           bool
	Hidden              bool
}

// Extended window styles this package owns on the client window.
const (
	wsExTopmost     uint32 = 0x00000008
	wsExTransparent uint32 = 0x00000020
	wsExToolWindow  uint32 = 0x00000080
	wsExAppWindow   uint32 = 0x00040000
	wsExLayered     uint32 = 0x00080000
	wsExNoActivate  uint32 = 0x08000000

	// A taskbar entry is decided by TOOLWINDOW, and APPWINDOW would beat it.
	toolBits  = wsExToolWindow | wsExAppWindow
	clickBits = wsExNoActivate | wsExTransparent | wsExLayered
	ownedBits = toolBits | clickBits | wsExTopmost
)

// wantedStyle replaces the owned bits of an extended style and keeps the rest.
// baseLayered is the window's own WS_EX_LAYERED bit from before we attached.
func wantedStyle(current uint32, state StealthState, pinned bool, baseLayered uint32) uint32 {
	style := current&^ownedBits | baseLayered&wsExLayered
	if state.HideFromTaskbar {
		style |= wsExToolWindow
	} else {
		style |= wsExAppWindow
	}
	if state.ClickThrough {
		style |= clickBits
	}
	if pinned {
		style |= wsExTopmost
	}
	return style
}

// Virtual-key codes of the Alt+Shift chords and their modifiers.
const (
	vkShift  = 0x10
	vkAlt    = 0x12
	vkLeft   = 0x25
	vkUp     = 0x26
	vkRight  = 0x27
	vkDown   = 0x28
	vkF      = 0x46
	vkH      = 0x48
	vkQ      = 0x51
	vkT      = 0x54
	vkLShift = 0xa0
	vkRShift = 0xa1
	vkLAlt   = 0xa4
	vkRAlt   = 0xa5
	vkOEM4   = 0xdb // [
	vkOEM6   = 0xdd // ]

	scanRightShift = 0x36
)

var chordActions = map[uint32]Action{
	vkH: Hide, vkF: ClickThrough, vkQ: Quit, vkT: Pin,
	vkLeft: Left, vkUp: Up, vkRight: Right, vkDown: Down,
	vkOEM4: OpacityDown, vkOEM6: OpacityUp,
}

var chordKeys = []uint32{vkH, vkF, vkQ, vkT, vkLeft, vkUp, vkRight, vkDown, vkOEM4, vkOEM6}

func actionFor(vk uint32) Action { return chordActions[vk] }

func isArrow(vk uint32) bool { return vk >= vkLeft && vk <= vkDown }

// keyState tracks the modifiers and chord keys seen by the keyboard hook.
type keyState struct {
	altLeft, altRight, shiftLeft, shiftRight bool
	down                                     [256]bool
	// absorbed records chord keys whose key-down was swallowed by the hook so
	// GetAsyncKeyState never saw them go down; reconcile preserves their latch
	// until the hook sees key-up or the modifiers are released.
	absorbed [256]bool
}

func (s *keyState) chord() bool { return (s.altLeft || s.altRight) && (s.shiftLeft || s.shiftRight) }

func (s *keyState) anyDown() bool {
	if s.altLeft || s.altRight || s.shiftLeft || s.shiftRight {
		return true
	}
	for _, vk := range chordKeys {
		if s.down[vk] {
			return true
		}
	}
	return false
}

// update records one key event and reports whether it triggers its chord.
// Held keys do not repeat, except the arrows.
func (s *keyState) update(vk, scan uint32, extended, released bool) bool {
	trigger, _ := s.updateChord(vk, scan, extended, released)
	return trigger
}

// updateChord records one key event and reports whether it triggers its chord
// and whether the low-level hook should absorb the event (preventing it from
// reaching lower-priority hooks such as VMware/RDP or the focused app). Only
// chord key-downs while Alt+Shift is held are absorbed; modifiers and key-ups
// always pass through so input-language switching and key-up state stay intact.
func (s *keyState) updateChord(vk, scan uint32, extended, released bool) (trigger, absorb bool) {
	switch vk {
	case vkLAlt:
		s.altLeft = !released
	case vkRAlt:
		s.altRight = !released
	case vkAlt:
		if extended {
			s.altRight = !released
		} else {
			s.altLeft = !released
		}
	case vkLShift:
		s.shiftLeft = !released
	case vkRShift:
		s.shiftRight = !released
	case vkShift:
		if scan&0xff == scanRightShift {
			s.shiftRight = !released
		} else {
			s.shiftLeft = !released
		}
	default:
		if actionFor(vk) != "" {
			if !released && s.chord() {
				trigger = !s.down[vk] || isArrow(vk)
				absorb = true
				s.down[vk] = true
				s.absorbed[vk] = true
				return trigger, absorb
			}
			s.down[vk] = !released
			if released {
				s.absorbed[vk] = false
			}
			return false, false
		}
	}
	return false, false
}

// hookGrace is how long what the keyboard hook reported about a key stands
// against a poll of the keyboard. Windows calls the hook before it updates the
// state GetAsyncKeyState reads, so a poll right after a key-down still finds
// the key up. Taken at its word, that poll erased the key-down, and the next
// poll found the key held and acted on it a second time: a toggle switched and
// switched back, an arrow moved one step more. A poll right after a key-up
// could act once more in the same way.
const hookGrace = 100 * time.Millisecond

// keyTimes holds when the hook last reported each key.
type keyTimes [256]time.Time

func (t *keyTimes) fresh(now time.Time, keys ...uint32) bool {
	for _, vk := range keys {
		if since := now.Sub(t[vk]); since >= 0 && since < hookGrace {
			return true
		}
	}
	return false
}

// reconcile takes a poll of the keyboard into the hook's state and returns the
// chord keys to act on: those held with the chord that the hook never
// reported (Windows silently removes a hook that answered too slowly). A key
// the hook reported within hookGrace keeps the hook's state.
func (s *keyState) reconcile(polled keyState, seen *keyTimes, now time.Time) (missed []uint32) {
	if seen.fresh(now, vkLAlt, vkAlt) {
		polled.altLeft = s.altLeft
	}
	if seen.fresh(now, vkRAlt, vkAlt) {
		polled.altRight = s.altRight
	}
	if seen.fresh(now, vkLShift, vkShift) {
		polled.shiftLeft = s.shiftLeft
	}
	if seen.fresh(now, vkRShift, vkShift) {
		polled.shiftRight = s.shiftRight
	}
	for _, vk := range chordKeys {
		if seen.fresh(now, vk) {
			polled.down[vk] = s.down[vk]
			polled.absorbed[vk] = s.absorbed[vk]
		} else if s.absorbed[vk] && polled.chord() {
			// A hook-absorbed key-down never updated GetAsyncKeyState; keep it
			// latched until the unabsorbed key-up arrives or modifiers release.
			polled.down[vk] = s.down[vk]
			polled.absorbed[vk] = true
		}
		if polled.chord() && polled.down[vk] && !s.down[vk] {
			missed = append(missed, vk)
		}
	}
	*s = polled
	return missed
}

// clampMove steps one axis like the Tauri client's step_axis: a window already
// outside the work area is never pulled inward, and never moves further out.
func clampMove(start, size, low, high, delta int32) int32 {
	target := int32(max(int64(-1<<31), min(int64(1<<31-1), int64(start)+int64(delta))))
	if delta < 0 {
		return max(target, min(low, start))
	}
	if delta > 0 {
		return min(target, max(high-size, start))
	}
	return start
}

type MeetingStatus struct {
	Enabled              bool   `json:"enabled"`
	State                string `json:"state"`
	MeetingProcesses     int    `json:"meetingProcesses"`
	ProtectedWindows     int    `json:"protectedWindows"`
	HiddenTaskbarWindows int    `json:"hiddenTaskbarWindows"`
	Error                string `json:"error,omitempty"`
}

// HelperAssets are the architecture-matched bridge/DLL pairs built from the
// existing audited native helper sources. Missing assets fail closed on enable.
type HelperAssets struct{ X86Host, X86DLL, X64Host, X64DLL []byte }

// MeetingOptions.TestProcessIDs limits every enumeration/write to those PIDs.
// Leave nil in production; tests must always set a nonempty fixture-only list.
type MeetingOptions struct {
	CacheDir       string
	Assets         HelperAssets
	OnStatus       func(MeetingStatus)
	TestProcessIDs []uint32
}

// Assets supplied by the host's generated embed file; never populated by tests.
var DefaultHelperAssets HelperAssets

func (a HelperAssets) complete() bool {
	return len(a.X86Host) > 0 && len(a.X86DLL) > 0 && len(a.X64Host) > 0 && len(a.X64DLL) > 0
}
