//go:build !windows

package main

import "context"

// newGameDetector returns nil: only Windows can tell which game is running.
func newGameDetector(map[string]string) gameDetector { return nil }

func runDisconnectHotkey(context.Context, *GameTracker) {}
