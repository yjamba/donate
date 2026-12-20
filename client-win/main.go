//go:build windows

package main

import (
	"embed"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unsafe"
)

// Compile-time configurable defaults via -ldflags
var (
	DefaultServerURL  = "http://localhost:3000"
	DefaultSyncSecret = ""
	GistID            = ""
	Version           = "dev"
	GitHubRepo        = "yjamba/donate"
)

//go:embed embedded_sounds/*.wav
var embeddedSounds embed.FS

//go:embed icon.ico
var iconIcoBytes []byte

//go:embed icon.png
var iconPngBytes []byte

type DonateEvent struct {
	Type        string `json:"type"` // "donate" or "chat"
	ID          string `json:"id"`
	Name        string `json:"name"`
	DiscordName string `json:"discordName,omitempty"`
	Amount      string `json:"amount"`
	Message     string `json:"message"`
	SoundKey    string `json:"soundKey"`
	Sticker     string `json:"sticker,omitempty"`
	AudioURL    string `json:"audioUrl"`
	DurationMs  int    `json:"durationMs"`
}

type AppConfig struct {
	ScalePercent       int    `json:"scalePercent"`       // 60..160
	OpacityPercent     int    `json:"opacityPercent"`     // 25..100
	ChatOpacityPercent int    `json:"chatOpacityPercent"` // 25..100
	VolumePercent      int    `json:"volumePercent"`      // 0..100
	DonateSec          int    `json:"donateSec"`          // 3..15
	ChatSec            int    `json:"chatSec"`            // 2..20
	Position           string `json:"position"`           // top-center, top-left, top-right, bottom-center
	ChatEnabled        bool   `json:"chatEnabled"`
	ChatPosition       string `json:"chatPosition"` // right-top, left-top, right-bottom, left-bottom
	Muted              bool   `json:"muted"`
	Voice              string `json:"voice"` // server, svetlana, irina
	SkipHotkey         string `json:"skipHotkey"`
	AutoUpdate         bool   `json:"autoUpdate"`
	GoalEnabled        bool   `json:"goalEnabled"`
	GoalTitle          string `json:"goalTitle"`
	GoalTarget         int64  `json:"goalTarget"`
	GoalPosition       string `json:"goalPosition"`
	BannerTheme        string `json:"bannerTheme"` // tiered, gold, neon
	SyncSecret         string `json:"syncSecret"`
	GsiAutoPredict     bool   `json:"gsiAutoPredict"`
	StreamerDiscordID  string `json:"streamerDiscordId"`
}

const (
	WS_POPUP = 0x80000000

	WS_EX_TOPMOST     = 0x00000008
	WS_EX_TRANSPARENT = 0x00000020
	WS_EX_TOOLWINDOW  = 0x00000080
	WS_EX_LAYERED     = 0x00080000
	WS_EX_NOACTIVATE  = 0x08000000

	LWA_COLORKEY = 0x00000001
	LWA_ALPHA    = 0x00000002

	SW_HIDE           = 0
	SW_SHOWNOACTIVATE = 4

	WM_DESTROY  = 0x0002
	WM_PAINT    = 0x000F
	WM_HOTKEY   = 0x0312
	WM_APP        = 0x8000
	WM_APP_SHOW   = WM_APP + 1
	WM_APP_HIDE   = WM_APP + 2
	WM_APP_REBIND = WM_APP + 3
	WM_TRAY       = WM_APP + 10

	WM_LBUTTONUP    = 0x0202
	WM_LBUTTONDBLCLK = 0x0203
	WM_RBUTTONUP    = 0x0205

	NIM_ADD    = 0x00000000
	NIM_MODIFY = 0x00000001
	NIM_DELETE = 0x00000002
	NIF_MESSAGE = 0x00000001
	NIF_ICON    = 0x00000002
	NIF_TIP     = 0x00000004

	MF_STRING    = 0x00000000
	MF_CHECKED   = 0x00000008
	MF_SEPARATOR = 0x00000800
	TPM_RETURNCMD   = 0x0100
	TPM_RIGHTBUTTON = 0x0002

	SM_CXSCREEN = 0
	SM_CYSCREEN = 1

	TRANSPARENT  = 1
	DT_LEFT      = 0x00000000
	DT_CENTER    = 0x00000001
	DT_WORDBREAK = 0x00000010
	DT_NOPREFIX  = 0x00000800

	FW_BOLD         = 700
	FW_NORMAL       = 400
	DEFAULT_CHARSET = 1

	SND_SYNC      = 0x0000
	SND_ASYNC     = 0x0001
	SND_NODEFAULT = 0x0002
	SND_MEMORY    = 0x0004
	SND_FILENAME  = 0x00020000

	colorKey  = 0x00010101
	baseWinW  = 640
	baseWinH  = 190
	baseChatW = 380
	baseChatH = 92
	baseGoalW = 360
	baseGoalH = 56
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	msimg32  = syscall.NewLazyDLL("msimg32.dll")

	procGetSystemMetrics      = user32.NewProc("GetSystemMetrics")
	procRegisterClassExW      = user32.NewProc("RegisterClassExW")
	procCreateWindowExW       = user32.NewProc("CreateWindowExW")
	procDefWindowProcW        = user32.NewProc("DefWindowProcW")
	procShowWindow            = user32.NewProc("ShowWindow")
	procSetWindowPos          = user32.NewProc("SetWindowPos")
	procUpdateWindow          = user32.NewProc("UpdateWindow")
	procInvalidateRect        = user32.NewProc("InvalidateRect")
	procFillRect              = user32.NewProc("FillRect")
	procSetLayeredWindowAttrs = user32.NewProc("SetLayeredWindowAttributes")
	procBeginPaint            = user32.NewProc("BeginPaint")
	procEndPaint              = user32.NewProc("EndPaint")
	procGetMessageW           = user32.NewProc("GetMessageW")
	procTranslateMessage      = user32.NewProc("TranslateMessage")
	procDispatchMessageW      = user32.NewProc("DispatchMessageW")
	procPostMessageW          = user32.NewProc("PostMessageW")
	procRegisterHotKey        = user32.NewProc("RegisterHotKey")
	procUnregisterHotKey      = user32.NewProc("UnregisterHotKey")
	procLoadIconW             = user32.NewProc("LoadIconW")
	procLoadImageW            = user32.NewProc("LoadImageW")
	procCreatePopupMenu       = user32.NewProc("CreatePopupMenu")
	procAppendMenuW           = user32.NewProc("AppendMenuW")
	procTrackPopupMenu        = user32.NewProc("TrackPopupMenu")
	procDestroyMenu           = user32.NewProc("DestroyMenu")
	procSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
	procGetCursorPos          = user32.NewProc("GetCursorPos")
	procPostQuitMessage       = user32.NewProc("PostQuitMessage")
	procShellNotifyIconW      = shell32.NewProc("Shell_NotifyIconW")
	procDrawTextW             = user32.NewProc("DrawTextW")

	procCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	procCreatePen        = gdi32.NewProc("CreatePen")
	procSelectObject     = gdi32.NewProc("SelectObject")
	procDeleteObject     = gdi32.NewProc("DeleteObject")
	procRoundRect        = gdi32.NewProc("RoundRect")
	procSetBkMode        = gdi32.NewProc("SetBkMode")
	procSetTextColor     = gdi32.NewProc("SetTextColor")
	procCreateFontW      = gdi32.NewProc("CreateFontW")
	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC         = gdi32.NewProc("DeleteDC")
	procCreateDIBSection = gdi32.NewProc("CreateDIBSection")
	procAlphaBlend       = msimg32.NewProc("AlphaBlend")

	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")
	procCreateMutexW     = kernel32.NewProc("CreateMutexW")
	procReleaseMutex     = kernel32.NewProc("ReleaseMutex")
	procCloseHandle      = kernel32.NewProc("CloseHandle")
	procPlaySoundW       = winmm.NewProc("PlaySoundW")
	procMciSendStringW   = winmm.NewProc("mciSendStringW")
)

type WNDCLASSEXW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type POINT struct {
	X, Y int32
}

type RECT struct {
	Left, Top, Right, Bottom int32
}

type MSG struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      POINT
}

type PAINTSTRUCT struct {
	Hdc         uintptr
	FErase      int32
	RcPaint     RECT
	FRestore    int32
	FIncUpdate  int32
	RgbReserved [32]byte
}

type NOTIFYICONDATAW struct {
	CbSize           uint32
	Hwnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
}

type BITMAPINFOHEADER struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type StickerFrame struct {
	W, H  int32
	BGRA  []byte
	Delay time.Duration
}

var (
	stickerMu     sync.Mutex
	curFrames     []StickerFrame
	curFrameIdx   int
	stickerAnimGen uint64
)

type DonorStat struct {
	Name   string `json:"name"`
	Amount int64  `json:"amount"`
}

var (
	stateMu      sync.Mutex
	curHeader    string
	curMessage   string
	curAmountNum int64
	mainHwnd     uintptr
	chatHwnd     uintptr
	goalHwnd     uintptr
	hAppIcon     uintptr
	localUIURL   string

	fadeMu        sync.Mutex
	donateFadeGen uint64
	chatFadeGen   uint64

	goalMu      sync.Mutex
	goalCurrent int64
	topDonors   = make(map[string]int64)
	numRe       = regexp.MustCompile(`\d+`)

	chatMu       sync.Mutex
	chatMessages []ChatLine
	chatTimerGen uint64

	cfgMu  sync.RWMutex
	appCfg = AppConfig{
		ScalePercent:       100,
		OpacityPercent:     95,
		ChatOpacityPercent: 85,
		VolumePercent:      100,
		DonateSec:          5,
		ChatSec:            7,
		Position:           "top-center",
		ChatEnabled:        true,
		ChatPosition:       "right-top",
		Muted:              false,
		Voice:              "google",
		SkipHotkey:         "F8",
		AutoUpdate:         true,
		GoalEnabled:        false,
		GoalTitle:          "На Аркану",
		GoalTarget:         50000,
		GoalPosition:       "left-top",
		SyncSecret:         "",
		GsiAutoPredict:     true,
	}
)

type ChatLine struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

var (
	statusMu      sync.RWMutex
	connConnected bool
	connServerURL string
	recentLogs    []string
	pendingLogs   []string
	singleMutexH  uintptr
	skipMu        sync.Mutex
	skipCh        chan struct{}
	gsiMu           sync.Mutex
	lastGsiMatch    string
	lastGsiState    string
	gsiMatchStarted bool
	gsiMatchLocked  bool
)

type uiLogWriter struct{}

func (uiLogWriter) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))
	if line != "" {
		statusMu.Lock()
		recentLogs = append(recentLogs, line)
		if len(recentLogs) > 80 {
			recentLogs = recentLogs[len(recentLogs)-80:]
		}
		pendingLogs = append(pendingLogs, line)
		if len(pendingLogs) > 100 {
			pendingLogs = pendingLogs[len(pendingLogs)-100:]
		}
		statusMu.Unlock()
	}
	return len(p), nil
}

func exeDir() string {
	exePath, _ := os.Executable()
	return filepath.Dir(exePath)
}

func dataDir() string {
	if uDir, err := os.UserConfigDir(); err == nil && uDir != "" {
		d := filepath.Join(uDir, "DonateOverlay")
		_ = os.MkdirAll(d, 0755)
		return d
	}
	return exeDir()
}

func readDataFile(filename string) ([]byte, error) {
	primary := filepath.Join(dataDir(), filename)
	if data, err := os.ReadFile(primary); err == nil {
		return data, nil
	}
	// One-time migration from legacy exeDir() if primary doesn't exist yet
	legacy := filepath.Join(exeDir(), filename)
	if legacy != primary {
		if data, err := os.ReadFile(legacy); err == nil {
			_ = os.WriteFile(primary, data, 0644)
			return data, nil
		}
	}
	return nil, os.ErrNotExist
}

func writeDataFile(filename string, data []byte) error {
	return os.WriteFile(filepath.Join(dataDir(), filename), data, 0644)
}

func loadConfig() {
	data, err := readDataFile("config.json")
	if err != nil {
		return
	}
	var loaded struct {
		ScalePercent       int    `json:"scalePercent"`
		OpacityPercent     int    `json:"opacityPercent"`
		ChatOpacityPercent int    `json:"chatOpacityPercent"`
		VolumePercent      int    `json:"volumePercent"`
		DonateSec          int    `json:"donateSec"`
		ChatSec            int    `json:"chatSec"`
		Position           string `json:"position"`
		ChatEnabled        *bool  `json:"chatEnabled"`
		ChatPosition       string `json:"chatPosition"`
		Muted              bool   `json:"muted"`
		Voice              string `json:"voice"`
		SkipHotkey         string `json:"skipHotkey"`
		AutoUpdate         *bool  `json:"autoUpdate"`
		GoalEnabled        bool   `json:"goalEnabled"`
		GoalTitle          string `json:"goalTitle"`
		GoalTarget         int64  `json:"goalTarget"`
		GoalPosition       string `json:"goalPosition"`
		BannerTheme        string `json:"bannerTheme"`
	}
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	cfgMu.Lock()
	if loaded.ScalePercent >= 60 && loaded.ScalePercent <= 160 {
		appCfg.ScalePercent = loaded.ScalePercent
	}
	if loaded.OpacityPercent >= 25 && loaded.OpacityPercent <= 100 {
		appCfg.OpacityPercent = loaded.OpacityPercent
	}
	if loaded.ChatOpacityPercent >= 25 && loaded.ChatOpacityPercent <= 100 {
		appCfg.ChatOpacityPercent = loaded.ChatOpacityPercent
	}
	if loaded.VolumePercent >= 0 && loaded.VolumePercent <= 100 {
		appCfg.VolumePercent = loaded.VolumePercent
	}
	if loaded.DonateSec >= 3 && loaded.DonateSec <= 15 {
		appCfg.DonateSec = loaded.DonateSec
	}
	if loaded.ChatSec >= 2 && loaded.ChatSec <= 20 {
		appCfg.ChatSec = loaded.ChatSec
	}
	if loaded.Position != "" {
		appCfg.Position = loaded.Position
	}
	if loaded.ChatEnabled != nil {
		appCfg.ChatEnabled = *loaded.ChatEnabled
	}
	if loaded.ChatPosition != "" {
		appCfg.ChatPosition = loaded.ChatPosition
	}
	appCfg.Muted = loaded.Muted
	if loaded.Voice != "" {
		appCfg.Voice = loaded.Voice
	}
	if loaded.SkipHotkey != "" {
		appCfg.SkipHotkey = loaded.SkipHotkey
	}
	if loaded.AutoUpdate != nil {
		appCfg.AutoUpdate = *loaded.AutoUpdate
	}
	appCfg.GoalEnabled = loaded.GoalEnabled
	if loaded.GoalTitle != "" {
		appCfg.GoalTitle = loaded.GoalTitle
	}
	if loaded.GoalTarget > 0 {
		appCfg.GoalTarget = loaded.GoalTarget
	}
	if loaded.GoalPosition != "" {
		appCfg.GoalPosition = loaded.GoalPosition
	}
	if loaded.BannerTheme != "" {
		appCfg.BannerTheme = loaded.BannerTheme
	}
	cfgMu.Unlock()
}

func saveConfig(c AppConfig) {
	if c.ScalePercent < 60 {
		c.ScalePercent = 60
	} else if c.ScalePercent > 160 {
		c.ScalePercent = 160
	}
	if c.OpacityPercent < 25 {
		c.OpacityPercent = 25
	} else if c.OpacityPercent > 100 {
		c.OpacityPercent = 100
	}
	if c.ChatOpacityPercent < 25 {
		c.ChatOpacityPercent = 25
	} else if c.ChatOpacityPercent > 100 {
		c.ChatOpacityPercent = 100
	}
	if c.VolumePercent < 0 {
		c.VolumePercent = 0
	} else if c.VolumePercent > 100 {
		c.VolumePercent = 100
	}
	if c.DonateSec < 3 {
		c.DonateSec = 3
	} else if c.DonateSec > 15 {
		c.DonateSec = 15
	}
	if c.ChatSec < 2 {
		c.ChatSec = 2
	} else if c.ChatSec > 20 {
		c.ChatSec = 20
	}
	if c.Position == "" {
		c.Position = "top-center"
	}
	if c.ChatPosition == "" {
		c.ChatPosition = "right-top"
	}
	if c.Voice == "" || c.Voice == "server" || c.Voice == "svetlana" {
		c.Voice = "google"
	}
	if c.SkipHotkey == "" {
		c.SkipHotkey = "F8"
	}
	if c.GoalTitle == "" {
		c.GoalTitle = "На Аркану"
	}
	if c.GoalTarget <= 0 {
		c.GoalTarget = 50000
	}
	if c.GoalPosition == "" {
		c.GoalPosition = "left-top"
	}
	if c.BannerTheme == "" {
		c.BannerTheme = "tiered"
	}

	cfgMu.Lock()
	appCfg = c
	cfgMu.Unlock()

	data, _ := json.MarshalIndent(c, "", "  ")
	if err := writeDataFile("config.json", data); err != nil {
		log.Printf("❌ Ошибка сохранения config.json: %v", err)
	} else {
		log.Printf("⚙️ Конфиг сохранён: voice=%s, gsiAutoPredict=%v", c.Voice, c.GsiAutoPredict)
	}
}

func getConfig() AppConfig {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return appCfg
}

func scaledDims(c AppConfig) (int32, int32) {
	w := int32(baseWinW * c.ScalePercent / 100)
	h := int32(baseWinH * c.ScalePercent / 100)
	return w, h
}

func calcWindowPos(c AppConfig, w, h int32) (int32, int32) {
	sw, _, _ := procGetSystemMetrics.Call(SM_CXSCREEN)
	sh, _, _ := procGetSystemMetrics.Call(SM_CYSCREEN)
	screenW := int32(sw)
	screenH := int32(sh)
	margin := int32(28)

	switch c.Position {
	case "top-left":
		return margin, margin
	case "top-right":
		return screenW - w - margin, margin
	case "bottom-center":
		return (screenW - w) / 2, screenH - h - 64
	default: // top-center
		return (screenW - w) / 2, margin
	}
}

func openSettingsBrowser() {
	urlStr := localUIURL
	if urlStr == "" {
		urlStr = "http://127.0.0.1:17321"
	}
	edgePaths := []string{
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
	}
	for _, ep := range edgePaths {
		if _, err := os.Stat(ep); err == nil {
			_ = exec.Command(ep, "--app="+urlStr).Start()
			return
		}
	}
	_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", urlStr).Start()
}

func fadeWindow(hwnd uintptr, targetX, targetY, w, h int32, targetAlpha byte, show bool, genPtr *uint64) {
	if hwnd == 0 {
		return
	}
	fadeMu.Lock()
	*genPtr++
	myGen := *genPtr
	fadeMu.Unlock()

	const steps = 10
	const stepDelay = 24 * time.Millisecond
	const slideOffset = int32(24)

	if show {
		procSetLayeredWindowAttrs.Call(hwnd, colorKey, 0, LWA_COLORKEY|LWA_ALPHA)
		procSetWindowPos.Call(hwnd, ^uintptr(0), uintptr(targetX), uintptr(targetY-slideOffset), uintptr(w), uintptr(h), 0x0050)
		procUpdateWindow.Call(hwnd)
		go func() {
			for i := 1; i <= steps; i++ {
				fadeMu.Lock()
				ok := *genPtr == myGen
				fadeMu.Unlock()
				if !ok {
					return
				}
				a := byte(int(targetAlpha) * i / steps)
				curY := targetY - slideOffset + (slideOffset * int32(i) / steps)
				procSetLayeredWindowAttrs.Call(hwnd, colorKey, uintptr(a), LWA_COLORKEY|LWA_ALPHA)
				procSetWindowPos.Call(hwnd, ^uintptr(0), uintptr(targetX), uintptr(curY), uintptr(w), uintptr(h), 0x0015 /* SWP_NOSIZE|SWP_NOZORDER|SWP_NOACTIVATE */)
				time.Sleep(stepDelay)
			}
		}()
	} else {
		go func() {
			for i := steps - 1; i >= 0; i-- {
				fadeMu.Lock()
				ok := *genPtr == myGen
				fadeMu.Unlock()
				if !ok {
					return
				}
				a := byte(int(targetAlpha) * i / steps)
				curY := targetY - int32(14*(steps-i)/steps)
				procSetLayeredWindowAttrs.Call(hwnd, colorKey, uintptr(a), LWA_COLORKEY|LWA_ALPHA)
				procSetWindowPos.Call(hwnd, ^uintptr(0), uintptr(targetX), uintptr(curY), uintptr(w), uintptr(h), 0x0015)
				time.Sleep(stepDelay)
			}
			fadeMu.Lock()
			ok := *genPtr == myGen
			fadeMu.Unlock()
			if ok {
				procShowWindow.Call(hwnd, SW_HIDE)
			}
		}()
	}
}

func loadAppIcon() uintptr {
	if hAppIcon != 0 {
		return hAppIcon
	}
	icoPath := filepath.Join(os.TempDir(), "donate_tray.ico")
	if len(iconIcoBytes) > 0 && os.WriteFile(icoPath, iconIcoBytes, 0644) == nil {
		// IMAGE_ICON = 1, LR_LOADFROMFILE = 0x0010, LR_DEFAULTSIZE = 0x0040
		hAppIcon, _, _ = procLoadImageW.Call(0, uintptr(unsafe.Pointer(utf16Ptr(icoPath))), 1, 0, 0, 0x0050)
	}
	if hAppIcon == 0 {
		hAppIcon, _, _ = procLoadIconW.Call(0, 32512 /* IDI_APPLICATION */)
	}
	return hAppIcon
}

func trayAdd(hwnd uintptr) {
	hIcon := loadAppIcon()
	var nid NOTIFYICONDATAW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = hwnd
	nid.UID = 1
	nid.UFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP
	nid.UCallbackMessage = WM_TRAY
	nid.HIcon = hIcon
	tip := syscall.StringToUTF16("DonateOverlay")
	copy(nid.SzTip[:], tip)
	procShellNotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(&nid)))
}

func trayRemove(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	var nid NOTIFYICONDATAW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = hwnd
	nid.UID = 1
	procShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
}

func trayShowMenu(hwnd uintptr) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	procAppendMenuW.Call(menu, MF_STRING, 1001, uintptr(unsafe.Pointer(utf16Ptr("Открыть настройки"))))
	muteFlags := uintptr(MF_STRING)
	if getConfig().Muted {
		muteFlags |= MF_CHECKED
	}
	procAppendMenuW.Call(menu, muteFlags, 1002, uintptr(unsafe.Pointer(utf16Ptr("Без звука (Мут)"))))
	procAppendMenuW.Call(menu, MF_STRING, 1003, uintptr(unsafe.Pointer(utf16Ptr("Скипнуть донат"))))
	procAppendMenuW.Call(menu, MF_SEPARATOR, 0, 0)
	procAppendMenuW.Call(menu, MF_STRING, 1004, uintptr(unsafe.Pointer(utf16Ptr("Выход"))))

	var pt POINT
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(menu, TPM_RETURNCMD|TPM_RIGHTBUTTON, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	switch cmd {
	case 1001:
		go openSettingsBrowser()
	case 1002:
		c := getConfig()
		c.Muted = !c.Muted
		saveConfig(c)
	case 1003:
		go triggerSkip()
	case 1004:
		trayRemove(hwnd)
		os.Exit(0)
	}
}

func applyWindowGeometry(hwnd uintptr, show bool) {
	c := getConfig()
	w, h := scaledDims(c)
	x, y := calcWindowPos(c, w, h)

	alpha := byte(c.OpacityPercent * 255 / 100)
	procSetLayeredWindowAttrs.Call(hwnd, colorKey, uintptr(alpha), LWA_COLORKEY|LWA_ALPHA)

	flags := uintptr(0x0010) // SWP_NOACTIVATE
	if show {
		flags |= 0x0040 // SWP_SHOWWINDOW
	} else {
		flags |= 0x0080 // SWP_HIDEWINDOW
	}
	// HWND_TOPMOST = ^uintptr(0)
	procSetWindowPos.Call(hwnd, ^uintptr(0), uintptr(x), uintptr(y), uintptr(w), uintptr(h), flags)
}

func scaledChatDims(c AppConfig) (int32, int32) {
	w := int32(baseChatW * c.ScalePercent / 100)
	h := int32(baseChatH * c.ScalePercent / 100)
	return w, h
}

func calcChatPos(c AppConfig, w, h int32) (int32, int32) {
	sw, _, _ := procGetSystemMetrics.Call(SM_CXSCREEN)
	sh, _, _ := procGetSystemMetrics.Call(SM_CYSCREEN)
	screenW := int32(sw)
	screenH := int32(sh)
	margin := int32(22)

	switch c.ChatPosition {
	case "left-top":
		return margin, 110
	case "left-bottom":
		return margin, screenH - h - 72
	case "right-bottom":
		return screenW - w - margin, screenH - h - 72
	default: // right-top
		return screenW - w - margin, 110
	}
}

func applyChatGeometry(hwnd uintptr, show bool) {
	if hwnd == 0 {
		return
	}
	c := getConfig()
	w, h := scaledChatDims(c)
	x, y := calcChatPos(c, w, h)

	alpha := byte(c.ChatOpacityPercent * 255 / 100)
	procSetLayeredWindowAttrs.Call(hwnd, colorKey, uintptr(alpha), LWA_COLORKEY|LWA_ALPHA)

	flags := uintptr(0x0010)
	if show {
		flags |= 0x0040
	} else {
		flags |= 0x0080
	}
	procSetWindowPos.Call(hwnd, ^uintptr(0), uintptr(x), uintptr(y), uintptr(w), uintptr(h), flags)
}

func chatWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case WM_APP_SHOW:
		c := getConfig()
		w, h := scaledChatDims(c)
		x, y := calcChatPos(c, w, h)
		procInvalidateRect.Call(hwnd, 0, 1)
		alpha := byte(c.ChatOpacityPercent * 255 / 100)
		fadeWindow(hwnd, x, y, w, h, alpha, true, &chatFadeGen)
		return 0
	case WM_APP_HIDE:
		c := getConfig()
		w, h := scaledChatDims(c)
		x, y := calcChatPos(c, w, h)
		alpha := byte(c.ChatOpacityPercent * 255 / 100)
		fadeWindow(hwnd, x, y, w, h, alpha, false, &chatFadeGen)
		return 0
	case WM_APP_REBIND:
		applySkipHotkey(hwnd)
		return 0
	case WM_HOTKEY:
		triggerSkip()
		return 0
	case WM_PAINT:
		var ps PAINTSTRUCT
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

		c := getConfig()
		w, h := scaledChatDims(c)
		scale := float64(c.ScalePercent) / 100.0

		bgBrush, _, _ := procCreateSolidBrush.Call(colorKey)
		fullRect := RECT{Left: 0, Top: 0, Right: w, Bottom: h}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&fullRect)), bgBrush)

		cardBrush, _, _ := procCreateSolidBrush.Call(0x001A1212)
		borderPen, _, _ := procCreatePen.Call(0, 2, 0x004A3830)
		oldBrush, _, _ := procSelectObject.Call(hdc, cardBrush)
		oldPen, _, _ := procSelectObject.Call(hdc, borderPen)
		procRoundRect.Call(hdc, 4, 4, uintptr(w-4), uintptr(h-4), 16, 16)

		procSetBkMode.Call(hdc, TRANSPARENT)

		fontSize := int32(17 * scale)
		chatFont, _, _ := procCreateFontW.Call(
			uintptr(fontSize), 0, 0, 0, FW_NORMAL, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		oldFont, _, _ := procSelectObject.Call(hdc, chatFont)
		procSetTextColor.Call(hdc, 0x00FFFFFF)

		chatMu.Lock()
		var lastMsg *ChatLine
		if len(chatMessages) > 0 {
			m := chatMessages[len(chatMessages)-1]
			lastMsg = &m
		}
		chatMu.Unlock()

		chatStickerMu.Lock()
		var chatActiveFrame *StickerFrame
		if len(chatFrames) > 0 {
			fr := chatFrames[chatFrameIdx%len(chatFrames)]
			chatActiveFrame = &fr
		}
		chatStickerMu.Unlock()

		if lastMsg != nil {
			pad := int32(14 * scale)
			hdrH := int32(22 * scale)
			procSetTextColor.Call(hdc, 0x0066D1FF) // Gold nick
			nickFont, _, _ := procCreateFontW.Call(
				uintptr(fontSize), 0, 0, 0, FW_BOLD, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
				uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
			)
			procSelectObject.Call(hdc, nickFont)
			rNick := RECT{Left: pad, Top: pad - 2, Right: w - pad, Bottom: pad + hdrH}
			nickUTF16 := syscall.StringToUTF16("💬 " + lastMsg.Name)
			procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&nickUTF16[0])), uintptr(len(nickUTF16)-1), uintptr(unsafe.Pointer(&rNick)), DT_LEFT|DT_NOPREFIX)

			msgLeft := pad
			if chatActiveFrame != nil {
				stSz := int32(52 * scale)
				drawStickerFrame(hdc, pad, pad+hdrH+4, stSz, *chatActiveFrame)
				msgLeft = pad + stSz + int32(10*scale)
			}

			if lastMsg.Message != "" {
				procSelectObject.Call(hdc, chatFont)
				procSetTextColor.Call(hdc, 0x00FFFFFF) // White message
				rMsg := RECT{Left: msgLeft, Top: pad + hdrH + 2, Right: w - pad, Bottom: h - pad + 4}
				msgUTF16 := syscall.StringToUTF16(lastMsg.Message)
				procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&msgUTF16[0])), uintptr(len(msgUTF16)-1), uintptr(unsafe.Pointer(&rMsg)), DT_LEFT|DT_WORDBREAK|DT_NOPREFIX)
			}
			procDeleteObject.Call(nickFont)
		}

		procSelectObject.Call(hdc, oldFont)
		procSelectObject.Call(hdc, oldBrush)
		procSelectObject.Call(hdc, oldPen)
		procDeleteObject.Call(chatFont)
		procDeleteObject.Call(cardBrush)
		procDeleteObject.Call(borderPen)
		procDeleteObject.Call(bgBrush)

		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

var (
	chatStickerMu sync.Mutex
	chatFrames    []StickerFrame
	chatFrameIdx  int
	chatAnimGen   uint64
)

func handleChatMessage(name, message, stickerPath string) {
	frames := loadStickerFrames(stickerPath)
	chatStickerMu.Lock()
	chatFrames = frames
	chatFrameIdx = 0
	chatAnimGen++
	animGen := chatAnimGen
	chatStickerMu.Unlock()

	if len(frames) > 1 {
		go func() {
			for {
				chatStickerMu.Lock()
				if chatAnimGen != animGen || len(chatFrames) <= 1 {
					chatStickerMu.Unlock()
					return
				}
				delay := chatFrames[chatFrameIdx%len(chatFrames)].Delay
				chatFrameIdx = (chatFrameIdx + 1) % len(chatFrames)
				chatStickerMu.Unlock()
				if chatHwnd != 0 {
					procInvalidateRect.Call(chatHwnd, 0, 0)
				}
				time.Sleep(delay)
			}
		}()
	}

	chatMu.Lock()
	histMsg := message
	if histMsg == "" && stickerPath != "" {
		histMsg = "[Стикер]"
	}
	chatMessages = append(chatMessages, ChatLine{Name: name, Message: message})
	if len(chatMessages) > 6 {
		chatMessages = chatMessages[len(chatMessages)-6:]
	}
	_ = histMsg
	chatTimerGen++
	gen := chatTimerGen
	chatMu.Unlock()

	cfg := getConfig()
	if cfg.ChatEnabled && chatHwnd != 0 {
		procPostMessageW.Call(chatHwnd, WM_APP_SHOW, 0, 0)
		sec := cfg.ChatSec
		if sec < 2 {
			sec = 7
		}
		go func(myGen uint64, waitSec int) {
			time.Sleep(time.Duration(waitSec) * time.Second)
			chatMu.Lock()
			stillSame := chatTimerGen == myGen
			chatMu.Unlock()
			if stillSame && chatHwnd != 0 {
				procPostMessageW.Call(chatHwnd, WM_APP_HIDE, 0, 0)
				chatStickerMu.Lock()
				chatAnimGen++
				chatFrames = nil
				chatStickerMu.Unlock()
			}
		}(gen, sec)
	}
}

func utf16Ptr(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func calcGoalPos(c AppConfig, w, h int32) (int32, int32) {
	sw, _, _ := procGetSystemMetrics.Call(SM_CXSCREEN)
	sh, _, _ := procGetSystemMetrics.Call(SM_CYSCREEN)
	screenW := int32(sw)
	screenH := int32(sh)
	margin := int32(22)

	switch c.GoalPosition {
	case "right-top":
		return screenW - w - margin, 28
	case "left-bottom":
		return margin, screenH - h - 72
	case "right-bottom":
		return screenW - w - margin, screenH - h - 72
	default: // left-top
		return margin, 28
	}
}

func calcGoalDims(c AppConfig) (int32, int32, []DonorStat) {
	top := getTopDonors()
	if len(top) > 3 {
		top = top[:3]
	}
	extraH := 0
	if len(top) > 0 {
		extraH = 8 + len(top)*19
	}
	w := int32(baseGoalW * c.ScalePercent / 100)
	h := int32((baseGoalH + extraH) * c.ScalePercent / 100)
	return w, h, top
}

func applyGoalGeometry() {
	if goalHwnd == 0 {
		return
	}
	c := getConfig()
	w, h, _ := calcGoalDims(c)
	x, y := calcGoalPos(c, w, h)
	alpha := byte(c.OpacityPercent * 255 / 100)
	procSetLayeredWindowAttrs.Call(goalHwnd, colorKey, uintptr(alpha), LWA_COLORKEY|LWA_ALPHA)
	flags := uintptr(0x0010)
	if c.GoalEnabled {
		flags |= 0x0040
	} else {
		flags |= 0x0080
	}
	procSetWindowPos.Call(goalHwnd, ^uintptr(0), uintptr(x), uintptr(y), uintptr(w), uintptr(h), flags)
	if c.GoalEnabled {
		procInvalidateRect.Call(goalHwnd, 0, 1)
		procUpdateWindow.Call(goalHwnd)
	}
}

func goalWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case WM_APP_SHOW:
		applyGoalGeometry()
		return 0
	case WM_PAINT:
		var ps PAINTSTRUCT
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

		c := getConfig()
		w, h, top := calcGoalDims(c)
		scale := float64(c.ScalePercent) / 100.0

		bgBrush, _, _ := procCreateSolidBrush.Call(colorKey)
		fullRect := RECT{Left: 0, Top: 0, Right: w, Bottom: h}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&fullRect)), bgBrush)

		cardBrush, _, _ := procCreateSolidBrush.Call(0x001A1212)
		borderPen, _, _ := procCreatePen.Call(0, 2, 0x0066D1FF)
		oldBrush, _, _ := procSelectObject.Call(hdc, cardBrush)
		oldPen, _, _ := procSelectObject.Call(hdc, borderPen)
		procRoundRect.Call(hdc, 2, 2, uintptr(w-2), uintptr(h-2), 14, 14)

		goalMu.Lock()
		cur := goalCurrent
		goalMu.Unlock()
		target := c.GoalTarget
		if target <= 0 {
			target = 50000
		}

		// Progress bar track
		pad := int32(10 * scale)
		barTop := int32(34 * scale)
		barBot := int32(44 * scale)
		barW := w - pad*2
		trackBrush, _, _ := procCreateSolidBrush.Call(0x00342828)
		trackRect := RECT{Left: pad, Top: barTop, Right: w - pad, Bottom: barBot}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&trackRect)), trackBrush)

		fillW := int32(0)
		if cur > 0 {
			ratio := float64(cur) / float64(target)
			if ratio > 1 {
				ratio = 1
			}
			fillW = int32(float64(barW) * ratio)
		}
		if fillW > 0 {
			fillBrush, _, _ := procCreateSolidBrush.Call(0x0066D1FF)
			fillRect := RECT{Left: pad, Top: barTop, Right: pad + fillW, Bottom: barBot}
			procFillRect.Call(hdc, uintptr(unsafe.Pointer(&fillRect)), fillBrush)
			procDeleteObject.Call(fillBrush)
		}

		procSetBkMode.Call(hdc, TRANSPARENT)
		fontSize := int32(17 * scale)
		gFont, _, _ := procCreateFontW.Call(
			uintptr(fontSize), 0, 0, 0, FW_BOLD, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		oldFont, _, _ := procSelectObject.Call(hdc, gFont)
		procSetTextColor.Call(hdc, 0x00FFFFFF)
		label := fmt.Sprintf("%s: %d / %d", c.GoalTitle, cur, target)
		lblUTF16 := syscall.StringToUTF16(label)
		rLbl := RECT{Left: pad, Top: int32(7 * scale), Right: w - pad, Bottom: barTop - 2}
		procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&lblUTF16[0])), uintptr(len(lblUTF16)-1), uintptr(unsafe.Pointer(&rLbl)), DT_CENTER|DT_NOPREFIX)

		if len(top) > 0 {
			topFontSize := int32(14 * scale)
			tFont, _, _ := procCreateFontW.Call(
				uintptr(topFontSize), 0, 0, 0, FW_NORMAL, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
				uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
			)
			procSelectObject.Call(hdc, tFont)
			procSetTextColor.Call(hdc, 0x00DCE6F2)
			yTop := barBot + int32(6*scale)
			rowH := int32(19 * scale)
			for i, d := range top {
				line := fmt.Sprintf("%d. %s — %d", i+1, d.Name, d.Amount)
				lineUTF16 := syscall.StringToUTF16(line)
				rRow := RECT{Left: pad, Top: yTop, Right: w - pad, Bottom: yTop + rowH}
				procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&lineUTF16[0])), uintptr(len(lineUTF16)-1), uintptr(unsafe.Pointer(&rRow)), DT_LEFT|DT_NOPREFIX)
				yTop += rowH
			}
			procSelectObject.Call(hdc, oldFont)
			procDeleteObject.Call(tFont)
		}

		procSelectObject.Call(hdc, oldFont)
		procSelectObject.Call(hdc, oldBrush)
		procSelectObject.Call(hdc, oldPen)
		procDeleteObject.Call(gFont)
		procDeleteObject.Call(trackBrush)
		procDeleteObject.Call(cardBrush)
		procDeleteObject.Call(borderPen)
		procDeleteObject.Call(bgBrush)

		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

type savedStats struct {
	GoalCurrent int64            `json:"goalCurrent"`
	TopDonors   map[string]int64 `json:"topDonors"`
}

func loadStats() {
	data, err := readDataFile("stats.json")
	if err != nil {
		return
	}
	var s savedStats
	if json.Unmarshal(data, &s) != nil {
		return
	}
	goalMu.Lock()
	goalCurrent = s.GoalCurrent
	if s.TopDonors != nil {
		topDonors = s.TopDonors
	}
	goalMu.Unlock()
}

func saveStats() {
	goalMu.Lock()
	s := savedStats{
		GoalCurrent: goalCurrent,
		TopDonors:   make(map[string]int64, len(topDonors)),
	}
	for k, v := range topDonors {
		s.TopDonors[k] = v
	}
	goalMu.Unlock()
	if data, err := json.MarshalIndent(s, "", "  "); err == nil {
		if wErr := writeDataFile("stats.json", data); wErr != nil {
			log.Printf("⚠️ Ошибка сохранения stats.json: %v", wErr)
		}
	}
}

func recordDonationStats(name, amountStr string) {
	cleaned := strings.ReplaceAll(amountStr, " ", "")
	m := numRe.FindString(cleaned)
	if m == "" {
		return
	}
	val, err := strconv.ParseInt(m, 10, 64)
	if err != nil || val <= 0 {
		return
	}
	goalMu.Lock()
	goalCurrent += val
	if name != "" {
		topDonors[name] += val
	}
	goalMu.Unlock()
	saveStats()
	if goalHwnd != 0 && getConfig().GoalEnabled {
		procPostMessageW.Call(goalHwnd, WM_APP_SHOW, 0, 0)
	}
}

func getTopDonors() []DonorStat {
	goalMu.Lock()
	defer goalMu.Unlock()
	list := make([]DonorStat, 0, len(topDonors))
	for k, v := range topDonors {
		list = append(list, DonorStat{Name: k, Amount: v})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Amount > list[j].Amount
	})
	if len(list) > 10 {
		list = list[:10]
	}
	return list
}

func applySkipHotkey(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	procUnregisterHotKey.Call(hwnd, 1)
	hk := getConfig().SkipHotkey
	var mod, vk uintptr
	switch hk {
	case "none":
		return
	case "F8":
		vk = 0x77
	case "F10":
		vk = 0x79
	case "F11":
		vk = 0x7A
	case "End":
		vk = 0x23
	case "Insert":
		vk = 0x2D
	case "Delete":
		vk = 0x2E
	case "Pause":
		vk = 0x13
	case "Ctrl+Shift+S":
		mod = 0x0006
		vk = 0x53
	default:
		vk = 0x77 // F8
	}
	procRegisterHotKey.Call(hwnd, 1, mod, vk)
}

func imageToPremulBGRA(img image.Image) (int32, int32, []byte) {
	b := img.Bounds()
	w := b.Dx()
	h := b.Dy()
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
	bgra := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		r := uint32(rgba.Pix[i*4+0])
		g := uint32(rgba.Pix[i*4+1])
		bl := uint32(rgba.Pix[i*4+2])
		a := uint32(rgba.Pix[i*4+3])
		// Premultiply for AlphaBlend
		bgra[i*4+0] = byte((bl * a) / 255)
		bgra[i*4+1] = byte((g * a) / 255)
		bgra[i*4+2] = byte((r * a) / 255)
		bgra[i*4+3] = byte(a)
	}
	return int32(w), int32(h), bgra
}

func findStickerPath(amount int64) string {
	stickersDir := filepath.Join(exeDir(), "stickers")
	tier := "1000"
	if amount >= 10000 {
		tier = "10000"
	} else if amount >= 5000 {
		tier = "5000"
	}
	exts := []string{".gif", ".png", ".jpg", ".jpeg"}
	for _, ext := range exts {
		p := filepath.Join(stickersDir, tier+ext)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func loadStickerFrames(path string) []StickerFrame {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	if strings.EqualFold(filepath.Ext(path), ".gif") {
		g, err := gif.DecodeAll(f)
		if err != nil || len(g.Image) == 0 {
			return nil
		}
		canvas := image.NewRGBA(image.Rect(0, 0, g.Config.Width, g.Config.Height))
		var frames []StickerFrame
		for i, frame := range g.Image {
			draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
			w, h, bgra := imageToPremulBGRA(canvas)
			d := time.Duration(g.Delay[i]*10) * time.Millisecond
			if d < 30*time.Millisecond {
				d = 80 * time.Millisecond
			}
			frames = append(frames, StickerFrame{W: w, H: h, BGRA: bgra, Delay: d})
			if i < len(g.Disposal) && g.Disposal[i] == gif.DisposalBackground {
				draw.Draw(canvas, frame.Bounds(), image.Transparent, image.Point{}, draw.Src)
			}
		}
		return frames
	}

	img, _, err := image.Decode(f)
	if err != nil {
		return nil
	}
	w, h, bgra := imageToPremulBGRA(img)
	return []StickerFrame{{W: w, H: h, BGRA: bgra, Delay: 0}}
}

func drawStickerFrame(hdc uintptr, dstX, dstY, dstSize int32, fr StickerFrame) {
	if fr.W <= 0 || fr.H <= 0 || len(fr.BGRA) == 0 {
		return
	}
	bmi := BITMAPINFOHEADER{
		BiSize:        uint32(unsafe.Sizeof(BITMAPINFOHEADER{})),
		BiWidth:       fr.W,
		BiHeight:      -fr.H, // top-down DIB
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: 0,
	}
	var bitsPtr unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(hdc, uintptr(unsafe.Pointer(&bmi)), 0, uintptr(unsafe.Pointer(&bitsPtr)), 0, 0)
	if hBmp == 0 || bitsPtr == nil {
		return
	}
	defer procDeleteObject.Call(hBmp)

	dstSlice := unsafe.Slice((*byte)(bitsPtr), len(fr.BGRA))
	copy(dstSlice, fr.BGRA)

	memDC, _, _ := procCreateCompatibleDC.Call(hdc)
	if memDC == 0 {
		return
	}
	defer procDeleteDC.Call(memDC)
	oldBmp, _, _ := procSelectObject.Call(memDC, hBmp)
	defer procSelectObject.Call(memDC, oldBmp)

	// Keep aspect ratio inside dstSize x dstSize box
	drawW, drawH := dstSize, dstSize
	if fr.W > fr.H {
		drawH = dstSize * fr.H / fr.W
	} else if fr.H > fr.W {
		drawW = dstSize * fr.W / fr.H
	}
	offX := dstX + (dstSize-drawW)/2
	offY := dstY + (dstSize-drawH)/2

	// BLENDFUNCTION: AC_SRC_OVER(0) | 0 | 255<<16 | AC_SRC_ALPHA(1)<<24 = 0x01FF0000
	procAlphaBlend.Call(
		hdc,
		uintptr(offX), uintptr(offY), uintptr(drawW), uintptr(drawH),
		memDC,
		0, 0, uintptr(fr.W), uintptr(fr.H),
		0x01FF0000,
	)
}

func getRemoteStickerPath(baseURL, stickerName string) string {
	if stickerName == "" {
		return ""
	}
	safeName := filepath.Base(stickerName)
	cacheDir := filepath.Join(exeDir(), "stickers", "cache")
	_ = os.MkdirAll(cacheDir, 0755)
	dst := filepath.Join(cacheDir, safeName)
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		return dst
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(strings.TrimRight(baseURL, "/") + "/stickers/" + safeName)
	if err != nil {
		log.Printf("⚠️ Ошибка скачивания стикера %s: %v", safeName, err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	f, err := os.Create(dst)
	if err != nil {
		return ""
	}
	_, copyErr := io.Copy(f, resp.Body)
	f.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return ""
	}
	return dst
}

func startStickerAnimation(amount int64, overridePath string) {
	p := overridePath
	if p == "" {
		p = findStickerPath(amount)
	}
	frames := loadStickerFrames(p)
	stickerMu.Lock()
	curFrames = frames
	curFrameIdx = 0
	stickerAnimGen++
	gen := stickerAnimGen
	stickerMu.Unlock()

	if len(frames) > 1 {
		go func() {
			for {
				stickerMu.Lock()
				if stickerAnimGen != gen || len(curFrames) <= 1 {
					stickerMu.Unlock()
					return
				}
				delay := curFrames[curFrameIdx].Delay
				curFrameIdx = (curFrameIdx + 1) % len(curFrames)
				stickerMu.Unlock()

				if mainHwnd != 0 {
					procInvalidateRect.Call(mainHwnd, 0, 0)
				}
				time.Sleep(delay)
			}
		}()
	}
}

func stopStickerAnimation() {
	stickerMu.Lock()
	stickerAnimGen++
	curFrames = nil
	curFrameIdx = 0
	stickerMu.Unlock()
}

func bannerAccentColor(amount int64, theme string) uintptr {
	switch theme {
	case "gold":
		return 0x0066D1FF // #FFD166
	case "neon":
		return 0x00FC84C0 // #C084FC
	default: // tiered (Twitch-style)
		if amount >= 10000 {
			return 0x005E3FF4 // #F43F5E (crimson/red)
		}
		if amount >= 5000 {
			return 0x0066D1FF // #FFD166 (gold)
		}
		return 0x00BFD42D // #2DD4BF (teal/turquoise)
	}
}

func wndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case WM_APP_SHOW:
		c := getConfig()
		w, h := scaledDims(c)
		x, y := calcWindowPos(c, w, h)
		procInvalidateRect.Call(hwnd, 0, 1)
		alpha := byte(c.OpacityPercent * 255 / 100)
		fadeWindow(hwnd, x, y, w, h, alpha, true, &donateFadeGen)
		return 0
	case WM_APP_HIDE:
		c := getConfig()
		w, h := scaledDims(c)
		x, y := calcWindowPos(c, w, h)
		alpha := byte(c.OpacityPercent * 255 / 100)
		fadeWindow(hwnd, x, y, w, h, alpha, false, &donateFadeGen)
		return 0
	case WM_TRAY:
		switch lParam {
		case WM_LBUTTONUP, WM_LBUTTONDBLCLK:
			go openSettingsBrowser()
		case WM_RBUTTONUP:
			trayShowMenu(hwnd)
		}
		return 0
	case WM_APP_REBIND:
		applySkipHotkey(hwnd)
		return 0
	case WM_HOTKEY:
		triggerSkip()
		return 0
	case WM_PAINT:
		var ps PAINTSTRUCT
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

		c := getConfig()
		w, h := scaledDims(c)
		scale := float64(c.ScalePercent) / 100.0

		// Fill entire window with transparent colorkey
		bgBrush, _, _ := procCreateSolidBrush.Call(colorKey)
		fullRect := RECT{Left: 0, Top: 0, Right: w, Bottom: h}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&fullRect)), bgBrush)

		stateMu.Lock()
		hdr := curHeader
		body := curMessage
		amtNum := curAmountNum
		stateMu.Unlock()

		accent := bannerAccentColor(amtNum, c.BannerTheme)

		// Draw dark card with tiered accent border
		cardBrush, _, _ := procCreateSolidBrush.Call(0x001E1414)
		penW := int32(3 * scale)
		if penW < 2 {
			penW = 2
		}
		goldPen, _, _ := procCreatePen.Call(0, uintptr(penW), accent)
		oldBrush, _, _ := procSelectObject.Call(hdc, cardBrush)
		oldPen, _, _ := procSelectObject.Call(hdc, goldPen)
		pad := int32(6 * scale)
		rad := int32(22 * scale)
		procRoundRect.Call(hdc, uintptr(pad), uintptr(pad), uintptr(w-pad), uintptr(h-pad), uintptr(rad), uintptr(rad))

		procSetBkMode.Call(hdc, TRANSPARENT)

		// Draw custom sticker/GIF on the left side ONLY if user uploaded one
		textLeft := int32(24 * scale)
		stickerMu.Lock()
		var activeFrame *StickerFrame
		if len(curFrames) > 0 {
			f := curFrames[curFrameIdx%len(curFrames)]
			activeFrame = &f
		}
		stickerMu.Unlock()

		if activeFrame != nil {
			iconSz := int32(84 * scale)
			iconX := int32(20 * scale)
			iconY := (h - iconSz) / 2
			drawStickerFrame(hdc, iconX, iconY, iconSz, *activeFrame)
			textLeft = iconX + iconSz + int32(14*scale)
		}

		hdrSize := int32(27 * scale)
		hdrFont, _, _ := procCreateFontW.Call(
			uintptr(hdrSize), 0, 0, 0, FW_BOLD, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		oldFont, _, _ := procSelectObject.Call(hdc, hdrFont)
		procSetTextColor.Call(hdc, accent)
		hdrRect := RECT{
			Left:   textLeft,
			Top:    int32(22 * scale),
			Right:  w - int32(20*scale),
			Bottom: int32(62 * scale),
		}
		hdrUTF16 := syscall.StringToUTF16(hdr)
		procDrawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(&hdrUTF16[0])),
			uintptr(len(hdrUTF16)-1),
			uintptr(unsafe.Pointer(&hdrRect)),
			DT_CENTER|DT_NOPREFIX,
		)

		msgSize := int32(21 * scale)
		msgFont, _, _ := procCreateFontW.Call(
			uintptr(msgSize), 0, 0, 0, FW_NORMAL, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		procSelectObject.Call(hdc, msgFont)
		procSetTextColor.Call(hdc, 0x00FFFFFF)
		msgRect := RECT{
			Left:   textLeft,
			Top:    int32(68 * scale),
			Right:  w - int32(20*scale),
			Bottom: h - int32(18*scale),
		}
		msgUTF16 := syscall.StringToUTF16(body)
		procDrawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(&msgUTF16[0])),
			uintptr(len(msgUTF16)-1),
			uintptr(unsafe.Pointer(&msgRect)),
			DT_CENTER|DT_WORDBREAK|DT_NOPREFIX,
		)

		procSelectObject.Call(hdc, oldFont)
		procSelectObject.Call(hdc, oldBrush)
		procSelectObject.Call(hdc, oldPen)
		procDeleteObject.Call(hdrFont)
		procDeleteObject.Call(msgFont)
		procDeleteObject.Call(cardBrush)
		procDeleteObject.Call(goldPen)
		procDeleteObject.Call(bgBrush)

		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case WM_DESTROY:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

var (
	gistCacheMu   sync.Mutex
	cachedGistURL string
	lastGistCheck time.Time
)

func resolveServerURL(flagServer string, forceRefresh bool) string {
	if flagServer != "" {
		return strings.TrimRight(flagServer, "/")
	}

	dir := exeDir()
	if data, err := os.ReadFile(filepath.Join(dir, "server.txt")); err == nil {
		s := strings.TrimSpace(string(data))
		if s != "" {
			return strings.TrimRight(s, "/")
		}
	}

	gist := GistID
	if gist == "" {
		if data, err := os.ReadFile(filepath.Join(dir, "gist.txt")); err == nil {
			gist = strings.TrimSpace(string(data))
		}
	}

	if gist != "" {
		gistCacheMu.Lock()
		needFetch := cachedGistURL == "" || time.Since(lastGistCheck) >= 90*time.Second || (forceRefresh && time.Since(lastGistCheck) >= 15*time.Second)
		current := cachedGistURL
		gistCacheMu.Unlock()

		if needFetch {
			if u, err := fetchServerFromGist(gist); err == nil && u != "" {
				u = strings.TrimRight(u, "/")
				gistCacheMu.Lock()
				cachedGistURL = u
				lastGistCheck = time.Now()
				gistCacheMu.Unlock()
				return u
			} else {
				log.Printf("Gist lookup failed (%s): %v", gist, err)
				gistCacheMu.Lock()
				lastGistCheck = time.Now()
				gistCacheMu.Unlock()
			}
		}
		if current != "" {
			return current
		}
	}

	return strings.TrimRight(DefaultServerURL, "/")
}

func fetchServerFromGist(gistID string) (string, error) {
	client := &http.Client{Timeout: 8 * time.Second}

	req, _ := http.NewRequest("GET", "https://api.github.com/gists/"+gistID, nil)
	req.Header.Set("User-Agent", "DonateOverlay")
	if resp, err := client.Do(req); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var payload struct {
				Files map[string]struct {
					Content string `json:"content"`
				} `json:"files"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&payload); err == nil {
				for _, f := range payload.Files {
					var cfg struct {
						ServerURL string `json:"serverUrl"`
					}
					if err := json.Unmarshal([]byte(f.Content), &cfg); err == nil && cfg.ServerURL != "" {
						return cfg.ServerURL, nil
					}
				}
			}
		} else {
			log.Printf("GitHub API status %d, falling back to raw gist...", resp.StatusCode)
		}
	}

	rawURL := fmt.Sprintf("https://gist.githubusercontent.com/yjamba/%s/raw/server.json?t=%d", gistID, time.Now().Unix())
	resp2, err := client.Get(rawURL)
	if err != nil {
		return "", err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		return "", fmt.Errorf("raw gist status %d", resp2.StatusCode)
	}
	var cfg struct {
		ServerURL string `json:"serverUrl"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&cfg); err != nil {
		return "", err
	}
	if cfg.ServerURL == "" {
		return "", fmt.Errorf("serverUrl not found in gist")
	}
	return cfg.ServerURL, nil
}

func downloadAudio(baseURL, audioPath, id string) (string, error) {
	if audioPath == "" {
		return "", nil
	}
	url := baseURL + audioPath
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("audio status %d", resp.StatusCode)
	}

	tmpPath := filepath.Join(os.TempDir(), "donate_"+id+".wav")
	f, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	if _, err := io.Copy(f, resp.Body); err != nil {
		return "", err
	}
	return tmpPath, nil
}

// scaleWavPCM finds the RIFF "data" chunk and scales 16-bit PCM samples by volumePercent (0..100).
func scaleWavPCM(data []byte, volumePercent int) []byte {
	if volumePercent >= 100 || len(data) < 44 {
		return data
	}
	out := make([]byte, len(data))
	copy(out, data)

	// Walk RIFF chunks starting at offset 12 (after "RIFF" + size + "WAVE")
	pos := 12
	dataStart := -1
	dataEnd := len(out)
	for pos+8 <= len(out) {
		chunkID := string(out[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(out[pos+4 : pos+8]))
		if chunkID == "data" {
			dataStart = pos + 8
			if dataStart+chunkSize < dataEnd {
				dataEnd = dataStart + chunkSize
			}
			break
		}
		// Chunks are word-aligned (padded to even byte)
		step := 8 + chunkSize + (chunkSize & 1)
		if step <= 8 {
			break
		}
		pos += step
	}
	if dataStart < 0 || dataStart >= len(out) {
		return out
	}

	if volumePercent <= 0 {
		for i := dataStart; i < dataEnd; i++ {
			out[i] = 0
		}
		return out
	}
	factor := float64(volumePercent) / 100.0
	for i := dataStart; i+1 < dataEnd; i += 2 {
		s := int16(binary.LittleEndian.Uint16(out[i : i+2]))
		scaled := int32(float64(s) * factor)
		if scaled > 32767 {
			scaled = 32767
		} else if scaled < -32768 {
			scaled = -32768
		}
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(scaled)))
	}
	return out
}

func wavDuration(data []byte) time.Duration {
	if len(data) < 44 {
		return 2 * time.Second
	}
	// Read sample rate (offset 24, uint32) and byte rate (offset 28, uint32) from WAV header
	byteRate := binary.LittleEndian.Uint32(data[28:32])
	if byteRate == 0 {
		byteRate = 44100
	}
	dataBytes := len(data) - 44
	if dataBytes < 0 {
		dataBytes = 0
	}
	return time.Duration(int64(dataBytes)*1000/int64(byteRate))*time.Millisecond + 150*time.Millisecond
}

func playMemoryWavSkippable(data []byte, volumePercent int, skip chan struct{}) {
	if len(data) == 0 || volumePercent <= 0 || isSkipped(skip) {
		return
	}
	scaled := scaleWavPCM(data, volumePercent)
	procPlaySoundW.Call(uintptr(unsafe.Pointer(&scaled[0])), 0, SND_MEMORY|SND_ASYNC|SND_NODEFAULT)
	dur := wavDuration(scaled)
	select {
	case <-skip:
		procPlaySoundW.Call(0, 0, 0)
	case <-time.After(dur):
	}
}

func playWavFileSkippable(path string, volumePercent int, skip chan struct{}) {
	if path == "" || volumePercent <= 0 || isSkipped(skip) {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("⚠️ Ошибка чтения WAV %s: %v", path, err)
		return
	}
	playMemoryWavSkippable(data, volumePercent, skip)
}

func mciExec(cmd string) uintptr {
	ret, _, _ := procMciSendStringW.Call(uintptr(unsafe.Pointer(utf16Ptr(cmd))), 0, 0, 0)
	return ret
}

func mciStatusMode() string {
	buf := make([]uint16, 64)
	ret, _, _ := procMciSendStringW.Call(
		uintptr(unsafe.Pointer(utf16Ptr("status customalert mode"))),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
	)
	if ret != 0 {
		return ""
	}
	return strings.ToLower(syscall.UTF16ToString(buf))
}

func playCustomFileSkippable(path string, volumePercent int, skip chan struct{}) bool {
	if volumePercent <= 0 || isSkipped(skip) {
		return true
	}
	mciExec(`close customalert`)
	if errCode := mciExec(fmt.Sprintf(`open "%s" type mpegvideo alias customalert`, path)); errCode != 0 {
		log.Printf("⚠️ MCI open error %d for %s", errCode, path)
		return false
	}
	mciExec(fmt.Sprintf(`setaudio customalert volume to %d`, volumePercent*10))
	if playErr := mciExec(`play customalert`); playErr != 0 {
		log.Printf("⚠️ MCI play error %d for %s", playErr, path)
		mciExec(`close customalert`)
		return false
	}
	for {
		if isSkipped(skip) {
			mciExec(`stop customalert`)
			mciExec(`close customalert`)
			return true
		}
		mode := mciStatusMode()
		if mode != "playing" && mode != "seeking" {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	mciExec(`close customalert`)
	return true
}

type CustomSound struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	File  string `json:"file"`
}

func customSoundsDir() string {
	d := filepath.Join(dataDir(), "custom_sounds")
	_ = os.MkdirAll(d, 0755)
	return d
}

func loadCustomSounds() []CustomSound {
	data, err := readDataFile("custom_sounds.json")
	if err != nil {
		return nil
	}
	var list []CustomSound
	if json.Unmarshal(data, &list) != nil {
		return nil
	}
	return list
}

func saveCustomSounds(list []CustomSound) {
	if list == nil {
		list = []CustomSound{}
	}
	if data, err := json.MarshalIndent(list, "", "  "); err == nil {
		if err := writeDataFile("custom_sounds.json", data); err != nil {
			log.Printf("⚠️ Ошибка сохранения custom_sounds.json: %v", err)
		}
	}
}

func syncSoundsToServer() {
	list := loadCustomSounds()
	type syncItem struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}
	payload := make([]syncItem, 0, len(list))
	for _, s := range list {
		payload = append(payload, syncItem{Key: s.Key, Label: s.Label})
	}
	_, code, err := callServerAPI(http.MethodPost, "/api/sounds/sync", map[string]any{"sounds": payload})
	if err == nil && code == http.StatusOK {
		log.Printf("🔊 Синхронизировано звуков с сервером: %d своих + 3 стандартных", len(payload))
	}
}

func findCustomSoundPath(soundKey string) string {
	for _, s := range loadCustomSounds() {
		if s.Key == soundKey {
			p := filepath.Join(customSoundsDir(), s.File)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	soundsDir := filepath.Join(exeDir(), "sounds")

	names := []string{soundKey}
	switch soundKey {
	case "worms_start":
		names = append(names, "1000")
	case "worms_thanks":
		names = append(names, "5000")
	case "artas":
		names = append(names, "10000")
	}

	exts := []string{".mp3", ".wav", ".aac", ".wma"}
	for _, n := range names {
		for _, ext := range exts {
			p := filepath.Join(soundsDir, n+ext)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

func playAlertSoundSkippable(soundKey string, volumePercent int, skip chan struct{}) {
	if soundKey == "" || soundKey == "none" || volumePercent <= 0 || isSkipped(skip) {
		return
	}
	if customPath := findCustomSoundPath(soundKey); customPath != "" {
		if playCustomFileSkippable(customPath, volumePercent, skip) {
			return
		}
	}
	embeddedMap := map[string]string{
		"worms_start":  "embedded_sounds/worms_start.wav",
		"worms_thanks": "embedded_sounds/worms_thanks.wav",
		"artas":        "embedded_sounds/artas.wav",
	}
	if embPath, ok := embeddedMap[soundKey]; ok {
		data, err := embeddedSounds.ReadFile(embPath)
		if err != nil {
			log.Printf("⚠️ Ошибка чтения встроенного звука %s: %v", embPath, err)
			return
		}
		playMemoryWavSkippable(data, volumePercent, skip)
	}
}

var piperFixOnce sync.Once

func sanitizePiperConfig(jsonPath string) {
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return
	}
	pmap, ok := root["phoneme_id_map"].(map[string]any)
	if !ok {
		return
	}
	changed := false
	for k := range pmap {
		if len([]rune(k)) > 1 {
			delete(pmap, k)
			changed = true
		}
	}
	if changed {
		if out, err := json.MarshalIndent(root, "", "  "); err == nil {
			_ = os.WriteFile(jsonPath, out, 0644)
			log.Println("🔧 Исправлен конфиг Piper (удалены многосимвольные фонемы)")
		}
	}
}

func generatePiperTTS(text, id string) (string, error) {
	ttsDir := filepath.Join(exeDir(), "tts")
	piperExe := filepath.Join(ttsDir, "piper.exe")
	modelPath := filepath.Join(ttsDir, "ru_RU-irina-medium.onnx")
	if _, err := os.Stat(piperExe); err != nil {
		return "", fmt.Errorf("piper.exe не найден в %s", ttsDir)
	}
	if _, err := os.Stat(modelPath); err != nil {
		return "", fmt.Errorf("модель %s не найдена", modelPath)
	}
	piperFixOnce.Do(func() {
		sanitizePiperConfig(modelPath + ".json")
	})
	tmpPath := filepath.Join(os.TempDir(), "donate_piper_"+id+".wav")
	args := []string{"--model", modelPath, "--output_file", tmpPath}
	espeakDir := filepath.Join(ttsDir, "espeak-ng-data")
	if _, err := os.Stat(espeakDir); err == nil {
		args = append(args, "--espeak_data", espeakDir)
	}
	// Sanitize input text for Piper (strip emojis/rare symbols that may crash phonemizer)
	var cleanRunes []rune
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || strings.ContainsRune(".,!?-:;()'\"", r) {
			cleanRunes = append(cleanRunes, r)
		} else {
			cleanRunes = append(cleanRunes, ' ')
		}
	}
	cleanText := strings.Join(strings.Fields(string(cleanRunes)), " ")
	if cleanText == "" {
		cleanText = "донат"
	}

	cmd := exec.Command(piperExe, args...)
	cmd.Dir = ttsDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	cmd.Stdin = strings.NewReader(cleanText)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("piper failed: %v (%s)", err, string(out))
	}
	return tmpPath, nil
}

func splitTextRunes(text string, maxLen int) []string {
	words := strings.Fields(text)
	var chunks []string
	var cur strings.Builder
	for _, w := range words {
		wr := []rune(w)
		if len(wr) > maxLen {
			if cur.Len() > 0 {
				chunks = append(chunks, cur.String())
				cur.Reset()
			}
			for len(wr) > maxLen {
				chunks = append(chunks, string(wr[:maxLen]))
				wr = wr[maxLen:]
			}
			cur.WriteString(string(wr))
			continue
		}
		curRunes := len([]rune(cur.String()))
		if curRunes > 0 && curRunes+1+len(wr) > maxLen {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(w)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	if len(chunks) == 0 {
		return []string{text}
	}
	return chunks
}

func fetchGoogleTTSMp3s(text, id string) ([]string, error) {
	chunks := splitTextRunes(text, 180)
	client := &http.Client{Timeout: 8 * time.Second}
	var files []string
	cleanup := func() {
		for _, f := range files {
			_ = os.Remove(f)
		}
	}
	for i, ch := range chunks {
		gttsURL := "https://translate.google.com/translate_tts?ie=UTF-8&client=tw-ob&tl=ru&q=" + url.QueryEscape(ch)
		req, err := http.NewRequest(http.MethodGet, gttsURL, nil)
		if err != nil {
			cleanup()
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			cleanup()
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cleanup()
			return nil, fmt.Errorf("google tts status %d", resp.StatusCode)
		}
		tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("donate_gtts_%s_%d.mp3", id, i))
		f, err := os.Create(tmpPath)
		if err != nil {
			resp.Body.Close()
			cleanup()
			return nil, err
		}
		_, copyErr := io.Copy(f, resp.Body)
		resp.Body.Close()
		f.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			cleanup()
			return nil, copyErr
		}
		files = append(files, tmpPath)
	}
	return files, nil
}

func generateIrinaTTS(text, id string) (string, error) {
	tmpPath := filepath.Join(os.TempDir(), "donate_irina_"+id+".wav")
	psScript := `Add-Type -AssemblyName System.Speech; $s = New-Object System.Speech.Synthesis.SpeechSynthesizer; try { $s.SelectVoiceByHints([System.Speech.Synthesis.VoiceGender]::Female, [System.Speech.Synthesis.VoiceAge]::Adult, 0, [System.Globalization.CultureInfo]::GetCultureInfo('ru-RU')) } catch {}; $s.SetOutputToWaveFile($env:DONATE_TTS_OUT); $s.Speak($env:DONATE_TTS_TEXT); $s.Dispose()`
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", psScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	cmd.Env = append(os.Environ(), "DONATE_TTS_TEXT="+text, "DONATE_TTS_OUT="+tmpPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("irina tts failed: %v (%s)", err, string(out))
	}
	return tmpPath, nil
}

func stopWav() {
	procPlaySoundW.Call(0, 0, 0)
	mciExec("stop customalert")
	mciExec("close customalert")
}

func triggerSkip() {
	skipMu.Lock()
	if skipCh != nil {
		select {
		case <-skipCh:
		default:
			close(skipCh)
		}
	}
	skipMu.Unlock()
	stopWav()
	stopStickerAnimation()
	if mainHwnd != 0 {
		procPostMessageW.Call(mainHwnd, WM_APP_HIDE, 0, 0)
	}
	log.Println("⏭️ Донат пропущен (скип)")
}

func isSkipped(ch chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func speakTextLocal(spokenText, id string, vol int, skip chan struct{}) {
	cfgNow := getConfig()
	if cfgNow.Muted || vol <= 0 {
		return
	}
	var wavPath string
	var mp3Files []string
	var err error
	switch cfgNow.Voice {
	case "irina":
		wavPath, err = generateIrinaTTS(spokenText, id)
	case "piper":
		wavPath, err = generatePiperTTS(spokenText, id)
		if err != nil {
			log.Printf("Piper unavailable (%v), falling back to Windows Ирина", err)
			wavPath, err = generateIrinaTTS(spokenText, id)
		}
	default:
		mp3Files, err = fetchGoogleTTSMp3s(spokenText, id)
		if err != nil {
			log.Printf("Google TTS unavailable (%v), falling back to Windows Ирина", err)
			wavPath, err = generateIrinaTTS(spokenText, id)
		}
	}
	if err != nil {
		log.Printf("TTS audio error: %v", err)
		return
	}
	for _, mp := range mp3Files {
		if isSkipped(skip) {
			break
		}
		if !playCustomFileSkippable(mp, vol, skip) {
			log.Printf("⚠️ Фоновая озвучка: ошибка MP3, откат на Windows Ирина")
			if irinaWav, iErr := generateIrinaTTS(spokenText, id); iErr == nil {
				playWavFileSkippable(irinaWav, vol, skip)
				_ = os.Remove(irinaWav)
			}
			break
		}
	}
	if wavPath != "" && !isSkipped(skip) {
		playWavFileSkippable(wavPath, vol, skip)
	}
	if wavPath != "" {
		_ = os.Remove(wavPath)
	}
	for _, mp := range mp3Files {
		_ = os.Remove(mp)
	}
}

var bgSpeechQueue = make(chan string, 16)

func init() {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for text := range bgSpeechQueue {
			// Wait briefly if a donation alert is currently playing so we don't interrupt it
			for i := 0; i < 40; i++ {
				skipMu.Lock()
				busy := skipCh != nil
				skipMu.Unlock()
				if !busy {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			c := getConfig()
			if c.Muted || c.VolumePercent <= 0 {
				continue
			}
			id := fmt.Sprintf("bet_%d", time.Now().UnixNano())
			speakTextLocal(text, id, c.VolumePercent, nil)
		}
	}()
}

func btcWord(n int64) string {
	if n < 0 {
		n = -n
	}
	rem100 := n % 100
	if rem100 >= 11 && rem100 <= 14 {
		return "биткоинов"
	}
	switch n % 10 {
	case 1:
		return "биткоин"
	case 2, 3, 4:
		return "биткоина"
	default:
		return "биткоинов"
	}
}

func workerLoop(flagServer string, queue chan DonateEvent) {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for ev := range queue {
			cfgNow := getConfig()
			cleaned := strings.ReplaceAll(ev.Amount, " ", "")
			var parsedAmt int64
			if m := numRe.FindString(cleaned); m != "" {
				parsedAmt, _ = strconv.ParseInt(m, 10, 64)
			}
			spokenText := fmt.Sprintf("%s задонатил %s. %s", ev.Name, ev.Amount, ev.Message)
			if parsedAmt > 0 {
				spokenText = fmt.Sprintf("%s задонатил %s %s. %s", ev.Name, ev.Amount, btcWord(parsedAmt), ev.Message)
			}

			var wavPath string
			var mp3Files []string
			var err error
			if ev.ID != "startup" && !cfgNow.Muted {
				log.Printf("🔊 Генерация озвучки (голос=%s)...", cfgNow.Voice)
				switch cfgNow.Voice {
				case "irina":
					wavPath, err = generateIrinaTTS(spokenText, ev.ID)
				case "piper":
					wavPath, err = generatePiperTTS(spokenText, ev.ID)
					if err != nil {
						log.Printf("⚠️ Piper недоступен (%v), откат на Windows Ирина", err)
						wavPath, err = generateIrinaTTS(spokenText, ev.ID)
					}
				default:
					mp3Files, err = fetchGoogleTTSMp3s(spokenText, ev.ID)
					if err != nil {
						log.Printf("⚠️ Google TTS недоступен (%v), откат на Windows Ирина", err)
						wavPath, err = generateIrinaTTS(spokenText, ev.ID)
					}
				}
				if err != nil {
					log.Printf("❌ Ошибка генерации озвучки: %v", err)
				} else {
					log.Printf("🔊 Озвучка готова (mp3=%d, wav=%v)", len(mp3Files), wavPath != "")
				}
			}

			stateMu.Lock()
			curHeader = fmt.Sprintf("%s — %s", ev.Name, ev.Amount)
			curMessage = ev.Message
			curAmountNum = parsedAmt
			stateMu.Unlock()

			vol := cfgNow.VolumePercent
			if cfgNow.Muted {
				vol = 0
			}
			curSkip := make(chan struct{})
			skipMu.Lock()
			skipCh = curSkip
			skipMu.Unlock()

			startTime := time.Now()
			stickerPath := ""
			if ev.Sticker != "" {
				stickerPath = getRemoteStickerPath(resolveServerURL(flagServer, false), ev.Sticker)
			}
			startStickerAnimation(parsedAmt, stickerPath)
			if mainHwnd != 0 {
				procPostMessageW.Call(mainHwnd, WM_APP_SHOW, 0, 0)
			}

			playAlertSoundSkippable(ev.SoundKey, vol, curSkip)
			mp3OK := true
			for _, mp := range mp3Files {
				if isSkipped(curSkip) {
					break
				}
				if !playCustomFileSkippable(mp, vol, curSkip) {
					mp3OK = false
					break
				}
			}
			if !mp3OK && wavPath == "" && !isSkipped(curSkip) {
				log.Printf("⚠️ Ошибка воспроизведения MP3, откат на Windows Ирина")
				if irinaWav, iErr := generateIrinaTTS(spokenText, ev.ID); iErr == nil {
					wavPath = irinaWav
				}
			}
			if wavPath != "" && !isSkipped(curSkip) {
				playWavFileSkippable(wavPath, vol, curSkip)
			}

			minDur := time.Duration(cfgNow.DonateSec) * time.Second
			if minDur < 3*time.Second {
				minDur = 5 * time.Second
			}
			elapsed := time.Since(startTime)
			if elapsed < minDur && !isSkipped(curSkip) {
				select {
				case <-curSkip:
				case <-time.After(minDur - elapsed):
				}
			}

			skipMu.Lock()
			if skipCh == curSkip {
				skipCh = nil
			}
			skipMu.Unlock()

			if mainHwnd != 0 {
				procPostMessageW.Call(mainHwnd, WM_APP_HIDE, 0, 0)
			}
			stopStickerAnimation()
			stopWav()
			if wavPath != "" {
				_ = os.Remove(wavPath)
			}
			for _, mp := range mp3Files {
				_ = os.Remove(mp)
			}
		}
	}()

	var lastSeq int64 = -1
	client := &http.Client{Timeout: 30 * time.Second}
	connectedURL := ""
	forceRefresh := false

	for {
		baseURL := resolveServerURL(flagServer, forceRefresh)
		forceRefresh = false

		if baseURL != connectedURL {
			if connectedURL != "" {
				log.Printf("🔄 Адрес сервера изменился: %s", baseURL)
				lastSeq = -1
			} else {
				log.Printf("Connecting to %s ...", baseURL)
			}
		}

		pollURL := fmt.Sprintf("%s/poll?since=%d", baseURL, lastSeq)
		resp, err := client.Get(pollURL)
		if err != nil {
			log.Printf("Connection error (%s): %v", baseURL, err)
			connectedURL = ""
			forceRefresh = true
			statusMu.Lock()
			connConnected = false
			connServerURL = baseURL
			statusMu.Unlock()
			time.Sleep(3 * time.Second)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			log.Printf("Server returned %d (%s)", resp.StatusCode, baseURL)
			resp.Body.Close()
			connectedURL = ""
			forceRefresh = true
			statusMu.Lock()
			connConnected = false
			connServerURL = baseURL
			statusMu.Unlock()
			time.Sleep(3 * time.Second)
			continue
		}

		var payload struct {
			Seq    int64         `json:"seq"`
			Events []DonateEvent `json:"events"`
		}
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil {
			log.Printf("Decode error: %v", err)
			connectedURL = ""
			forceRefresh = true
			statusMu.Lock()
			connConnected = false
			statusMu.Unlock()
			time.Sleep(3 * time.Second)
			continue
		}

		if connectedURL != baseURL {
			log.Printf("✅ Подключено к %s! Жду донаты...", baseURL)
			connectedURL = baseURL
		}
		statusMu.Lock()
		connConnected = true
		connServerURL = baseURL
		statusMu.Unlock()

		if payload.Seq > lastSeq {
			lastSeq = payload.Seq
		}
		for _, ev := range payload.Events {
			if ev.Type == "chat" {
				chatStickerPath := ""
				if ev.Sticker != "" {
					chatStickerPath = getRemoteStickerPath(baseURL, ev.Sticker)
				}
				chatText := ev.Message
				if ev.DiscordName != "" && ev.DiscordName != ev.Name {
					log.Printf("💬 Чат: %s (Discord: %s): %s %s", ev.Name, ev.DiscordName, chatText, ev.Sticker)
				} else {
					log.Printf("💬 Чат: %s: %s %s", ev.Name, chatText, ev.Sticker)
				}
				handleChatMessage(ev.Name, chatText, chatStickerPath)
			} else if ev.Type == "prediction" {
				if ev.Name != "" {
					log.Printf("🎲 Ставка: %s поставил %s ₿ %s", ev.Name, ev.Amount, ev.Message)
					amtNum, _ := strconv.ParseInt(strings.TrimSpace(ev.Amount), 10, 64)
					betText := fmt.Sprintf("%s сделал ставку %s %s %s", ev.Name, ev.Amount, btcWord(amtNum), ev.Message)
					select {
					case bgSpeechQueue <- betText:
					default:
					}
				}
				continue
			} else if ev.Type == "" || ev.Type == "donate" {
				if ev.DiscordName != "" && ev.DiscordName != ev.Name {
					log.Printf("💸 Прилетел донат: %s (Discord: %s) (%s): %s", ev.Name, ev.DiscordName, ev.Amount, ev.Message)
				} else {
					log.Printf("💸 Прилетел донат: %s (%s): %s", ev.Name, ev.Amount, ev.Message)
				}
				donorName := ev.Name
				if ev.DiscordName != "" {
					donorName = ev.DiscordName
				}
				recordDonationStats(donorName, ev.Amount)
				queue <- ev
			}
		}
	}
}

type UpdateInfo struct {
	CurrentVersion string `json:"currentVersion"`
	LatestCommit   string `json:"latestCommit"`
	PublishedAt    string `json:"publishedAt"`
	Notes          string `json:"notes"`
	DownloadURL    string `json:"downloadUrl"`
	HasUpdate      bool   `json:"hasUpdate"`
	Error          string `json:"error,omitempty"`
}

var (
	updCacheMu    sync.Mutex
	cachedUpdInfo UpdateInfo
	lastUpdCheck  time.Time
)

func checkGitHubUpdate(force bool) UpdateInfo {
	if !force {
		updCacheMu.Lock()
		if !lastUpdCheck.IsZero() && time.Since(lastUpdCheck) < 60*time.Second {
			cached := cachedUpdInfo
			updCacheMu.Unlock()
			return cached
		}
		updCacheMu.Unlock()
	}

	info := UpdateInfo{CurrentVersion: Version}
	client := &http.Client{Timeout: 10 * time.Second}
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/latest", GitHubRepo)
	req, _ := http.NewRequest("GET", apiURL, nil)
	req.Header.Set("User-Agent", "DonateOverlay")
	resp, err := client.Do(req)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		info.Error = fmt.Sprintf("GitHub вернул статус %d (проверь, что репозиторий %s публичный и есть релиз latest)", resp.StatusCode, GitHubRepo)
		return info
	}
	var rel struct {
		Body        string `json:"body"`
		PublishedAt string `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		info.Error = err.Error()
		return info
	}
	info.PublishedAt = rel.PublishedAt
	info.Notes = strings.TrimSpace(rel.Body)
	for _, line := range strings.Split(rel.Body, "\n") {
		if strings.Contains(line, "Коммит:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				sha := strings.TrimSpace(parts[1])
				if len(sha) >= 7 {
					info.LatestCommit = sha[:7]
				} else {
					info.LatestCommit = sha
				}
			}
		}
	}
	for _, a := range rel.Assets {
		if strings.EqualFold(a.Name, "DonateOverlay.exe") {
			info.DownloadURL = a.BrowserDownloadURL
			break
		}
	}
	if info.LatestCommit != "" && info.LatestCommit != Version {
		info.HasUpdate = true
	} else if info.DownloadURL != "" && Version == "dev" {
		info.HasUpdate = true
	}
	updCacheMu.Lock()
	cachedUpdInfo = info
	lastUpdCheck = time.Now()
	updCacheMu.Unlock()
	return info
}

func applyGitHubUpdate(downloadURL string) error {
	if downloadURL == "" {
		return fmt.Errorf("ссылка на файл не найдена")
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	newPath := exePath + ".new"
	oldPath := exePath + ".old"
	_ = os.Remove(newPath)
	_ = os.Remove(oldPath)

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ошибка скачивания: %d", resp.StatusCode)
	}
	f, err := os.Create(newPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	f.Close()

	if err := os.Rename(exePath, oldPath); err != nil {
		return fmt.Errorf("не удалось переименовать текущий exe: %v", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		_ = os.Rename(oldPath, exePath)
		return fmt.Errorf("не удалось заменить exe: %v", err)
	}

	// Release single-instance mutex, remove tray icon, and schedule silent restart via temp .bat
	trayRemove(mainHwnd)
	if singleMutexH != 0 {
		procReleaseMutex.Call(singleMutexH)
		procCloseHandle.Call(singleMutexH)
	}
	batPath := filepath.Join(os.TempDir(), "donate_restart.bat")
	batContent := fmt.Sprintf("@echo off\r\nping 127.0.0.1 -n 2 >nul\r\nstart \"\" \"%s\" --silent\r\ndel \"%%~f0\"\r\n", exePath)
	_ = os.WriteFile(batPath, []byte(batContent), 0644)
	restartCmd := exec.Command("cmd", "/C", batPath)
	restartCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	_ = restartCmd.Start()
	go func() {
		time.Sleep(150 * time.Millisecond)
		os.Exit(0)
	}()
	return nil
}

type BalanceRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	Coins     int64  `json:"coins"`
}

func loadLocalBalances() []BalanceRecord {
	data, err := readDataFile("balances.json")
	if err != nil {
		return nil
	}
	var list []BalanceRecord
	if err := json.Unmarshal(data, &list); err != nil {
		return nil
	}
	return list
}

func saveLocalBalances(list []BalanceRecord) {
	if len(list) == 0 {
		return
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	if err := writeDataFile("balances.json", data); err != nil {
		log.Printf("⚠️ Ошибка сохранения balances.json: %v", err)
	}
}

func balanceSyncLoop(flagServer string) {
	client := &http.Client{Timeout: 10 * time.Second}
	time.Sleep(2 * time.Second)
	for {
		baseURL := resolveServerURL(flagServer, false)
		secret := strings.TrimSpace(getConfig().SyncSecret)
		if secret == "" {
			secret = strings.TrimSpace(DefaultSyncSecret)
		}

		req, err := http.NewRequest(http.MethodGet, baseURL+"/api/balances", nil)
		if err == nil {
			if secret != "" {
				req.Header.Set("X-Sync-Secret", secret)
			}
			resp, err := client.Do(req)
			if err == nil {
				if resp.StatusCode == http.StatusOK {
					var payload struct {
						BootID   string          `json:"bootId"`
						Restored bool            `json:"restored"`
						Balances []BalanceRecord `json:"balances"`
					}
					if json.NewDecoder(resp.Body).Decode(&payload) == nil {
						if !payload.Restored {
							local := loadLocalBalances()
							if len(local) > 0 {
								body, _ := json.Marshal(map[string]any{"balances": local})
								rReq, rErr := http.NewRequest(http.MethodPost, baseURL+"/api/balances/restore", strings.NewReader(string(body)))
								if rErr == nil {
									rReq.Header.Set("Content-Type", "application/json")
									if secret != "" {
										rReq.Header.Set("X-Sync-Secret", secret)
									}
									if rResp, rErr2 := client.Do(rReq); rErr2 == nil {
										rResp.Body.Close()
										if rResp.StatusCode == http.StatusOK {
											log.Printf("💰 Восстановлено балансов зрителей на сервере: %d", len(local))
										}
									}
								}
							} else if len(payload.Balances) > 0 {
								saveLocalBalances(payload.Balances)
							}
						} else if len(payload.Balances) > 0 {
							saveLocalBalances(payload.Balances)
						}
					}
				} else if resp.StatusCode == http.StatusForbidden {
					log.Printf("⚠️ Синхронизация балансов отклонена (403): проверь SYNC_SECRET")
				}
				resp.Body.Close()
			}
		}
		time.Sleep(25 * time.Second)
	}
}

func logShipperLoop(flagServer string) {
	client := &http.Client{Timeout: 8 * time.Second}
	for {
		time.Sleep(10 * time.Second)
		statusMu.Lock()
		if len(pendingLogs) == 0 {
			statusMu.Unlock()
			continue
		}
		batch := append([]string(nil), pendingLogs...)
		pendingLogs = nil
		statusMu.Unlock()

		baseURL := resolveServerURL(flagServer, false)
		body, _ := json.Marshal(map[string]any{"lines": batch})
		resp, err := client.Post(baseURL+"/api/client-logs", "application/json", strings.NewReader(string(body)))
		if err != nil {
			continue
		}
		resp.Body.Close()
	}
}

func autoUpdateLoop() {
	if Version == "dev" {
		return
	}
	time.Sleep(30 * time.Second)
	for {
		if getConfig().AutoUpdate {
			info := checkGitHubUpdate(false)
			if info.Error == "" && info.HasUpdate && info.DownloadURL != "" {
				skipMu.Lock()
				busy := skipCh != nil
				skipMu.Unlock()
				if !busy {
					log.Printf("🔄 Найдено обновление (%s -> %s), устанавливаю автоматически...", Version, info.LatestCommit)
					if err := applyGitHubUpdate(info.DownloadURL); err != nil {
						log.Printf("Автообновление не удалось: %v", err)
					}
				}
			}
		}
		time.Sleep(3 * time.Minute)
	}
}

func callServerAPI(method, apiPath string, payload any) ([]byte, int, error) {
	baseURL := resolveServerURL("", false)
	secret := strings.TrimSpace(getConfig().SyncSecret)
	if secret == "" {
		secret = strings.TrimSpace(DefaultSyncSecret)
	}
	var bodyReader io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		bodyReader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, baseURL+apiPath, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if secret != "" {
		req.Header.Set("X-Sync-Secret", secret)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("⚠️ Ошибка API %s %s: %v", method, apiPath, err)
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		log.Printf("⚠️ API %s %s вернул %d: %s", method, apiPath, resp.StatusCode, strings.TrimSpace(string(out)))
	}
	return out, resp.StatusCode, nil
}

func installDota2GSI() (string, error) {
	var roots []string
	cmd := exec.Command("reg", "query", `HKCU\Software\Valve\Steam`, "/v", "SteamPath")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd.CombinedOutput(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "SteamPath") {
				parts := strings.SplitN(line, "REG_SZ", 2)
				if len(parts) == 2 {
					p := strings.TrimSpace(parts[1])
					p = strings.ReplaceAll(p, "/", `\`)
					if p != "" {
						roots = append(roots, p)
						if vdf, vErr := os.ReadFile(filepath.Join(p, "steamapps", "libraryfolders.vdf")); vErr == nil {
							for _, vline := range strings.Split(string(vdf), "\n") {
								if strings.Contains(vline, `"path"`) {
									fields := strings.Split(vline, `"`)
									if len(fields) >= 4 {
										lp := strings.ReplaceAll(fields[3], `\\`, `\`)
										if lp != "" {
											roots = append(roots, lp)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	roots = append(roots, `C:\Program Files (x86)\Steam`, `C:\Steam`, `D:\Steam`, `D:\SteamLibrary`, `E:\SteamLibrary`)

	var cfgDir string
	for _, r := range roots {
		cand := filepath.Join(r, "steamapps", "common", "dota 2 beta", "game", "dota", "cfg")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			cfgDir = filepath.Join(cand, "gamestate_integration")
			break
		}
	}
	if cfgDir == "" {
		return "", fmt.Errorf("папка Dota 2 не найдена (проверь, что Dota 2 установлена через Steam)")
	}
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(cfgDir, "gamestate_integration_donate.cfg")
	cfgText := `"DonateOverlay GSI"
{
    "uri"           "http://127.0.0.1:17321/api/gsi"
    "timeout"       "5.0"
    "buffer"        "0.1"
    "throttle"      "0.5"
    "heartbeat"     "10.0"
    "data"
    {
        "provider"  "1"
        "map"       "1"
        "player"    "1"
    }
}
`
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0644); err != nil {
		return "", err
	}
	return cfgPath, nil
}

func startLocalUI(queue chan DonateEvent, openBrowser bool) {
	ln, err := net.Listen("tcp", "127.0.0.1:17321")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Printf("Local UI failed: %v", err)
			return
		}
	}
	uiURL := "http://" + ln.Addr().String()
	localUIURL = uiURL
	log.Printf("⚙️  Панель настроек: %s", uiURL)

	mux := http.NewServeMux()
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(iconPngBytes)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, settingsPageHTML)
	})

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		statusMu.RLock()
		connected := connConnected
		srvURL := connServerURL
		logsCopy := append([]string(nil), recentLogs...)
		statusMu.RUnlock()

		custom := map[string]string{}
		for _, tier := range []string{"1000", "5000", "10000"} {
			key := map[string]string{"1000": "worms_start", "5000": "worms_thanks", "10000": "artas"}[tier]
			if p := findCustomSoundPath(key); p != "" {
				custom[tier] = filepath.Base(p)
			}
		}

		chatMu.Lock()
		chatCopy := append([]ChatLine(nil), chatMessages...)
		chatMu.Unlock()

		goalMu.Lock()
		gCur := goalCurrent
		goalMu.Unlock()

		customStickers := map[string]string{}
		for _, tier := range []string{"1000", "5000", "10000"} {
			amtVal, _ := strconv.ParseInt(tier, 10, 64)
			if p := findStickerPath(amtVal); p != "" {
				customStickers[tier] = filepath.Base(p)
			}
		}

		_, piperErr := os.Stat(filepath.Join(exeDir(), "tts", "piper.exe"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"connected":      connected,
			"serverUrl":      srvURL,
			"config":         getConfig(),
			"customSounds":   custom,
			"customStickers": customStickers,
			"piperInstalled": piperErr == nil,
			"logs":           logsCopy,
			"chat":           chatCopy,
			"goalCurrent":    gCur,
			"topDonors":      getTopDonors(),
		})
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var c AppConfig
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		saveConfig(c)
		if mainHwnd != 0 {
			procPostMessageW.Call(mainHwnd, WM_APP_REBIND, 0, 0)
		}
		if goalHwnd != 0 {
			procPostMessageW.Call(goalHwnd, WM_APP_SHOW, 0, 0)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/goal/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		goalMu.Lock()
		goalCurrent = 0
		topDonors = make(map[string]int64)
		goalMu.Unlock()
		saveStats()
		if goalHwnd != 0 {
			procPostMessageW.Call(goalHwnd, WM_APP_SHOW, 0, 0)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/skip", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		triggerSkip()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/viewers", func(w http.ResponseWriter, r *http.Request) {
		baseURL := resolveServerURL("", false)
		secret := strings.TrimSpace(getConfig().SyncSecret)
		if secret == "" {
			secret = strings.TrimSpace(DefaultSyncSecret)
		}
		var list []BalanceRecord
		var syncErr string
		httpReq, err := http.NewRequest(http.MethodGet, baseURL+"/api/balances", nil)
		if err == nil {
			if secret != "" {
				httpReq.Header.Set("X-Sync-Secret", secret)
			}
			client := &http.Client{Timeout: 5 * time.Second}
			if resp, err := client.Do(httpReq); err == nil {
				if resp.StatusCode == http.StatusOK {
					var payload struct {
						Balances []BalanceRecord `json:"balances"`
					}
					if json.NewDecoder(resp.Body).Decode(&payload) == nil {
						list = payload.Balances
						if len(list) > 0 {
							saveLocalBalances(list)
						}
					}
				} else if resp.StatusCode == http.StatusForbidden {
					syncErr = "Ошибка 403: неверный SYNC_SECRET (проверь ключ в Настройках → Логи и на Render/GitHub)"
				} else {
					syncErr = fmt.Sprintf("Сервер вернул код %d", resp.StatusCode)
				}
				resp.Body.Close()
			} else {
				syncErr = "Нет связи с сервером: " + err.Error()
			}
		}
		if len(list) == 0 {
			list = loadLocalBalances()
		}
		if list == nil {
			list = []BalanceRecord{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"viewers":           list,
			"error":             syncErr,
			"streamerDiscordId": strings.TrimSpace(getConfig().StreamerDiscordID),
		})
	})

	mux.HandleFunc("/api/viewers/set-streamer", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c := getConfig()
		c.StreamerDiscordID = strings.TrimSpace(req.ID)
		saveConfig(c)
		out, code, err := callServerAPI(http.MethodPost, "/api/streamer/set", map[string]string{"id": c.StreamerDiscordID})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if code != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(out)), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/api/viewers/grant", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID    string `json:"id"`
			Delta int64  `json:"delta"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		baseURL := resolveServerURL("", false)
		secret := strings.TrimSpace(getConfig().SyncSecret)
		if secret == "" {
			secret = strings.TrimSpace(DefaultSyncSecret)
		}
		body, _ := json.Marshal(req)
		httpReq, err := http.NewRequest(http.MethodPost, baseURL+"/api/balances/grant", strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if secret != "" {
			httpReq.Header.Set("X-Sync-Secret", secret)
		}
		client := &http.Client{Timeout: 8 * time.Second}
		resp, err := client.Do(httpReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(respBody)), resp.StatusCode)
			return
		}
		var parsed struct {
			OK     bool          `json:"ok"`
			Viewer BalanceRecord `json:"viewer"`
		}
		if json.Unmarshal(respBody, &parsed) == nil && parsed.Viewer.ID != "" {
			list := loadLocalBalances()
			found := false
			for i := range list {
				if list[i].ID == parsed.Viewer.ID {
					list[i] = parsed.Viewer
					found = true
					break
				}
			}
			if !found {
				list = append(list, parsed.Viewer)
			}
			saveLocalBalances(list)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBody)
	})

	mux.HandleFunc("/api/pred/status", func(w http.ResponseWriter, r *http.Request) {
		out, code, err := callServerAPI(http.MethodGet, "/api/prediction", nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if code != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(out)), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/api/pred/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out, code, err := callServerAPI(http.MethodPost, "/api/prediction/start", req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if code != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(out)), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/api/pred/lock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out, code, err := callServerAPI(http.MethodPost, "/api/prediction/lock", map[string]any{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if code != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(out)), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/api/pred/resolve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Winner string `json:"winner"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out, code, err := callServerAPI(http.MethodPost, "/api/prediction/resolve", req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if code != http.StatusOK {
			http.Error(w, strings.TrimSpace(string(out)), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/api/gsi/install", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p, err := installDota2GSI()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("🎮 Dota 2 GSI конфиг установлен: %s", p)
		c := getConfig()
		c.GsiAutoPredict = true
		saveConfig(c)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": p})
	})

	mux.HandleFunc("/api/gsi", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		var payload struct {
			Map struct {
				MatchID   string `json:"matchid"`
				GameState string `json:"game_state"`
				WinTeam   string `json:"win_team"`
				ClockTime int    `json:"clock_time"`
			} `json:"map"`
			Player struct {
				TeamName string `json:"team_name"`
			} `json:"player"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			w.WriteHeader(http.StatusOK)
			return
		}
		gs := payload.Map.GameState
		if gs != "" {
			autoPred := getConfig().GsiAutoPredict
			gsiMu.Lock()
			prevState := lastGsiState
			lastGsiState = gs
			if gs == "DOTA_GAMERULES_STATE_INIT" || gs == "DOTA_GAMERULES_STATE_DISCONNECT" {
				gsiMatchStarted = false
				gsiMatchLocked = false
			}
			if prevState != gs {
				log.Printf("🎮 Dota 2 GSI: %s (match=%s, clock=%d, autoPred=%v, started=%v, win=%q, myTeam=%q)", gs, payload.Map.MatchID, payload.Map.ClockTime, autoPred, gsiMatchStarted, payload.Map.WinTeam, payload.Player.TeamName)
			}
			if !autoPred && (gs == "DOTA_GAMERULES_STATE_HERO_SELECTION" || gs == "DOTA_GAMERULES_STATE_STRATEGY_TIME") && prevState != gs {
				log.Println("ℹ️ Dota 2 GSI: стадия пиков, но тумблер «Авто-ставки по Dota 2 GSI» выключен")
			}
			shouldStart := false
			if autoPred && !gsiMatchStarted && (gs == "DOTA_GAMERULES_STATE_HERO_SELECTION" || gs == "DOTA_GAMERULES_STATE_STRATEGY_TIME" || gs == "DOTA_GAMERULES_STATE_PRE_GAME") {
				if payload.Map.MatchID == "" || payload.Map.MatchID != lastGsiMatch || prevState != gs {
					gsiMatchStarted = true
					gsiMatchLocked = false
					if payload.Map.MatchID != "" {
						lastGsiMatch = payload.Map.MatchID
					}
					shouldStart = true
				}
			}
			shouldLock := false
			if autoPred && !gsiMatchLocked && gs == "DOTA_GAMERULES_STATE_GAME_IN_PROGRESS" && payload.Map.ClockTime >= 300 {
				gsiMatchLocked = true
				shouldLock = true
			}
			shouldResolve := autoPred && gs == "DOTA_GAMERULES_STATE_POST_GAME" && prevState != gs && payload.Map.WinTeam != "" && payload.Player.TeamName != ""
			if autoPred && gs == "DOTA_GAMERULES_STATE_POST_GAME" && prevState != gs && (payload.Map.WinTeam == "" || payload.Player.TeamName == "") {
				log.Printf("⚠️ Dota 2 GSI: POST_GAME без win_team/team_name (win=%q, myTeam=%q)", payload.Map.WinTeam, payload.Player.TeamName)
			}
			if shouldResolve {
				gsiMatchStarted = false
				gsiMatchLocked = false
			}
			gsiMu.Unlock()

			if shouldStart {
				log.Println("🎲 Dota 2 GSI: отправляю запрос на открытие ставки...")
				go func() {
					_, code, _ := callServerAPI(http.MethodPost, "/api/prediction/start", map[string]string{"title": "Выиграет эту катку?"})
					if code == http.StatusOK {
						log.Println("🎲 Dota 2 GSI: автоматически открыта ставка на матч!")
					}
				}()
			} else if shouldLock {
				log.Printf("🔒 Dota 2 GSI: 5-я минута матча (clock=%d), закрываю приём ставок...", payload.Map.ClockTime)
				go func() {
					_, _, _ = callServerAPI(http.MethodPost, "/api/prediction/lock", map[string]any{})
				}()
			} else if shouldResolve {
				winner := "no"
				if strings.EqualFold(payload.Map.WinTeam, payload.Player.TeamName) {
					winner = "yes"
				}
				log.Printf("🏁 Dota 2 GSI: рассчитываю ставку (win=%s, myTeam=%s -> winner=%s)...", payload.Map.WinTeam, payload.Player.TeamName, winner)
				go func(win string) {
					_, code, _ := callServerAPI(http.MethodPost, "/api/prediction/resolve", map[string]string{"winner": win})
					if code == http.StatusOK {
						log.Printf("🎲 Dota 2 GSI: матч завершён (победа=%s), ставка рассчитана!", win)
					}
				}(winner)
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		tier := r.URL.Query().Get("tier")
		if tier == "chat" {
			handleChatMessage("Тест", "Проверка мини-чата поверх игры!", "")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		soundKey := "worms_start"
		amt := "1000"
		switch tier {
		case "5000":
			soundKey = "worms_thanks"
			amt = "5000"
		case "10000":
			soundKey = "artas"
			amt = "10000"
		}
		queue <- DonateEvent{
			ID:         "test_" + strconv.FormatInt(time.Now().UnixNano(), 36),
			Name:       "Тестовый донат",
			Amount:     amt,
			Message:    "Проверка размера, прозрачности и громкости баннера!",
			SoundKey:   soundKey,
			DurationMs: 5000,
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/custom-sounds", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			list := loadCustomSounds()
			if list == nil {
				list = []CustomSound{}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"sounds": list})
		case http.MethodPost:
			if err := r.ParseMultipartForm(20 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			label := strings.TrimSpace(r.FormValue("label"))
			file, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "Выбери аудиофайл", http.StatusBadRequest)
				return
			}
			defer file.Close()
			ext := strings.ToLower(filepath.Ext(header.Filename))
			if ext != ".mp3" && ext != ".wav" && ext != ".aac" && ext != ".wma" {
				http.Error(w, "Поддерживаются только .mp3, .wav, .aac, .wma", http.StatusBadRequest)
				return
			}
			if label == "" {
				label = strings.TrimSuffix(header.Filename, filepath.Ext(header.Filename))
			}
			key := fmt.Sprintf("custom_%d", time.Now().UnixNano())
			fileName := key + ext
			dstPath := filepath.Join(customSoundsDir(), fileName)
			dst, err := os.Create(dstPath)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, copyErr := io.Copy(dst, file)
			dst.Close()
			if copyErr != nil {
				_ = os.Remove(dstPath)
				http.Error(w, copyErr.Error(), http.StatusInternalServerError)
				return
			}
			list := loadCustomSounds()
			list = append(list, CustomSound{Key: key, Label: label, File: fileName})
			saveCustomSounds(list)
			go syncSoundsToServer()
			log.Printf("🎵 Добавлен свой звук: %s (%s)", label, header.Filename)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		case http.MethodDelete:
			key := strings.TrimSpace(r.URL.Query().Get("key"))
			list := loadCustomSounds()
			var next []CustomSound
			for _, s := range list {
				if s.Key == key {
					_ = os.Remove(filepath.Join(customSoundsDir(), s.File))
				} else {
					next = append(next, s)
				}
			}
			saveCustomSounds(next)
			go syncSoundsToServer()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/api/upload-sound", func(w http.ResponseWriter, r *http.Request) {
		tier := r.URL.Query().Get("tier")
		if tier != "1000" && tier != "5000" && tier != "10000" {
			http.Error(w, "Invalid tier", http.StatusBadRequest)
			return
		}
		soundsDir := filepath.Join(exeDir(), "sounds")
		_ = os.MkdirAll(soundsDir, 0755)

		// Remove existing custom files for this tier
		for _, ext := range []string{".mp3", ".wav", ".aac", ".wma"} {
			_ = os.Remove(filepath.Join(soundsDir, tier+ext))
		}

		if r.Method == http.MethodDelete {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if err := r.ParseMultipartForm(20 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer file.Close()

		ext := strings.ToLower(filepath.Ext(header.Filename))
		if ext != ".mp3" && ext != ".wav" && ext != ".aac" && ext != ".wma" {
			http.Error(w, "Поддерживаются только .mp3, .wav, .aac, .wma", http.StatusBadRequest)
			return
		}
		dstPath := filepath.Join(soundsDir, tier+ext)
		dst, err := os.Create(dstPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer dst.Close()
		if _, err := io.Copy(dst, file); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		log.Printf("🎵 Загружен свой звук для %s: %s", tier, header.Filename)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/upload-sticker", func(w http.ResponseWriter, r *http.Request) {
		tier := r.URL.Query().Get("tier")
		if tier != "1000" && tier != "5000" && tier != "10000" {
			http.Error(w, "Invalid tier", http.StatusBadRequest)
			return
		}
		stickersDir := filepath.Join(exeDir(), "stickers")
		_ = os.MkdirAll(stickersDir, 0755)
		for _, ext := range []string{".gif", ".png", ".jpg", ".jpeg"} {
			_ = os.Remove(filepath.Join(stickersDir, tier+ext))
		}
		if r.Method == http.MethodDelete {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseMultipartForm(20 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer file.Close()

		ext := strings.ToLower(filepath.Ext(header.Filename))
		if ext != ".gif" && ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			http.Error(w, "Поддерживаются только .gif, .png, .jpg", http.StatusBadRequest)
			return
		}
		dstPath := filepath.Join(stickersDir, tier+ext)
		dst, err := os.Create(dstPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer dst.Close()
		if _, err := io.Copy(dst, file); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("🖼️ Загружен стикер/GIF для %s: %s", tier, header.Filename)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/update/check", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		force := r.URL.Query().Get("force") == "1"
		_ = json.NewEncoder(w).Encode(checkGitHubUpdate(force))
	})

	mux.HandleFunc("/api/update/apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		info := checkGitHubUpdate(false)
		if info.Error != "" {
			http.Error(w, info.Error, http.StatusBadRequest)
			return
		}
		if err := applyGitHubUpdate(info.DownloadURL); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
		go func() {
			time.Sleep(200 * time.Millisecond)
			trayRemove(mainHwnd)
			os.Exit(0)
		}()
	})

	go func() {
		_ = http.Serve(ln, mux)
	}()

	// Open settings UI in Edge app mode if requested (skipped on --silent auto-update restarts)
	if openBrowser {
		go func() {
			time.Sleep(350 * time.Millisecond)
			openSettingsBrowser()
		}()
	}
}

func main() {
	runtime.LockOSThread()

	flagServer := flag.String("server", "", "Override server URL")
	flagSilent := flag.Bool("silent", false, "Do not open settings window on startup")
	flag.Parse()

	mHandle, _, mutexErr := procCreateMutexW.Call(0, 1, uintptr(unsafe.Pointer(utf16Ptr("DonateOverlaySingleInstanceMutex"))))
	singleMutexH = mHandle
	if errno, ok := mutexErr.(syscall.Errno); ok && errno == 183 {
		fmt.Println("DonateOverlay уже запущен! Открой http://127.0.0.1:17321 для настроек.")
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:17321").Start()
		time.Sleep(2 * time.Second)
		return
	}

	if exePath, err := os.Executable(); err == nil {
		_ = os.Remove(exePath + ".old")
	}

	logFile, err := os.OpenFile(filepath.Join(os.TempDir(), "DonateOverlay.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		log.SetOutput(io.MultiWriter(uiLogWriter{}, logFile, os.Stdout))
		defer logFile.Close()
	} else {
		log.SetOutput(io.MultiWriter(uiLogWriter{}, os.Stdout))
	}

	loadConfig()
	loadStats()

	log.Println("=== DonateOverlay запускается ===")
	log.Println("Сверни это окно (НЕ закрывай), чтобы оверлей работал в фоне.")
	initCfg := getConfig()
	log.Printf("⚙️ Конфиг загружен: voice=%s, gsiAutoPredict=%v, chatEnabled=%v, goalEnabled=%v", initCfg.Voice, initCfg.GsiAutoPredict, initCfg.ChatEnabled, initCfg.GoalEnabled)

	if cw, _, _ := procGetConsoleWindow.Call(); cw != 0 {
		procShowWindow.Call(cw, SW_HIDE)
	}

	soundsDir := filepath.Join(exeDir(), "sounds")
	if os.MkdirAll(soundsDir, 0755) == nil {
		readmePath := filepath.Join(soundsDir, "как_заменить_звук.txt")
		if _, err := os.Stat(readmePath); os.IsNotExist(err) {
			_ = os.WriteFile(readmePath, []byte("Положи сюда свои .mp3 или .wav файлы с названиями:\r\n1000.mp3  (вместо звука доната от 1000)\r\n5000.mp3  (вместо звука доната от 5000)\r\n10000.mp3 (вместо звука доната от 10000)\r\n"), 0644)
		}
	}

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className := utf16Ptr("DonateOverlayWindowClass")

	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     hInst,
		LpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	c := getConfig()
	w, h := scaledDims(c)
	x, y := calcWindowPos(c, w, h)

	exStyle := uintptr(WS_EX_TOPMOST | WS_EX_LAYERED | WS_EX_TRANSPARENT | WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE)
	hwnd, _, err := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("DonateOverlay"))),
		WS_POPUP,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		log.Fatalf("CreateWindowExW failed: %v", err)
	}
	mainHwnd = hwnd

	alpha := byte(c.OpacityPercent * 255 / 100)
	procSetLayeredWindowAttrs.Call(hwnd, colorKey, uintptr(alpha), LWA_COLORKEY|LWA_ALPHA)
	procShowWindow.Call(hwnd, SW_HIDE)
	applySkipHotkey(hwnd)
	trayAdd(hwnd)
	defer trayRemove(hwnd)

	// Create goal progress overlay window
	goalClass := utf16Ptr("DonateGoalWindowClass")
	goalWc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(goalWndProc),
		HInstance:     hInst,
		LpszClassName: goalClass,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&goalWc)))
	gw := int32(baseGoalW * c.ScalePercent / 100)
	gh := int32(baseGoalH * c.ScalePercent / 100)
	gx, gy := calcGoalPos(c, gw, gh)
	gHwnd, _, _ := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(goalClass)),
		uintptr(unsafe.Pointer(utf16Ptr("DonateGoal"))),
		WS_POPUP,
		uintptr(gx), uintptr(gy), uintptr(gw), uintptr(gh),
		0, 0, hInst, 0,
	)
	if gHwnd != 0 {
		goalHwnd = gHwnd
		applyGoalGeometry()
	}

	// Create secondary transparent click-through overlay window for mini-chat
	chatClass := utf16Ptr("DonateChatWindowClass")
	chatWc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(chatWndProc),
		HInstance:     hInst,
		LpszClassName: chatClass,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&chatWc)))
	cw, ch := scaledChatDims(c)
	cx, cy := calcChatPos(c, cw, ch)
	cHwnd, _, _ := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(chatClass)),
		uintptr(unsafe.Pointer(utf16Ptr("DonateChat"))),
		WS_POPUP,
		uintptr(cx), uintptr(cy), uintptr(cw), uintptr(ch),
		0, 0, hInst, 0,
	)
	if cHwnd != 0 {
		chatHwnd = cHwnd
		procSetLayeredWindowAttrs.Call(cHwnd, colorKey, uintptr(alpha), LWA_COLORKEY|LWA_ALPHA)
		procShowWindow.Call(cHwnd, SW_HIDE)
	}

	queue := make(chan DonateEvent, 32)
	queue <- DonateEvent{
		ID:         "startup",
		Name:       "DonateOverlay",
		Amount:     "Готов!",
		Message:    "Оверлей запущен. Если видишь это поверх игры — всё работает!",
		DurationMs: 3500,
	}
	go workerLoop(*flagServer, queue)
	go logShipperLoop(*flagServer)
	go balanceSyncLoop(*flagServer)
	go func() {
		time.Sleep(3 * time.Second)
		syncSoundsToServer()
		if sid := strings.TrimSpace(getConfig().StreamerDiscordID); sid != "" {
			_, _, _ = callServerAPI(http.MethodPost, "/api/streamer/set", map[string]string{"id": sid})
		}
	}()
	go autoUpdateLoop()
	startLocalUI(queue, !*flagSilent)

	var msg MSG
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

const settingsPageHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>DonateOverlay — Настройки</title>
<link rel="icon" type="image/png" href="/icon.png">
<style>
  :root {
    --bg-sidebar: #2B2D31;
    --bg-main: #313338;
    --bg-card: #2B2D31;
    --bg-input: #1E1F22;
    --bg-hover: #35373C;
    --bg-active: #404249;
    --text-main: #F2F3F5;
    --text-muted: #949BA4;
    --blurple: #5865F2;
    --blurple-hover: #4752C4;
    --green: #23A55A;
    --red: #DA373C;
    --border: rgba(255,255,255,0.06);
  }
  * { box-sizing: border-box; font-family: "gg sans", "Segoe UI", system-ui, sans-serif; }
  body { margin: 0; background: var(--bg-main); color: var(--text-main); display: flex; height: 100vh; overflow: hidden; }
  .sidebar { width: 230px; background: var(--bg-sidebar); display: flex; flex-direction: column; border-right: 1px solid var(--border); flex-shrink: 0; }
  .brand { padding: 16px; display: flex; align-items: center; gap: 10px; border-bottom: 1px solid var(--border); font-weight: 700; font-size: 16px; }
  .brand img { width: 30px; height: 30px; border-radius: 8px; object-fit: contain; }
  .nav { padding: 10px 8px; flex: 1; overflow-y: auto; display: flex; flex-direction: column; gap: 4px; }
  .tab { width: 100%; text-align: left; padding: 9px 12px; border: none; background: transparent; color: var(--text-muted); border-radius: 6px; cursor: pointer; font-weight: 600; font-size: 14px; display: flex; align-items: center; gap: 8px; transition: background .12s, color .12s; }
  .tab:hover { background: var(--bg-hover); color: var(--text-main); }
  .tab.active { background: var(--bg-active); color: #fff; }
  .user-bar { padding: 10px 12px; background: #232428; display: flex; align-items: center; justify-content: space-between; gap: 8px; border-top: 1px solid var(--border); }
  .status-pill { display: flex; align-items: center; gap: 7px; font-size: 13px; font-weight: 600; color: var(--text-muted); }
  .dot { width: 10px; height: 10px; border-radius: 50%; background: #80848E; }
  .dot.ok { background: var(--green); box-shadow: 0 0 8px rgba(35,165,90,0.6); }
  .dot.err { background: var(--red); }
  .quit-btn { padding: 6px 10px; border: none; border-radius: 6px; background: rgba(218,55,60,0.16); color: #F87171; font-size: 12px; font-weight: 700; cursor: pointer; }
  .quit-btn:hover { background: var(--red); color: #fff; }

  .content { flex: 1; overflow-y: auto; padding: 24px 28px; }
  .panel { display: none; max-width: 720px; }
  .panel.active { display: block; }
  h2 { margin: 0 0 16px; font-size: 19px; font-weight: 700; color: #fff; }
  .section { background: var(--bg-card); border-radius: 10px; padding: 16px 18px; margin-bottom: 14px; border: 1px solid var(--border); }
  .row { margin-bottom: 14px; }
  .row:last-child { margin-bottom: 0; }
  .row label { display: flex; justify-content: space-between; align-items: center; font-size: 13px; font-weight: 600; color: #DBDEE1; margin-bottom: 6px; }
  .val { color: #94A3FF; font-weight: 700; }
  input[type="range"] { width: 100%; accent-color: var(--blurple); cursor: pointer; }
  select, input[type="text"], input[type="number"] { width: 100%; padding: 9px 12px; background: var(--bg-input); border: 1px solid rgba(255,255,255,0.08); color: var(--text-main); border-radius: 6px; font-size: 14px; outline: none; }
  select:focus, input[type="text"]:focus, input[type="number"]:focus { border-color: var(--blurple); }

  .toggle-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 4px 0; }
  .toggle-title { font-size: 14px; font-weight: 600; color: var(--text-main); }
  .toggle-sub { font-size: 12px; color: var(--text-muted); margin-top: 2px; }
  .switch { position: relative; display: inline-block; width: 42px; height: 24px; flex-shrink: 0; }
  .switch input { opacity: 0; width: 0; height: 0; }
  .slider { position: absolute; cursor: pointer; inset: 0; background: #80848E; border-radius: 24px; transition: .2s; }
  .slider:before { position: absolute; content: ""; height: 18px; width: 18px; left: 3px; bottom: 3px; background: white; border-radius: 50%; transition: .2s; }
  .switch input:checked + .slider { background: var(--green); }
  .switch input:checked + .slider:before { transform: translateX(18px); }

  .btn { padding: 9px 15px; border: none; border-radius: 6px; font-size: 13px; font-weight: 600; cursor: pointer; background: var(--blurple); color: #fff; transition: background .12s; }
  .btn:hover { background: var(--blurple-hover); }
  .btn.sec { background: #4E5058; color: #fff; }
  .btn.sec:hover { background: #6D6F78; }
  .btn.danger { background: var(--red); color: #fff; }
  .btn-row { display: flex; gap: 8px; flex-wrap: wrap; }
  .sound-card { display: flex; align-items: center; justify-content: space-between; gap: 10px; padding: 12px 14px; background: var(--bg-input); border-radius: 8px; margin-bottom: 8px; }
  .sound-info b { color: #fff; font-size: 14px; }
  .sound-info small { display: block; color: var(--text-muted); margin-top: 2px; font-size: 12px; }
  pre { background: var(--bg-input); border-radius: 8px; padding: 12px; height: 320px; overflow-y: auto; font-size: 12px; color: #DBDEE1; white-space: pre-wrap; margin: 0; line-height: 1.45; }
</style>
</head>
<body>
  <aside class="sidebar">
    <div class="brand">
      <img src="/icon.png" alt="">
      <span>DonateOverlay</span>
    </div>
    <nav class="nav">
      <button class="tab active" onclick="showTab('ui', this)">🎨 Баннер и звук</button>
      <button class="tab" onclick="showTab('goal', this)">🎯 Цель и Топ</button>
      <button class="tab" onclick="showTab('viewers', this); loadViewers();">🪙 Баллы</button>
      <button class="tab" onclick="showTab('pred', this); loadPred();">🎲 Ставки</button>
      <button class="tab" onclick="showTab('chat', this)">💬 Мини-чат</button>
      <button class="tab" onclick="showTab('sounds', this)">🔊 Звуки и GIF</button>
      <button class="tab" onclick="showTab('logs', this)">📜 Логи</button>
      <button class="tab" onclick="showTab('update', this); checkUpd();">🔄 Обновления</button>
    </nav>
    <div class="user-bar">
      <div class="status-pill"><span class="dot" id="statusDot"></span><span id="statusText">Проверка...</span></div>
      <button class="quit-btn" onclick="quitApp()">Выход</button>
    </div>
  </aside>

  <main class="content">
    <div class="panel active" id="tab-ui">
      <h2>Баннер и озвучка</h2>
      <div class="section">
        <div class="row">
          <label>Голос озвучки <span class="val" id="piperBadge" style="font-size:11px;"></span></label>
          <select id="voice" onchange="saveCfg()">
            <option value="google">Google TTS (напрямую с ПК, резерв: Ирина)</option>
            <option value="piper">Piper (оффлайн нейросеть на ПК, резерв: Ирина)</option>
            <option value="irina">Ирина (встроенная в Windows)</option>
          </select>
        </div>
        <div class="row">
          <label>Громкость <span class="val" id="volVal">100%</span></label>
          <input type="range" id="vol" min="0" max="100" value="100" oninput="volVal.textContent=this.value+'%'" onchange="saveCfg()">
        </div>
        <div class="row toggle-row">
          <div><div class="toggle-title">Режим без звука (Мут)</div><div class="toggle-sub">Показывать только текст без аудио</div></div>
          <label class="switch"><input type="checkbox" id="muted" onchange="saveCfg()"><span class="slider"></span></label>
        </div>
      </div>

      <div class="section">
        <div class="row">
          <label>Размер баннера и чата <span class="val" id="scaleVal">100%</span></label>
          <input type="range" id="scale" min="60" max="160" step="5" value="100" oninput="scaleVal.textContent=this.value+'%'" onchange="saveCfg()">
        </div>
        <div class="row">
          <label>Прозрачность баннера доната <span class="val" id="opVal">95%</span></label>
          <input type="range" id="op" min="25" max="100" step="5" value="95" oninput="opVal.textContent=this.value+'%'" onchange="saveCfg()">
        </div>
        <div class="row">
          <label>Тема рамки баннера</label>
          <select id="bannerTheme" onchange="saveCfg()">
            <option value="tiered">По сумме (1000 бирюза, 5000 золото, 10000+ красный)</option>
            <option value="gold">Всегда золото</option>
            <option value="neon">Неоновый фиолетовый</option>
          </select>
        </div>
        <div class="row">
          <label>Время показа доната (минимум) <span class="val" id="donSecVal">5 сек</span></label>
          <input type="range" id="donSec" min="3" max="15" step="1" value="5" oninput="donSecVal.textContent=this.value+' сек'" onchange="saveCfg()">
        </div>
        <div class="row">
          <label>Позиция доната</label>
          <select id="pos" onchange="saveCfg()">
            <option value="top-center">Сверху по центру</option>
            <option value="top-left">Сверху слева</option>
            <option value="top-right">Сверху справа</option>
            <option value="bottom-center">Снизу по центру</option>
          </select>
        </div>
      </div>

      <div class="section">
        <div class="row">
          <label>Кнопка быстрого скипа доната</label>
          <select id="skipKey" onchange="saveCfg()">
            <option value="F8">F8 (1 кнопка)</option>
            <option value="F10">F10 (1 кнопка)</option>
            <option value="F11">F11 (1 кнопка)</option>
            <option value="End">End (1 кнопка)</option>
            <option value="Insert">Insert (1 кнопка)</option>
            <option value="Delete">Delete (1 кнопка)</option>
            <option value="Pause">Pause (1 кнопка)</option>
            <option value="Ctrl+Shift+S">Ctrl + Shift + S</option>
            <option value="none">Выключено</option>
          </select>
        </div>
        <div class="btn-row">
          <button class="btn" onclick="testDonate('1000')">Тест 1000</button>
          <button class="btn" onclick="testDonate('5000')">Тест 5000</button>
          <button class="btn" onclick="testDonate('10000')">Тест 10000</button>
          <button class="btn sec" onclick="testDonate('chat')">Тест чата</button>
          <button class="btn sec" id="skipBtn" onclick="skipDonate()">⏭️ Скип (F8)</button>
        </div>
      </div>
    </div>

    <div class="panel" id="tab-goal">
      <h2>Цель сбора и Топ донатеров</h2>
      <div class="section">
        <div class="row toggle-row">
          <div><div class="toggle-title">Показывать полоску цели поверх игры</div><div class="toggle-sub">По умолчанию выключено</div></div>
          <label class="switch"><input type="checkbox" id="goalEn" onchange="saveCfg()"><span class="slider"></span></label>
        </div>
        <div class="row" style="display:flex;gap:10px;margin-top:12px;">
          <div style="flex:2;">
            <label>Название цели</label>
            <input type="text" id="goalTitle" value="На Аркану" maxlength="40" onchange="saveCfg()">
          </div>
          <div style="flex:1;">
            <label>Сумма цели</label>
            <input type="number" id="goalTarget" value="50000" min="100" onchange="saveCfg()">
          </div>
        </div>
        <div class="row" style="display:flex;align-items:center;justify-content:space-between;gap:10px;">
          <select id="goalPos" onchange="saveCfg()" style="flex:1;">
            <option value="left-top">Полоска: Слева сверху</option>
            <option value="right-top">Полоска: Справа сверху</option>
            <option value="left-bottom">Полоска: Слева снизу</option>
            <option value="right-bottom">Полоска: Справа снизу</option>
          </select>
          <button class="btn danger" onclick="resetGoal()">Сбросить сбор и топ</button>
        </div>
      </div>
      <div class="section">
        <div class="row" style="font-size:15px;font-weight:700;color:#fff;">Собрано за сессию: <span class="val" id="goalCurVal">0</span></div>
        <pre id="topBox" style="height:200px;"></pre>
      </div>
    </div>

    <div class="panel" id="tab-viewers">
      <h2>Баллы зрителей (Discord)</h2>
      <div class="section">
        <div class="row" style="margin-bottom:10px;">
          <label>👑 Аккаунт стримера (куда зачисляются донаты)</label>
          <div style="font-size:12px;color:var(--text-muted);margin-bottom:8px;" id="streamerCurInfo">Не выбран</div>
          <div class="btn-row">
            <select id="streamerSelect" style="flex:1;min-width:180px;"></select>
            <button class="btn" onclick="applyStreamerSelect()">Выбрать</button>
            <button class="btn sec" onclick="setStreamer('', '')">Сбросить</button>
          </div>
          <div style="font-size:11px;color:var(--text-muted);margin-top:6px;">Ничего вводить вручную не нужно — просто зайди на сайт донатов через Discord, и твой ник появится здесь и в списке ниже.</div>
        </div>
      </div>
      <div class="section">
        <div style="font-size:12px;color:var(--text-muted);margin-bottom:10px;">Лимит выдачи: максимум <b>100 ₿</b> одному зрителю раз в <b>5 часов</b>.</div>
        <div class="btn-row" style="margin-bottom:12px;">
          <button class="btn sec" onclick="loadViewers()">Обновить список</button>
        </div>
        <div id="viewersList" style="color:var(--text-muted);font-size:13px;">Загрузка...</div>
      </div>
    </div>

    <div class="panel" id="tab-pred">
      <h2>Ставки за монеты (Predictions)</h2>
      <div class="section">
        <div class="row">
          <label>Вопрос для зрителей</label>
          <input type="text" id="predTitleInput" value="Выиграет эту катку?" maxlength="80">
        </div>
        <div class="btn-row" style="margin-bottom:12px;">
          <button class="btn" onclick="predStart()">Открыть ставку</button>
          <button class="btn sec" onclick="predLock()">Закрыть приём</button>
          <button class="btn sec" onclick="loadPred()">Обновить</button>
        </div>
        <div id="predInfo" style="margin-bottom:12px;font-size:13px;color:var(--text-muted);">Загрузка...</div>
        <div class="btn-row" style="margin-bottom:14px;">
          <button class="btn" style="background:#22c55e;color:#052e16;" onclick="predResolve('yes')">✅ Победа (Да)</button>
          <button class="btn danger" onclick="predResolve('no')">❌ Поражение (Нет)</button>
          <button class="btn sec" onclick="predResolve('cancel')">↩️ Отмена (вернуть)</button>
        </div>
        <table style="width:100%;border-collapse:collapse;font-size:13px;background:var(--bg-input);border-radius:8px;overflow:hidden;">
          <thead>
            <tr style="text-align:left;color:var(--text-muted);border-bottom:1px solid var(--border);">
              <th style="padding:8px 10px;">Зритель</th>
              <th style="padding:8px 10px;">Исход</th>
              <th style="padding:8px 10px;">Поставил</th>
              <th style="padding:8px 10px;">Выигрыш</th>
            </tr>
          </thead>
          <tbody id="predTableBody">
            <tr><td colspan="4" style="padding:10px;color:var(--text-muted);">Пока никто не ставил...</td></tr>
          </tbody>
        </table>
      </div>
      <div class="section">
        <div class="row toggle-row">
          <div><div class="toggle-title">Авто-ставки по Dota 2 GSI</div><div class="toggle-sub">Само открывает ставку на пике и закрывает после падения трона</div></div>
          <label class="switch"><input type="checkbox" id="gsiAuto" onchange="saveCfg()"><span class="slider"></span></label>
        </div>
        <div class="btn-row" style="margin-top:12px;">
          <button class="btn sec" onclick="installGSI()">🎮 Подключить Dota 2 GSI (1 клик)</button>
        </div>
        <div id="gsiStatus" style="margin-top:8px;font-size:12px;color:var(--text-muted);"></div>
      </div>
    </div>

    <div class="panel" id="tab-chat">
      <h2>Мини-чат поверх игры</h2>
      <div class="section">
        <div class="row toggle-row">
          <div><div class="toggle-title">Показывать мини-чат поверх игры</div><div class="toggle-sub">Всплывает по одному сообщению</div></div>
          <label class="switch"><input type="checkbox" id="chatEn" checked onchange="saveCfg()"><span class="slider"></span></label>
        </div>
        <div class="row" style="margin-top:12px;">
          <label>Прозрачность мини-чата <span class="val" id="chatOpVal">85%</span></label>
          <input type="range" id="chatOp" min="25" max="100" step="5" value="85" oninput="chatOpVal.textContent=this.value+'%'" onchange="saveCfg()">
        </div>
        <div class="row">
          <label>Время показа сообщения чата <span class="val" id="chatSecVal">7 сек</span></label>
          <input type="range" id="chatSec" min="2" max="20" step="1" value="7" oninput="chatSecVal.textContent=this.value+' сек'" onchange="saveCfg()">
        </div>
        <div class="row">
          <label>Позиция мини-чата</label>
          <select id="chatPos" onchange="saveCfg()">
            <option value="right-top">Справа сверху</option>
            <option value="left-top">Слева сверху</option>
            <option value="right-bottom">Справа снизу</option>
            <option value="left-bottom">Слева снизу</option>
          </select>
        </div>
      </div>
      <div class="section">
        <pre id="chatBox" style="height:220px;"></pre>
      </div>
    </div>

    <div class="panel" id="tab-sounds">
      <h2>Звуки и GIF-стикеры</h2>
      <div class="section">
        <div class="sound-card"><div class="sound-info"><b>Звук 1 (стандартный)</b><small>Worms — Dobry początek</small></div></div>
        <div class="sound-card"><div class="sound-info"><b>Звук 2 (стандартный)</b><small>Worms — Wielkie dzięki</small></div></div>
        <div class="sound-card" style="margin-bottom:0;"><div class="sound-info"><b>Звук 3 (стандартный)</b><small>Артас — Быть принцем</small></div></div>
      </div>

      <div class="section">
        <div style="font-weight:700;color:#fff;margin-bottom:10px;">Свои звуки (зрители смогут выбирать их на сайте)</div>
        <div class="row" style="display:flex;gap:8px;margin-bottom:10px;">
          <input type="text" id="newSoundLabel" placeholder="Название звука (например: Скример)" maxlength="40" style="flex:2;">
          <input type="file" id="newSoundFile" accept=".mp3,.wav,.aac,.wma" style="display:none" onchange="addCustomSound(this)">
          <button class="btn" onclick="document.getElementById('newSoundFile').click()">➕ Добавить звук</button>
        </div>
        <div id="customSoundsList" style="color:var(--text-muted);font-size:13px;">Загрузка...</div>
      </div>

      <div class="section">
        <div class="sound-card">
          <div class="sound-info"><b>Картинка / GIF (донат до 4999)</b><small id="stlbl-1000">Нет (только текст)</small></div>
          <div class="btn-row">
            <input type="file" id="stfile-1000" accept=".gif,.png,.jpg,.jpeg" style="display:none" onchange="uploadSticker('1000', this)">
            <button class="btn sec" onclick="document.getElementById('stfile-1000').click()">Выбрать GIF/PNG</button>
            <button class="btn sec" onclick="resetSticker('1000')">Убрать</button>
          </div>
        </div>
        <div class="sound-card">
          <div class="sound-info"><b>Картинка / GIF (донат 5000–9999)</b><small id="stlbl-5000">Нет (только текст)</small></div>
          <div class="btn-row">
            <input type="file" id="stfile-5000" accept=".gif,.png,.jpg,.jpeg" style="display:none" onchange="uploadSticker('5000', this)">
            <button class="btn sec" onclick="document.getElementById('stfile-5000').click()">Выбрать GIF/PNG</button>
            <button class="btn sec" onclick="resetSticker('5000')">Убрать</button>
          </div>
        </div>
        <div class="sound-card" style="margin-bottom:0;">
          <div class="sound-info"><b>Картинка / GIF (донат 10000+)</b><small id="stlbl-10000">Нет (только текст)</small></div>
          <div class="btn-row">
            <input type="file" id="stfile-10000" accept=".gif,.png,.jpg,.jpeg" style="display:none" onchange="uploadSticker('10000', this)">
            <button class="btn sec" onclick="document.getElementById('stfile-10000').click()">Выбрать GIF/PNG</button>
            <button class="btn sec" onclick="resetSticker('10000')">Убрать</button>
          </div>
        </div>
      </div>
    </div>

    <div class="panel" id="tab-logs">
      <h2>Логи подключения</h2>
      <div class="section">
        <div style="margin-bottom:10px;font-size:13px;color:var(--text-muted);">Сервер: <span id="srvUrl" style="color:#fff;">-</span></div>
        <div class="row" style="margin-bottom:12px;">
          <label>Ключ синхронизации балансов (SYNC_SECRET)</label>
          <input type="password" id="syncSecret" placeholder="Такой же как SYNC_SECRET на Render (если задан)" onchange="saveCfg()">
        </div>
        <pre id="logsBox"></pre>
      </div>
    </div>

    <div class="panel" id="tab-update">
      <h2>Обновления приложения</h2>
      <div class="section">
        <div class="row"><label>Текущая версия <span class="val" id="curVer">-</span></label></div>
        <div class="row"><label>Последняя на GitHub <span class="val" id="latVer">-</span></label></div>
        <div class="row toggle-row">
          <div><div class="toggle-title">Автообновление (каждые 3 мин)</div><div class="toggle-sub">Ставит обновления тихо, пока не идёт донат</div></div>
          <label class="switch"><input type="checkbox" id="autoUpd" checked onchange="saveCfg()"><span class="slider"></span></label>
        </div>
        <div class="row" style="font-size:13px;color:var(--text-muted);margin-top:10px;" id="updStatus">Нажми «Проверить обновления».</div>
        <pre id="updNotes" style="height:120px;margin-bottom:14px;"></pre>
        <div class="btn-row">
          <button class="btn sec" onclick="checkUpd(true)">Проверить обновления</button>
          <button class="btn" id="updBtn" style="display:none;" onclick="applyUpd()">Обновить и перезапустить</button>
        </div>
      </div>
    </div>
  </main>

<script>
let cfgLoaded = false;
function showTab(id, el) {
  document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
  document.querySelectorAll('.panel').forEach(p => p.classList.remove('active'));
  el.classList.add('active');
  document.getElementById('tab-' + id).classList.add('active');
}

async function refresh() {
  try {
    const r = await fetch('/api/state');
    const d = await r.json();
    document.getElementById('statusDot').className = 'dot ' + (d.connected ? 'ok' : 'err');
    document.getElementById('statusText').textContent = d.connected ? 'Подключено' : 'Нет связи';
    document.getElementById('srvUrl').textContent = d.serverUrl || '-';
    document.getElementById('piperBadge').textContent = d.piperInstalled ? 'Piper установлен' : 'Piper не найден (нужен установщик)';
    if (!cfgLoaded && d.config) {
      document.getElementById('vol').value = d.config.volumePercent;
      document.getElementById('volVal').textContent = d.config.volumePercent + '%';
      document.getElementById('voice').value = d.config.voice || 'server';
      document.getElementById('muted').checked = !!d.config.muted;
      document.getElementById('scale').value = d.config.scalePercent;
      document.getElementById('scaleVal').textContent = d.config.scalePercent + '%';
      document.getElementById('op').value = d.config.opacityPercent;
      document.getElementById('opVal').textContent = d.config.opacityPercent + '%';
      document.getElementById('bannerTheme').value = d.config.bannerTheme || 'tiered';
      document.getElementById('donSec').value = d.config.donateSec || 5;
      document.getElementById('donSecVal').textContent = (d.config.donateSec || 5) + ' сек';
      document.getElementById('pos').value = d.config.position || 'top-center';
      document.getElementById('chatOp').value = d.config.chatOpacityPercent || 85;
      document.getElementById('chatOpVal').textContent = (d.config.chatOpacityPercent || 85) + '%';
      document.getElementById('chatSec').value = d.config.chatSec || 7;
      document.getElementById('chatSecVal').textContent = (d.config.chatSec || 7) + ' сек';
      document.getElementById('chatEn').checked = d.config.chatEnabled !== false;
      document.getElementById('chatPos').value = d.config.chatPosition || 'right-top';
      document.getElementById('skipKey').value = d.config.skipHotkey || 'F8';
      document.getElementById('skipBtn').textContent = '⏭️ Скип (' + (d.config.skipHotkey || 'F8') + ')';
      document.getElementById('autoUpd').checked = d.config.autoUpdate !== false;
      document.getElementById('goalEn').checked = !!d.config.goalEnabled;
      document.getElementById('goalTitle').value = d.config.goalTitle || 'На Аркану';
      document.getElementById('goalTarget').value = d.config.goalTarget || 50000;
      document.getElementById('goalPos').value = d.config.goalPosition || 'left-top';
      document.getElementById('syncSecret').value = d.config.syncSecret || '';
      document.getElementById('gsiAuto').checked = !!d.config.gsiAutoPredict;
      cfgLoaded = true;
    }
    document.getElementById('goalCurVal').textContent = (d.goalCurrent || 0) + ' / ' + (d.config ? (d.config.goalTarget || 50000) : 50000);
    document.getElementById('topBox').textContent = (d.topDonors && d.topDonors.length)
      ? d.topDonors.map((x, i) => (i+1) + '. ' + x.name + ' — ' + x.amount).join('\n')
      : 'Пока донатов не было...';
    for (const t of ['1000','5000','10000']) {
      document.getElementById('stlbl-'+t).textContent = (d.customStickers && d.customStickers[t]) ? ('Файл: ' + d.customStickers[t]) : 'Нет (только текст)';
    }
    loadCustomSoundsUI();
    const box = document.getElementById('logsBox');
    box.textContent = (d.logs || []).join('\n');
    box.scrollTop = box.scrollHeight;
    const cbox = document.getElementById('chatBox');
    cbox.textContent = (d.chat || []).map(m => m.name + ': ' + m.message).join('\n') || 'Пока сообщений нет...';
    cbox.scrollTop = cbox.scrollHeight;
  } catch (_) {}
}

async function saveCfg() {
  await fetch('/api/config', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({
      volumePercent: parseInt(document.getElementById('vol').value),
      voice: document.getElementById('voice').value,
      muted: document.getElementById('muted').checked,
      scalePercent: parseInt(document.getElementById('scale').value),
      opacityPercent: parseInt(document.getElementById('op').value),
      bannerTheme: document.getElementById('bannerTheme').value,
      donateSec: parseInt(document.getElementById('donSec').value),
      position: document.getElementById('pos').value,
      chatOpacityPercent: parseInt(document.getElementById('chatOp').value),
      chatSec: parseInt(document.getElementById('chatSec').value),
      chatEnabled: document.getElementById('chatEn').checked,
      chatPosition: document.getElementById('chatPos').value,
      skipHotkey: document.getElementById('skipKey').value,
      autoUpdate: document.getElementById('autoUpd').checked,
      goalEnabled: document.getElementById('goalEn').checked,
      goalTitle: document.getElementById('goalTitle').value,
      goalTarget: parseInt(document.getElementById('goalTarget').value) || 50000,
      goalPosition: document.getElementById('goalPos').value,
      syncSecret: document.getElementById('syncSecret').value.trim(),
      gsiAutoPredict: document.getElementById('gsiAuto').checked
    })
  });
  document.getElementById('skipBtn').textContent = '⏭️ Скип (' + document.getElementById('skipKey').value + ')';
}

async function resetGoal() {
  await fetch('/api/goal/reset', {method: 'POST'});
  refresh();
}

async function testDonate(tier) {
  await fetch('/api/test?tier=' + tier, {method: 'POST'});
}

async function loadPred() {
  const el = document.getElementById('predInfo');
  const tbody = document.getElementById('predTableBody');
  try {
    const r = await fetch('/api/pred/status');
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    const st = {none:'Нет активной ставки', open:'🟢 Приём открыт', locked:'🔒 Идёт матч', resolved:'🏁 Завершено', cancelled:'↩️ Отменено'};
    el.textContent = (st[d.status] || d.status) + ' | ' + (d.title || '-') + ' | ДА: ' + (d.yesPool || 0) + ' ₿ (' + (d.yesCount || 0) + ') / НЕТ: ' + (d.noPool || 0) + ' ₿ (' + (d.noCount || 0) + ')';
    const bets = d.bets || [];
    if (!bets.length) {
      tbody.innerHTML = '<tr><td colspan="4" style="padding:10px;color:var(--text-muted);">Пока никто не ставил...</td></tr>';
      return;
    }
    const totPool = (d.yesPool || 0) + (d.noPool || 0);
    tbody.innerHTML = '';
    for (const b of bets) {
      const tr = document.createElement('tr');
      tr.style.borderBottom = '1px solid var(--border)';
      const td1 = document.createElement('td');
      td1.style.padding = '8px 10px';
      td1.textContent = b.name || 'Зритель';
      const td2 = document.createElement('td');
      td2.style.padding = '8px 10px';
      td2.textContent = b.side === 'yes' ? '✅ ДА' : '❌ НЕТ';
      const td3 = document.createElement('td');
      td3.style.padding = '8px 10px';
      td3.textContent = b.amount + ' ₿';
      const td4 = document.createElement('td');
      td4.style.padding = '8px 10px';
      if (d.status === 'resolved') {
        td4.textContent = b.payout > 0 ? ('🏆 ' + b.payout + ' ₿') : '0 ₿';
        td4.style.color = b.payout > 0 ? '#4ade80' : '#949BA4';
      } else if (d.status === 'cancelled') {
        td4.textContent = '↩️ ' + b.amount + ' ₿';
      } else {
        const sidePool = b.side === 'yes' ? (d.yesPool || 0) : (d.noPool || 0);
        const minWin = Math.floor((b.amount * 3 + 1) / 2);
        const est = Math.max(minWin, (sidePool > 0 && totPool > 0) ? Math.floor((b.amount * totPool) / sidePool) : minWin);
        td4.textContent = '⏳ ~' + est + ' ₿';
      }
      tr.appendChild(td1);
      tr.appendChild(td2);
      tr.appendChild(td3);
      tr.appendChild(td4);
      tbody.appendChild(tr);
    }
  } catch (e) {
    el.textContent = 'Ошибка: ' + e.message;
  }
}

async function predStart() {
  const title = document.getElementById('predTitleInput').value.trim() || 'Выиграет эту катку?';
  const r = await fetch('/api/pred/start', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({title})});
  if (!r.ok) alert(await r.text());
  loadPred();
}

async function predLock() {
  const r = await fetch('/api/pred/lock', {method:'POST'});
  if (!r.ok) alert(await r.text());
  loadPred();
}

async function predResolve(winner) {
  const r = await fetch('/api/pred/resolve', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({winner})});
  if (!r.ok) alert(await r.text());
  loadPred();
}

async function installGSI() {
  const st = document.getElementById('gsiStatus');
  st.textContent = 'Ищу папку Dota 2...';
  const r = await fetch('/api/gsi/install', {method:'POST'});
  if (!r.ok) {
    st.textContent = '❌ ' + await r.text();
    return;
  }
  const d = await r.json();
  st.textContent = '✅ Установлено: ' + d.path + ' (перезапусти Dota 2, если она сейчас открыта)';
}

async function loadViewers() {
  const box = document.getElementById('viewersList');
  try {
    const r = await fetch('/api/viewers', {cache: 'no-store'});
    const d = await r.json();
    const list = d.viewers || [];
    const streamerId = (d.streamerDiscordId || '').trim();
    const curEl = document.getElementById('streamerCurInfo');
    const sel = document.getElementById('streamerSelect');
    if (sel) {
      sel.innerHTML = '';
      const defOpt = document.createElement('option');
      defOpt.value = '';
      defOpt.textContent = list.length ? '— Выбери ник из списка —' : '— Пока никто не заходил через Discord —';
      sel.appendChild(defOpt);
      for (const v of list) {
        const opt = document.createElement('option');
        opt.value = v.id;
        opt.textContent = (v.name || 'Зритель') + ' (' + v.coins + ' ₿)';
        sel.appendChild(opt);
      }
      if (streamerId && !list.some(x => x.id === streamerId)) {
        const customOpt = document.createElement('option');
        customOpt.value = streamerId;
        customOpt.textContent = 'ID: ' + streamerId;
        sel.appendChild(customOpt);
      }
      sel.value = streamerId;
    }
    if (curEl) {
      if (streamerId) {
        const match = list.find(x => x.id === streamerId);
        curEl.textContent = 'Выбран: ' + (match ? match.name : streamerId);
        curEl.style.color = '#4ade80';
      } else {
        curEl.textContent = 'Не выбран (выбери ник в списке или нажми «👑 Стример» у карточки ниже)';
        curEl.style.color = '';
      }
    }
    if (!list.length) {
      box.textContent = d.error ? ('⚠️ ' + d.error) : 'Пока нет зрителей (список обновится после входа зрителей через Discord).';
      return;
    }
    box.innerHTML = '';
    for (const v of list) {
      const card = document.createElement('div');
      card.className = 'sound-card';
      const info = document.createElement('div');
      info.className = 'sound-info';
      const b = document.createElement('b');
      b.textContent = (v.name || 'Зритель') + ' — ' + v.coins + ' ₿';
      const sm = document.createElement('small');
      sm.textContent = 'Discord ID: ' + v.id;
      info.appendChild(b);
      info.appendChild(sm);
      const ctrl = document.createElement('div');
      ctrl.className = 'btn-row';
      const inp = document.createElement('input');
      inp.type = 'number';
      inp.min = '1';
      inp.max = '100';
      inp.value = '100';
      inp.style.width = '88px';
      const btnAdd = document.createElement('button');
      btnAdd.className = 'btn';
      btnAdd.textContent = 'Закинуть';
      btnAdd.onclick = () => {
        const val = parseInt(inp.value, 10) || 0;
        if (val < 1 || val > 100) { alert('Можно закинуть от 1 до 100 ₿ за раз'); return; }
        grantCoins(v.id, val);
      };
      const btn100 = document.createElement('button');
      btn100.className = 'btn sec';
      btn100.textContent = '+100';
      btn100.onclick = () => grantCoins(v.id, 100);
      const btnStr = document.createElement('button');
      const isStr = streamerId && v.id === streamerId;
      btnStr.className = isStr ? 'btn' : 'btn sec';
      if (isStr) {
        btnStr.style.background = '#22c55e';
        btnStr.style.color = '#052e16';
      }
      btnStr.textContent = isStr ? '👑 Стример ✓' : '👑 Стример';
      btnStr.title = 'Зачислять все донаты на этот аккаунт';
      btnStr.onclick = () => setStreamer(v.id, v.name);
      ctrl.appendChild(inp);
      ctrl.appendChild(btnAdd);
      ctrl.appendChild(btn100);
      ctrl.appendChild(btnStr);
      card.appendChild(info);
      card.appendChild(ctrl);
      box.appendChild(card);
    }
  } catch (e) {
    box.textContent = 'Ошибка загрузки: ' + e;
  }
}

function applyStreamerSelect() {
  const sel = document.getElementById('streamerSelect');
  if (!sel || !sel.value) { alert('Выбери ник из списка'); return; }
  const label = sel.options[sel.selectedIndex] ? sel.options[sel.selectedIndex].textContent : sel.value;
  setStreamer(sel.value, label);
}

async function setStreamer(id, name) {
  const r = await fetch('/api/viewers/set-streamer', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({id})
  });
  if (!r.ok) {
    alert('Ошибка: ' + await r.text());
    return;
  }
  loadViewers();
  if (id) {
    alert('✅ Теперь все донаты будут падать на баланс ' + (name || id) + '!');
  } else {
    alert('Аккаунт стримера сброшен.');
  }
}

async function grantCoins(id, delta) {
  if (!delta) return;
  const r = await fetch('/api/viewers/grant', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({id, delta})
  });
  if (!r.ok) {
    alert('Ошибка: ' + await r.text());
    return;
  }
  loadViewers();
}

async function skipDonate() {
  await fetch('/api/skip', {method: 'POST'});
}

async function loadCustomSoundsUI() {
  const box = document.getElementById('customSoundsList');
  try {
    const r = await fetch('/api/custom-sounds');
    const d = await r.json();
    const list = d.sounds || [];
    if (!list.length) {
      box.textContent = 'Своих звуков пока нет — добавь выше.';
      return;
    }
    box.innerHTML = '';
    for (const s of list) {
      const card = document.createElement('div');
      card.className = 'sound-card';
      const info = document.createElement('div');
      info.className = 'sound-info';
      const b = document.createElement('b');
      b.textContent = s.label;
      const sm = document.createElement('small');
      sm.textContent = s.file;
      info.appendChild(b);
      info.appendChild(sm);
      const btn = document.createElement('button');
      btn.className = 'btn danger';
      btn.textContent = 'Удалить';
      btn.onclick = () => deleteCustomSound(s.key);
      card.appendChild(info);
      card.appendChild(btn);
      box.appendChild(card);
    }
  } catch (_) {}
}

async function addCustomSound(input) {
  if (!input.files || !input.files[0]) return;
  const fd = new FormData();
  fd.append('label', document.getElementById('newSoundLabel').value.trim());
  fd.append('file', input.files[0]);
  const r = await fetch('/api/custom-sounds', {method: 'POST', body: fd});
  input.value = '';
  if (!r.ok) {
    alert(await r.text());
    return;
  }
  document.getElementById('newSoundLabel').value = '';
  loadCustomSoundsUI();
}

async function deleteCustomSound(key) {
  await fetch('/api/custom-sounds?key=' + encodeURIComponent(key), {method: 'DELETE'});
  loadCustomSoundsUI();
}

async function uploadSound(tier, input) {
  if (!input.files || !input.files[0]) return;
  const fd = new FormData();
  fd.append('file', input.files[0]);
  await fetch('/api/upload-sound?tier=' + tier, {method: 'POST', body: fd});
  input.value = '';
  refresh();
}

async function resetSound(tier) {
  await fetch('/api/upload-sound?tier=' + tier, {method: 'DELETE'});
  refresh();
}

async function uploadSticker(tier, input) {
  if (!input.files || !input.files[0]) return;
  const fd = new FormData();
  fd.append('file', input.files[0]);
  await fetch('/api/upload-sticker?tier=' + tier, {method: 'POST', body: fd});
  input.value = '';
  refresh();
}

async function resetSticker(tier) {
  await fetch('/api/upload-sticker?tier=' + tier, {method: 'DELETE'});
  refresh();
}

async function checkUpd(force) {
  const st = document.getElementById('updStatus');
  const btn = document.getElementById('updBtn');
  st.textContent = 'Проверяю GitHub Releases...';
  try {
    const r = await fetch('/api/update/check' + (force ? '?force=1' : ''), {cache: 'no-store'});
    const u = await r.json();
    document.getElementById('curVer').textContent = u.currentVersion || 'dev';
    document.getElementById('latVer').textContent = u.latestCommit || '-';
    document.getElementById('updNotes').textContent = u.notes || '';
    if (u.error) {
      st.textContent = '❌ ' + u.error;
      btn.style.display = 'none';
    } else if (u.hasUpdate) {
      st.textContent = '🔥 Доступно обновление!';
      btn.style.display = 'inline-block';
    } else {
      st.textContent = '✅ У тебя последняя версия!';
      btn.style.display = 'none';
    }
  } catch (e) {
    st.textContent = '❌ Ошибка проверки: ' + e;
  }
}

async function applyUpd() {
  const st = document.getElementById('updStatus');
  const btn = document.getElementById('updBtn');
  btn.disabled = true;
  st.textContent = '⏳ Скачиваю обновление и перезапускаю...';
  try {
    const r = await fetch('/api/update/apply', {method: 'POST'});
    if (!r.ok) throw new Error(await r.text());
    setTimeout(() => location.reload(), 2500);
  } catch (e) {
    st.textContent = '❌ Ошибка: ' + e.message;
    btn.disabled = false;
  }
}

async function quitApp() {
  await fetch('/api/quit', {method: 'POST'}).catch(() => {});
  window.close();
}

refresh();
setInterval(refresh, 2000);
</script>
</body>
</html>`
