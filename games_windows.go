package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const steamKeyPath = `Software\Valve\Steam`

// newGameDetector finds the running game: a program from GamePrograms or extraPrograms, else whatever Steam says it is running.
// It only reads the process list and Steam's registry keys, and never opens the game itself. Steam leaves its
// last value behind when it crashes, so that is only believed while steam.exe runs.
func newGameDetector(extraPrograms map[string]string) gameDetector {
	programs := maps.Clone(GamePrograms)
	maps.Copy(programs, extraPrograms)
	names := make(map[uint64]string)

	return func() (string, error) {
		running, err := runningPrograms()
		if err != nil {
			return "", err
		}
		if game := gameByProcess(running, programs); game != "" {
			return game, nil
		}
		if gameByProcess(running, map[string]string{"steam.exe": "Steam"}) == "" {
			return "", nil
		}
		userKey, appID := runningSteamApp()
		if appID == 0 {
			return "", nil
		}
		if names[appID] == "" {
			names[appID] = lookUpSteamName(userKey, appID)
		}
		return names[appID], nil
	}
}

// runningPrograms lists the file name of every running process.
func runningPrograms() ([]string, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("listing processes: %w", err)
	}
	defer windows.CloseHandle(snapshot)

	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var programs []string
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		programs = append(programs, windows.UTF16ToString(entry.ExeFile[:]))
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("listing processes: %w", err)
	}
	return programs, nil
}

// runningSteamApp returns the running Steam game's app id and the registry path of the user running it.
// It looks through every logged-in user, because the installed Houston runs as SYSTEM, and past the apps in
// SteamAppsIgnored, which can hide the game behind them.
func runningSteamApp() (string, uint64) {
	users, err := registry.USERS.ReadSubKeyNames(-1)
	if err != nil {
		return "", 0
	}
	for _, user := range users {
		userKey := user + `\` + steamKeyPath
		appID := registryNumber(userKey, "RunningAppID")
		if appID != 0 && !SteamAppsIgnored[appID] {
			return userKey, appID
		}
		if appID == 0 {
			continue
		}
		apps, err := registry.OpenKey(registry.USERS, userKey+`\Apps`, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		ids, _ := apps.ReadSubKeyNames(-1)
		apps.Close()
		for _, id := range ids {
			appID, err := strconv.ParseUint(id, 10, 64)
			if err == nil && !SteamAppsIgnored[appID] && registryNumber(userKey+`\Apps\`+id, "Running") == 1 {
				return userKey, appID
			}
		}
	}
	return "", 0
}

func registryNumber(path, name string) uint64 {
	key, err := registry.OpenKey(registry.USERS, path, registry.QUERY_VALUE)
	if err != nil {
		return 0
	}
	defer key.Close()
	value, _, _ := key.GetIntegerValue(name)
	return value
}

func registryText(path, name string) string {
	key, err := registry.OpenKey(registry.USERS, path, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	value, _, _ := key.GetStringValue(name)
	return value
}

// lookUpSteamName finds a Steam game's name from its manifest, then the registry, then falls back to its id.
func lookUpSteamName(userKey string, appID uint64) string {
	if steamPath := registryText(userKey, "SteamPath"); steamPath != "" {
		libraries := []string{steamPath}
		if raw, err := os.ReadFile(filepath.Join(steamPath, "steamapps", "libraryfolders.vdf")); err == nil {
			libraries = append(libraries, steamLibraryPaths(string(raw))...)
		}
		for _, library := range libraries {
			raw, err := os.ReadFile(filepath.Join(library, "steamapps", fmt.Sprintf("appmanifest_%d.acf", appID)))
			if err != nil {
				continue
			}
			if name := steamAppName(string(raw)); name != "" {
				return name
			}
		}
	}
	if name := strings.TrimSpace(registryText(fmt.Sprintf(`%s\Apps\%d`, userKey, appID), "Name")); name != "" {
		return name
	}
	return fmt.Sprintf("Steam app %d", appID)
}

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	registerHotKey   = user32.NewProc("RegisterHotKey")
	unregisterHotKey = user32.NewProc("UnregisterHotKey")
	waitForMessage   = user32.NewProc("MsgWaitForMultipleObjects")
	peekMessage      = user32.NewProc("PeekMessageW")
	beep             = windows.NewLazySystemDLL("kernel32.dll").NewProc("Beep")
)

const (
	hotkeyModifiers = 0x0002 | 0x0004 | 0x4000 // MOD_CONTROL, MOD_SHIFT, MOD_NOREPEAT
	hotkeyWait      = 250 * time.Millisecond   // how long shutdown may wait for the hotkey loop
	messageHotkey   = 0x0312                   // WM_HOTKEY
	removeMessage   = 1                        // PM_REMOVE
	anyMessage      = 0x04FF                   // QS_ALLINPUT
)

// windowsMessage is the Win32 MSG struct.
type windowsMessage struct {
	window  uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	x, y    int32
	private uint32
}

// runGameHotkeys marks a disconnect or lag whenever one of GameHotkeys is pressed, in any window.
// High beeps mean it was saved, a low one that no game is running. Windows delivers hotkeys to the thread that
// registered them, hence the locked thread.
func runGameHotkeys(ctx context.Context, tracker *GameTracker) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	registered := false
	for id, hotkey := range GameHotkeys {
		if ok, _, err := registerHotKey.Call(0, uintptr(id), hotkeyModifiers, hotkey.Code); ok == 0 {
			log.Printf("games: could not register %s, use the dashboard button: %v", hotkey.Name, err)
			continue
		}
		defer unregisterHotKey.Call(0, uintptr(id))
		tracker.setHotkey(hotkey)
		registered = true
	}

	for registered && ctx.Err() == nil {
		waitForMessage.Call(0, 0, 0, uintptr(hotkeyWait.Milliseconds()), anyMessage)
		var message windowsMessage
		for {
			found, _, _ := peekMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0, removeMessage)
			if found == 0 {
				break
			}
			if message.message == messageHotkey && message.wParam < uintptr(len(GameHotkeys)) {
				pressGameHotkey(tracker, GameHotkeys[message.wParam])
			}
		}
	}
}

func pressGameHotkey(tracker *GameTracker, hotkey GameHotkey) {
	if err := tracker.Mark(hotkey.Kind); err != nil {
		log.Printf("games: %s pressed, but %v", hotkey.Name, err)
		playBeep(300, 400*time.Millisecond)
		return
	}
	for range hotkey.Beeps {
		playBeep(1000, 100*time.Millisecond)
	}
}

func (tracker *GameTracker) setHotkey(hotkey GameHotkey) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	tracker.hotkeys[hotkey.Kind] = hotkey.Name
}

func playBeep(frequencyHz uint32, length time.Duration) {
	_, _, _ = beep.Call(uintptr(frequencyHz), uintptr(length.Milliseconds()))
}
