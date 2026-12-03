//go:build windows

package nativewin

import (
	"errors"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

const subclassID = 0x53434d47 // "SCMG"

// The step of one arrow-key chord, in pixels at 96 DPI.
const moveStep = 60

// Z-order guard message and timer for pinned windows (fallback when running
// without uiAccess, and zero-cost no-op when already in ZBID_UIACCESS).
const (
	wmZOrderCheck     = wmApp + 0x53
	zorderTimerID     = 0x53435a4f // "SCZO"
	zorderCheckMillis = 500
)

var (
	attached         sync.Map // HWND -> *Window
	subclassCallback uintptr
)

func init() { subclassCallback = windows.NewCallback(windowProc) }

// Window owns the stealth styles, capture affinity and pinning of one HWND.
// The framework rewrites the whole extended style on its own state changes, so
// a window subclass keeps the owned bits in place.
type Window struct {
	hwnd                uintptr
	owner               uint32 // UI thread
	options             Options
	desired             StealthState
	pinned              bool
	originalStyle       uint32
	originalWindowStyle uint32
	originalAffinity    uint32
	baseLayered         uint32
	closed              atomic.Bool
	hooks               *hotkeys
}

// Attach takes over hwnd with capture protection and taskbar hiding on and
// click-through off. It must run on the thread that owns hwnd.
func Attach(hwnd uintptr, options Options) (*Window, error) {
	var pid uint32
	thread, _, _ := getWindowThread.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if hwnd == 0 || pid != windows.GetCurrentProcessId() || uint32(thread) != windows.GetCurrentThreadId() {
		return nil, errors.New("Attach requires an owned HWND on its UI thread")
	}
	if options.Dispatch == nil {
		return nil, errors.New("nativewin requires a UI dispatcher")
	}
	if _, ok := attached.Load(hwnd); ok {
		return nil, errors.New("HWND already attached")
	}
	style := exStyle(hwnd)
	windowStyle, _, _ := getWindowLong.Call(hwnd, gwlStyle)
	w := &Window{
		hwnd: hwnd, owner: uint32(thread), options: options,
		desired:       StealthState{ScreenCaptureProtection: true, HideFromTaskbar: true},
		pinned:        style&wsExTopmost != 0,
		originalStyle: style, originalWindowStyle: uint32(windowStyle),
		baseLayered: style & wsExLayered,
	}
	r, _, e := getAffinity.Call(hwnd, uintptr(unsafe.Pointer(&w.originalAffinity)))
	if err := apiError("GetWindowDisplayAffinity", r, e); err != nil {
		return nil, err
	}
	attached.Store(hwnd, w)
	r, _, e = setWindowSubclass.Call(hwnd, subclassCallback, subclassID, 0)
	if err := apiError("SetWindowSubclass", r, e); err != nil {
		attached.Delete(hwnd)
		return nil, err
	}
	if err := w.apply(); err != nil {
		w.Close()
		return nil, err
	}
	w.syncZOrderTimer()
	return w, nil
}

func (w *Window) check() error {
	if w.closed.Load() {
		return errors.New("native window is closed")
	}
	if windows.GetCurrentThreadId() != w.owner {
		return errors.New("native window operation must run on UI thread")
	}
	return nil
}

func windowProc(hwnd, msg, wparam uintptr, lparam unsafe.Pointer, _, _ uintptr) uintptr {
	if value, ok := attached.Load(hwnd); ok {
		w := value.(*Window)
		index := uintptr(int32(wparam)) // GWL_STYLE or GWL_EXSTYLE for the style messages
		switch msg {
		case wmStyleChanging:
			if styles := (*struct{ Old, New uint32 })(lparam); styles != nil {
				if index == gwlExStyle {
					styles.New = wantedStyle(styles.New, w.desired, w.pinned, w.baseLayered)
				} else if index == gwlStyle && w.options.CustomWindowControls {
					styles.New &^= wsSysMenu
				}
			}
		case wmStyleChanged:
			if index == gwlExStyle {
				w.writeStyle()
			} else if index == gwlStyle {
				w.writeWindowControls()
			}
		case wmMouseActivate:
			if w.desired.ClickThrough {
				return maNoActivate
			}
		case wmExitSizeMove:
			w.emitPlacement(false)
		case wmSize:
			// Capture maximize/restore transitions without saving minimized rects.
			if wparam != 1 { // SIZE_MINIMIZED
				w.emitPlacement(false)
			}
		case wmZOrderCheck:
			w.ensureTopmost()
			return 0
		case wmTimer:
			if wparam == zorderTimerID {
				w.ensureTopmost()
				return 0
			}
		case wmNCDestroy:
			w.closed.Store(true)
			killTimer.Call(hwnd, zorderTimerID)
			if w.hooks != nil {
				w.hooks.stop()
			}
			attached.Delete(hwnd)
			removeSubclass.Call(hwnd, subclassCallback, subclassID)
		}
	}
	r, _, _ := defSubclassProc.Call(hwnd, msg, wparam, uintptr(lparam))
	return r
}

func (w *Window) writeStyle() {
	current := exStyle(w.hwnd)
	if want := wantedStyle(current, w.desired, w.pinned, w.baseLayered); want != current {
		setWindowLong.Call(w.hwnd, gwlExStyle, uintptr(want))
	}
}

// writeWindowControls removes WS_SYSMENU: on a tool window DWM would otherwise
// draw a native close button over the page's own.
func (w *Window) writeWindowControls() {
	if !w.options.CustomWindowControls {
		return
	}
	style, _, _ := getWindowLong.Call(w.hwnd, gwlStyle)
	if uint32(style)&wsSysMenu != 0 {
		setWindowLong.Call(w.hwnd, gwlStyle, style&^uintptr(wsSysMenu))
	}
}

// apply writes w.desired to the window and checks that Windows took it.
func (w *Window) apply() error {
	w.writeWindowControls()
	w.writeStyle()
	// A newly layered window paints nothing until it has attributes. Opacity is
	// the page's business, so the window itself stays fully opaque.
	if w.desired.ClickThrough && w.baseLayered == 0 {
		r, _, e := setLayered.Call(w.hwnd, 0, 255, lwaAlpha)
		if err := apiError("SetLayeredWindowAttributes", r, e); err != nil {
			return err
		}
	}
	affinity := uintptr(0)
	if w.desired.ScreenCaptureProtection {
		affinity = uintptr(wdaExcludeFromCapture)
	}
	r, _, e := setAffinity.Call(w.hwnd, affinity)
	if err := apiError("SetWindowDisplayAffinity", r, e); err != nil {
		return err
	}
	r, _, e = setWindowPos.Call(w.hwnd, 0, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoZOrder|swpNoActivate|swpFrameChanged)
	if err := apiError("SetWindowPos", r, e); err != nil {
		return err
	}
	if w.options.SetTaskbarHidden != nil {
		if err := w.options.SetTaskbarHidden(w.desired.HideFromTaskbar); err != nil {
			return err
		}
	}
	actual, err := w.State()
	if err != nil {
		return err
	}
	if actual != w.desired {
		return errors.New("Windows did not apply requested window settings")
	}
	if w.options.CustomWindowControls {
		style, _, _ := getWindowLong.Call(w.hwnd, gwlStyle)
		if uint32(style)&wsSysMenu != 0 {
			return errors.New("Windows retained native caption controls")
		}
	}
	return nil
}

// State reads the stealth state back from the window.
func (w *Window) State() (StealthState, error) {
	if err := w.check(); err != nil {
		return StealthState{}, err
	}
	var affinity uint32
	r, _, e := getAffinity.Call(w.hwnd, uintptr(unsafe.Pointer(&affinity)))
	if err := apiError("GetWindowDisplayAffinity", r, e); err != nil {
		return StealthState{}, err
	}
	style := exStyle(w.hwnd)
	return StealthState{
		ClickThrough:            style&clickBits == clickBits,
		ScreenCaptureProtection: affinity == wdaExcludeFromCapture,
		HideFromTaskbar:         style&toolBits == wsExToolWindow,
	}, nil
}

// SetStealth applies state and returns what the window reads back. Enabling
// click-through also pins the window and needs a healthy shortcut listener,
// the only way back out of it. A failure restores the previous state.
func (w *Window) SetStealth(state StealthState) (StealthState, error) {
	if err := w.check(); err != nil {
		return StealthState{}, err
	}
	if state.ClickThrough && !w.HotkeyStatus().NativeListener {
		return StealthState{}, errors.New("click-through requires a healthy native shortcut listener")
	}
	previous, wasPinned := w.desired, w.pinned
	if state.ClickThrough && !wasPinned {
		if err := w.SetPinned(true); err != nil {
			return StealthState{}, err
		}
	}
	w.desired = state
	if err := w.apply(); err != nil {
		w.desired = previous
		_ = w.apply()
		_ = w.SetPinned(wasPinned)
		return StealthState{}, err
	}
	return w.State()
}

// SetPinned makes the window topmost, or not, without activating it. Windows
// only grants topmost to a process with foreground rights (one the user just
// clicked, or whose registered hotkey just fired), so the result is read back.
func (w *Window) SetPinned(pinned bool) error {
	if err := w.check(); err != nil {
		return err
	}
	previous := w.pinned
	w.pinned = pinned
	after := hwndNoTopmost
	if pinned {
		after = hwndTopmost
	}
	r, _, e := setWindowPos.Call(w.hwnd, after, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
	err := apiError("SetWindowPos", r, e)
	if err == nil && exStyle(w.hwnd)&wsExTopmost != 0 != pinned {
		err = errors.New("Windows did not apply pinning")
	}
	if err != nil {
		w.pinned = previous
	}
	w.syncZOrderTimer()
	return err
}

func (w *Window) syncZOrderTimer() {
	if w.closed.Load() {
		return
	}
	if w.pinned {
		setTimer.Call(w.hwnd, zorderTimerID, zorderCheckMillis, 0)
	} else {
		killTimer.Call(w.hwnd, zorderTimerID)
	}
}

// pokeZOrderCheck asks the UI thread to verify pinned Z-order immediately.
// Safe to call from any thread (such as the foreground WinEvent callback).
func (w *Window) pokeZOrderCheck() {
	if w == nil || w.closed.Load() {
		return
	}
	postMessage.Call(w.hwnd, wmZOrderCheck, 0, 0)
}

// ensureTopmost re-asserts HWND_TOPMOST without activating the window when
// another visible external window (such as VMware/RDP fullscreen with
// WS_EX_TOPMOST) has moved above a pinned client window. Under uiAccess
// (ZBID_UIACCESS) no desktop window sits above w.hwnd, so this is a no-op.
func (w *Window) ensureTopmost() {
	if w.closed.Load() || !w.pinned || !visible(w.hwnd) {
		return
	}
	if minimized, _, _ := isIconic.Call(w.hwnd); minimized != 0 {
		return
	}
	if !occludedByExternalTopWindow(w.hwnd) {
		return
	}
	setWindowPos.Call(w.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
}

func occludedByExternalTopWindow(hwnd uintptr) bool {
	selfPID := windows.GetCurrentProcessId()
	for prev, _, _ := getWindow.Call(hwnd, gwHwndPrev); prev != 0; prev, _, _ = getWindow.Call(prev, gwHwndPrev) {
		if !visible(prev) {
			continue
		}
		var pid uint32
		getWindowThread.Call(prev, uintptr(unsafe.Pointer(&pid)))
		if pid == selfPID {
			continue
		}
		if isTransientSystemOverlay(prev) {
			continue
		}
		return true
	}
	return false
}

// isTransientSystemOverlay skips IME candidate windows, tooltips and popup
// menus so the Z-order guard does not fight transient input UI.
func isTransientSystemOverlay(hwnd uintptr) bool {
	var buf [64]uint16
	n, _, _ := getClassName.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return false
	}
	switch windows.UTF16ToString(buf[:n]) {
	case "IME", "MSCTFIME UI", "CiceroUIWndFrame", "tooltips_class32", "#32768":
		return true
	}
	return false
}

func (w *Window) IsPinned() (bool, error) {
	if err := w.check(); err != nil {
		return false, err
	}
	return exStyle(w.hwnd)&wsExTopmost != 0, nil
}

// ToggleVisibility hides or shows the window without activating it and
// reports whether it is now visible. A minimized window is out of sight
// already, and has no taskbar button to come back from: the shortcut restores
// it. It is never hidden while minimized, because MyGo stops presenting a
// minimized window and a window shown again from that state stays empty.
func (w *Window) ToggleVisibility() (bool, error) {
	if err := w.check(); err != nil {
		return false, err
	}
	command := uintptr(swShowNoActivate)
	if minimized, _, _ := isIconic.Call(w.hwnd); visible(w.hwnd) && minimized == 0 {
		command = swHide
	}
	// Always use ShowWindow so Windows delivers WM_SHOWWINDOW and MyGo's
	// DirectComposition/WebView2 surface resumes presenting; when pinned,
	// follow up with SetWindowPos(HWND_TOPMOST, SWP_NOACTIVATE) so fallback
	// (non-uiAccess) windows also rise back above fullscreen topmost apps.
	showWindow.Call(w.hwnd, command)
	if command == swShowNoActivate && w.pinned {
		setWindowPos.Call(w.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
	}
	w.emitPlacement(true)
	return visible(w.hwnd), nil
}

// Placement reads the window's normal desktop bounds plus maximized and hidden
// flags. Normal bounds come from GetWindowPlacement so maximized or hidden
// windows still record their restored coordinates.
func (w *Window) Placement() (Placement, bool) {
	if w.closed.Load() {
		return Placement{}, false
	}
	var wp winPlacement
	wp.Length = uint32(unsafe.Sizeof(wp))
	var r rect
	if ok, _, _ := getWindowPlacement.Call(w.hwnd, uintptr(unsafe.Pointer(&wp))); ok != 0 {
		r = wp.NormalPosition
	} else if ok, _, _ := getWindowRect.Call(w.hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return Placement{}, false
	}
	zoomed, _, _ := isZoomed.Call(w.hwnd)
	return Placement{
		X:         r.Left,
		Y:         r.Top,
		Width:     r.Right - r.Left,
		Height:    r.Bottom - r.Top,
		Maximized: zoomed != 0 || wp.ShowCmd == swShowMaximized,
		Hidden:    !visible(w.hwnd),
	}, true
}

func (w *Window) emitPlacement(immediate bool) {
	if w.options.OnPlacementChange == nil || w.closed.Load() {
		return
	}
	if p, ok := w.Placement(); ok {
		w.options.OnPlacementChange(p, immediate)
	}
}

// ApplyPlacement moves and resizes the window into bounds clamped to the
// current displays' work area, without showing or activating it.
func (w *Window) ApplyPlacement(p Placement) error {
	if err := w.check(); err != nil {
		return err
	}
	bounds, err := unionWorkArea()
	if err == nil {
		areaW := bounds.Right - bounds.Left
		areaH := bounds.Bottom - bounds.Top
		if areaW > 0 && p.Width > areaW {
			p.Width = areaW
		}
		if areaH > 0 && p.Height > areaH {
			p.Height = areaH
		}
		if p.X+p.Width > bounds.Right {
			p.X = bounds.Right - p.Width
		}
		if p.X < bounds.Left {
			p.X = bounds.Left
		}
		if p.Y+p.Height > bounds.Bottom {
			p.Y = bounds.Bottom - p.Height
		}
		if p.Y < bounds.Top {
			p.Y = bounds.Top
		}
	}
	ok, _, e := setWindowPos.Call(w.hwnd, 0, uintptr(p.X), uintptr(p.Y), uintptr(p.Width), uintptr(p.Height), swpNoZOrder|swpNoActivate)
	return apiError("SetWindowPos", ok, e)
}

// ShowRecovered presents a crash-recovered window without stealing foreground
// focus from whatever fullscreen app or meeting the user is in, and honors a
// previously hidden (Alt+Shift+H) state.
func (w *Window) ShowRecovered(maximized, hidden bool) {
	if w.closed.Load() {
		return
	}
	if hidden {
		showWindow.Call(w.hwnd, swHide)
		return
	}
	if maximized {
		showWindow.Call(w.hwnd, swShowMaximized)
	} else {
		showWindow.Call(w.hwnd, swShowNoActivate)
	}
	if w.pinned {
		setWindowPos.Call(w.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
	}
}

// ShowNormal presents the window on an ordinary user launch (maximizing if it
// was maximized previously).
func (w *Window) ShowNormal(maximized bool) {
	if w.closed.Load() {
		return
	}
	if maximized {
		showWindow.Call(w.hwnd, swShowMaximized)
	} else {
		showWindow.Call(w.hwnd, swShow)
	}
}

// Move steps the window by one unit in each given direction (-1, 0 or 1)
// within the screens' work areas, without activating it.
func (w *Window) Move(dx, dy int) error {
	if err := w.check(); err != nil {
		return err
	}
	if dx < -1 || dx > 1 || dy < -1 || dy > 1 {
		return errors.New("movement directions must be -1, 0 or 1")
	}
	if minimized, _, _ := isIconic.Call(w.hwnd); !visible(w.hwnd) || minimized != 0 {
		return nil
	}
	var r rect
	ok, _, e := getWindowRect.Call(w.hwnd, uintptr(unsafe.Pointer(&r)))
	if err := apiError("GetWindowRect", ok, e); err != nil {
		return err
	}
	dpi, _, _ := getDPI.Call(w.hwnd)
	if dpi == 0 {
		dpi = 96
	}
	step := int32((moveStep*dpi + 48) / 96)
	bounds, err := unionWorkArea()
	if err != nil {
		return err
	}
	x := clampMove(r.Left, r.Right-r.Left, bounds.Left, bounds.Right, int32(dx)*step)
	y := clampMove(r.Top, r.Bottom-r.Top, bounds.Top, bounds.Bottom, int32(dy)*step)
	ok, _, e = setWindowPos.Call(w.hwnd, 0, uintptr(x), uintptr(y), 0, 0, swpNoSize|swpNoZOrder|swpNoActivate)
	if err := apiError("SetWindowPos", ok, e); err != nil {
		return err
	}
	w.emitPlacement(true)
	return nil
}

// Close detaches from the window and restores the styles, affinity and
// z-order it had before Attach. It does not destroy the window, and must run
// on the UI thread before the framework does.
func (w *Window) Close() error {
	if w.closed.Load() {
		return nil
	}
	if err := w.check(); err != nil {
		return err
	}
	w.closed.Store(true)
	killTimer.Call(w.hwnd, zorderTimerID)
	if w.hooks != nil {
		w.hooks.stop()
	}
	removeSubclass.Call(w.hwnd, subclassCallback, subclassID)
	attached.Delete(w.hwnd)
	restored := exStyle(w.hwnd)&^ownedBits | w.originalStyle&ownedBits
	setWindowLong.Call(w.hwnd, gwlExStyle, uintptr(restored))
	setAffinity.Call(w.hwnd, uintptr(w.originalAffinity))
	after := hwndNoTopmost
	if w.originalStyle&wsExTopmost != 0 {
		after = hwndTopmost
	}
	setWindowPos.Call(w.hwnd, after, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate|swpFrameChanged)
	var err error
	if w.options.SetTaskbarHidden != nil {
		err = w.options.SetTaskbarHidden(w.originalStyle&toolBits == wsExToolWindow)
	}
	if w.options.CustomWindowControls {
		// After the taskbar callback, which may rebuild the whole window style.
		style, _, _ := getWindowLong.Call(w.hwnd, gwlStyle)
		setWindowLong.Call(w.hwnd, gwlStyle, style&^uintptr(wsSysMenu)|uintptr(w.originalWindowStyle&wsSysMenu))
		setWindowPos.Call(w.hwnd, 0, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoZOrder|swpNoActivate|swpFrameChanged)
	}
	return err
}
