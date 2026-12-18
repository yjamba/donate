package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	Seq         int64  `json:"seq"`
	Type        string `json:"type"` // "donate" or "chat"
	ID          string `json:"id"`
	Name        string `json:"name"`
	DiscordName string `json:"discordName,omitempty"`
	Amount      string `json:"amount"`
	Message     string `json:"message"`
	SoundKey    string `json:"soundKey"`
	AudioURL    string `json:"audioUrl"`
	DurationMs  int    `json:"durationMs"`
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

type Viewer struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	AvatarURL     string    `json:"avatarUrl"`
	Coins         int64     `json:"coins"`
	WatchSec      int       `json:"watchSec"`
	LastHeartbeat time.Time `json:"-"`
	Modified      bool      `json:"-"`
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

	authMu           sync.Mutex
	discordClientID  string
	discordSecret    string
	syncSecret       string
	serverBootID     = randomHex(8)
	balancesRestored bool
	sessions         = make(map[string]string)  // sessionToken -> discordUserID
	viewers          = make(map[string]*Viewer) // discordUserID -> Viewer
	oauthStates      = make(map[string]time.Time)

	overlayMu       sync.Mutex
	lastOverlayPoll time.Time
)

type BalanceRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	Coins     int64  `json:"coins"`
}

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
		{"worms_start", "Worms — Dobry początek", filepath.Join(baseDir, "worms-dobry-poczatek.mp3"), 1000},
		{"worms_thanks", "Worms — Wielkie dzięki", filepath.Join(baseDir, "wielkie-dzieki-worms.mp3"), 5000},
		{"artas", "Артас — Быть принцем", filepath.Join(baseDir, "artas_-_byt_princem_ne_tak_uzh_legko.mp3"), 10000},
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

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func discordEnabled() bool {
	return discordClientID != "" && discordSecret != ""
}

func getBaseURL(r *http.Request) string {
	if u := strings.TrimSpace(os.Getenv("PUBLIC_URL")); u != "" {
		return strings.TrimRight(u, "/")
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		if strings.HasPrefix(r.Host, "localhost") || strings.HasPrefix(r.Host, "127.0.0.1") {
			proto = "http"
		} else {
			proto = "https"
		}
	}
	return proto + "://" + r.Host
}

type sessionPayload struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	Exp       int64  `json:"exp"`
}

func sessionSigningKey() []byte {
	h := sha256.Sum256([]byte("donate-session-v1|" + discordSecret + "|" + syncSecret))
	return h[:]
}

func signSession(id, name, avatarURL string) string {
	p := sessionPayload{
		ID:        id,
		Name:      name,
		AvatarURL: avatarURL,
		Exp:       time.Now().Add(30 * 24 * time.Hour).Unix(),
	}
	raw, _ := json.Marshal(p)
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, sessionSigningKey())
	mac.Write([]byte(b64))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return b64 + "." + sig
}

func verifySession(tok string) (sessionPayload, bool) {
	var p sessionPayload
	parts := strings.SplitN(tok, ".", 2)
	if len(parts) != 2 {
		return p, false
	}
	mac := hmac.New(sha256.New, sessionSigningKey())
	mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(got, expected) {
		return p, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &p) != nil {
		return p, false
	}
	if p.ID == "" || time.Now().Unix() > p.Exp {
		return p, false
	}
	return p, true
}

func getSessionViewer(r *http.Request) *Viewer {
	c, err := r.Cookie("donate_session")
	if err != nil || c.Value == "" {
		return nil
	}
	authMu.Lock()
	defer authMu.Unlock()
	if uid, ok := sessions[c.Value]; ok {
		if v := viewers[uid]; v != nil {
			return v
		}
	}
	p, ok := verifySession(c.Value)
	if !ok {
		return nil
	}
	v, exists := viewers[p.ID]
	if !exists {
		v = &Viewer{
			ID:        p.ID,
			Name:      p.Name,
			AvatarURL: p.AvatarURL,
			Coins:     100,
		}
		viewers[p.ID] = v
	}
	sessions[c.Value] = p.ID
	return v
}

func isStreamLive() bool {
	overlayMu.Lock()
	defer overlayMu.Unlock()
	return !lastOverlayPoll.IsZero() && time.Since(lastOverlayPoll) < 60*time.Second
}

var strictDigitsRe = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

func main() {
	defaultPort := 3000
	if p := os.Getenv("PORT"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil {
			defaultPort = parsed
		}
	}
	pinCode := strings.TrimSpace(os.Getenv("PIN_CODE"))
	discordClientID = strings.TrimSpace(os.Getenv("DISCORD_CLIENT_ID"))
	discordSecret = strings.TrimSpace(os.Getenv("DISCORD_CLIENT_SECRET"))
	syncSecret = strings.TrimSpace(os.Getenv("SYNC_SECRET"))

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

	mux.HandleFunc("/auth/discord", func(w http.ResponseWriter, r *http.Request) {
		if !discordEnabled() {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		state := randomHex(16)
		authMu.Lock()
		oauthStates[state] = time.Now()
		for k, t := range oauthStates {
			if time.Since(t) > 10*time.Minute {
				delete(oauthStates, k)
			}
		}
		authMu.Unlock()

		redirectURI := getBaseURL(r) + "/auth/discord/callback"
		authURL := "https://discord.com/api/oauth2/authorize?client_id=" + url.QueryEscape(discordClientID) +
			"&redirect_uri=" + url.QueryEscape(redirectURI) +
			"&response_type=code&scope=identify&state=" + url.QueryEscape(state)
		http.Redirect(w, r, authURL, http.StatusFound)
	})

	mux.HandleFunc("/auth/discord/callback", func(w http.ResponseWriter, r *http.Request) {
		if !discordEnabled() {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		authMu.Lock()
		_, validState := oauthStates[state]
		delete(oauthStates, state)
		authMu.Unlock()
		if !validState || code == "" {
			http.Error(w, "Недействительный OAuth2 state", http.StatusBadRequest)
			return
		}

		redirectURI := getBaseURL(r) + "/auth/discord/callback"
		form := url.Values{
			"client_id":     {discordClientID},
			"client_secret": {discordSecret},
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {redirectURI},
		}
		resp, err := http.PostForm("https://discord.com/api/oauth2/token", form)
		if err != nil {
			http.Error(w, "Ошибка Discord token: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
			http.Error(w, "Не удалось получить токен Discord", http.StatusBadGateway)
			return
		}

		req, _ := http.NewRequest("GET", "https://discord.com/api/users/@me", nil)
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		uResp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "Ошибка профиля Discord: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer uResp.Body.Close()
		var du struct {
			ID         string `json:"id"`
			Username   string `json:"username"`
			GlobalName string `json:"global_name"`
			Avatar     string `json:"avatar"`
		}
		if err := json.NewDecoder(uResp.Body).Decode(&du); err != nil || du.ID == "" {
			http.Error(w, "Не удалось прочитать профиль Discord", http.StatusBadGateway)
			return
		}

		displayName := du.GlobalName
		if displayName == "" {
			displayName = du.Username
		}
		avatarURL := ""
		if du.Avatar != "" {
			avatarURL = fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.png?size=64", du.ID, du.Avatar)
		}

		sessTok := signSession(du.ID, displayName, avatarURL)
		authMu.Lock()
		v, exists := viewers[du.ID]
		if !exists {
			v = &Viewer{
				ID:    du.ID,
				Coins: 100, // Стартовый бонус при первом входе
			}
			viewers[du.ID] = v
		}
		v.Name = displayName
		v.AvatarURL = avatarURL
		sessions[sessTok] = du.ID
		authMu.Unlock()

		http.SetCookie(w, &http.Cookie{
			Name:     "donate_session",
			Value:    sessTok,
			Path:     "/",
			MaxAge:   30 * 24 * 3600,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, "/", http.StatusFound)
	})

	mux.HandleFunc("/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("donate_session"); err == nil && c.Value != "" {
			authMu.Lock()
			delete(sessions, c.Value)
			authMu.Unlock()
		}
		http.SetCookie(w, &http.Cookie{Name: "donate_session", Value: "", Path: "/", MaxAge: -1})
		http.Redirect(w, r, "/", http.StatusFound)
	})

	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		v := getSessionViewer(r)
		live := isStreamLive()
		w.Header().Set("Content-Type", "application/json")
		if v == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"discordEnabled": discordEnabled(),
				"loggedIn":       false,
				"streamLive":     live,
			})
			return
		}
		authMu.Lock()
		snap := *v
		authMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"discordEnabled": discordEnabled(),
			"loggedIn":       true,
			"streamLive":     live,
			"user": map[string]any{
				"id":              snap.ID,
				"name":            snap.Name,
				"avatarUrl":       snap.AvatarURL,
				"coins":           snap.Coins,
				"watchSec":        snap.WatchSec,
				"nextRewardInSec": 300 - snap.WatchSec,
			},
		})
	})

	mux.HandleFunc("/api/viewer/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		live := isStreamLive()
		now := time.Now()
		rewarded := false

		authMu.Lock()
		if live {
			if !v.LastHeartbeat.IsZero() {
				dt := int(now.Sub(v.LastHeartbeat).Seconds())
				if dt > 45 {
					dt = 45
				}
				if dt > 0 {
					v.WatchSec += dt
					for v.WatchSec >= 300 {
						v.WatchSec -= 300
						v.Coins += 50
						v.Modified = true
						rewarded = true
					}
				}
			}
			v.LastHeartbeat = now
		} else {
			v.LastHeartbeat = time.Time{}
		}
		coins := v.Coins
		watchSec := v.WatchSec
		authMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"streamLive":      live,
			"coins":           coins,
			"watchSec":        watchSec,
			"nextRewardInSec": 300 - watchSec,
			"rewarded":        rewarded,
		})
	})

	mux.HandleFunc("/api/sounds", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sounds":      sounds,
			"pinRequired": pinCode != "",
		})
	})

	mux.HandleFunc("/poll", func(w http.ResponseWriter, r *http.Request) {
		overlayMu.Lock()
		lastOverlayPoll = time.Now()
		overlayMu.Unlock()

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

	mux.HandleFunc("/api/balances", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		authMu.Lock()
		list := make([]BalanceRecord, 0, len(viewers))
		for _, v := range viewers {
			list = append(list, BalanceRecord{
				ID:        v.ID,
				Name:      v.Name,
				AvatarURL: v.AvatarURL,
				Coins:     v.Coins,
			})
		}
		restored := balancesRestored
		authMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"bootId":   serverBootID,
			"restored": restored,
			"balances": list,
		})
	})

	mux.HandleFunc("/api/balances/restore", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			Balances []BalanceRecord `json:"balances"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		if balancesRestored {
			authMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "alreadyRestored": true})
			return
		}
		restoredCount := 0
		for _, b := range req.Balances {
			id := strings.TrimSpace(b.ID)
			if id == "" || b.Coins < 0 {
				continue
			}
			if v, ok := viewers[id]; ok {
				if !v.Modified {
					v.Coins = b.Coins
				}
				if b.Name != "" {
					v.Name = b.Name
				}
				if b.AvatarURL != "" {
					v.AvatarURL = b.AvatarURL
				}
			} else {
				viewers[id] = &Viewer{
					ID:            id,
					Name:          b.Name,
					AvatarURL:     b.AvatarURL,
					Coins:         b.Coins,
					LastHeartbeat: time.Now(),
				}
			}
			restoredCount++
		}
		balancesRestored = true
		authMu.Unlock()
		log.Printf("Restored %d viewer balances from client", restoredCount)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "restoredCount": restoredCount})
	})

	mux.HandleFunc("/api/balances/grant", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			ID    string `json:"id"`
			Delta int64  `json:"delta"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		id := strings.TrimSpace(req.ID)
		if id == "" || req.Delta == 0 {
			http.Error(w, "Укажи ID зрителя и ненулевое количество монет", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		v, ok := viewers[id]
		if !ok {
			authMu.Unlock()
			http.Error(w, "Зритель не найден", http.StatusNotFound)
			return
		}
		v.Coins += req.Delta
		if v.Coins < 0 {
			v.Coins = 0
		}
		v.Modified = true
		updated := BalanceRecord{
			ID:        v.ID,
			Name:      v.Name,
			AvatarURL: v.AvatarURL,
			Coins:     v.Coins,
		}
		authMu.Unlock()
		log.Printf("Streamer adjusted coins for %s (%s) by %+d -> %d", updated.Name, updated.ID, req.Delta, updated.Coins)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "viewer": updated})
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
		if !strictDigitsRe.MatchString(req.Amount) {
			http.Error(w, "Некорректная сумма: вводи только цифры от 1 (без минуса, пробелов и букв)", http.StatusBadRequest)
			return
		}
		parsedAmt, err := strconv.ParseInt(req.Amount, 10, 64)
		if err != nil || parsedAmt < 1 {
			http.Error(w, "Некорректная сумма: вводи только цифры от 1", http.StatusBadRequest)
			return
		}

		var v *Viewer
		var cost int64
		var discordName string
		if discordEnabled() {
			v = getSessionViewer(r)
			if v == nil {
				http.Error(w, "Сначала войди через Discord!", http.StatusUnauthorized)
				return
			}
			discordName = v.Name
			if req.Name == "" {
				req.Name = v.Name
			}
			cost = parsedAmt
		}

		if req.Name == "" {
			req.Name = "Аноним"
		}
		if req.Message == "" {
			http.Error(w, "Сообщение не может быть пустым", http.StatusBadRequest)
			return
		}

		if v != nil {
			authMu.Lock()
			if v.Coins < cost {
				have := v.Coins
				authMu.Unlock()
				http.Error(w, fmt.Sprintf("Не хватает монет! Нужно %d, у тебя %d", cost, have), http.StatusPaymentRequired)
				return
			}
			v.Coins -= cost
			v.Modified = true
			authMu.Unlock()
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
			Type:        "donate",
			ID:          id,
			Name:        req.Name,
			DiscordName: discordName,
			Amount:      req.Amount,
			Message:     req.Message,
			SoundKey:    soundKey,
			AudioURL:    audioURL,
			DurationMs:  durationMs,
		}
		seq := broker.Publish(ev)
		if discordName != "" && discordName != req.Name {
			log.Printf("Donate sent #%d: %s (Discord: %s) (%s): %s [audio=%s, %dms]", seq, req.Name, discordName, req.Amount, req.Message, audioURL, durationMs)
		} else {
			log.Printf("Donate sent #%d: %s (%s): %s [audio=%s, %dms]", seq, req.Name, req.Amount, req.Message, audioURL, durationMs)
		}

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
		var chatDiscordName string
		if discordEnabled() {
			v := getSessionViewer(r)
			if v == nil {
				http.Error(w, "Сначала войди через Discord!", http.StatusUnauthorized)
				return
			}
			chatDiscordName = v.Name
			if strings.TrimSpace(req.Name) == "" {
				req.Name = v.Name
			}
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
			Type:        "chat",
			ID:          id,
			Name:        req.Name,
			DiscordName: chatDiscordName,
			Message:     req.Message,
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
  .user-box { display: flex; align-items: center; justify-content: space-between; gap: 10px; background: #101018; border: 1px solid #2f2f45; border-radius: 10px; padding: 10px 12px; margin-bottom: 14px; }
  .user-left { display: flex; align-items: center; gap: 10px; }
  .user-left img { width: 34px; height: 34px; border-radius: 50%; object-fit: cover; background: #232334; }
  .coins { color: #ffd166; font-weight: 700; font-size: 14px; }
  .watch-hint { font-size: 11px; color: #a8a8be; margin-top: 2px; }
  .discord-btn { display: block; width: 100%; text-align: center; text-decoration: none; padding: 13px; border-radius: 10px; font-weight: 700; font-size: 15px; background: #5865F2; color: #fff; margin-bottom: 10px; }
  .discord-btn:hover { background: #4752C4; }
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
  <div id="loginGate" style="display:none;">
    <a href="/auth/discord" class="discord-btn">Войти через Discord</a>
    <div style="text-align:center;font-size:12px;color:#a8a8be;">За каждые 5 минут просмотра стрима начисляется +50 монет</div>
  </div>
  <div id="userBar" class="user-box" style="display:none;">
    <div class="user-left">
      <img id="uAvatar" src="" alt="">
      <div>
        <div id="uName" style="font-weight:700;font-size:14px;">-</div>
        <div class="watch-hint" id="uTimer">Загрузка...</div>
      </div>
    </div>
    <div style="text-align:right;">
      <div class="coins"><span id="uCoins">0</span> 🪙</div>
      <a href="/auth/logout" style="font-size:11px;color:#a8a8be;text-decoration:none;">Выйти</a>
    </div>
  </div>
  <div id="mainApp">
  <div class="tabs">
    <button type="button" class="tab active" onclick="switchTab('donate', this)">💸 Донат</button>
    <button type="button" class="tab" onclick="switchTab('chat', this)">💬 Чат</button>
  </div>
  <form id="form">
    <div class="row">
      <div id="nickCol">
        <label>Твой ник <small id="nickHint" style="font-weight:400;color:#7c7c96;"></small></label>
        <input type="text" id="name" value="Зритель" maxlength="32" required oninput="nameTouched=true">
      </div>
      <div id="amtCol">
        <label id="amtLabel">Сумма</label>
        <input type="text" id="amount" inputmode="numeric" pattern="[1-9][0-9]*" value="1000" maxlength="9" required oninput="sanitizeAmount(this)">
      </div>
    </div>
    <div id="donateFields">
      <div class="presets" id="presets">
        <button type="button" class="preset" onclick="setAmt('1000')">1000</button>
        <button type="button" class="preset" onclick="setAmt('5000')">5000</button>
        <button type="button" class="preset" onclick="setAmt('10000')">10000</button>
      </div>
      <label>Музыка / звук уведомления</label>
      <select id="sound">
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
</div>
<script>
const form = document.getElementById('form');
const btn = document.getElementById('btn');
const statusEl = document.getElementById('status');
const soundEl = document.getElementById('sound');
const chatLog = document.getElementById('chatLog');
let mode = 'donate';
let authEnabled = false;
let cooldownActive = false;

const amtEl = document.getElementById('amount');
let presetsConfigured = false;
let nameTouched = false;

function sanitizeAmount(el) {
  const cleaned = String(el.value || '').replace(/[^0-9]/g, '').replace(/^0+/, '');
  if (el.value !== cleaned) el.value = cleaned;
  updateDonateBtn();
}

amtEl.addEventListener('keydown', (e) => {
  if (e.ctrlKey || e.metaKey || e.altKey) return;
  const nav = ['Backspace','Delete','Tab','Escape','Enter','ArrowLeft','ArrowRight','ArrowUp','ArrowDown','Home','End'];
  if (nav.includes(e.key)) return;
  if (!/^[0-9]$/.test(e.key)) {
    e.preventDefault();
    return;
  }
  if (e.key === '0' && (amtEl.value === '' || (amtEl.selectionStart === 0 && amtEl.selectionEnd === 0))) {
    e.preventDefault();
  }
});

function calcCost(amtStr) {
  const n = parseInt(String(amtStr || '').replace(/[^0-9]/g, ''), 10);
  return (!isNaN(n) && n > 0) ? n : 0;
}

function updateDonateBtn() {
  if (cooldownActive) return;
  if (mode === 'chat') {
    btn.textContent = 'Отправить в чат';
  } else if (authEnabled) {
    const c = calcCost(amtEl.value);
    btn.textContent = c > 0 ? ('Отправить за ' + c + ' 🪙') : 'Введи количество монет';
  } else {
    btn.textContent = 'Отправить на экран';
  }
}

function setAmt(val) { amtEl.value = val; sanitizeAmount(amtEl); }

function switchTab(m, el) {
  mode = m;
  document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
  el.classList.add('active');
  document.getElementById('donateFields').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('amtCol').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('chatFields').style.display = m === 'chat' ? 'block' : 'none';
  updateDonateBtn();
  statusEl.textContent = '';
}

function formatTimer(sec, live) {
  if (!live) return '🔴 Стрим оффлайн (монеты не капают)';
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  return '🟢 +50 🪙 через ' + m + ':' + String(s).padStart(2, '0');
}

async function loadMe() {
  try {
    const r = await fetch('/api/me');
    const d = await r.json();
    authEnabled = !!d.discordEnabled;
    if (!authEnabled) return;
    if (!presetsConfigured) {
      presetsConfigured = true;
      document.getElementById('amtLabel').textContent = 'Сколько монет потратить';
      if (amtEl.value === '1000') amtEl.value = '50';
      const pBtns = document.querySelectorAll('#presets .preset');
      const coinPresets = ['50', '150', '300'];
      pBtns.forEach((b, idx) => {
        if (coinPresets[idx]) {
          b.textContent = coinPresets[idx] + ' 🪙';
          b.setAttribute('onclick', "setAmt('" + coinPresets[idx] + "')");
        }
      });
    }
    if (!d.loggedIn) {
      document.getElementById('loginGate').style.display = 'block';
      document.getElementById('mainApp').style.display = 'none';
      return;
    }
    document.getElementById('loginGate').style.display = 'none';
    document.getElementById('mainApp').style.display = 'block';
    document.getElementById('userBar').style.display = 'flex';
    document.getElementById('uName').textContent = d.user.name;
    document.getElementById('nickHint').textContent = '(Discord: ' + d.user.name + ')';
    if (!nameTouched) document.getElementById('name').value = d.user.name;
    document.getElementById('uCoins').textContent = d.user.coins;
    if (d.user.avatarUrl) document.getElementById('uAvatar').src = d.user.avatarUrl;
    document.getElementById('uTimer').textContent = formatTimer(d.user.nextRewardInSec, d.streamLive);
    updateDonateBtn();
  } catch (_) {}
}

setInterval(async () => {
  if (!authEnabled || document.visibilityState !== 'visible') return;
  try {
    const r = await fetch('/api/viewer/heartbeat', {method: 'POST'});
    if (!r.ok) return;
    const d = await r.json();
    document.getElementById('uCoins').textContent = d.coins;
    document.getElementById('uTimer').textContent = formatTimer(d.nextRewardInSec, d.streamLive);
  } catch (_) {}
}, 30000);

loadMe();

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
  if (soundEl.options.length > 1) soundEl.selectedIndex = 0;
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

  const amtVal = amtEl.value.trim();
  if (!/^[1-9][0-9]{0,8}$/.test(amtVal)) {
    statusEl.textContent = '❌ Введи целое число от 1 (только цифры, без минуса и букв)';
    statusEl.style.color = '#f87171';
    amtEl.focus();
    btn.disabled = false;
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
    if (authEnabled) loadMe();
    cooldownStarted = true;
    cooldownActive = true;
    let sec = 5;
    btn.disabled = true;
    btn.textContent = 'Подожди ' + sec + ' сек...';
    const iv = setInterval(() => {
      sec--;
      if (sec <= 0) {
        clearInterval(iv);
        cooldownActive = false;
        btn.disabled = false;
        updateDonateBtn();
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
