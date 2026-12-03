//go:build !windows

package main

type watchdogHandle struct{}

func maybeRunWatchdog() bool        { return false }
func suppressCrashDialogs()         {}
func startWatchdog() *watchdogHandle { return nil }
func (*watchdogHandle) stopAndWait() {}
