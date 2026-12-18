package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type DonateRequest struct {
	Name    string `json:"name"`
	Amount  string `json:"amount"`
	Message string `json:"message"`
	Sound   string `json:"sound"`
	Pin     string `json:"pin"`
}

type SoundItem struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	WavPath   string `json:"-"`
	MinAmount int    `json:"minAmount"`
}

type DonateEvent struct {
	Seq        int64  `json:"seq"`
	Type       string `json:"type"` // "donate" or "chat"
	ID         string `json:"id"`
	Name       string `json:"name"`
	Amount     string `json:"amount"`
	Message    string `json:"message"`
	SoundKey   string `json:"soundKey"`
	AudioURL   string `json:"audioUrl"`
	DurationMs int    `json:"durationMs"`
}

type Broker struct {
	mu      sync.Mutex
	clients map[chan string]struct{}
	history []DonateEvent
	seq     int64
	notify  chan struct{}
}

func NewBroker() *Broker {
	return &Broker{
		clients: make(map[chan string]struct{}),
		seq:     time.Now().Unix(),
		notify:  make(chan struct{}),
	}
}

func (b *Broker) Subscribe() chan string {
	ch := make(chan string, 16)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *Broker) Unsubscribe(ch chan string) {
	b.mu.Lock()
	delete(b.clients, ch)
	close(ch)
	b.mu.Unlock()
}

func (b *Broker) Publish(ev DonateEvent) int64 {
	b.mu.Lock()
	b.seq++
	ev.Seq = b.seq
	b.history = append(b.history, ev)
	if len(b.history) > 50 {
		b.history = b.history[len(b.history)-50:]
	}
	close(b.notify)
	b.notify = make(chan struct{})
	data, _ := json.Marshal(ev)
	payload := string(data)
	for ch := range b.clients {
		select {
		case ch <- payload:
		default:
		}
	}
	b.mu.Unlock()
	return ev.Seq
}

func (b *Broker) Poll(since int64) (int64, []DonateEvent, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []DonateEvent
	for _, ev := range b.history {
		if ev.Seq > since {
			out = append(out, ev)
		}
	}
	return b.seq, out, b.notify
}

var (
	audioDir string
	voice    string
	sounds   []SoundItem
	soundMap = make(map[string]SoundItem)
	numRe    = regexp.MustCompile(`\d+`)

	clientLogsMu sync.Mutex
	clientLogs   []string

	donateCooldownMu sync.Mutex
	lastDonateByIP   = make(map[string]time.Time)
)

func convertToWav(srcPath, key string) string {
	out := filepath.Join(audioDir, "preset_"+key+".wav")
	cmd := exec.Command("ffmpeg", "-y", "-i", srcPath, "-ar", "22050", "-ac", "1", "-c:a", "pcm_s16le", out)
	if output, err := cmd.CombinedOutput(); err != nil {
		log.Printf("Failed to convert %s: %v\n%s", srcPath, err, string(output))
		return ""
	}
	return out
}

func loadSounds(baseDir string) {
	candidates := []struct {
		key       string
		label     string
		path      string
		minAmount int
	}{
		{"worms_start", "Worms — Dobry początek (от 1000)", filepath.Join(baseDir, "worms-dobry-poczatek.mp3"), 1000},
		{"worms_thanks", "Worms — Wielkie dzięki (от 5000)", filepath.Join(baseDir, "wielkie-dzieki-worms.mp3"), 5000},
		{"artas", "Артас — Быть принцем (от 10000)", filepath.Join(baseDir, "artas_-_byt_princem_ne_tak_uzh_legko.mp3"), 10000},
	}

	// Also scan baseDir/sounds/ if it exists and baseDir isn't already sounds/
	soundsDir := filepath.Join(baseDir, "sounds")
	if filepath.Base(baseDir) != "sounds" {
		if entries, err := os.ReadDir(soundsDir); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if name == "worms-dobry-poczatek.mp3" || name == "wielkie-dzieki-worms.mp3" || name == "artas_-_byt_princem_ne_tak_uzh_legko.mp3" {
					continue
				}
				ext := strings.ToLower(filepath.Ext(name))
				if ext != ".mp3" && ext != ".aac" && ext != ".wav" && ext != ".ogg" {
					continue
				}
				base := strings.TrimSuffix(name, ext)
				minAmt := 0
				if m := numRe.FindString(base); m != "" {
					minAmt, _ = strconv.Atoi(m)
				}
				candidates = append(candidates, struct {
					key       string
					label     string
					path      string
					minAmount int
				}{
					key:       "custom_" + base,
					label:     name,
					path:      filepath.Join(soundsDir, name),
					minAmount: minAmt,
				})
			}
		}
	}

	for _, c := range candidates {
		if _, err := os.Stat(c.path); err != nil {
			continue
		}
		wav := convertToWav(c.path, c.key)
		if wav == "" {
			continue
		}
		item := SoundItem{Key: c.key, Label: c.label, WavPath: wav, MinAmount: c.minAmount}
		sounds = append(sounds, item)
		soundMap[c.key] = item
		log.Printf("Loaded sound [%s] minAmount=%d -> %s", c.key, c.minAmount, wav)
	}

	sort.Slice(sounds, func(i, j int) bool {
		return sounds[i].MinAmount < sounds[j].MinAmount
	})
}

func pickSoundKey(soundKey, amountStr string) string {
	if soundKey == "none" {
		return "none"
	}
	if soundKey != "" && soundKey != "auto" {
		if _, ok := soundMap[soundKey]; ok {
			return soundKey
		}
	}
	cleaned := strings.ReplaceAll(amountStr, " ", "")
	amt := 0
	if m := numRe.FindString(cleaned); m != "" {
		amt, _ = strconv.Atoi(m)
	}
	var chosen SoundItem
	found := false
	for _, s := range sounds {
		if s.MinAmount <= amt {
			chosen = s
			found = true
		}
	}
	if !found && len(sounds) > 0 {
		chosen = sounds[0]
		found = true
	}
	if found {
		return chosen.Key
	}
	return "none"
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

func fetchGoogleTTS(id, text string) (string, error) {
	chunks := splitTextRunes(text, 180)
	var partFiles []string
	for i, ch := range chunks {
		part := filepath.Join(audioDir, fmt.Sprintf("%s_gtts_%d.mp3", id, i))
		gttsURL := "https://translate.google.com/translate_tts?ie=UTF-8&client=tw-ob&tl=ru&q=" + url.QueryEscape(ch)
		if out, err := exec.Command("curl", "-fsSL", "-A", "Mozilla/5.0", gttsURL, "-o", part).CombinedOutput(); err != nil {
			for _, p := range partFiles {
				_ = os.Remove(p)
			}
			return "", fmt.Errorf("curl gtts: %v (%s)", err, string(out))
		}
		partFiles = append(partFiles, part)
	}
	if len(partFiles) == 1 {
		return partFiles[0], nil
	}
	// Concatenate multiple mp3 chunks via ffmpeg concat demuxer
	listFile := filepath.Join(audioDir, id+"_parts.txt")
	var sb strings.Builder
	for _, p := range partFiles {
		sb.WriteString("file '" + p + "'\n")
	}
	_ = os.WriteFile(listFile, []byte(sb.String()), 0644)
	outMp3 := filepath.Join(audioDir, id+"_gtts_all.mp3")
	cmd := exec.Command("ffmpeg", "-y", "-f", "concat", "-safe", "0", "-i", listFile, "-c", "copy", outMp3)
	out, err := cmd.CombinedOutput()
	_ = os.Remove(listFile)
	for _, p := range partFiles {
		_ = os.Remove(p)
	}
	if err != nil {
		return "", fmt.Errorf("ffmpeg gtts concat: %v (%s)", err, string(out))
	}
	return outMp3, nil
}

func buildDonationAudioWithVoice(id, text, voiceMode string) (string, int, error) {
	ttsAiff := filepath.Join(audioDir, id+"_tts.aiff")
	ttsEdge := filepath.Join(audioDir, id+"_edge.mp3")
	ttsEspeak := filepath.Join(audioDir, id+"_espeak.wav")
	finalWav := filepath.Join(audioDir, id+".wav")

	defer os.Remove(ttsAiff)
	defer os.Remove(ttsEdge)
	defer os.Remove(ttsEspeak)

	var srcForConv string
	if voiceMode == "svetlana" {
		edgeCmd := exec.Command("edge-tts", "--voice", "ru-RU-SvetlanaNeural", "--text", text, "--write-media", ttsEdge)
		if out, err := edgeCmd.CombinedOutput(); err == nil {
			srcForConv = ttsEdge
		} else {
			log.Printf("edge-tts failed, falling back: %v (%s)", err, string(out))
		}
	}

	if srcForConv == "" {
		if _, err := exec.LookPath("say"); err == nil {
			// macOS: fast local built-in 'say'
			sayCmd := exec.Command("say", "-v", voice, "-o", ttsAiff, text)
			if out, err := sayCmd.CombinedOutput(); err != nil {
				return "", 0, fmt.Errorf("say failed: %v (%s)", err, string(out))
			}
			srcForConv = ttsAiff
		} else {
			// Linux / Render: Google TTS (chunked <=180 chars) -> fallback to built-in espeak-ng (~5MB)
			if gttsFile, gErr := fetchGoogleTTS(id, text); gErr == nil {
				defer os.Remove(gttsFile)
				srcForConv = gttsFile
			} else {
				log.Printf("gtts failed, using espeak-ng fallback: %v", gErr)
				esCmd := exec.Command("espeak-ng", "-v", "ru", "-w", ttsEspeak, text)
				if eOut, eErr := esCmd.CombinedOutput(); eErr == nil {
					srcForConv = ttsEspeak
				} else {
					return "", 0, fmt.Errorf("all tts failed: %v (%s)", eErr, string(eOut))
				}
			}
		}
	}

	// Convert TTS audio directly to 22050Hz mono 16-bit PCM WAV
	convCmd := exec.Command("ffmpeg", "-y", "-i", srcForConv, "-ar", "22050", "-ac", "1", "-c:a", "pcm_s16le", finalWav)
	if out, err := convCmd.CombinedOutput(); err != nil {
		return "", 0, fmt.Errorf("ffmpeg tts convert failed: %v (%s)", err, string(out))
	}

	// Estimate duration from PCM WAV size: 22050 samples/sec * 2 bytes/sample = 44100 bytes/sec
	info, err := os.Stat(finalWav)
	durationMs := 6000
	if err == nil && info.Size() > 44 {
		pcmBytes := info.Size() - 44
		ms := int((pcmBytes * 1000) / 44100)
		if ms+1200 > durationMs {
			durationMs = ms + 1200
		}
	}

	// Cleanup generated wav after 5 minutes
	go func(p string) {
		time.Sleep(5 * time.Minute)
		_ = os.Remove(p)
	}(finalWav)

	return "/audio/" + id + ".wav", durationMs, nil
}

func main() {
	defaultPort := 3000
	if p := os.Getenv("PORT"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil {
			defaultPort = parsed
		}
	}
	pinCode := strings.TrimSpace(os.Getenv("PIN_CODE"))

	port := flag.Int("port", defaultPort, "HTTP port")
	soundsBase := flag.String("sounds-dir", "..", "Base directory with sound files")
	ttsVoice := flag.String("voice", "Milena", "macOS say voice name")
	flag.Parse()

	voice = *ttsVoice
	audioDir = filepath.Join(os.TempDir(), "donate-prank-audio")
	if err := os.MkdirAll(audioDir, 0755); err != nil {
		log.Fatal(err)
	}

	loadSounds(*soundsBase)
	broker := NewBroker()

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, sendPageHTML)
	})

	mux.HandleFunc("/overlay", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, overlayPageHTML)
	})

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	mux.HandleFunc("/api/client-logs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Lines []string `json:"lines"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Bad JSON", http.StatusBadRequest)
			return
		}
		clientLogsMu.Lock()
		clientLogs = append(clientLogs, req.Lines...)
		if len(clientLogs) > 120 {
			clientLogs = clientLogs[len(clientLogs)-120:]
		}
		clientLogsMu.Unlock()
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/client-logs", func(w http.ResponseWriter, r *http.Request) {
		clientLogsMu.Lock()
		out := strings.Join(clientLogs, "\n")
		clientLogsMu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if out == "" {
			fmt.Fprint(w, "Логов от клиента пока нет.")
			return
		}
		fmt.Fprint(w, out)
	})

	mux.HandleFunc("/api/tts", func(w http.ResponseWriter, r *http.Request) {
		text := strings.TrimSpace(r.URL.Query().Get("text"))
		voiceMode := strings.TrimSpace(r.URL.Query().Get("voice"))
		if text == "" {
			http.Error(w, "empty text", http.StatusBadRequest)
			return
		}
		id := "tts_" + strconv.FormatInt(time.Now().UnixNano(), 36)
		audioURL, _, err := buildDonationAudioWithVoice(id, text, voiceMode)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.ServeFile(w, r, filepath.Join(audioDir, strings.TrimPrefix(audioURL, "/audio/")))
	})

	mux.HandleFunc("/api/sounds", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sounds":      sounds,
			"pinRequired": pinCode != "",
		})
	})

	mux.HandleFunc("/poll", func(w http.ResponseWriter, r *http.Request) {
		sinceStr := r.URL.Query().Get("since")
		since, _ := strconv.ParseInt(sinceStr, 10, 64)
		// If client just started (since == -1), return current latest seq immediately
		if since < 0 {
			seq, _, _ := broker.Poll(0)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"seq":%d,"events":[]}`, seq)
			return
		}

		seq, events, ch := broker.Poll(since)
		if len(events) == 0 {
			select {
			case <-ch:
				seq, events, _ = broker.Poll(since)
			case <-time.After(20 * time.Second):
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(struct {
			Seq    int64         `json:"seq"`
			Events []DonateEvent `json:"events"`
		}{Seq: seq, Events: events})
	})

	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		ch := broker.Subscribe()
		defer broker.Unsubscribe(ch)

		fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()

		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			case msg, ok := <-ch:
				if !ok {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", msg)
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("/api/donate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req DonateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		if pinCode != "" && strings.TrimSpace(req.Pin) != pinCode {
			http.Error(w, "Неверный PIN-код", http.StatusForbidden)
			return
		}

		req.Name = strings.TrimSpace(req.Name)
		req.Amount = strings.TrimSpace(req.Amount)
		req.Message = strings.TrimSpace(req.Message)
		if req.Name == "" {
			req.Name = "Аноним"
		}
		if req.Amount == "" {
			req.Amount = "1000"
		}
		if req.Message == "" {
			http.Error(w, "Сообщение не может быть пустым", http.StatusBadRequest)
			return
		}

		clientIP := r.Header.Get("X-Forwarded-For")
		if clientIP == "" {
			clientIP = r.RemoteAddr
		} else {
			clientIP = strings.Split(clientIP, ",")[0]
		}
		clientIP = strings.TrimSpace(clientIP)
		donateCooldownMu.Lock()
		if prev, ok := lastDonateByIP[clientIP]; ok {
			if rem := 5*time.Second - time.Since(prev); rem > 0 {
				donateCooldownMu.Unlock()
				http.Error(w, fmt.Sprintf("Подожди ещё %d сек перед следующим донатом", int(rem.Seconds())+1), http.StatusTooManyRequests)
				return
			}
		}
		lastDonateByIP[clientIP] = time.Now()
		donateCooldownMu.Unlock()

		id := strconv.FormatInt(time.Now().UnixNano(), 36)
		spokenText := fmt.Sprintf("%s задонатил %s. %s", req.Name, req.Amount, req.Message)

		soundKey := pickSoundKey(req.Sound, req.Amount)
		audioURL, durationMs, err := buildDonationAudioWithVoice(id, spokenText, "")
		if err != nil {
			log.Printf("Audio generation error: %v", err)
			durationMs = 6000
		}

		ev := DonateEvent{
			Type:       "donate",
			ID:         id,
			Name:       req.Name,
			Amount:     req.Amount,
			Message:    req.Message,
			SoundKey:   soundKey,
			AudioURL:   audioURL,
			DurationMs: durationMs,
		}
		seq := broker.Publish(ev)
		log.Printf("Donate sent #%d: %s (%s): %s [audio=%s, %dms]", seq, req.Name, req.Amount, req.Message, audioURL, durationMs)

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"id":%q}`, id)
	})

	mux.HandleFunc("/api/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req DonateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		if pinCode != "" && strings.TrimSpace(req.Pin) != pinCode {
			http.Error(w, "Неверный PIN-код", http.StatusForbidden)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.Message = strings.TrimSpace(req.Message)
		if req.Name == "" {
			req.Name = "Зритель"
		}
		if req.Message == "" {
			http.Error(w, "Сообщение не может быть пустым", http.StatusBadRequest)
			return
		}

		clientIP := r.Header.Get("X-Forwarded-For")
		if clientIP == "" {
			clientIP = r.RemoteAddr
		} else {
			clientIP = strings.Split(clientIP, ",")[0]
		}
		clientIP = strings.TrimSpace(clientIP)
		donateCooldownMu.Lock()
		if prev, ok := lastDonateByIP[clientIP]; ok {
			if rem := 5*time.Second - time.Since(prev); rem > 0 {
				donateCooldownMu.Unlock()
				http.Error(w, fmt.Sprintf("Подожди ещё %d сек перед следующим донатом", int(rem.Seconds())+1), http.StatusTooManyRequests)
				return
			}
		}
		lastDonateByIP[clientIP] = time.Now()
		donateCooldownMu.Unlock()

		id := strconv.FormatInt(time.Now().UnixNano(), 36)
		ev := DonateEvent{
			Type:    "chat",
			ID:      id,
			Name:    req.Name,
			Message: req.Message,
		}
		seq := broker.Publish(ev)
		log.Printf("Chat #%d: %s: %s", seq, req.Name, req.Message)

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"id":%q}`, id)
	})

	mux.Handle("/audio/", http.StripPrefix("/audio/", http.FileServer(http.Dir(audioDir))))

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("Donate server listening on http://localhost%s (voice=%s)", addr, voice)
	log.Fatal(http.ListenAndServe(addr, mux))
}

const sendPageHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Донат стримеру Райымбечному</title>
<style>
  * { box-sizing: border-box; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; }
  body { margin: 0; min-height: 100vh; background: #0e0e14; color: #f5f5f7; display: flex; align-items: center; justify-content: center; padding: 16px; }
  .card { width: 100%; max-width: 440px; background: #181824; border: 1px solid #2b2b3d; border-radius: 16px; padding: 24px; box-shadow: 0 20px 50px rgba(0,0,0,0.5); }
  h1 { margin: 0 0 18px; font-size: 22px; text-align: center; color: #ffd166; }
  label { display: block; font-size: 13px; color: #a8a8be; margin-bottom: 6px; }
  input[type="text"], textarea, select {
    width: 100%; background: #101018; border: 1px solid #2f2f45; border-radius: 10px;
    color: #fff; padding: 12px; font-size: 15px; margin-bottom: 14px; outline: none;
  }
  input[type="text"]:focus, textarea:focus, select:focus { border-color: #ffd166; }
  textarea { resize: vertical; min-height: 96px; }
  .row { display: flex; gap: 10px; }
  .row > div { flex: 1; }
  .presets { display: flex; gap: 8px; margin-bottom: 14px; }
  .preset { flex: 1; padding: 8px; background: #232334; border: 1px solid #35354f; border-radius: 8px; color: #ffd166; font-size: 13px; font-weight: 600; cursor: pointer; }
  .preset:hover { background: #2d2d42; }
  .tabs { display: flex; gap: 8px; margin-bottom: 16px; }
  .tab { flex: 1; padding: 9px; background: #101018; border: 1px solid #2f2f45; border-radius: 10px; color: #a8a8be; font-weight: 700; cursor: pointer; }
  .tab.active { background: #252538; color: #ffd166; border-color: #ffd166; }
  .chat-log { background: #101018; border: 1px solid #2f2f45; border-radius: 10px; padding: 10px 12px; height: 180px; overflow-y: auto; margin-bottom: 12px; font-size: 14px; }
  .chat-line { margin-bottom: 6px; line-height: 1.35; word-break: break-word; }
  .chat-line b { color: #ffd166; }
  button[type="submit"] {
    width: 100%; padding: 14px; border: none; border-radius: 10px; font-size: 16px; font-weight: 700;
    background: linear-gradient(135deg, #ffd166, #f77f00); color: #14141e; cursor: pointer; transition: transform .1s;
  }
  button[type="submit"]:active { transform: scale(0.98); }
  button[type="submit"]:disabled { opacity: 0.6; cursor: wait; }
  .status { margin-top: 12px; text-align: center; font-size: 14px; min-height: 20px; }
</style>
</head>
<body>
<div class="card">
  <h1>💸 Донат стримеру Райымбечному</h1>
  <div class="tabs">
    <button type="button" class="tab active" onclick="switchTab('donate', this)">💸 Донат</button>
    <button type="button" class="tab" onclick="switchTab('chat', this)">💬 Чат</button>
  </div>
  <form id="form">
    <div class="row">
      <div>
        <label>Твой ник</label>
        <input type="text" id="name" value="Зритель" maxlength="32" required>
      </div>
      <div id="amtCol">
        <label>Сумма</label>
        <input type="text" id="amount" value="1000" maxlength="20" required>
      </div>
    </div>
    <div id="donateFields">
      <div class="presets">
        <button type="button" class="preset" onclick="setAmt('1000')">1000</button>
        <button type="button" class="preset" onclick="setAmt('5000')">5000</button>
        <button type="button" class="preset" onclick="setAmt('10000')">10000</button>
      </div>
      <label>Звук уведомления</label>
      <select id="sound">
        <option value="auto">Авто по сумме</option>
        <option value="none">Без звука (только озвучка)</option>
      </select>
      <label>Сообщение (озвучится голосом)</label>
      <textarea id="message" placeholder="Пиши сюда что-нибудь смешное..." maxlength="250"></textarea>
    </div>
    <div id="chatFields" style="display:none;">
      <div class="chat-log" id="chatLog"><div id="chatEmpty" style="color:#6b6b84;font-size:13px;">История чата (пока пусто — сообщения появятся здесь)...</div></div>
      <label>Сообщение в чат (Enter — отправить)</label>
      <input type="text" id="chatMsg" placeholder="Напиши в чат без звука..." maxlength="200">
    </div>
    <div id="pinRow" style="display:none;">
      <label>PIN-код</label>
      <input type="text" id="pin" placeholder="Спроси PIN у организатора" maxlength="32">
    </div>
    <button type="submit" id="btn">Отправить на экран</button>
    <div class="status" id="status"></div>
  </form>
</div>
<script>
const form = document.getElementById('form');
const btn = document.getElementById('btn');
const statusEl = document.getElementById('status');
const soundEl = document.getElementById('sound');
const chatLog = document.getElementById('chatLog');
let mode = 'donate';

function setAmt(val) { document.getElementById('amount').value = val; }

function switchTab(m, el) {
  mode = m;
  document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
  el.classList.add('active');
  document.getElementById('donateFields').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('amtCol').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('chatFields').style.display = m === 'chat' ? 'block' : 'none';
  btn.textContent = m === 'donate' ? 'Отправить на экран' : 'Отправить в чат';
  statusEl.textContent = '';
}

function appendChat(name, msg) {
  const empty = document.getElementById('chatEmpty');
  if (empty) empty.remove();
  const div = document.createElement('div');
  div.className = 'chat-line';
  const b = document.createElement('b');
  b.textContent = name + ': ';
  div.appendChild(b);
  div.appendChild(document.createTextNode(msg));
  chatLog.appendChild(div);
  chatLog.scrollTop = chatLog.scrollHeight;
}

const es = new EventSource('/events');
es.onmessage = (e) => {
  try {
    const ev = JSON.parse(e.data);
    if (ev.type === 'chat') appendChat(ev.name, ev.message);
  } catch (_) {}
};

fetch('/api/sounds').then(r => r.json()).then(data => {
  const list = Array.isArray(data) ? data : (data.sounds || []);
  if (data && data.pinRequired) {
    document.getElementById('pinRow').style.display = 'block';
    document.getElementById('pin').required = true;
  }
  for (const s of list) {
    const opt = document.createElement('option');
    opt.value = s.key;
    opt.textContent = s.label;
    soundEl.insertBefore(opt, soundEl.lastElementChild);
  }
}).catch(() => {});

form.addEventListener('submit', async (e) => {
  e.preventDefault();
  btn.disabled = true;
  if (mode === 'chat') {
    const msg = document.getElementById('chatMsg').value.trim();
    if (!msg) { btn.disabled = false; return; }
    try {
      const res = await fetch('/api/chat', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          name: document.getElementById('name').value,
          message: msg,
          pin: document.getElementById('pin').value
        })
      });
      if (!res.ok) throw new Error(await res.text());
      document.getElementById('chatMsg').value = '';
      statusEl.textContent = '';
    } catch (err) {
      statusEl.textContent = '❌ Ошибка: ' + err.message;
      statusEl.style.color = '#f87171';
    } finally {
      btn.disabled = false;
    }
    return;
  }

  const dMsg = document.getElementById('message').value.trim();
  if (!dMsg) { btn.disabled = false; return; }
  statusEl.textContent = 'Генерируем озвучку...';
  statusEl.style.color = '#a8a8be';
  let cooldownStarted = false;
  try {
    const res = await fetch('/api/donate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        name: document.getElementById('name').value,
        amount: document.getElementById('amount').value,
        message: dMsg,
        sound: soundEl.value,
        pin: document.getElementById('pin').value
      })
    });
    if (!res.ok) throw new Error(await res.text());
    statusEl.textContent = '✅ Донат улетел на экран!';
    statusEl.style.color = '#4ade80';
    document.getElementById('message').value = '';
    cooldownStarted = true;
    let sec = 5;
    btn.disabled = true;
    btn.textContent = 'Подожди ' + sec + ' сек...';
    const iv = setInterval(() => {
      sec--;
      if (sec <= 0) {
        clearInterval(iv);
        btn.disabled = false;
        btn.textContent = mode === 'donate' ? 'Отправить на экран' : 'Отправить в чат';
      } else {
        btn.textContent = 'Подожди ' + sec + ' сек...';
      }
    }, 1000);
  } catch (err) {
    statusEl.textContent = '❌ Ошибка: ' + err.message;
    statusEl.style.color = '#f87171';
  } finally {
    if (!cooldownStarted) btn.disabled = false;
  }
});
</script>
</body>
</html>`

const overlayPageHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="UTF-8">
<title>Donate Overlay Preview</title>
<style>
  body { margin: 0; background: transparent; overflow: hidden; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; display: flex; justify-content: center; padding-top: 32px; }
  .box { display: none; max-width: 620px; background: rgba(20, 20, 30, 0.94); border: 2px solid #ffd166; border-radius: 14px; padding: 18px 26px; text-align: center; box-shadow: 0 12px 35px rgba(0,0,0,0.65); }
  .box.show { display: block; animation: pop .25s ease-out; }
  .head { font-size: 24px; font-weight: 800; color: #ffd166; margin-bottom: 8px; }
  .msg { font-size: 20px; color: #ffffff; line-height: 1.35; word-wrap: break-word; }
  @keyframes pop { from { transform: translateY(-20px) scale(0.95); opacity: 0; } to { transform: translateY(0) scale(1); opacity: 1; } }
</style>
</head>
<body>
<div class="box" id="box">
  <div class="head" id="head"></div>
  <div class="msg" id="msg"></div>
</div>
<script>
const box = document.getElementById('box');
const head = document.getElementById('head');
const msg = document.getElementById('msg');
const queue = [];
let playing = false;

function next() {
  if (playing || queue.length === 0) return;
  playing = true;
  const ev = queue.shift();
  head.textContent = ev.name + ' — ' + ev.amount;
  msg.textContent = ev.message;
  box.classList.add('show');
  if (ev.audioUrl) {
    const audio = new Audio(ev.audioUrl);
    audio.play().catch(() => {});
  }
  setTimeout(() => {
    box.classList.remove('show');
    playing = false;
    next();
  }, ev.durationMs || 6000);
}

const es = new EventSource('/events');
es.onmessage = (e) => {
  try {
    queue.push(JSON.parse(e.data));
    next();
  } catch (_) {}
};
</script>
</body>
</html>`
