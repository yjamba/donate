//go:build windows

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Compile-time configurable defaults via -ldflags
var (
	DefaultServerURL = "http://localhost:3000"
	GistID           = ""
)

type DonateEvent struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Amount     string `json:"amount"`
	Message    string `json:"message"`
	AudioURL   string `json:"audioUrl"`
	DurationMs int    `json:"durationMs"`
}

const (
	WS_POPUP = 0x80000000

	WS_EX_TOPMOST     = 0x00000008
	WS_EX_TRANSPARENT = 0x00000020
	WS_EX_TOOLWINDOW  = 0x00000080
	WS_EX_LAYERED     = 0x00080000
	WS_EX_NOACTIVATE  = 0x08000000

	LWA_COLORKEY = 0x00000001

	SW_HIDE           = 0
	SW_SHOWNOACTIVATE = 4

	WM_DESTROY  = 0x0002
	WM_PAINT    = 0x000F
	WM_APP      = 0x8000
	WM_APP_SHOW = WM_APP + 1
	WM_APP_HIDE = WM_APP + 2

	SM_CXSCREEN = 0

	TRANSPARENT = 1
	DT_CENTER   = 0x00000001
	DT_WORDBREAK = 0x00000010
	DT_NOPREFIX = 0x00000800

	FW_BOLD = 700
	FW_NORMAL = 400
	DEFAULT_CHARSET = 1

	SND_ASYNC     = 0x0001
	SND_NODEFAULT = 0x0002
	SND_FILENAME  = 0x00020000
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")

	procGetSystemMetrics         = user32.NewProc("GetSystemMetrics")
	procRegisterClassExW         = user32.NewProc("RegisterClassExW")
	procCreateWindowExW          = user32.NewProc("CreateWindowExW")
	procDefWindowProcW           = user32.NewProc("DefWindowProcW")
	procShowWindow               = user32.NewProc("ShowWindow")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procUpdateWindow             = user32.NewProc("UpdateWindow")
	procInvalidateRect           = user32.NewProc("InvalidateRect")
	procFillRect                 = user32.NewProc("FillRect")
	procSetLayeredWindowAttrs    = user32.NewProc("SetLayeredWindowAttributes")
	procBeginPaint               = user32.NewProc("BeginPaint")
	procEndPaint                 = user32.NewProc("EndPaint")
	procGetMessageW              = user32.NewProc("GetMessageW")
	procTranslateMessage         = user32.NewProc("TranslateMessage")
	procDispatchMessageW         = user32.NewProc("DispatchMessageW")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procPostQuitMessage          = user32.NewProc("PostQuitMessage")
	procDrawTextW                = user32.NewProc("DrawTextW")

	procCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	procCreatePen        = gdi32.NewProc("CreatePen")
	procSelectObject     = gdi32.NewProc("SelectObject")
	procDeleteObject     = gdi32.NewProc("DeleteObject")
	procRoundRect        = gdi32.NewProc("RoundRect")
	procSetBkMode        = gdi32.NewProc("SetBkMode")
	procSetTextColor     = gdi32.NewProc("SetTextColor")
	procCreateFontW      = gdi32.NewProc("CreateFontW")

	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procCreateMutexW     = kernel32.NewProc("CreateMutexW")
	procGetLastError     = kernel32.NewProc("GetLastError")
	procPlaySoundW       = winmm.NewProc("PlaySoundW")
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

const (
	winW = 640
	winH = 190
	// Color key: RGB(1, 1, 1) -> 0x00010101
	colorKey = 0x00010101
)

var (
	stateMu    sync.Mutex
	curHeader  string
	curMessage string
	mainHwnd   uintptr
)

func utf16Ptr(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func wndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case WM_APP_SHOW:
		procInvalidateRect.Call(hwnd, 0, 1)
		// HWND_TOPMOST = ^uintptr(0) (-1), SWP_NOMOVE|SWP_NOSIZE|SWP_NOACTIVATE|SWP_SHOWWINDOW = 0x0053
		procSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, 0x0053)
		procShowWindow.Call(hwnd, SW_SHOWNOACTIVATE)
		procUpdateWindow.Call(hwnd)
		return 0
	case WM_APP_HIDE:
		procShowWindow.Call(hwnd, SW_HIDE)
		return 0
	case WM_PAINT:
		var ps PAINTSTRUCT
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

		// Fill entire window with transparent colorkey
		bgBrush, _, _ := procCreateSolidBrush.Call(colorKey)
		fullRect := RECT{Left: 0, Top: 0, Right: winW, Bottom: winH}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&fullRect)), bgBrush)

		// Draw dark card with gold border: BGR(30, 20, 20) = 0x001E1414, gold = BGR(102, 209, 255) = 0x0066D1FF
		cardBrush, _, _ := procCreateSolidBrush.Call(0x001E1414)
		goldPen, _, _ := procCreatePen.Call(0 /* PS_SOLID */, 3, 0x0066D1FF)
		oldBrush, _, _ := procSelectObject.Call(hdc, cardBrush)
		oldPen, _, _ := procSelectObject.Call(hdc, goldPen)
		procRoundRect.Call(hdc, 6, 6, winW-6, winH-6, 22, 22)

		procSetBkMode.Call(hdc, TRANSPARENT)

		stateMu.Lock()
		hdr := curHeader
		body := curMessage
		stateMu.Unlock()

		// Header font (gold)
		hdrFont, _, _ := procCreateFontW.Call(
			28, 0, 0, 0, FW_BOLD, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		oldFont, _, _ := procSelectObject.Call(hdc, hdrFont)
		procSetTextColor.Call(hdc, 0x0066D1FF) // Gold
		hdrRect := RECT{Left: 24, Top: 22, Right: winW - 24, Bottom: 62}
		hdrUTF16 := syscall.StringToUTF16(hdr)
		procDrawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(&hdrUTF16[0])),
			uintptr(len(hdrUTF16)-1),
			uintptr(unsafe.Pointer(&hdrRect)),
			DT_CENTER|DT_NOPREFIX,
		)

		// Message font (white)
		msgFont, _, _ := procCreateFontW.Call(
			22, 0, 0, 0, FW_NORMAL, 0, 0, 0, DEFAULT_CHARSET, 0, 0, 0, 0,
			uintptr(unsafe.Pointer(utf16Ptr("Segoe UI"))),
		)
		procSelectObject.Call(hdc, msgFont)
		procSetTextColor.Call(hdc, 0x00FFFFFF) // White
		msgRect := RECT{Left: 28, Top: 68, Right: winW - 28, Bottom: winH - 20}
		msgUTF16 := syscall.StringToUTF16(body)
		procDrawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(&msgUTF16[0])),
			uintptr(len(msgUTF16)-1),
			uintptr(unsafe.Pointer(&msgRect)),
			DT_CENTER|DT_WORDBREAK|DT_NOPREFIX,
		)

		// Cleanup GDI objects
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

	exePath, _ := os.Executable()
	exeDir := filepath.Dir(exePath)

	if data, err := os.ReadFile(filepath.Join(exeDir, "server.txt")); err == nil {
		s := strings.TrimSpace(string(data))
		if s != "" {
			return strings.TrimRight(s, "/")
		}
	}

	gist := GistID
	if gist == "" {
		if data, err := os.ReadFile(filepath.Join(exeDir, "gist.txt")); err == nil {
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

	// 1. Try GitHub API first (instant updates, no CDN cache)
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

	// 2. Fallback to raw CDN URL (no 60/hr rate limit)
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

func playWavAsync(path string) {
	if path == "" {
		return
	}
	p := utf16Ptr(path)
	procPlaySoundW.Call(uintptr(unsafe.Pointer(p)), 0, SND_FILENAME|SND_ASYNC|SND_NODEFAULT)
}

func stopWav() {
	procPlaySoundW.Call(0, 0, 0)
}

func workerLoop(flagServer string, queue chan DonateEvent) {
	// Background player goroutine
	go func() {
		for ev := range queue {
			baseURL := resolveServerURL(flagServer, false)
			wavPath, err := downloadAudio(baseURL, ev.AudioURL, ev.ID)
			if err != nil {
				log.Printf("Download audio error: %v", err)
			}

			stateMu.Lock()
			curHeader = fmt.Sprintf("%s — %s", ev.Name, ev.Amount)
			curMessage = ev.Message
			stateMu.Unlock()

			if mainHwnd != 0 {
				procPostMessageW.Call(mainHwnd, WM_APP_SHOW, 0, 0)
			}
			if wavPath != "" {
				playWavAsync(wavPath)
			}

			dur := time.Duration(ev.DurationMs) * time.Millisecond
			if dur < 5*time.Second {
				dur = 6 * time.Second
			}
			time.Sleep(dur)

			if mainHwnd != 0 {
				procPostMessageW.Call(mainHwnd, WM_APP_HIDE, 0, 0)
			}
			stopWav()
			if wavPath != "" {
				_ = os.Remove(wavPath)
			}
		}
	}()

	// Long-polling loop (reliable without SSE buffering)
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
			time.Sleep(3 * time.Second)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			log.Printf("Server returned %d (%s)", resp.StatusCode, baseURL)
			resp.Body.Close()
			connectedURL = ""
			forceRefresh = true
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
			time.Sleep(3 * time.Second)
			continue
		}

		if connectedURL != baseURL {
			log.Printf("✅ Подключено к %s! Жду донаты...", baseURL)
			connectedURL = baseURL
		}

		if payload.Seq > lastSeq {
			lastSeq = payload.Seq
		}
		for _, ev := range payload.Events {
			log.Printf("💸 Прилетел донат: %s (%s): %s", ev.Name, ev.Amount, ev.Message)
			queue <- ev
		}
	}
}

func main() {
	runtime.LockOSThread()

	flagServer := flag.String("server", "", "Override server URL")
	flag.Parse()

	// Single instance check
	procCreateMutexW.Call(0, 1, uintptr(unsafe.Pointer(utf16Ptr("DonateOverlaySingleInstanceMutex"))))
	if lastErr, _, _ := procGetLastError.Call(); lastErr == 183 /* ERROR_ALREADY_EXISTS */ {
		fmt.Println("DonateOverlay уже запущен! Закрой старое окно в диспетчере задач или используй его.")
		time.Sleep(3 * time.Second)
		return
	}

	// Log to both console and temp file
	logFile, err := os.OpenFile(filepath.Join(os.TempDir(), "DonateOverlay.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		log.SetOutput(io.MultiWriter(os.Stdout, logFile))
		defer logFile.Close()
	}

	log.Println("=== DonateOverlay запускается ===")
	log.Println("Сверни это окно (НЕ закрывай), чтобы оверлей работал в фоне.")

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className := utf16Ptr("DonateOverlayWindowClass")

	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     hInst,
		LpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	screenW, _, _ := procGetSystemMetrics.Call(SM_CXSCREEN)
	posX := (int32(screenW) - winW) / 2
	posY := int32(28)

	exStyle := uintptr(WS_EX_TOPMOST | WS_EX_LAYERED | WS_EX_TRANSPARENT | WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE)
	hwnd, _, err := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("DonateOverlay"))),
		WS_POPUP,
		uintptr(posX), uintptr(posY), winW, winH,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		log.Fatalf("CreateWindowExW failed: %v", err)
	}
	mainHwnd = hwnd

	procSetLayeredWindowAttrs.Call(hwnd, colorKey, 0, LWA_COLORKEY)
	procShowWindow.Call(hwnd, SW_HIDE)

	queue := make(chan DonateEvent, 32)
	queue <- DonateEvent{
		ID:         "startup",
		Name:       "DonateOverlay",
		Amount:     "Готов!",
		Message:    "Оверлей запущен. Если видишь это поверх игры — всё работает!",
		DurationMs: 3500,
	}
	go workerLoop(*flagServer, queue)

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
