//go:build windows

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	semFailCriticalErrors = 0x0001
	semNoGPFaultErrorBox  = 0x0002

	createNoWindow  = 0x08000000
	detachedProcess = 0x00000008

	seeMaskNoCloseProcess = 0x00000040
	swShowNormal          = 1
)

var (
	wdKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	wdShell32  = windows.NewLazySystemDLL("shell32.dll")

	pSetErrorMode   = wdKernel32.NewProc("SetErrorMode")
	pShellExecuteEx = wdShell32.NewProc("ShellExecuteExW")
)

type shellExecuteInfoW struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	_            uint32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	_            uint32
	hIconMonitor uintptr
	hProcess     uintptr
}

type watchdogHandle struct {
	stopEvent windows.Handle
	process   windows.Handle
}

// maybeRunWatchdog checks whether this process was started as the headless
// crash-recovery watchdog (--watchdog). If so, it runs the watchdog loop and
// returns true so main() exits without initializing MyGo or WebView2.
func maybeRunWatchdog() bool {
	if !hasFlag(os.Args[1:], "--watchdog") {
		return false
	}
	fs := flag.NewFlagSet("watchdog", flag.ContinueOnError)
	_ = fs.Bool("watchdog", false, "run as crash-recovery watchdog")
	parentPID := fs.Uint("pid", 0, "watched client PID")
	eventName := fs.String("event", "", "named stop event for clean shutdown")
	if err := fs.Parse(os.Args[1:]); err != nil || *parentPID == 0 || *eventName == "" {
		return true
	}
	runWatchdog(uint32(*parentPID), *eventName)
	return true
}

func suppressCrashDialogs() {
	pSetErrorMode.Call(semFailCriticalErrors | semNoGPFaultErrorBox)
}

func startWatchdog() *watchdogHandle {
	if os.Getenv("SHARECODE_DISABLE_WATCHDOG") == "1" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	pid := windows.GetCurrentProcessId()
	eventName := fmt.Sprintf(`Local\ShareCodeWatchdogStop-%s-%d`, applicationID, pid)
	eventNamePtr, err := windows.UTF16PtrFromString(eventName)
	if err != nil {
		return nil
	}
	stopEvent, err := windows.CreateEvent(nil, 1, 0, eventNamePtr)
	if err != nil {
		log.Printf("Watchdog stop event: %v", err)
		return nil
	}

	cmdLine := fmt.Sprintf(`"%s" --watchdog --pid %d --event "%s"`, exe, pid, eventName)
	cmdPtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		_ = windows.CloseHandle(stopEvent)
		return nil
	}
	exePtr, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		_ = windows.CloseHandle(stopEvent)
		return nil
	}
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		exePtr,
		cmdPtr,
		nil, nil, false,
		createNoWindow|detachedProcess,
		nil, nil,
		&si, &pi,
	)
	if err != nil {
		log.Printf("Watchdog start: %v", err)
		_ = windows.CloseHandle(stopEvent)
		return nil
	}
	_ = windows.CloseHandle(pi.Thread)
	return &watchdogHandle{stopEvent: stopEvent, process: pi.Process}
}

// stopAndWait signals a clean shutdown and waits briefly for the watchdog
// process to exit before the main client exits, so installers/updaters never
// encounter a locked executable.
func (w *watchdogHandle) stopAndWait() {
	if w == nil {
		return
	}
	if w.stopEvent != 0 {
		_ = windows.SetEvent(w.stopEvent)
	}
	if w.process != 0 {
		_, _ = windows.WaitForSingleObject(w.process, 2000)
		_ = windows.CloseHandle(w.process)
		w.process = 0
	}
	if w.stopEvent != 0 {
		_ = windows.CloseHandle(w.stopEvent)
		w.stopEvent = 0
	}
}

func runWatchdog(parentPID uint32, eventName string) {
	suppressCrashDialogs()

	parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, parentPID)
	if err != nil {
		// Parent already exited before we attached; do not blindly restart.
		return
	}
	defer windows.CloseHandle(parent)

	eventPtr, err := windows.UTF16PtrFromString(eventName)
	if err != nil {
		return
	}
	stopEvent, err := windows.OpenEvent(windows.SYNCHRONIZE, false, eventPtr)
	if err != nil {
		return
	}
	defer windows.CloseHandle(stopEvent)

	// Block with 0% CPU until either the parent exits or signals clean shutdown.
	handles := []windows.Handle{parent, stopEvent}
	event, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
	if err != nil || event != windows.WAIT_OBJECT_0 {
		// Clean shutdown signaled (stopEvent) or wait failed.
		return
	}
	// Double-check whether clean shutdown was signaled concurrently with exit.
	if s, err := windows.WaitForSingleObject(stopEvent, 0); err == nil && s == windows.WAIT_OBJECT_0 {
		return
	}

	// Unexpected crash! Apply backoff + circuit breaker before relaunching.
	delay, ok := recordCrashAndGetDelay()
	if !ok {
		return
	}
	time.Sleep(delay)

	exe, err := os.Executable()
	if err != nil {
		return
	}
	relaunchRecovered(exe)
}

func recordCrashAndGetDelay() (time.Duration, bool) {
	dir, err := stateDir()
	if err != nil {
		return 2 * time.Second, true
	}
	path := filepath.Join(dir, "watchdog-restarts.json")
	var history []int64
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &history)
	}
	updated, delay, ok := nextWatchdogRestart(history, time.Now())
	if data, err := json.Marshal(updated); err == nil {
		tmp := path + ".tmp"
		if os.WriteFile(tmp, data, 0600) == nil {
			_ = os.Rename(tmp, path)
		}
	}
	return delay, ok
}

// relaunchRecovered starts the client with --recovered through ShellExecuteExW
// so Windows AppInfo grants uiAccess="true" (ZBID_UIACCESS) without prompting
// UAC again (this watchdog is already elevated).
func relaunchRecovered(exePath string) {
	filePtr, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		return
	}
	paramsPtr, err := windows.UTF16PtrFromString("--recovered")
	if err != nil {
		return
	}
	dirPtr, _ := windows.UTF16PtrFromString(filepath.Dir(exePath))
	sei := shellExecuteInfoW{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfoW{})),
		fMask:        seeMaskNoCloseProcess,
		lpFile:       filePtr,
		lpParameters: paramsPtr,
		lpDirectory:  dirPtr,
		nShow:        swShowNormal,
	}
	r, _, _ := pShellExecuteEx.Call(uintptr(unsafe.Pointer(&sei)))
	if r != 0 && sei.hProcess != 0 {
		_ = windows.CloseHandle(windows.Handle(sei.hProcess))
	} else if r == 0 {
		// Fallback to direct CreateProcess if ShellExecuteEx is unavailable.
		var si windows.StartupInfo
		si.Cb = uint32(unsafe.Sizeof(si))
		var pi windows.ProcessInformation
		cmdLine, _ := syscall.UTF16PtrFromString(`"` + exePath + `" --recovered`)
		if err := windows.CreateProcess(filePtr, cmdLine, nil, nil, false, 0, nil, dirPtr, &si, &pi); err == nil {
			_ = windows.CloseHandle(pi.Process)
			_ = windows.CloseHandle(pi.Thread)
		}
	}
}
