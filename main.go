package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/getlantern/systray"
)

//go:embed assets/icon.ico
var iconICO []byte

// i hate the windows api
var (
	user32                  = syscall.NewLazyDLL("user32.dll")
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procSetWindowsHookEx    = user32.NewProc("SetWindowsHookExW")
	procCallNextHookEx      = user32.NewProc("CallNextHookEx")
	procUnhookWindowsHookEx = user32.NewProc("UnhookWindowsHookEx")
	procGetMessage          = user32.NewProc("GetMessageW")
	procSendInput           = user32.NewProc("SendInput")
	procRegisterHotKey      = user32.NewProc("RegisterHotKey")
	procUnregisterHotKey    = user32.NewProc("UnregisterHotKey")
	procGetModuleHandle     = kernel32.NewProc("GetModuleHandleW")
	procGetAsyncKeyState    = user32.NewProc("GetAsyncKeyState")
)

// https://learn.microsoft.com/en-us/windows/win32/winmsg/about-hooks
// these are all magic from win32 and winuser
const (
	WH_KEYBOARD_LL  = 13
	WM_KEYDOWN      = 0x0100
	HC_ACTION       = 0
	INPUT_KEYBOARD  = 1
	KEYEVENTF_KEYUP = 0x0002
	VK_SPACE        = 0x20
	VK_BACK         = 0x08
	VK_CONTROL      = 0x11
	VK_MENU         = 0x12 // Alt
	VK_LWIN         = 0x5B
	VK_RWIN         = 0x5C
	LLKHF_INJECTED  = 0x00000010
	WM_HOTKEY       = 0x0312
	MOD_ALT         = 0x0001
	MOD_CONTROL     = 0x0002
	MOD_SHIFT       = 0x0004
	MOD_NOREPEAT    = 0x4000
	hotkeyID        = 1
)

type KBDLLHOOKSTRUCT struct {
	VkCode      uint32
	ScanCode    uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type INPUT struct {
	Type uint32
	_    [4]byte // padding (align union to 8 bytes)
	Ki   KEYBDINPUT
	_    [8]byte // padding so sizeof(INPUT)==40, matching MOUSEINPUT union member
}

// INPUT must match the win32 layout (40 bytes).
var _ [40]byte = [unsafe.Sizeof(INPUT{})]byte{}

type KEYBDINPUT struct {
	Wvk         uint16
	Wscan       uint16
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type MSG struct {
	Hwnd    syscall.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
}

var (
	// hookHandle is written once on the hook OS thread and read from cleanup();
	// use atomic to avoid a data race between those two goroutines
	hookHandle atomic.Uintptr

	typedHistoryMu sync.Mutex
	typedHistory   []uint32

	// injectCh offloads SendInput off the hook callback to avoid stalling the
	// input chain. 512 slots give ample headroom; drops are logged as warnings.
	injectCh = make(chan func(), 512)

	cleanupOnce sync.Once
)

// used by sys tray toggle
var enabled atomic.Bool

// used for hotkey config
var hotKeyMod uint32
var hotKeyVK uint32
var hotkeyCh = make(chan struct{}, 8)

func startInjector() {
	go func() {
		for fn := range injectCh {
			fn()
		}
	}()
}

func sendAsync(fn func()) {
	select {
	case injectCh <- fn:
	default:
		log.Println("warning: injectCh full, keystroke injection dropped")
	}
}

func parseHotkeyString(s string) (uint32, uint32, error) {
	s = strings.TrimSpace(s)

	if s == "" {
		return 0, 0, fmt.Errorf("empty hotkey")
	}

	parts := strings.Split(s, "+")
	var mod uint32
	var vk uint32

	for _, p := range parts {
		t := strings.TrimSpace(strings.ToLower(p))
		switch t {
		case "ctrl", "control":
			mod |= MOD_CONTROL
		case "alt", "menu":
			mod |= MOD_ALT
		case "shift":
			mod |= MOD_SHIFT
		case "space":
			vk = VK_SPACE
		case "enter", "return":
			vk = 0x0D
		case "tab":
			vk = 0x09
		default:
			// only letters and digits have a virtual-key code equal to their character
			const charKeys = "abcdefghijklmnopqrstuvwxyz0123456789"
			if len(t) == 1 && strings.Contains(charKeys, t) {
				vk = uint32(strings.ToUpper(t)[0])
			} else if strings.HasPrefix(t, "f") {
				n, err := strconv.Atoi(t[1:])
				if err == nil && n >= 1 && n <= 24 {
					vk = uint32(0x70 + (n - 1))
				} else {
					return 0, 0, fmt.Errorf("unknown function key %q", p)
				}
			} else {
				return 0, 0, fmt.Errorf("unknown key %q", p)
			}
		}
	}

	if vk == 0 {
		return 0, 0, fmt.Errorf("no key specified in hotkey")
	}

	return mod, vk, nil
}

// loadHotkeyConfig reads spacey_config.json next to the executable and sets hotKeyMod/hotKeyVK.
// Defaults to Ctrl+Alt+S on error or missing file.
func loadHotkeyConfig() {
	exePath, err := os.Executable()
	dir := "."

	if err == nil {
		dir = filepath.Dir(exePath)
	}

	cfgPath := filepath.Join(dir, "spacey_config.json")

	hotKeyMod = MOD_CONTROL | MOD_ALT
	hotKeyVK = uint32('S')

	b, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			if cerr := createConfig(cfgPath); cerr != nil {
				log.Printf("warning: failed to create default config %s: %v", cfgPath, cerr)
			} else {
				log.Printf("created default config %s", cfgPath)
			}
		} else {
			log.Printf("warning: failed to read config %s: %v", cfgPath, err)
		}
		return
	}

	var cfg struct {
		Hotkey string `json:"hotkey"`
	}

	if err := json.Unmarshal(b, &cfg); err != nil {
		log.Printf("warning: invalid config %s: %v", cfgPath, err)
		return
	}

	mod, vk, err := parseHotkeyString(cfg.Hotkey)
	if err != nil {
		log.Printf("warning: invalid hotkey in %s: %v", cfgPath, err)
		return
	}

	hotKeyMod = mod
	hotKeyVK = vk
}

func createConfig(cfgPath string) error {
	const defaultHotkey = "Ctrl+Alt+S"

	cfg := struct {
		Hotkey string `json:"hotkey"`
	}{Hotkey: defaultHotkey}

	out, err := json.MarshalIndent(cfg, "", "  ")

	if err != nil {
		return fmt.Errorf("marshal default config: %w", err)
	}

	if err := os.WriteFile(cfgPath, append(out, '\n'), 0644); err != nil {
		return fmt.Errorf("write default config %s: %w", cfgPath, err)
	}

	return nil
}

// callNextHook passes the event on. CallNextHookEx ignores its hhk parameter, so 0 is passed.
func callNextHook(nCode int, wParam uintptr, lParam unsafe.Pointer) uintptr {
	ret, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(lParam))
	return ret
}

func lowLevelKeyboardProc(nCode int, wParam uintptr, lParam unsafe.Pointer) uintptr {
	if nCode < 0 {
		return callNextHook(nCode, wParam, lParam)
	}

	if nCode == HC_ACTION && wParam == WM_KEYDOWN {
		if !enabled.Load() {
			return callNextHook(nCode, wParam, lParam)
		}

		// Windows guarantees lParam points to a KBDLLHOOKSTRUCT for WH_KEYBOARD_LL.
		kbd := (*KBDLLHOOKSTRUCT)(lParam)

		// ignore injected events to avoid recursion
		if kbd.Flags&LLKHF_INJECTED != 0 {
			return callNextHook(nCode, wParam, lParam)
		}

		// leave keyboard shortcuts alone
		if shortcutModifierHeld() {
			return callNextHook(nCode, wParam, lParam)
		}

		vkCode := kbd.VkCode

		if vkCode == VK_BACK {
			typedHistoryMu.Lock()

			if len(typedHistory) == 0 {
				typedHistoryMu.Unlock()
				return callNextHook(nCode, wParam, lParam)
			}

			last := typedHistory[len(typedHistory)-1]
			typedHistory = typedHistory[:len(typedHistory)-1]
			typedHistoryMu.Unlock()

			// we injected one extra space (or two for VK_SPACE) after the original
			// keystroke, so we need to erase those injected characters in addition to
			// the character itself: 2 backspaces for a normal key, 3 for a space.
			n := 2
			if last == VK_SPACE {
				n = 3
			}
			sendAsync(func() { injectKey(VK_BACK, n) })
			return 1
		}

		if isSpacingCandidate(vkCode) {
			typedHistoryMu.Lock()
			typedHistory = append(typedHistory, vkCode)

			if len(typedHistory) > 1024 {
				typedHistory = typedHistory[len(typedHistory)-512:]
			}

			typedHistoryMu.Unlock()

			ret := callNextHook(nCode, wParam, lParam)

			// inject one trailing space for normal keys, two for VK_SPACE so the
			// double-space produces the expected visual gap.
			// the specific reason for 2 and not 3 is because previous entries will
			// already add 1 space
			n := 1
			if vkCode == VK_SPACE {
				n = 2
			}
			sendAsync(func() { injectKey(VK_SPACE, n) })
			return ret
		}
	}

	return callNextHook(nCode, wParam, lParam)
}

// isSpacingCandidate reports whether a virtual key should have a trailing space
// injected. Covered ranges:
//   - 0x30–0x39: digit keys 0–9
//   - 0x41–0x5A: letter keys A–Z
//   - 0x20:      Space
//   - 0xBA–0xC0: OEM keys ; = , - . / `
//   - 0xDB-0xDD: OEM keys [ \ ]
func isSpacingCandidate(vk uint32) bool {
	return (vk >= '0' && vk <= '9') ||
		(vk >= 'A' && vk <= 'Z') ||
		vk == VK_SPACE ||
		(vk >= 0xBA && vk <= 0xC0) ||
		(vk >= 0xDB && vk <= 0xDD)
}

// shortcutModifierHeld reports whether Ctrl, Alt or a Windows key is down, meaning the
// current key press is a shortcut rather than typed text.
func shortcutModifierHeld() bool {
	for _, vk := range []uintptr{VK_CONTROL, VK_MENU, VK_LWIN, VK_RWIN} {
		state, _, _ := procGetAsyncKeyState.Call(vk)
		if uint16(state)&0x8000 != 0 {
			return true
		}
	}
	return false
}

func injectKey(vk uint16, n int) {
	inputs := make([]INPUT, 0, n*2)
	for i := 0; i < n; i++ {
		inputs = append(inputs,
			INPUT{Type: INPUT_KEYBOARD, Ki: KEYBDINPUT{Wvk: vk}},
			INPUT{Type: INPUT_KEYBOARD, Ki: KEYBDINPUT{Wvk: vk, DwFlags: KEYEVENTF_KEYUP}},
		)
	}

	procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(INPUT{}),
	)
}

func installHook() error {
	moduleHandle, _, _ := procGetModuleHandle.Call(0)

	if moduleHandle == 0 {
		return fmt.Errorf("failed to get module handle")
	}

	hookCallback := syscall.NewCallback(lowLevelKeyboardProc)
	ret, _, err := procSetWindowsHookEx.Call(WH_KEYBOARD_LL, hookCallback, moduleHandle, 0)
	if ret == 0 {
		return fmt.Errorf("SetWindowsHookEx failed: %v", err)
	}

	hookHandle.Store(ret)

	return nil
}

// runHookThread installs the hook and pumps messages on a dedicated OS thread.
// WH_KEYBOARD_LL requires the installing thread to have a running message loop;
// LockOSThread prevents Go from migrating this goroutine to another thread.
func runHookThread(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := installHook(); err != nil {
		ready <- err
		return
	}

	if hotKeyVK != 0 {
		ret, _, err := procRegisterHotKey.Call(0, uintptr(hotkeyID), uintptr(hotKeyMod|MOD_NOREPEAT), uintptr(hotKeyVK))
		if ret == 0 {
			log.Printf("warning: RegisterHotKey failed (combo may be taken): %v", err)
		}
		defer procUnregisterHotKey.Call(0, hotkeyID)
	}
	ready <- nil

	var msg MSG
	for {
		ret, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		if msg.Message == WM_HOTKEY && msg.WParam == hotkeyID {
			select {
			case hotkeyCh <- struct{}{}:
			default:
			}
			continue
		}
	}
}

func onReady() {
	systray.SetIcon(iconICO)
	systray.SetTitle("Spacey")
	systray.SetTooltip("Adds spaces between characters")

	mToggle := systray.AddMenuItem("Disable Spacing", "Disable spacing injection")
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Exit the application")

	go func() {
		<-mQuit.ClickedCh
		cleanup()
		systray.Quit()
	}()

	loadHotkeyConfig()
	startInjector()
	enabled.Store(true)

	ready := make(chan error, 1)
	go runHookThread(ready)
	if err := <-ready; err != nil {
		log.Printf("Failed to install hook: %v\n", err)
		systray.SetTooltip("Failed to install keyboard hook")
		return
	}

	systray.SetTooltip("Spacey is running")

	// from systray
	// https://github.com/getlantern/systray/blob/master/example/main.go
	go func() {
		toggle := func() {
			if enabled.Load() {
				enabled.Store(false)
				typedHistoryMu.Lock()
				typedHistory = nil
				typedHistoryMu.Unlock()
				systray.SetTooltip("Spacey is disabled")
				mToggle.SetTitle("Enable Spacing")
			} else {
				enabled.Store(true)
				systray.SetTooltip("Spacey is running")
				mToggle.SetTitle("Disable Spacing")
			}
		}
		for {
			select {
			case <-mToggle.ClickedCh:
				toggle()
			case <-hotkeyCh:
				toggle()
			}
		}
	}()
}

func onExit() {
	cleanup()
}

func cleanup() {
	cleanupOnce.Do(func() {
		if h := hookHandle.Load(); h != 0 {
			procUnhookWindowsHookEx.Call(h)
			hookHandle.Store(0)
		}
	})
}

func main() {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		systray.Quit()
	}()

	systray.Run(onReady, onExit)
}
