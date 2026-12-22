package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed icon.png
var serverIconPng []byte

//go:embed icon.ico
var serverIconIco []byte

type DonateRequest struct {
	Name    string `json:"name"`
	Amount  string `json:"amount"`
	Message string `json:"message"`
	Sound   string `json:"sound"`
	Sticker string `json:"sticker"`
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
	Sticker     string `json:"sticker,omitempty"`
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
	soundsMu      sync.RWMutex
	defaultSounds []SoundItem
	sounds        []SoundItem
	soundMap      = make(map[string]SoundItem)
	stickersDir  string
	stickerFiles []string
	stickerSet   = make(map[string]bool)
	assetsDir    string
	numRe        = regexp.MustCompile(`\d+`)

	clientLogsMu sync.Mutex
	clientLogs   []string

	donateCooldownMu sync.Mutex
	lastDonateByIP   = make(map[string]time.Time)

	authMu            sync.Mutex
	discordClientID   string
	discordSecret     string
	syncSecret        string
	streamerDiscordID string
	serverBootID     = randomHex(8)
	balancesRestored bool
	sessions         = make(map[string]string)    // sessionToken -> discordUserID
	viewers          = make(map[string]*Viewer)   // discordUserID -> Viewer
	oauthStates      = make(map[string]time.Time)
	lastStreamerGrant = make(map[string]time.Time) // discordUserID -> last grant time

	overlayMu       sync.Mutex
	lastOverlayPoll time.Time
)

type BalanceRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	Coins     int64  `json:"coins"`
}

type Bet struct {
	Name   string `json:"name"`
	Side   string `json:"side"` // "yes" or "no"
	Amount int64  `json:"amount"`
	Payout int64  `json:"payout"`
}

type Prediction struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Status    string         `json:"status"` // "none", "open", "locked", "resolved", "cancelled"
	YesPool   int64          `json:"yesPool"`
	NoPool    int64          `json:"noPool"`
	Winner    string         `json:"winner"`
	Bets      map[string]Bet `json:"-"`
	CreatedAt time.Time      `json:"createdAt"`
}

var prediction = Prediction{
	Status: "none",
	Bets:   make(map[string]Bet),
}

func loadSounds(_ string) {
	presets := []SoundItem{
		{Key: "worms_start", Label: "Worms — Dobry początek", MinAmount: 1000},
		{Key: "worms_thanks", Label: "Worms — Wielkie dzięki", MinAmount: 5000},
		{Key: "artas", Label: "Артас — Быть принцем", MinAmount: 10000},
	}

	defaultSounds = presets
	for _, item := range presets {
		sounds = append(sounds, item)
		soundMap[item.Key] = item
		log.Printf("Registered sound metadata [%s] minAmount=%d", item.Key, item.MinAmount)
	}

	sort.Slice(sounds, func(i, j int) bool {
		return sounds[i].MinAmount < sounds[j].MinAmount
	})
}

func loadStickers() {
	for _, cand := range []string{"stickers", filepath.Join("..", "stickers"), "/app/stickers"} {
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			stickersDir = cand
			break
		}
	}
	if stickersDir == "" {
		return
	}
	entries, err := os.ReadDir(stickersDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".gif" && ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			continue
		}
		stickerFiles = append(stickerFiles, name)
		stickerSet[name] = true
	}
	sort.Strings(stickerFiles)
	log.Printf("Loaded %d stickers from %s", len(stickerFiles), stickersDir)
}

func loadAssets() {
	for _, cand := range []string{"assets", filepath.Join("..", "assets"), "/app/assets"} {
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			assetsDir = cand
			break
		}
	}
	if assetsDir != "" {
		log.Printf("Serving 3D assets from %s", assetsDir)
	}
}

type WheelSector struct {
	Label      string `json:"label"`
	Color      string `json:"color"`
	Payout     int64  `json:"payout"`
	SpinAgain  bool   `json:"spinAgain,omitempty"`
	Candies    int    `json:"candies,omitempty"`
	Rerolls    int    `json:"rerolls,omitempty"`
	Arcana     bool   `json:"arcana,omitempty"`
	RandomItem bool   `json:"randomItem,omitempty"`
	Weight     int    `json:"-"`
}

const wheelSpinCost int64 = 10

var wheelSectors = []WheelSector{
	{Label: "ПУСТО", Color: "#1d3557", Payout: 0, Weight: 900},
	{Label: "+4 КОНФЕТЫ", Color: "#9d174d", Candies: 4, Weight: 1000},
	{Label: "+10 ₿", Color: "#2b6cb0", Payout: 10, Weight: 1100},
	{Label: "+1 РЕРОЛЛ", Color: "#0369a1", Rerolls: 1, Weight: 1600},
	{Label: "SPIN AGAIN", Color: "#13294b", Payout: 10, SpinAgain: true, Weight: 600},
	{Label: "+10 КОНФЕТ", Color: "#be185d", Candies: 10, Weight: 1000},
	{Label: "+25 ₿", Color: "#1d7874", Payout: 25, Weight: 450},
	{Label: "+5 РЕРОЛЛОВ", Color: "#0284c7", Rerolls: 5, Weight: 800},
	{Label: "+1000 ₿", Color: "#7c3aed", Payout: 1000, Weight: 10},
	{Label: "ПРЕДМЕТ", Color: "#15803d", RandomItem: true, Weight: 250},
	{Label: "+5000 ₿", Color: "#ca8a04", Payout: 5000, Weight: 2},
	{Label: "ПУСТО", Color: "#1d3557", Payout: 0, Weight: 900},
	{Label: "+4 КОНФЕТЫ", Color: "#9d174d", Candies: 4, Weight: 1000},
	{Label: "+50 ₿", Color: "#6b21a8", Payout: 50, Weight: 200},
	{Label: "+100 ₿", Color: "#0f766e", Payout: 100, Weight: 70},
	{Label: "+20 КОНФЕТ", Color: "#db2777", Candies: 20, Weight: 35},
	{Label: "+500 ₿", Color: "#9333ea", Payout: 500, Weight: 20},
	{Label: "+10 РЕРОЛЛОВ", Color: "#0ea5e9", Rerolls: 10, Weight: 60},
	{Label: "ARCANA", Color: "#d97706", Arcana: true, Weight: 3},
}

func pickWheelSector() int {
	total := 0
	for _, s := range wheelSectors {
		total += s.Weight
	}
	nBig, err := rand.Int(rand.Reader, big.NewInt(int64(total)))
	if err != nil {
		return 0
	}
	r := int(nBig.Int64())
	acc := 0
	for i, s := range wheelSectors {
		acc += s.Weight
		if r < acc {
			return i
		}
	}
	return 0
}

func pickSoundKey(soundKey, amountStr string) string {
	if soundKey == "none" {
		return "none"
	}
	soundsMu.RLock()
	defer soundsMu.RUnlock()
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
	streamerDiscordID = strings.TrimSpace(os.Getenv("STREAMER_DISCORD_ID"))
	initDB()

	port := flag.Int("port", defaultPort, "HTTP port")
	soundsBase := flag.String("sounds-dir", "..", "Base directory with sound files")
	_ = flag.String("voice", "Milena", "Unused legacy flag")
	flag.Parse()

	loadSounds(*soundsBase)
	loadStickers()
	loadAssets()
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

	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(serverIconIco)
	})

	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(serverIconPng)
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
		snapID, snapName, snapAvatar, snapCoins := v.ID, v.Name, v.AvatarURL, v.Coins
		authMu.Unlock()
		dbSaveViewer(snapID, snapName, snapAvatar, snapCoins)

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
		caravanMu.Lock()
		colStats := getCollectionStatsForViewer(snap.ID)
		caravanMu.Unlock()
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
				"miningReward":    colStats.MiningReward,
				"collection":      colStats,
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

		caravanMu.Lock()
		colStats := getCollectionStatsForViewer(v.ID)
		caravanMu.Unlock()
		miningReward := colStats.MiningReward
		if miningReward < 50 {
			miningReward = 50
		}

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
						v.Coins += miningReward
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
		snapID, snapName, snapAvatar := v.ID, v.Name, v.AvatarURL
		authMu.Unlock()
		if rewarded {
			dbSaveViewer(snapID, snapName, snapAvatar, coins)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"streamLive":      live,
			"coins":           coins,
			"watchSec":        watchSec,
			"nextRewardInSec": 300 - watchSec,
			"rewarded":        rewarded,
			"miningReward":    miningReward,
			"collection":      colStats,
		})
	})

	mux.HandleFunc("/api/sounds", func(w http.ResponseWriter, r *http.Request) {
		soundsMu.RLock()
		list := append([]SoundItem(nil), sounds...)
		soundsMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sounds":      list,
			"pinRequired": pinCode != "",
		})
	})

	mux.HandleFunc("/api/sounds/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			Sounds []struct {
				Key   string `json:"key"`
				Label string `json:"label"`
			} `json:"sounds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		soundsMu.Lock()
		newSounds := append([]SoundItem(nil), defaultSounds...)
		newMap := make(map[string]SoundItem, len(defaultSounds)+len(req.Sounds))
		for _, item := range defaultSounds {
			newMap[item.Key] = item
		}
		for _, s := range req.Sounds {
			k := strings.TrimSpace(s.Key)
			lbl := strings.TrimSpace(s.Label)
			if k == "" || lbl == "" || k == "none" || k == "auto" {
				continue
			}
			if _, exists := newMap[k]; exists {
				continue
			}
			item := SoundItem{Key: k, Label: lbl}
			newSounds = append(newSounds, item)
			newMap[k] = item
		}
		sounds = newSounds
		soundMap = newMap
		count := len(sounds)
		soundsMu.Unlock()
		log.Printf("Synced sounds list from client: %d total", count)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "count": count})
	})

	mux.HandleFunc("/api/stickers", func(w http.ResponseWriter, r *http.Request) {
		list := stickerFiles
		if list == nil {
			list = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"stickers": list})
	})

	if stickersDir != "" {
		fs := http.StripPrefix("/stickers/", http.FileServer(http.Dir(stickersDir)))
		mux.Handle("/stickers/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			fs.ServeHTTP(w, r)
		}))
	}
	if assetsDir != "" {
		afs := http.StripPrefix("/assets/", http.FileServer(http.Dir(assetsDir)))
		mux.Handle("/assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=300")
			afs.ServeHTTP(w, r)
		}))
	}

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
		var toSave []BalanceRecord
		for _, vv := range viewers {
			toSave = append(toSave, BalanceRecord{
				ID:        vv.ID,
				Name:      vv.Name,
				AvatarURL: vv.AvatarURL,
				Coins:     vv.Coins,
			})
		}
		authMu.Unlock()
		dbSaveViewersBatch(toSave)
		log.Printf("Restored %d viewer balances from client", restoredCount)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "restoredCount": restoredCount})
	})

	mux.HandleFunc("/api/streamer/set", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		streamerDiscordID = strings.TrimSpace(req.ID)
		idOut := streamerDiscordID
		authMu.Unlock()
		dbSaveSetting("streamer_discord_id", idOut)
		log.Printf("Streamer Discord ID set to: %s", idOut)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "streamerDiscordId": idOut})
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
		if id == "" || req.Delta < 1 || req.Delta > 100 {
			http.Error(w, "Можно закинуть от 1 до 100 биткоинов за раз", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		v, ok := viewers[id]
		if !ok {
			authMu.Unlock()
			http.Error(w, "Зритель не найден", http.StatusNotFound)
			return
		}
		if prev, exists := lastStreamerGrant[id]; exists {
			if rem := 5*time.Hour - time.Since(prev); rem > 0 {
				authMu.Unlock()
				h := int(rem.Hours())
				m := int(rem.Minutes()) % 60
				http.Error(w, fmt.Sprintf("Этому зрителю уже выдавали ₿! Следующая выдача через %d ч %d мин", h, m), http.StatusTooManyRequests)
				return
			}
		}
		grantNow := time.Now()
		lastStreamerGrant[id] = grantNow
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
		dbSaveViewerGrant(updated.ID, updated.Name, updated.AvatarURL, updated.Coins, grantNow)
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
			if !isStreamLive() {
				http.Error(w, "🔴 Стрим оффлайн — донаты откроются, когда стример запустит приложение", http.StatusBadRequest)
				return
			}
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
			var toSave []BalanceRecord
			authMu.Lock()
			if v.Coins < cost {
				have := v.Coins
				authMu.Unlock()
				http.Error(w, fmt.Sprintf("Не хватает биткоинов! Нужно %d, у тебя %d", cost, have), http.StatusPaymentRequired)
				return
			}
			v.Coins -= cost
			v.Modified = true
			toSave = append(toSave, BalanceRecord{ID: v.ID, Name: v.Name, AvatarURL: v.AvatarURL, Coins: v.Coins})
			if streamerDiscordID != "" && v.ID != streamerDiscordID {
				sv, ok := viewers[streamerDiscordID]
				if !ok {
					sv = &Viewer{ID: streamerDiscordID, Name: "Стример", Modified: true}
					viewers[streamerDiscordID] = sv
				}
				sv.Coins += cost
				sv.Modified = true
				toSave = append(toSave, BalanceRecord{ID: sv.ID, Name: sv.Name, AvatarURL: sv.AvatarURL, Coins: sv.Coins})
				log.Printf("Credited +%d BTC to streamer (%s) from %s", cost, streamerDiscordID, v.Name)
			}
			authMu.Unlock()
			dbSaveViewersBatch(toSave)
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
		durationMs := 3500 + len([]rune(spokenText))*65
		if durationMs < 5000 {
			durationMs = 5000
		}
		if durationMs > 15000 {
			durationMs = 15000
		}

		req.Sticker = strings.TrimSpace(req.Sticker)
		if req.Sticker != "" && !stickerSet[req.Sticker] {
			req.Sticker = ""
		}

		ev := DonateEvent{
			Type:        "donate",
			ID:          id,
			Name:        req.Name,
			DiscordName: discordName,
			Amount:      req.Amount,
			Message:     req.Message,
			SoundKey:    soundKey,
			Sticker:     req.Sticker,
			DurationMs:  durationMs,
		}
		seq := broker.Publish(ev)
		triggerAIDonateReply(broker, req.Name, req.Amount, req.Message)
		if discordName != "" && discordName != req.Name {
			log.Printf("Donate sent #%d: %s (Discord: %s) (%s): %s [%dms]", seq, req.Name, discordName, req.Amount, req.Message, durationMs)
		} else {
			log.Printf("Donate sent #%d: %s (%s): %s [%dms]", seq, req.Name, req.Amount, req.Message, durationMs)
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
		req.Sticker = strings.TrimSpace(req.Sticker)
		if req.Sticker != "" && !stickerSet[req.Sticker] {
			req.Sticker = ""
		}
		if req.Name == "" {
			req.Name = "Зритель"
		}
		if req.Message == "" && req.Sticker == "" {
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
			Sticker:     req.Sticker,
		}
		seq := broker.Publish(ev)
		triggerAIChatReply(broker, req.Name, req.Message)
		log.Printf("Chat #%d: %s: %s", seq, req.Name, req.Message)

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"id":%q}`, id)
	})

	mux.HandleFunc("/api/prediction", func(w http.ResponseWriter, r *http.Request) {
		v := getSessionViewer(r)
		authMu.Lock()
		yesCount, noCount := 0, 0
		betsList := make([]Bet, 0, len(prediction.Bets))
		for _, b := range prediction.Bets {
			if b.Side == "yes" {
				yesCount++
			} else if b.Side == "no" {
				noCount++
			}
			betsList = append(betsList, b)
		}
		sort.Slice(betsList, func(i, j int) bool {
			return betsList[i].Amount > betsList[j].Amount
		})
		var myBet *Bet
		if v != nil {
			if b, ok := prediction.Bets[v.ID]; ok {
				cp := b
				myBet = &cp
			}
		}
		resp := map[string]any{
			"id":       prediction.ID,
			"title":    prediction.Title,
			"status":   prediction.Status,
			"yesPool":  prediction.YesPool,
			"noPool":   prediction.NoPool,
			"yesCount": yesCount,
			"noCount":  noCount,
			"winner":   prediction.Winner,
			"myBet":    myBet,
			"bets":     betsList,
		}
		authMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/api/prediction/bet", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Сначала войди через Discord!", http.StatusUnauthorized)
			return
		}
		if !isStreamLive() {
			http.Error(w, "🔴 Стрим оффлайн — ставки откроются, когда стример запустит приложение", http.StatusBadRequest)
			return
		}
		var req struct {
			Side   string `json:"side"`
			Amount int64  `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		if req.Side != "yes" && req.Side != "no" {
			http.Error(w, "Выбери Да или Нет", http.StatusBadRequest)
			return
		}
		if req.Amount < 1 {
			http.Error(w, "Ставка должна быть от 1 монеты", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		if prediction.Status != "open" {
			authMu.Unlock()
			http.Error(w, "Приём ставок сейчас закрыт", http.StatusBadRequest)
			return
		}
		if prev, ok := prediction.Bets[v.ID]; ok && prev.Side != req.Side {
			authMu.Unlock()
			http.Error(w, "Ты уже поставил на другой исход!", http.StatusBadRequest)
			return
		}
		if v.Coins < req.Amount {
			have := v.Coins
			authMu.Unlock()
			http.Error(w, fmt.Sprintf("Не хватает биткоинов! Нужно %d, у тебя %d", req.Amount, have), http.StatusPaymentRequired)
			return
		}
		v.Coins -= req.Amount
		v.Modified = true
		curBet := prediction.Bets[v.ID]
		curBet.Name = v.Name
		curBet.Side = req.Side
		curBet.Amount += req.Amount
		prediction.Bets[v.ID] = curBet
		if req.Side == "yes" {
			prediction.YesPool += req.Amount
		} else {
			prediction.NoPool += req.Amount
		}
		coinsLeft := v.Coins
		snapID, snapName, snapAvatar := v.ID, v.Name, v.AvatarURL
		authMu.Unlock()
		dbSaveViewer(snapID, snapName, snapAvatar, coinsLeft)

		sideLabel := "на ДА"
		if req.Side == "no" {
			sideLabel = "на НЕТ"
		}
		broker.Publish(DonateEvent{
			Type:    "prediction",
			ID:      prediction.ID,
			Name:    v.Name,
			Amount:  strconv.FormatInt(req.Amount, 10),
			Message: sideLabel,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "coins": coinsLeft})
	})

	mux.HandleFunc("/api/prediction/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = "Выиграет эту катку?"
		}
		authMu.Lock()
		if prediction.Status == "open" || prediction.Status == "locked" {
			authMu.Unlock()
			http.Error(w, "Сначала заверши текущую ставку!", http.StatusBadRequest)
			return
		}
		prediction = Prediction{
			ID:        randomHex(6),
			Title:     title,
			Status:    "open",
			Bets:      make(map[string]Bet),
			CreatedAt: time.Now(),
		}
		authMu.Unlock()
		log.Printf("Prediction started: %s", title)
		broker.Publish(DonateEvent{Type: "prediction", ID: prediction.ID})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/prediction/lock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		authMu.Lock()
		if prediction.Status == "open" {
			prediction.Status = "locked"
		}
		authMu.Unlock()
		broker.Publish(DonateEvent{Type: "prediction", ID: prediction.ID})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	mux.HandleFunc("/api/prediction/resolve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if syncSecret != "" && r.Header.Get("X-Sync-Secret") != syncSecret {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var req struct {
			Winner string `json:"winner"` // "yes", "no", "cancel"
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		if req.Winner != "yes" && req.Winner != "no" && req.Winner != "cancel" {
			http.Error(w, "Invalid winner", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		if prediction.Status != "open" && prediction.Status != "locked" {
			authMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true,"alreadyResolved":true}`)
			return
		}
		totalPool := prediction.YesPool + prediction.NoPool
		winPool := prediction.YesPool
		if req.Winner == "no" {
			winPool = prediction.NoPool
		}
		if req.Winner == "cancel" || winPool == 0 {
			for uid, b := range prediction.Bets {
				if v, ok := viewers[uid]; ok {
					v.Coins += b.Amount
					v.Modified = true
				}
				b.Payout = b.Amount
				prediction.Bets[uid] = b
			}
			if req.Winner == "cancel" {
				prediction.Status = "cancelled"
			} else {
				prediction.Status = "resolved"
				prediction.Winner = req.Winner
			}
		} else {
			for uid, b := range prediction.Bets {
				if b.Side == req.Winner {
					payout := (b.Amount * totalPool) / winPool
					minWin := (b.Amount*3 + 1) / 2 // Минимум x1.5 при победе
					if payout < minWin {
						payout = minWin
					}
					if v, ok := viewers[uid]; ok {
						v.Coins += payout
						v.Modified = true
					}
					b.Payout = payout
				} else {
					b.Payout = 0
				}
				prediction.Bets[uid] = b
			}
			prediction.Status = "resolved"
			prediction.Winner = req.Winner
		}
		statusOut := prediction.Status
		winnerOut := prediction.Winner
		var toSave []BalanceRecord
		for uid := range prediction.Bets {
			if v, ok := viewers[uid]; ok {
				toSave = append(toSave, BalanceRecord{ID: v.ID, Name: v.Name, AvatarURL: v.AvatarURL, Coins: v.Coins})
			}
		}
		authMu.Unlock()
		dbSaveViewersBatch(toSave)
		if winnerOut == "yes" {
			grantVictoryCaravanBonus()
		}
		log.Printf("Prediction resolved: status=%s winner=%s pool=%d", statusOut, winnerOut, totalPool)
		broker.Publish(DonateEvent{Type: "prediction", ID: prediction.ID})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": statusOut, "winner": winnerOut})
	})

	mux.HandleFunc("/api/wheel", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cost":     wheelSpinCost,
			"sectors":  wheelSectors,
			"hasModel": assetsDir != "",
		})
	})

	registerCaravanRoutes(mux)

	mux.HandleFunc("/api/wheel/spin", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Сначала войди через Discord!", http.StatusUnauthorized)
			return
		}
		idx := pickWheelSector()
		sec := wheelSectors[idx]
		authMu.Lock()
		if v.Coins < wheelSpinCost {
			have := v.Coins
			authMu.Unlock()
			http.Error(w, fmt.Sprintf("Не хватает биткоинов! Нужно %d, у тебя %d", wheelSpinCost, have), http.StatusPaymentRequired)
			return
		}
		v.Coins -= wheelSpinCost
		v.Coins += sec.Payout
		v.Modified = true
		coinsLeft := v.Coins
		vName := v.Name
		snapID, snapAvatar := v.ID, v.AvatarURL
		authMu.Unlock()
		dbSaveViewer(snapID, vName, snapAvatar, coinsLeft)

		wonItemName := ""
		wonItemRarity := ""
		if sec.Candies > 0 || sec.Rerolls > 0 || sec.Arcana || sec.RandomItem {
			wonItemName, wonItemRarity = grantWheelCaravanReward(snapID, sec.Candies, sec.Rerolls, sec.Arcana, sec.RandomItem)
		}

		if sec.Arcana && wonItemName != "" {
			broker.Publish(DonateEvent{
				Type:    "chat",
				ID:      randomHex(6),
				Name:    "🎡 Колесо ЦМки",
				Message: fmt.Sprintf("🌟 ДЖЕКПОТ! %s выбил Аркану «%s»!", vName, wonItemName),
			})
		} else if sec.RandomItem && wonItemName != "" && (wonItemRarity == "mythical" || wonItemRarity == "immortal") {
			broker.Publish(DonateEvent{
				Type:    "chat",
				ID:      randomHex(6),
				Name:    "🎡 Колесо ЦМки",
				Message: fmt.Sprintf("🎁 %s выкрутил %s: «%s»!", vName, wonItemRarity, wonItemName),
			})
		} else if sec.Payout >= 150 || sec.Candies > 0 || sec.Rerolls >= 5 {
			broker.Publish(DonateEvent{
				Type:    "chat",
				ID:      randomHex(6),
				Name:    "🎡 Колесо ЦМки",
				Message: fmt.Sprintf("%s выкрутил %s!", vName, sec.Label),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sectorIndex":   idx,
			"label":         sec.Label,
			"payout":        sec.Payout,
			"spinAgain":     sec.SpinAgain,
			"candies":       sec.Candies,
			"rerolls":       sec.Rerolls,
			"arcana":        sec.Arcana,
			"randomItem":    sec.RandomItem,
			"wonItem":       wonItemName,
			"wonItemRarity": wonItemRarity,
			"coins":         coinsLeft,
			"sectors":       wheelSectors,
		})
	})

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("Donate server listening on http://localhost%s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

const sendPageHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Донат стримеру Райымбечному</title>
<link rel="icon" type="image/png" href="/icon.png">
<style>
  * { box-sizing: border-box; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; }
  body { margin: 0; min-height: 100vh; background: #0e0e14; color: #f5f5f7; display: flex; align-items: center; justify-content: center; padding: 16px; }
  .card { width: 100%; max-width: 440px; background: #181824; border: 1px solid #2b2b3d; border-radius: 16px; padding: 24px; box-shadow: 0 20px 50px rgba(0,0,0,0.5); transition: max-width .2s ease; }
  .card.wide { max-width: 680px; }
  .card.armory-wide { max-width: 1080px; }
  /* Dota 2 Armory & Candyworks Mockup */
  .d2-subnav { display:flex; align-items:center; justify-content:space-between; gap:12px; border-bottom:1px solid #2b323d; padding-bottom:10px; margin-bottom:14px; flex-wrap:wrap; }
  .d2-subtabs { display:flex; gap:16px; align-items:center; }
  .d2-subtab { background:none; border:none; color:#7b8494; font-size:13px; font-weight:700; letter-spacing:.06em; text-transform:uppercase; cursor:pointer; padding:4px 0; border-bottom:2px solid transparent; transition:color .15s, border-color .15s; }
  .d2-subtab:hover { color:#cbd5e1; }
  .d2-subtab.active { color:#fff; border-bottom-color:#eab308; }
  .d2-badge-demo { font-size:11px; background:#232834; border:1px solid #384152; color:#94a3b8; padding:3px 8px; border-radius:6px; }
  .d2-caravan-wrap { display:grid; grid-template-columns: 1fr 290px; gap:16px; align-items:start; }
  @media (max-width: 860px) { .d2-caravan-wrap { grid-template-columns: 1fr; } }
  .d2-slots { display:grid; grid-template-columns: repeat(3, 1fr); gap:12px; }
  @media (max-width: 600px) { .d2-slots { grid-template-columns: 1fr; } }
  .d2-slot { position:relative; min-height:310px; background: linear-gradient(180deg, #161a23 0%, #0d1016 70%, #151922 100%); border:1px solid #2c3444; border-radius:8px; padding:14px 10px 12px; display:flex; flex-direction:column; align-items:center; justify-content:space-between; overflow:hidden; transition:transform .2s, border-color .2s, opacity .2s; }
  .d2-slot.rolling { opacity:.35; transform:scale(0.96); }
  .d2-slot.arcana { border-color:#38bdf8; box-shadow: inset 0 0 40px rgba(45,212,191,0.22), 0 0 22px rgba(45,212,191,0.22); background: radial-gradient(circle at 50% 45%, rgba(45,212,191,0.28) 0%, #101820 68%, #0a0d12 100%); }
  .d2-slot.arcana::before { content:''; position:absolute; inset:0; background: radial-gradient(circle at 30% 25%, rgba(250,204,21,0.22) 0%, transparent 45%), radial-gradient(circle at 75% 60%, rgba(56,189,248,0.25) 0%, transparent 50%); pointer-events:none; animation: d2Glow 2.4s ease-in-out infinite alternate; }
  @keyframes d2Glow { from { opacity:.65; } to { opacity:1; } }
  .d2-slot-tag { font-size:10px; text-transform:uppercase; letter-spacing:.08em; padding:2px 7px; border-radius:4px; background:rgba(0,0,0,0.55); border:1px solid #334155; color:#94a3b8; z-index:1; }
  .d2-slot-tag.t-common { color:#b0c3d9; border-color:#64748b; }
  .d2-slot-tag.t-uncommon { color:#5e98d9; border-color:#5e98d9; }
  .d2-slot-tag.t-rare { color:#60a5fa; border-color:#4b69ff; }
  .d2-slot-tag.t-mythical { color:#c084fc; border-color:#8847ff; }
  .d2-slot-tag.t-immortal { color:#fbbf24; border-color:#e4ae39; }
  .d2-slot-tag.t-arcana { color:#ade55c; border-color:#ade55c; }
  .d2-slot .d2-rarity-bar { position:absolute; bottom:0; left:0; right:0; }
  .d2-slot-img { width:128px; height:96px; object-fit:cover; border-radius:6px; filter: drop-shadow(0 10px 18px rgba(0,0,0,0.85)); z-index:1; margin:10px 0; }
  .d2-slot-name { font-size:13px; font-weight:700; color:#e2e8f0; text-align:center; line-height:1.25; min-height:32px; z-index:1; }
  .d2-candies-row { display:flex; flex-wrap:wrap; justify-content:center; gap:4px; margin:8px 0 10px; min-height:26px; z-index:1; }
  .d2-candy-ico { width:22px; height:22px; font-size:18px; line-height:1; display:inline-flex; align-items:center; justify-content:center; transition:opacity .15s, filter .15s, transform .15s; filter: drop-shadow(0 2px 3px rgba(0,0,0,0.6)); user-select:none; }
  .d2-candy-ico.missing { opacity:0.22; filter:grayscale(1) brightness(0.65); }
  .d2-btn-metal { width:100%; padding:8px 10px; background: linear-gradient(180deg, #323946 0%, #1d222b 100%); border:1px solid #525d73; border-radius:4px; color:#e2e8f0; font-size:12px; font-weight:700; letter-spacing:.06em; text-transform:uppercase; cursor:pointer; z-index:1; }
  .d2-btn-metal:hover { background: linear-gradient(180deg, #414a5b 0%, #262d38 100%); border-color:#94a3b8; }
  .d2-btn-metal:disabled { opacity:.45; cursor:not-allowed; }
  .d2-reroll-bar { margin-top:12px; padding:10px 12px; background:#11151d; border:1px solid #28303e; border-radius:8px; display:flex; align-items:center; justify-content:space-between; gap:12px; flex-wrap:wrap; }
  .d2-dice-row { display:flex; gap:5px; align-items:center; flex-wrap:wrap; }
  .d2-die { width:22px; height:22px; border-radius:5px; display:inline-flex; align-items:center; justify-content:center; font-size:13px; background:#1e293b; border:1px solid #475569; color:#86efac; transition:opacity .2s; }
  .d2-die.used { opacity:.22; filter:grayscale(1); }
  .d2-sidebar { background: linear-gradient(180deg, #5c4636 0%, #3d2e24 22%, #2c221b 100%); border:1px solid #6e5543; border-radius:6px; padding:12px; box-shadow: inset 0 1px 0 rgba(255,255,255,0.12); }
  .d2-pot-head { display:flex; align-items:center; justify-content:space-between; gap:8px; padding-bottom:10px; border-bottom:1px solid rgba(255,255,255,0.12); margin-bottom:10px; }
  .d2-pot-count { font-size:24px; font-weight:800; color:#fff; line-height:1; }
  .d2-candy-grid { display:grid; grid-template-columns: repeat(10, minmax(0, 1fr)); gap:3px; margin-bottom:12px; width:100%; }
  .d2-candy-cell { aspect-ratio:1/1; min-width:0; overflow:hidden; background:rgba(15,11,9,0.55); border:1px solid rgba(255,255,255,0.08); border-radius:3px; display:flex; align-items:center; justify-content:center; padding:2px; }
  .d2-candy-cell .d2-candy-ico { width:100%; height:100%; max-width:18px; max-height:18px; }
  .d2-candy-cell.empty { opacity:0.35; }
  .d2-recipe-list { display:flex; flex-direction:column; gap:5px; margin-bottom:10px; }
  .d2-recipe-row { display:grid; grid-template-columns: 1fr 24px 1fr; align-items:center; gap:6px; background:rgba(18,13,10,0.55); border:1px solid rgba(255,255,255,0.09); border-radius:4px; padding:5px 8px; cursor:pointer; }
  .d2-recipe-row:hover { border-color:#38bdf8; background:rgba(28,22,18,0.85); }
  .d2-recipe-side { display:flex; align-items:center; gap:3px; flex-wrap:wrap; }
  .d2-recipe-side.right { justify-content:flex-end; }
  .d2-recipe-arrow { width:22px; height:22px; border-radius:50%; display:inline-flex; align-items:center; justify-content:center; font-size:10px; font-weight:900; }
  .d2-recipe-arrow.ready { background:radial-gradient(circle,#38bdf8,#0284c7); color:#fff; box-shadow:0 0 8px rgba(56,189,248,0.6); }
  .d2-recipe-arrow.dim { background:#27272a; color:#71717a; }
  .d2-cpick-wrap { position:relative; flex:1; min-width:0; }
  .d2-cpick-btn { width:100%; display:flex; align-items:center; justify-content:space-between; gap:4px; background:#141016; border:1px solid #4a3b4f; border-radius:4px; padding:5px 7px; cursor:pointer; color:#e2e8f0; min-height:32px; }
  .d2-cpick-btn:hover { border-color:#38bdf8; }
  .d2-cpick-icons { display:flex; align-items:center; gap:2px; }
  .d2-cpick-icons .d2-candy-ico { width:17px; height:17px; }
  .d2-cpick-menu { display:none; position:absolute; bottom:100%; left:0; right:0; margin-bottom:4px; background:#18131d; border:1px solid #524360; border-radius:6px; padding:4px; z-index:20; box-shadow:0 8px 20px rgba(0,0,0,0.75); }
  .d2-cpick-menu.open { display:block; }
  .d2-cpick-opt { display:flex; align-items:center; gap:6px; padding:5px 6px; border-radius:4px; cursor:pointer; font-size:11px; color:#e2e8f0; }
  .d2-cpick-opt:hover { background:#292033; }
  .d2-cpick-opt .d2-candy-ico { width:18px; height:18px; flex-shrink:0; }
  .d2-armory-controls { display:flex; align-items:center; justify-content:space-between; gap:10px; flex-wrap:wrap; margin-bottom:12px; font-size:12px; color:#94a3b8; }
  .d2-armory-checks { display:flex; gap:12px; align-items:center; flex-wrap:wrap; }
  .d2-armory-checks label { display:inline-flex; align-items:center; gap:5px; margin:0; cursor:pointer; font-size:12px; color:#cbd5e1; }
  .d2-armory-sort { display:flex; gap:8px; align-items:center; flex-wrap:wrap; }
  .d2-armory-sort select, .d2-armory-sort input { margin:0; padding:6px 10px; font-size:12px; width:auto; min-width:130px; background:#0f131a; border:1px solid #2c3545; border-radius:6px; }
  .d2-grid { display:grid; grid-template-columns: repeat(4, 1fr); gap:10px; }
  @media (max-width: 780px) { .d2-grid { grid-template-columns: repeat(2, 1fr); } }
  .d2-item-card { position:relative; background: linear-gradient(180deg, #1d222c 0%, #11141b 100%); border:1px solid #2c3342; border-radius:4px; overflow:hidden; display:flex; flex-direction:column; transition:transform .15s, border-color .15s; }
  .d2-item-card:hover { transform:translateY(-2px); border-color:#64748b; }
  .d2-price-tag { position:absolute; top:6px; left:6px; background:rgba(10,13,18,0.86); border:1px solid #334155; color:#e2e8f0; font-size:10px; font-weight:700; padding:2px 6px; border-radius:3px; z-index:2; }
  .d2-col-tag { position:absolute; top:6px; right:6px; background:rgba(6,40,24,0.9); border:1px solid #22c55e; color:#4ade80; font-size:9px; font-weight:700; padding:2px 6px; border-radius:3px; z-index:2; }
  .d2-col-tag.mkt { background:rgba(10,28,50,0.9); border-color:#38bdf8; color:#38bdf8; }
  .d2-item-thumb { width:100%; height:94px; object-fit:cover; display:block; background:#0c0f15; }
  .d2-item-body { padding:7px 8px; text-align:center; flex:1; display:flex; flex-direction:column; justify-content:space-between; }
  .d2-item-title { font-size:12px; font-weight:700; color:#e2e8f0; white-space:nowrap; overflow:hidden; text-overflow:ellipsis; }
  .d2-item-slot { font-size:10px; color:#7b8494; text-transform:uppercase; margin-top:2px; letter-spacing:.04em; }
  .d2-item-foot { margin-top:6px; padding-top:5px; border-top:1px solid #252b38; display:flex; align-items:center; justify-content:space-between; font-size:10px; font-weight:700; color:#cbd5e1; }
  .d2-sell-btn { background:#232a36; border:1px solid #3e495e; color:#ffd166; font-size:10px; font-weight:700; padding:2px 7px; border-radius:3px; cursor:pointer; }
  .d2-sell-btn:hover { background:#313b4c; }
  .d2-rarity-bar { height:4px; width:100%; }
  .r-common { background:#b0c3d9; }
  .r-uncommon { background:#5e98d9; }
  .r-rare { background:#4b69ff; }
  .r-mythical { background:#8847ff; }
  .r-immortal { background:#e4ae39; }
  .r-arcana { background:#ade55c; }
  h1 { margin: 0 0 18px; font-size: 22px; text-align: center; color: #ffd166; }
  label { display: block; font-size: 13px; color: #a8a8be; margin-bottom: 6px; }
  input[type="text"], textarea, select {
    width: 100%; background: #101018; border: 1px solid #2f2f45; border-radius: 10px;
    color: #fff; padding: 12px; font-size: 15px; margin-bottom: 14px; outline: none;
  }
  input[type="text"]:focus, textarea:focus, select:focus { border-color: #ffd166; }
  textarea { resize: vertical; min-height: 96px; }
  .row { display: flex; gap: 10px; align-items: flex-end; }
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
  .wheel-stage { position: relative; width: 100%; height: 400px; display: flex; align-items: center; justify-content: center; overflow: hidden; margin-bottom: 12px; }
  .wheel-tilt { transform: perspective(820px) rotateX(52deg); transform-style: preserve-3d; }
  #wheelCanvas { width: 520px; height: 520px; display: block; filter: drop-shadow(0 20px 28px rgba(0,0,0,0.85)); }
  .cm-center { position: absolute; left: 50%; top: 50%; transform: translate(-50%, -62%); width: 205px; height: 245px; pointer-events: none; z-index: 3; transition: transform .35s ease, filter .35s ease; }
  .cm-center.casting { animation: cmUlt 0.7s ease-in-out infinite alternate; filter: drop-shadow(0 0 18px #38bdf8) brightness(1.18); }
  @keyframes cmUlt { from { transform: translate(-50%, -64%) scale(1.03); } to { transform: translate(-50%, -72%) scale(1.07); } }
  #snowCanvas { position: absolute; inset: 0; width: 100%; height: 100%; pointer-events: none; z-index: 4; }
  .cm-pedestal { position: absolute; left: 50%; top: 50%; transform: translate(-50%, -44%) perspective(520px) rotateX(55deg); width: 148px; height: 148px; border-radius: 50%; background: radial-gradient(circle, #38bdf8 0%, #1e293b 55%, #0f172a 100%); border: 4px solid #64748b; box-shadow: 0 0 22px rgba(56,189,248,0.65); z-index: 2; pointer-events: none; }
  .wheel-gem { position: absolute; left: 50%; bottom: 18px; transform: translateX(-50%); width: 0; height: 0; border-left: 14px solid transparent; border-right: 14px solid transparent; border-bottom: 28px solid #38bdf8; filter: drop-shadow(0 0 10px #38bdf8); z-index: 4; }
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
      <div class="coins" id="coinsBox"><span id="uCoins">0</span> ₿</div>
      <a href="/auth/logout" style="font-size:11px;color:#a8a8be;text-decoration:none;">Выйти</a>
    </div>
  </div>
  <div id="topCollectionBar" style="display:none;background:#101018;border:1px solid #262638;border-radius:10px;padding:7px 11px;margin:-6px 0 12px;font-size:11px;color:#cbd5e1;text-align:center;line-height:1.45;"></div>
  <div id="mainApp">
  <div id="offlineNotice" style="display:none;background:#2a171c;border:1px solid #ef4444;color:#fca5a5;border-radius:10px;padding:10px 12px;font-size:12px;text-align:center;margin-bottom:12px;">
    🔴 Стрим оффлайн — донаты на экран и майнинг ₿ откроются на стриме (Колесо и Арсенал работают 24/7!)
  </div>
  <div class="tabs">
    <button type="button" class="tab active" onclick="switchTab('donate', this)">💸 Донат</button>
    <button type="button" class="tab" onclick="switchTab('chat', this)">💬 Чат</button>
    <button type="button" class="tab" id="predTabBtn" onclick="switchTab('pred', this)">🎲 Ставки</button>
    <button type="button" class="tab" onclick="switchTab('wheel', this)">🎡 Колесо</button>
    <button type="button" class="tab" onclick="switchTab('armory', this)">🎒 Арсенал</button>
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
      <label>Музыка / звук уведомления</label>
      <select id="sound">
        <option value="none">Без звука (только озвучка)</option>
      </select>
      <label>Стикер к донату</label>
      <select id="stickerSelect">
        <option value="">Без стикера</option>
      </select>
      <label>Сообщение (озвучится голосом)</label>
      <textarea id="message" placeholder="Пиши сюда что-нибудь смешное..." maxlength="250"></textarea>
    </div>
    <div id="chatFields" style="display:none;">
      <div class="chat-log" id="chatLog"><div id="chatEmpty" style="color:#6b6b84;font-size:13px;">История чата (пока пусто — сообщения появятся здесь)...</div></div>
      <div id="chatStickers" style="display:none;flex-wrap:wrap;gap:6px;margin-bottom:10px;background:#101018;border:1px solid #2f2f45;border-radius:10px;padding:8px;"></div>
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
  <div id="predFields" style="display:none;">
    <div style="background:#101018;border:1px solid #2f2f45;border-radius:12px;padding:14px;margin-bottom:14px;">
      <div style="display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:8px;">
        <b id="predTitle" style="color:#ffd166;font-size:16px;">Нет активной ставки</b>
        <span id="predBadge" style="font-size:12px;color:#a8a8be;">Ожидание</span>
      </div>
      <div style="display:flex;justify-content:space-between;font-size:13px;margin-bottom:6px;">
        <span style="color:#4ade80;">✅ Да: <b id="predYesPool">0</b> ₿ (<span id="predYesMult">x1.00</span>)</span>
        <span style="color:#f87171;">❌ Нет: <b id="predNoPool">0</b> ₿ (<span id="predNoMult">x1.00</span>)</span>
      </div>
      <div style="height:8px;background:#232334;border-radius:99px;overflow:hidden;display:flex;">
        <div id="predBarYes" style="width:50%;background:#4ade80;transition:width .25s;"></div>
        <div id="predBarNo" style="width:50%;background:#f87171;transition:width .25s;"></div>
      </div>
      <div id="predMyBet" style="margin-top:8px;font-size:12px;color:#a8a8be;"></div>
    </div>
    <div id="predBetControls" style="display:none;">
      <label>Сколько биткоинов поставить</label>
      <input type="text" id="predAmt" inputmode="numeric" value="50" maxlength="9" oninput="this.value=this.value.replace(/[^0-9]/g,'').replace(/^0+/,''); updatePredPreview();">
      <div id="predPreview" style="font-size:12px;color:#a8a8be;margin-bottom:12px;"></div>
      <div class="row">
        <button type="button" onclick="placeBet('yes')" style="background:#22c55e;color:#052e16;">✅ Ставка на ДА</button>
        <button type="button" onclick="placeBet('no')" style="background:#ef4444;color:#fff;">❌ Ставка на НЕТ</button>
      </div>
    </div>
    <div class="status" id="predStatus"></div>
  </div>
  <div id="wheelFields" style="display:none;">
    <div class="wheel-stage">
      <div class="wheel-tilt"><canvas id="wheelCanvas" width="540" height="540"></canvas></div>
      <div class="cm-pedestal"></div>
      <div id="cmSlot" class="cm-center"></div>
      <canvas id="snowCanvas" width="420" height="290"></canvas>
      <div class="wheel-gem"></div>
    </div>
    <button type="button" id="spinBtn" onclick="spinWheel()" style="width:100%;padding:14px;border:none;border-radius:10px;font-size:16px;font-weight:700;background:linear-gradient(135deg,#38bdf8,#2563eb);color:#fff;cursor:pointer;">❄️ Крутить за 10 ₿</button>
    <div class="status" id="wheelStatus"></div>
  </div>
  <div id="armoryFields" style="display:none;">
    <div class="d2-subnav">
      <div class="d2-subtabs">
        <button type="button" class="d2-subtab active" id="subTabCaravan" onclick="switchArmorySub('caravan')">🍬 Конфетный караван</button>
        <button type="button" class="d2-subtab" id="subTabItems" onclick="switchArmorySub('items')">📦 Все предметы</button>
        <button type="button" class="d2-subtab" id="subTabMarket" onclick="switchArmorySub('market')">🏪 Торговая площадка</button>
      </div>
      <span class="d2-badge-demo" id="armorySummaryBadge">🎁 Победа в Доте: +1 реролл и +2 конфеты</span>
    </div>

    <div id="armoryCaravanView">
      <div class="d2-caravan-wrap">
        <div>
          <div class="d2-slots" id="caravanSlots"></div>
          <div class="d2-reroll-bar">
            <div class="d2-dice-row" id="rerollDice"></div>
            <button type="button" class="d2-btn-metal" style="width:auto;padding:9px 16px;" id="rerollBtn" onclick="rerollCaravan()">🎲 ОБНОВИТЬ ПРЕДМЕТЫ</button>
          </div>
          <div style="font-size:11px;color:#7b8494;margin-top:8px;" id="caravanStatus">Нажми «Обновить предметы», чтобы прокрутить 3 слота (бесплатно до 10 рероллов).</div>
        </div>
        <div class="d2-sidebar">
          <div class="d2-pot-head">
            <div style="display:flex;align-items:center;gap:10px;">
              <svg viewBox="0 0 40 40" style="width:38px;height:38px;flex-shrink:0;filter:drop-shadow(0 3px 6px rgba(0,0,0,0.65));"><path d="M14 9l-3-5h18l-3 5z" fill="#a855f7"/><rect x="13" y="8" width="14" height="4" rx="2" fill="#facc15"/><path d="M11 13c-5 6-5 19 0 22h18c5-3 5-16 0-22z" fill="#9d174d" stroke="#fbcfe8" stroke-width="1.2"/><path d="M15 13c-2 7-2 15 0 22M20 13v22M25 13c2 7 2 15 0 22" stroke="#f472b6" stroke-width="2.2" opacity=".55" fill="none"/><circle cx="15" cy="12" r="2.2" fill="#4ade80"/><circle cx="25" cy="12" r="2.2" fill="#38bdf8"/></svg>
              <div>
                <div class="d2-pot-count" id="candyTotal">0</div>
                <div style="font-size:10px;color:#e7d7c9;letter-spacing:.06em;">КОНФЕТЫ</div>
              </div>
            </div>
            <button type="button" class="d2-btn-metal" style="width:auto;padding:7px 11px;font-size:10px;" id="buyBagBtn" onclick="buyCandyBag()">ЗАПОЛНИТЬ (500 ₿)</button>
          </div>
          <div style="font-size:10px;color:#e7d7c9;letter-spacing:.08em;margin-bottom:6px;text-align:center;font-weight:700;">ВАШИ КОНФЕТЫ</div>
          <div class="d2-candy-grid" id="candyBagGrid"></div>
          <div style="font-size:10px;color:#e7d7c9;letter-spacing:.08em;margin-bottom:6px;text-align:center;font-weight:700;">ОБМЕН КОНФЕТ</div>
          <div class="d2-recipe-list" id="candyRecipes"></div>
          <div style="font-size:10px;color:#e7d7c9;letter-spacing:.08em;margin-bottom:6px;text-align:center;font-weight:700;">СВОЙ РЕЦЕПТ (3 → 1)</div>
          <div style="display:flex;gap:6px;align-items:center;">
            <div class="d2-cpick-wrap">
              <button type="button" class="d2-cpick-btn" id="customFromBtn" onclick="toggleCandyMenu('from', event)"></button>
              <div class="d2-cpick-menu" id="customFromMenu"></div>
            </div>
            <span class="d2-recipe-arrow ready" style="flex-shrink:0;cursor:pointer;" onclick="exchangeCustomCandy()" title="Обменять 3 → 1">▶</span>
            <div class="d2-cpick-wrap">
              <button type="button" class="d2-cpick-btn" id="customToBtn" onclick="toggleCandyMenu('to', event)"></button>
              <div class="d2-cpick-menu" id="customToMenu"></div>
            </div>
          </div>
        </div>
      </div>
    </div>

    <div id="armoryItemsView" style="display:none;">
      <div id="collectionBanner" style="background:#11151d;border:1px solid #28303e;border-radius:8px;padding:10px 12px;margin-bottom:12px;display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap;font-size:12px;">
        <div id="collectionStatsText" style="color:#cbd5e1;">Бонус коллекции к майнингу: загрузка...</div>
        <div id="reforgeBar" style="display:flex;gap:6px;flex-wrap:wrap;"></div>
      </div>
      <div class="d2-armory-controls">
        <div class="d2-armory-checks">
          <label><input type="checkbox" id="chkDupes" onchange="renderArmoryGrid()"> Только дубликаты</label>
          <label><input type="checkbox" id="chkSets" onchange="renderArmoryGrid()"> Комплекты</label>
        </div>
        <div class="d2-armory-sort">
          <span>Сортировка:</span>
          <select id="armorySort" onchange="renderArmoryGrid()">
            <option value="price_desc">по цене (дороже)</option>
            <option value="price_asc">по цене (дешевле)</option>
            <option value="rarity">по редкости</option>
            <option value="name">по названию</option>
          </select>
          <input type="text" id="armorySearch" placeholder="Найти в арсенале..." oninput="renderArmoryGrid()">
        </div>
      </div>
      <div class="d2-grid" id="armoryGrid"></div>
    </div>

    <div id="armoryMarketView" style="display:none;">
      <div class="d2-armory-controls">
        <div style="font-size:12px;color:#cbd5e1;">🏪 Торговая площадка игроков (комиссия рынка: <b>10%</b>)</div>
        <div class="d2-armory-sort">
          <input type="text" id="marketSearch" placeholder="Найти лот..." oninput="renderMarketGrid()">
          <button type="button" class="d2-btn-metal" style="width:auto;padding:6px 12px;" onclick="loadMarket()">🔄 Обновить</button>
        </div>
      </div>
      <div class="d2-grid" id="marketGrid"></div>
    </div>
  </div>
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
    btn.textContent = c > 0 ? ('Отправить за ' + c + ' ₿') : 'Введи количество биткоинов';
  } else {
    btn.textContent = 'Отправить на экран';
  }
}

function setAmt(val) { amtEl.value = val; sanitizeAmount(amtEl); }

function switchTab(m, el) {
  mode = m;
  document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
  el.classList.add('active');
  document.querySelector('.card').classList.toggle('wide', m === 'wheel');
  document.querySelector('.card').classList.toggle('armory-wide', m === 'armory');
  document.getElementById('form').style.display = (m === 'pred' || m === 'wheel' || m === 'armory') ? 'none' : 'block';
  document.getElementById('predFields').style.display = m === 'pred' ? 'block' : 'none';
  document.getElementById('wheelFields').style.display = m === 'wheel' ? 'block' : 'none';
  document.getElementById('armoryFields').style.display = m === 'armory' ? 'block' : 'none';
  document.getElementById('donateFields').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('amtCol').style.display = m === 'donate' ? 'block' : 'none';
  document.getElementById('chatFields').style.display = m === 'chat' ? 'block' : 'none';
  updateDonateBtn();
  if (authEnabled && !lastStreamLive && m === 'donate' && !cooldownActive) btn.disabled = true;
  else if (!cooldownActive) btn.disabled = false;
  statusEl.textContent = '';
  if (m === 'pred') loadPrediction();
  if (m === 'wheel') initWheel();
  if (m === 'armory') initArmory();
}

let lastStreamLive = false;
let nextRewardSec = 300;
let myMiningReward = 50;

function formatTimer(sec, live) {
  if (!live) return '🔴 Стрим оффлайн (майнинг на паузе)';
  const sTot = Math.max(0, sec);
  const m = Math.floor(sTot / 60);
  const s = sTot % 60;
  return '🟢 Через ' + m + ':' + String(s).padStart(2, '0') + ' вы намайните ' + myMiningReward + ' ₿';
}

setInterval(() => {
  if (!authEnabled || !lastStreamLive || nextRewardSec <= 0) return;
  nextRewardSec--;
  document.getElementById('uTimer').textContent = formatTimer(nextRewardSec, true);
}, 1000);

function applyStreamLiveUI(live, coins) {
  lastStreamLive = !!live;
  const notice = document.getElementById('offlineNotice');
  const coinsBox = document.getElementById('coinsBox');
  const spinB = document.getElementById('spinBtn');
  if (coinsBox) coinsBox.innerHTML = '<span id="uCoins">' + (coins ?? 0) + '</span> ₿';
  if (spinB && !wheelSpinning) spinB.disabled = false;
  if (authEnabled && !lastStreamLive) {
    if (notice) notice.style.display = 'block';
    if (mode === 'donate' && !cooldownActive) btn.disabled = true;
  } else {
    if (notice) notice.style.display = 'none';
    if (!cooldownActive) btn.disabled = false;
  }
}

async function loadMe() {
  try {
    const r = await fetch('/api/me');
    const d = await r.json();
    authEnabled = !!d.discordEnabled;
    if (!authEnabled) return;
    if (!presetsConfigured) {
      presetsConfigured = true;
      document.getElementById('amtLabel').textContent = 'Сколько ₿ потратить';
      if (amtEl.value === '1000') amtEl.value = '50';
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
    if (d.user.avatarUrl) document.getElementById('uAvatar').src = d.user.avatarUrl;
    applyStreamLiveUI(d.streamLive, d.user.coins);
    if (d.user.miningReward) myMiningReward = d.user.miningReward;
    if (d.user.collection) { collectionStats = d.user.collection; renderCollectionBanner(); }
    nextRewardSec = d.user.nextRewardInSec || 0;
    document.getElementById('uTimer').textContent = formatTimer(nextRewardSec, lastStreamLive);
    updateDonateBtn();
  } catch (_) {}
}

setInterval(async () => {
  if (!authEnabled || document.visibilityState !== 'visible') return;
  try {
    const r = await fetch('/api/viewer/heartbeat', {method: 'POST'});
    if (!r.ok) return;
    const d = await r.json();
    const wasLive = lastStreamLive;
    applyStreamLiveUI(d.streamLive, d.coins);
    if (d.miningReward) myMiningReward = d.miningReward;
    if (d.collection) { collectionStats = d.collection; renderCollectionBanner(); }
    nextRewardSec = d.nextRewardInSec || 0;
    document.getElementById('uTimer').textContent = formatTimer(nextRewardSec, lastStreamLive);
    if (!wasLive && lastStreamLive) loadPrediction();
  } catch (_) {}
}, 30000);

loadMe();

function appendChat(name, msg, sticker) {
  const empty = document.getElementById('chatEmpty');
  if (empty) empty.remove();
  const div = document.createElement('div');
  div.className = 'chat-line';
  const b = document.createElement('b');
  b.textContent = name + ': ';
  div.appendChild(b);
  if (msg) div.appendChild(document.createTextNode(msg + (sticker ? ' ' : '')));
  if (sticker) {
    const img = document.createElement('img');
    img.src = '/stickers/' + encodeURIComponent(sticker);
    img.alt = sticker;
    img.style.cssText = 'width:52px;height:52px;object-fit:contain;vertical-align:middle;border-radius:6px;';
    div.appendChild(img);
  }
  chatLog.appendChild(div);
  chatLog.scrollTop = chatLog.scrollHeight;
}

async function sendChatSticker(sticker) {
  try {
    const res = await fetch('/api/chat', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        name: document.getElementById('name').value,
        message: '',
        sticker: sticker,
        pin: document.getElementById('pin').value
      })
    });
    if (!res.ok) throw new Error(await res.text());
    statusEl.textContent = '';
  } catch (err) {
    statusEl.textContent = '❌ Ошибка: ' + err.message;
    statusEl.style.color = '#f87171';
  }
}

fetch('/api/stickers').then(r => r.json()).then(d => {
  const list = d.stickers || [];
  if (!list.length) return;
  const bar = document.getElementById('chatStickers');
  const sel = document.getElementById('stickerSelect');
  bar.style.display = 'flex';
  for (const s of list) {
    const opt = document.createElement('option');
    opt.value = s;
    opt.textContent = s;
    sel.appendChild(opt);
    const btnImg = document.createElement('button');
    btnImg.type = 'button';
    btnImg.style.cssText = 'background:#181824;border:1px solid #2f2f45;border-radius:8px;padding:4px;cursor:pointer;width:48px;height:48px;display:flex;align-items:center;justify-content:center;';
    btnImg.title = 'Отправить ' + s;
    btnImg.onclick = () => sendChatSticker(s);
    const im = document.createElement('img');
    im.src = '/stickers/' + encodeURIComponent(s);
    im.style.cssText = 'max-width:38px;max-height:38px;object-fit:contain;';
    btnImg.appendChild(im);
    bar.appendChild(btnImg);
  }
}).catch(() => {});

let curYesPool = 0;
let curNoPool = 0;

function updatePredPreview() {
  const el = document.getElementById('predPreview');
  const amt = parseInt((document.getElementById('predAmt').value || '').replace(/[^0-9]/g, ''), 10) || 0;
  if (amt <= 0) {
    el.textContent = 'Введи сумму, чтобы увидеть прогнозируемый выигрыш';
    return;
  }
  const newTot = curYesPool + curNoPool + amt;
  const minWin = Math.floor((amt * 3 + 1) / 2);
  const winYes = Math.max(minWin, Math.floor((amt * newTot) / (curYesPool + amt)));
  const winNo = Math.max(minWin, Math.floor((amt * newTot) / (curNoPool + amt)));
  el.textContent = 'Прогноз выигрыша: если ДА → ~' + winYes + ' ₿ | если НЕТ → ~' + winNo + ' ₿';
}

async function loadPrediction() {
  try {
    const r = await fetch('/api/prediction');
    const d = await r.json();
    const tabBtn = document.getElementById('predTabBtn');
    tabBtn.textContent = d.status === 'open' ? '🎲 Ставки 🔴' : '🎲 Ставки';
    document.getElementById('predTitle').textContent = d.title || 'Нет активной ставки';
    const stMap = {none:'Нет ставки', open:'🟢 Приём ставок', locked:'🔒 Идёт матч', resolved:'🏁 Завершено', cancelled:'↩️ Отменено'};
    let badge = stMap[d.status] || d.status;
    if (d.status === 'resolved') badge += d.winner === 'yes' ? ' (Победа ДА)' : ' (Победа НЕТ)';
    document.getElementById('predBadge').textContent = badge;
    const yp = d.yesPool || 0, np = d.noPool || 0, tot = yp + np;
    curYesPool = yp;
    curNoPool = np;
    document.getElementById('predYesPool').textContent = yp;
    document.getElementById('predNoPool').textContent = np;
    document.getElementById('predYesMult').textContent = 'x' + ((yp > 0 && tot > 0) ? Math.max(1.5, tot / yp) : 1.5).toFixed(2);
    document.getElementById('predNoMult').textContent = 'x' + ((np > 0 && tot > 0) ? Math.max(1.5, tot / np) : 1.5).toFixed(2);
    const pctYes = tot > 0 ? Math.round((yp * 100) / tot) : 50;
    document.getElementById('predBarYes').style.width = pctYes + '%';
    document.getElementById('predBarNo').style.width = (100 - pctYes) + '%';
    const myEl = document.getElementById('predMyBet');
    myEl.textContent = d.myBet ? ('Твоя ставка: ' + d.myBet.amount + ' ₿ на ' + (d.myBet.side === 'yes' ? 'ДА ✅' : 'НЕТ ❌')) : '';
    document.getElementById('predBetControls').style.display = (d.status === 'open' && authEnabled && lastStreamLive) ? 'block' : 'none';
    updatePredPreview();
  } catch (_) {}
}

async function placeBet(side) {
  const st = document.getElementById('predStatus');
  const amtStr = document.getElementById('predAmt').value.trim();
  if (!/^[1-9][0-9]{0,8}$/.test(amtStr)) {
    st.textContent = '❌ Введи сумму от 1 (только цифры)';
    st.style.color = '#f87171';
    return;
  }
  try {
    const r = await fetch('/api/prediction/bet', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({side, amount: parseInt(amtStr, 10)})
    });
    if (!r.ok) throw new Error(await r.text());
    st.textContent = '✅ Ставка принята!';
    st.style.color = '#4ade80';
    loadPrediction();
    loadMe();
  } catch (e) {
    st.textContent = '❌ ' + e.message;
    st.style.color = '#f87171';
  }
}

loadPrediction();

const es = new EventSource('/events');
let wheelInited = false;
let wheelData = {cost: 50, sectors: [], hasModel: false};
let wheelAngle = 0;
let wheelSpinning = false;
let audioCtx = null;

function playTick() {
  try {
    if (!audioCtx) audioCtx = new (window.AudioContext || window.webkitAudioContext)();
    const osc = audioCtx.createOscillator();
    const g = audioCtx.createGain();
    osc.type = 'triangle';
    osc.frequency.value = 620;
    g.gain.setValueAtTime(0.06, audioCtx.currentTime);
    g.gain.exponentialRampToValueAtTime(0.001, audioCtx.currentTime + 0.035);
    osc.connect(g); g.connect(audioCtx.destination);
    osc.start(); osc.stop(audioCtx.currentTime + 0.04);
  } catch (_) {}
}

function drawWheel(ang) {
  const c = document.getElementById('wheelCanvas');
  if (!c || !wheelData.sectors.length) return;
  const ctx = c.getContext('2d');
  const cx = c.width / 2, cy = c.height / 2, R = 258;
  ctx.clearRect(0, 0, c.width, c.height);

  ctx.save();
  ctx.translate(cx, cy);
  ctx.rotate(ang);
  ctx.beginPath(); ctx.arc(0, 0, R, 0, Math.PI * 2);
  ctx.fillStyle = '#252a34'; ctx.fill();
  ctx.lineWidth = 5; ctx.strokeStyle = '#0f172a'; ctx.stroke();

  const n = wheelData.sectors.length;
  const step = (Math.PI * 2) / n;
  for (let i = 0; i < n; i++) {
    const a0 = i * step, a1 = a0 + step;
    ctx.beginPath(); ctx.moveTo(0, 0); ctx.arc(0, 0, R - 4, a0, a1); ctx.closePath();
    ctx.strokeStyle = '#111827'; ctx.lineWidth = 3; ctx.stroke();

    ctx.beginPath(); ctx.moveTo(0, 0); ctx.arc(0, 0, R - 46, a0, a1); ctx.closePath();
    ctx.fillStyle = wheelData.sectors[i].color;
    ctx.fill();
    ctx.strokeStyle = '#0b101b'; ctx.lineWidth = 2.5; ctx.stroke();

    ctx.save();
    ctx.rotate(a0 + step / 2);
    ctx.fillStyle = '#f8fafc';
    ctx.font = 'bold 15px sans-serif';
    ctx.textAlign = 'right';
    ctx.textBaseline = 'middle';
    ctx.fillText(wheelData.sectors[i].label, R - 56, 0);
    ctx.restore();
  }
  ctx.beginPath(); ctx.arc(0, 0, R - 46, 0, Math.PI * 2);
  ctx.strokeStyle = '#38bdf8'; ctx.lineWidth = 3; ctx.stroke();
  ctx.restore();
}

async function initWheel() {
  if (!wheelInited) {
    wheelInited = true;
    try {
      const r = await fetch('/api/wheel');
      wheelData = await r.json();
      document.getElementById('spinBtn').textContent = '❄️ Крутить за ' + (wheelData.cost || 50) + ' ₿';
      drawWheel(wheelAngle);
      if (wheelData.hasModel) {
        if (!document.querySelector('script[data-mv]')) {
          const s = document.createElement('script');
          s.type = 'module';
          s.dataset.mv = '1';
          s.src = 'https://ajax.googleapis.com/ajax/libs/model-viewer/3.5.0/model-viewer.min.js';
          document.head.appendChild(s);
        }
        customElements.whenDefined('model-viewer').then(() => {
          const slot = document.getElementById('cmSlot');
          if (slot.querySelector('model-viewer')) return;
          const mv = document.createElement('model-viewer');
          mv.id = 'cmViewer';
          mv.setAttribute('src', '/assets/cm.glb?v=4');
          mv.setAttribute('animation-name', 'spinwheel_idle');
          mv.setAttribute('autoplay', '');
          mv.setAttribute('camera-orbit', '0deg 78deg 115%');
          mv.setAttribute('disable-zoom', '');
          mv.setAttribute('interaction-prompt', 'none');
          mv.style.cssText = 'width:100%;height:100%;background:transparent;';
          mv.addEventListener('load', () => {
            mv.animationName = 'spinwheel_idle';
            if (typeof mv.play === 'function') mv.play();
          });
          slot.appendChild(mv);
        });
      }
    } catch (_) {}
  } else {
    drawWheel(wheelAngle);
  }
}

async function spinWheel() {
  if (wheelSpinning) return;
  const st = document.getElementById('wheelStatus');
  const sBtn = document.getElementById('spinBtn');
  wheelSpinning = true;
  sBtn.disabled = true;
  st.textContent = '❄️ Крутим колесо ЦМки...';
  st.style.color = '#38bdf8';
  try {
    const r = await fetch('/api/wheel/spin', {method: 'POST'});
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    if (Array.isArray(d.sectors) && d.sectors.length) {
      wheelData.sectors = d.sectors;
    }
    const n = wheelData.sectors.length;
    const step = (Math.PI * 2) / n;
    const targetMod = (Math.PI / 2) - (d.sectorIndex * step + step / 2);
    const curMod = ((wheelAngle % (Math.PI * 2)) + Math.PI * 2) % (Math.PI * 2);
    let delta = ((targetMod - curMod) % (Math.PI * 2) + Math.PI * 2) % (Math.PI * 2);
    const startAng = wheelAngle;
    const endAng = startAng + Math.PI * 2 * 6 + delta;
    const dur = 4500;
    const t0 = performance.now();
    let lastSector = Math.floor(startAng / step);
    const cmEl = document.getElementById('cmSlot');
    cmEl.classList.add('casting');
    const mv = document.getElementById('cmViewer');
    if (mv) {
      mv.animationName = 'freezing_field_spinwheel';
      mv.currentTime = 0;
      if (typeof mv.play === 'function') mv.play();
    }
    const sc = document.getElementById('snowCanvas');
    const sctx = sc.getContext('2d');
    const flakes = Array.from({length: 34}, () => ({
      a: Math.random() * Math.PI * 2,
      r: 25 + Math.random() * 145,
      y: 30 + Math.random() * 210,
      sp: 0.06 + Math.random() * 0.09,
      sz: 1.5 + Math.random() * 2.5
    }));

    function frame(now) {
      const t = Math.min(1, (now - t0) / dur);
      const ease = 1 - Math.pow(1 - t, 3.4);
      wheelAngle = startAng + (endAng - startAng) * ease;
      const curSec = Math.floor(wheelAngle / step);
      if (curSec !== lastSector) {
        lastSector = curSec;
        playTick();
      }
      drawWheel(wheelAngle);
      sctx.clearRect(0, 0, sc.width, sc.height);
      for (const f of flakes) {
        f.a += f.sp;
        const fx = sc.width / 2 + Math.cos(f.a) * f.r;
        const fy = f.y + Math.sin(f.a * 2) * 10;
        sctx.beginPath(); sctx.arc(fx, fy, f.sz, 0, Math.PI * 2);
        sctx.fillStyle = 'rgba(186, 230, 253, 0.85)'; sctx.fill();
      }
      if (t < 1) {
        requestAnimationFrame(frame);
      } else {
        cmEl.classList.remove('casting');
        if (mv) {
          mv.animationName = 'spinwheel_idle';
          mv.currentTime = 0;
          if (typeof mv.play === 'function') mv.play();
        }
        sctx.clearRect(0, 0, sc.width, sc.height);
        wheelSpinning = false;
        sBtn.disabled = false;
        document.getElementById('uCoins').textContent = d.coins;
        if (d.arcana && d.wonItem) {
          st.textContent = '🌟 ДЖЕКПОТ! Выпала реальная Аркана «' + d.wonItem + '» (уже в Арсенале)!';
          st.style.color = '#ade55c';
        } else if (d.randomItem && d.wonItem) {
          st.textContent = '🎁 Выпал предмет: «' + d.wonItem + '» (' + (d.wonItemRarity || '').toUpperCase() + ') — уже в Арсенале!';
          st.style.color = '#4ade80';
        } else if (d.candies > 0) {
          st.textContent = '🍬 Выпало: +' + d.candies + ' случайные конфеты для Каравана!';
          st.style.color = '#f472b6';
        } else if (d.rerolls > 0) {
          st.textContent = '🎲 Выпало: +' + d.rerolls + ' реролл для Конфетного каравана!';
          st.style.color = '#38bdf8';
        } else if (d.spinAgain) {
          st.textContent = '🔄 SPIN AGAIN! Возвращено ' + d.payout + ' ₿ — крути ещё!';
          st.style.color = '#38bdf8';
        } else if (d.payout > 0) {
          st.textContent = '🎉 Выпало: ' + d.label + '!';
          st.style.color = '#4ade80';
        } else {
          st.textContent = '❄️ Увы, ПУСТО! Попробуй ещё раз.';
          st.style.color = '#94a3b8';
        }
      }
    }
    requestAnimationFrame(frame);
  } catch (e) {
    wheelSpinning = false;
    sBtn.disabled = false;
    st.textContent = '❌ ' + e.message;
    st.style.color = '#f87171';
  }
}
es.onmessage = (e) => {
  try {
    const ev = JSON.parse(e.data);
    if (ev.type === 'chat') appendChat(ev.name, ev.message, ev.sticker);
    if (ev.type === 'prediction') { loadPrediction(); if (authEnabled) loadMe(); }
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
  statusEl.textContent = 'Отправляем донат...';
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
        sticker: document.getElementById('stickerSelect').value,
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

// === Armory & Candyworks Caravan (Live Neon API) ===
const D2_CANDIES = [
  { id: 'berry', icon: '🥚', name: 'Небесное яйцо', svg: '<svg viewBox="0 0 32 32"><ellipse cx="16" cy="17" rx="9" ry="12" fill="#38bdf8" stroke="#bae6fd" stroke-width="1.5"/><ellipse cx="13" cy="12" rx="2.5" ry="4" fill="#e0f2fe" opacity=".6"/><circle cx="19" cy="19" r="1.5" fill="#0284c7"/><circle cx="14" cy="22" r="1.2" fill="#0284c7"/></svg>' },
  { id: 'lime',  icon: '🪱', name: 'Сахарный червяк', svg: '<svg viewBox="0 0 32 32"><path d="M8 23c0-5 5-4 6-9s6-7 9-4-2 7-4 10-5 6-9 5z" fill="#4ade80" stroke="#dcfce7" stroke-width="1.5" stroke-linejoin="round"/><path d="M12 18c2-2 4-2 5-4" stroke="#fbcfe8" stroke-width="2" stroke-linecap="round" fill="none"/></svg>' },
  { id: 'mint',  icon: '🍋', name: 'Лимонный леденец', svg: '<svg viewBox="0 0 32 32"><ellipse cx="16" cy="18" rx="10" ry="8" fill="#facc15" stroke="#fef08a" stroke-width="1.5"/><path d="M16 10c2-4 7-4 8-1-3 2-5 2-8 1z" fill="#22c55e"/><ellipse cx="13" cy="15" rx="3" ry="1.8" fill="#fef9c3" opacity=".7"/></svg>' },
  { id: 'swirl', icon: '🐠', name: 'Блестящая рыбка', svg: '<svg viewBox="0 0 32 32"><path d="M7 16c4-6 11-6 15-1l5-4v10l-5-4c-4 5-11 5-15-1z" fill="#f97316" stroke="#fed7aa" stroke-width="1.5" stroke-linejoin="round"/><circle cx="12" cy="15" r="1.5" fill="#fff"/></svg>' },
  { id: 'choco', icon: '🥩', name: 'Оглодское вяленое мясо', svg: '<svg viewBox="0 0 32 32"><path d="M7 14l7-6 11 4-2 11-10 3-6-5z" fill="#881337" stroke="#fda4af" stroke-width="1.3" stroke-linejoin="round"/><path d="M11 15l8-2M12 20l7-1" stroke="#f43f5e" stroke-width="1.4" stroke-linecap="round" opacity=".75"/></svg>' }
];

function candyIconHTML(c, isMissing) {
  return '<span class="d2-candy-ico' + (isMissing ? ' missing' : '') + '" title="' + c.name + (isMissing ? ' (не хватает)' : ' (есть)') + '">' + c.icon + '</span>';
}

let armoryInited = false;
let caravanState = { rerolls: 10, candies: {}, shelf: [], recipes: [], bagPrice: 500, bagCandies: 5, rerollPrice: 150 };
let inventoryList = [];

function updateViewerCoinsUI(coins) {
  if (typeof coins !== 'number') return;
  const el = document.getElementById('uCoins');
  if (el) el.textContent = coins;
}

function setCaravanStatus(msg, color) {
  const el = document.getElementById('caravanStatus');
  if (!el) return;
  el.textContent = msg;
  el.style.color = color || '#7b8494';
}

let customFromId = 'lime';
let customToId = 'mint';

function renderCustomCandyPickers() {
  const fc = D2_CANDIES.find(x => x.id === customFromId) || D2_CANDIES[0];
  const tc = D2_CANDIES.find(x => x.id === customToId) || D2_CANDIES[2];
  const fBtn = document.getElementById('customFromBtn');
  const tBtn = document.getElementById('customToBtn');
  if (fBtn) fBtn.innerHTML = '<span class="d2-cpick-icons">' + candyIconHTML(fc, false).repeat(3) + '</span><span style="font-size:10px;opacity:.7;">▾</span>';
  if (tBtn) tBtn.innerHTML = '<span class="d2-cpick-icons">' + candyIconHTML(tc, false) + '</span><span style="font-size:10px;opacity:.7;">▾</span>';
}

function toggleCandyMenu(which, ev) {
  if (ev) ev.stopPropagation();
  const fMenu = document.getElementById('customFromMenu');
  const tMenu = document.getElementById('customToMenu');
  if (which === 'from') {
    if (tMenu) tMenu.classList.remove('open');
    if (fMenu) fMenu.classList.toggle('open');
  } else {
    if (fMenu) fMenu.classList.remove('open');
    if (tMenu) tMenu.classList.toggle('open');
  }
}

document.addEventListener('click', () => {
  const fMenu = document.getElementById('customFromMenu');
  const tMenu = document.getElementById('customToMenu');
  if (fMenu) fMenu.classList.remove('open');
  if (tMenu) tMenu.classList.remove('open');
});

function initArmory() {
  if (!armoryInited) {
    armoryInited = true;
    const fMenu = document.getElementById('customFromMenu');
    const tMenu = document.getElementById('customToMenu');
    if (fMenu && tMenu) {
      fMenu.innerHTML = '';
      tMenu.innerHTML = '';
      D2_CANDIES.forEach(c => {
        const o1 = document.createElement('div');
        o1.className = 'd2-cpick-opt';
        o1.innerHTML = candyIconHTML(c, false) + '<span>' + c.name + '</span>';
        o1.onclick = (e) => { e.stopPropagation(); customFromId = c.id; fMenu.classList.remove('open'); renderCustomCandyPickers(); };
        fMenu.appendChild(o1);

        const o2 = document.createElement('div');
        o2.className = 'd2-cpick-opt';
        o2.innerHTML = candyIconHTML(c, false) + '<span>' + c.name + '</span>';
        o2.onclick = (e) => { e.stopPropagation(); customToId = c.id; tMenu.classList.remove('open'); renderCustomCandyPickers(); };
        tMenu.appendChild(o2);
      });
    }
    renderCustomCandyPickers();
  }
  loadCaravanState();
}

function switchArmorySub(sub) {
  document.getElementById('subTabCaravan').classList.toggle('active', sub === 'caravan');
  document.getElementById('subTabItems').classList.toggle('active', sub === 'items');
  document.getElementById('subTabMarket').classList.toggle('active', sub === 'market');
  document.getElementById('armoryCaravanView').style.display = sub === 'caravan' ? 'block' : 'none';
  document.getElementById('armoryItemsView').style.display = sub === 'items' ? 'block' : 'none';
  document.getElementById('armoryMarketView').style.display = sub === 'market' ? 'block' : 'none';
  if (sub === 'items') loadInventory();
  if (sub === 'market') loadMarket();
}

async function loadCaravanState() {
  try {
    const r = await fetch('/api/caravan/state', { cache: 'no-store' });
    if (!r.ok) {
      setCaravanStatus('⚠️ ' + await r.text(), '#f87171');
      return;
    }
    caravanState = await r.json();
    updateViewerCoinsUI(caravanState.coins);
    renderCaravan();
  } catch (e) {
    setCaravanStatus('❌ Ошибка загрузки: ' + e.message, '#f87171');
  }
}

function renderCaravan() {
  const bagBtn = document.getElementById('buyBagBtn');
  if (bagBtn) bagBtn.textContent = 'ЗАПОЛНИТЬ (' + (caravanState.bagPrice || 500) + ' ₿)';

  const slotsEl = document.getElementById('caravanSlots');
  slotsEl.innerHTML = '';
  const bag = caravanState.candies || {};
  (caravanState.shelf || []).forEach((item, idx) => {
    const card = document.createElement('div');
    card.className = 'd2-slot' + (item.rarity === 'arcana' ? ' arcana' : '');
    let canBuy = true;
    let costHTML = '';
    for (const c of D2_CANDIES) {
      const need = (item.cost && item.cost[c.id]) || 0;
      const have = bag[c.id] || 0;
      if (have < need) canBuy = false;
      for (let k = 0; k < need; k++) {
        const isMissing = k >= have;
        costHTML += candyIconHTML(c, isMissing);
      }
    }
    const rUp = (item.rarity || 'rare').toUpperCase();
    const tagTxt = (item.slot && item.slot.toUpperCase() === rUp) ? rUp : (item.slot + ' · ' + rUp);
    card.innerHTML =
      '<div class="d2-slot-tag t-' + item.rarity + '">' + tagTxt + '</div>' +
      '<img class="d2-slot-img" loading="lazy" src="' + item.img + '" alt="">' +
      '<div class="d2-slot-name">' + item.name + '</div>' +
      '<div class="d2-candies-row">' + costHTML + '</div>' +
      '<button type="button" class="d2-btn-metal" ' + (canBuy ? '' : 'disabled') + ' onclick="claimCaravanSlot(' + idx + ')">' + (canBuy ? 'ОБМЕНЯТЬ' : 'МАЛО КОНФЕТ') + '</button>' +
      '<div class="d2-rarity-bar r-' + item.rarity + '"></div>';
    slotsEl.appendChild(card);
  });

  const rerolls = caravanState.rerolls || 0;
  const diceEl = document.getElementById('rerollDice');
  diceEl.innerHTML = '';
  for (let i = 0; i < 10; i++) {
    const d = document.createElement('span');
    d.className = 'd2-die' + (i >= rerolls ? ' used' : '');
    d.textContent = '🎲';
    diceEl.appendChild(d);
  }
  const rBtn = document.getElementById('rerollBtn');
  if (rBtn) {
    rBtn.disabled = false;
    rBtn.textContent = rerolls > 0
      ? ('🎲 ЗАМЕНИТЬ ПРЕДМЕТЫ (' + rerolls + ')')
      : ('🎲 ЗАМЕНИТЬ ЗА ' + (caravanState.rerollPrice || 150) + ' ₿');
  }

  let total = 0;
  const bagItems = [];
  D2_CANDIES.forEach(c => {
    const cnt = bag[c.id] || 0;
    total += cnt;
    for (let k = 0; k < cnt; k++) bagItems.push(c);
  });
  const bagEl = document.getElementById('candyBagGrid');
  bagEl.innerHTML = '';
  const slotsCount = Math.max(30, Math.ceil(bagItems.length / 10) * 10);
  for (let i = 0; i < slotsCount; i++) {
    const cell = document.createElement('div');
    if (i < bagItems.length) {
      cell.className = 'd2-candy-cell';
      cell.innerHTML = candyIconHTML(bagItems[i], false);
    } else {
      cell.className = 'd2-candy-cell empty';
    }
    bagEl.appendChild(cell);
  }
  document.getElementById('candyTotal').textContent = total;

  const recEl = document.getElementById('candyRecipes');
  recEl.innerHTML = '';
  (caravanState.recipes || []).forEach((rp, idx) => {
    const fc = D2_CANDIES.find(x => x.id === rp.from);
    const tc = D2_CANDIES.find(x => x.id === rp.to);
    if (!fc || !tc) return;
    const haveFrom = bag[rp.from] || 0;
    const ready = haveFrom >= rp.fn;
    let leftHTML = '';
    for (let k = 0; k < rp.fn; k++) leftHTML += candyIconHTML(fc, k >= haveFrom);
    let rightHTML = '';
    for (let k = 0; k < rp.tn; k++) rightHTML += candyIconHTML(tc, false);

    const row = document.createElement('div');
    row.className = 'd2-recipe-row';
    row.innerHTML =
      '<div class="d2-recipe-side">' + leftHTML + '</div>' +
      '<span class="d2-recipe-arrow ' + (ready ? 'ready' : 'dim') + '">▶</span>' +
      '<div class="d2-recipe-side right">' + rightHTML + '</div>';
    row.onclick = () => exchangeRecipe(idx);
    recEl.appendChild(row);
  });
}

async function buyCandyBag() {
  const b = document.getElementById('buyBagBtn');
  if (b) b.disabled = true;
  try {
    const r = await fetch('/api/caravan/buy-bag', { method: 'POST' });
    if (!r.ok) throw new Error(await r.text());
    caravanState = await r.json();
    updateViewerCoinsUI(caravanState.coins);
    renderCaravan();
    const parts = [];
    for (const c of D2_CANDIES) {
      const n = (caravanState.added && caravanState.added[c.id]) || 0;
      if (n > 0) parts.push(c.icon + '×' + n);
    }
    setCaravanStatus('🍬 Открыт мешочек: ' + parts.join(' '), '#4ade80');
  } catch (e) {
    setCaravanStatus('❌ ' + e.message, '#f87171');
  } finally {
    if (b) b.disabled = false;
  }
}

async function rerollCaravan() {
  const rBtn = document.getElementById('rerollBtn');
  if (rBtn) rBtn.disabled = true;
  document.querySelectorAll('.d2-slot').forEach(el => el.classList.add('rolling'));
  try {
    const r = await fetch('/api/caravan/reroll', { method: 'POST' });
    if (!r.ok) throw new Error(await r.text());
    caravanState = await r.json();
    updateViewerCoinsUI(caravanState.coins);
    setTimeout(() => {
      renderCaravan();
      setCaravanStatus(
        caravanState.paidReroll
          ? ('🎲 Витрина обновлена за ' + (caravanState.rerollPrice || 150) + ' ₿!')
          : ('🎲 Витрина обновлена! Бесплатных замен осталось: ' + caravanState.rerolls + '/10'),
        '#38bdf8'
      );
    }, 220);
  } catch (e) {
    document.querySelectorAll('.d2-slot').forEach(el => el.classList.remove('rolling'));
    if (rBtn) rBtn.disabled = false;
    setCaravanStatus('❌ ' + e.message, '#f87171');
  }
}

async function exchangeRecipe(idx) {
  try {
    const r = await fetch('/api/caravan/exchange', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ recipeIdx: idx })
    });
    if (!r.ok) throw new Error(await r.text());
    caravanState = await r.json();
    renderCaravan();
    setCaravanStatus('⇄ Конфеты обменены по рецепту!', '#a8a8be');
  } catch (e) {
    setCaravanStatus('❌ ' + e.message, '#f87171');
  }
}

async function exchangeCustomCandy() {
  const f = customFromId;
  const t = customToId;
  try {
    const r = await fetch('/api/caravan/exchange', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ custom: true, from: f, to: t })
    });
    if (!r.ok) throw new Error(await r.text());
    caravanState = await r.json();
    renderCaravan();
    setCaravanStatus('⇄ Свой обмен 3 → 1 выполнен!', '#a8a8be');
  } catch (e) {
    setCaravanStatus('❌ ' + e.message, '#f87171');
  }
}

async function claimCaravanSlot(idx) {
  try {
    const r = await fetch('/api/caravan/claim', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ slotIdx: idx })
    });
    if (!r.ok) throw new Error(await r.text());
    caravanState = await r.json();
    renderCaravan();
    const nm = caravanState.claimed ? caravanState.claimed.name : 'Предмет';
    setCaravanStatus('✅ «' + nm + '» добавлен в твой Арсенал!', '#4ade80');
  } catch (e) {
    setCaravanStatus('❌ ' + e.message, '#f87171');
  }
}

let collectionStats = { common: 0, uncommon: 0, rare: 0, mythical: 0, immortal: 0, arcana: 0, bonusBtc: 0, miningReward: 50 };
let marketListings = [];

function renderCollectionBanner() {
  const cm = collectionStats.common || 0;
  const uc = collectionStats.uncommon || 0;
  const rr = collectionStats.rare || 0;
  const m = collectionStats.mythical || 0;
  const im = collectionStats.immortal || 0;
  const ar = collectionStats.arcana || 0;
  const rew = collectionStats.miningReward || 50;
  myMiningReward = rew;
  const summaryHTML =
    '⚡ Майнинг: <b style="color:#ffd166;">' + rew + ' ₿ / 5 мин</b> &nbsp;|&nbsp; ' +
    '<span style="color:' + (cm >= 10 ? '#4ade80' : '#b0c3d9') + ';">Common: ' + cm + '/10 (+5 ₿)</span> · ' +
    '<span style="color:' + (uc >= 10 ? '#4ade80' : '#5e98d9') + ';">Uncommon: ' + uc + '/10 (+10 ₿)</span> · ' +
    '<span style="color:' + (rr >= 10 ? '#4ade80' : '#60a5fa') + ';">Rare: ' + rr + '/10 (+15 ₿)</span> · ' +
    '<span style="color:' + (m >= 10 ? '#4ade80' : '#c084fc') + ';">Mythical: ' + m + '/10 (+20 ₿)</span> · ' +
    '<span style="color:' + (im >= 5 ? '#4ade80' : '#fbbf24') + ';">Immortal: ' + im + '/5 (+25 ₿)</span> · ' +
    '<span style="color:' + (ar >= 3 ? '#4ade80' : '#ade55c') + ';">Arcana: ' + ar + '/3 (+35 ₿)</span>';
  const topBar = document.getElementById('topCollectionBar');
  if (topBar) {
    topBar.style.display = 'block';
    topBar.innerHTML = summaryHTML;
  }
  const txt = document.getElementById('collectionStatsText');
  if (txt) {
    txt.innerHTML = summaryHTML;
  }
  const refBar = document.getElementById('reforgeBar');
  if (!refBar) return;
  refBar.innerHTML = '';
  const freeCounts = {};
  const sampleName = {};
  inventoryList.forEach(it => {
    if (!it.onMarket && it.rarity !== 'arcana') {
      freeCounts[it.id] = (freeCounts[it.id] || 0) + 1;
      sampleName[it.id] = it.name;
    }
  });
  Object.keys(freeCounts).forEach(id => {
    if (freeCounts[id] >= 3) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'd2-sell-btn';
      btn.style.padding = '5px 10px';
      btn.textContent = '♻️ Перековать 3× ' + sampleName[id];
      btn.onclick = () => reforgeItem(id);
      refBar.appendChild(btn);
    }
  });
}

async function loadInventory() {
  const grid = document.getElementById('armoryGrid');
  if (grid) grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#7b8494;padding:24px;">Загрузка Арсенала...</div>';
  try {
    const r = await fetch('/api/inventory', { cache: 'no-store' });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    inventoryList = d.items || [];
    if (d.collection) collectionStats = d.collection;
    updateViewerCoinsUI(d.coins);
    renderCollectionBanner();
    renderArmoryGrid();
  } catch (e) {
    if (grid) grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#f87171;padding:24px;">❌ ' + e.message + '</div>';
  }
}

function renderArmoryGrid() {
  const grid = document.getElementById('armoryGrid');
  if (!grid) return;
  const q = (document.getElementById('armorySearch').value || '').trim().toLowerCase();
  const onlyDupes = document.getElementById('chkDupes').checked;
  const onlySets = document.getElementById('chkSets').checked;
  const sortMode = document.getElementById('armorySort').value;

  const counts = {};
  inventoryList.forEach(it => { counts[it.id] = (counts[it.id] || 0) + 1; });

  let list = inventoryList.filter(it => {
    if (q && !it.name.toLowerCase().includes(q) && !it.slot.toLowerCase().includes(q)) return false;
    if (onlyDupes && (counts[it.id] || 0) < 2) return false;
    if (onlySets && !it.isSet) return false;
    return true;
  });

  const rOrder = { arcana: 6, immortal: 5, mythical: 4, rare: 3, uncommon: 2, common: 1 };
  list.sort((a, b) => {
    if (sortMode === 'price_desc') return b.price - a.price;
    if (sortMode === 'price_asc') return a.price - b.price;
    if (sortMode === 'rarity') return (rOrder[b.rarity] || 0) - (rOrder[a.rarity] || 0);
    return a.name.localeCompare(b.name);
  });

  const colUsedIds = {};
  const colLimits = { common: 10, uncommon: 10, rare: 10, mythical: 10, immortal: 5, arcana: 3 };
  const colUsedCounts = { common: 0, uncommon: 0, rare: 0, mythical: 0, immortal: 0, arcana: 0 };
  inventoryList.forEach(it => {
    if (it.onMarket || colUsedIds[it.id]) return;
    const lim = colLimits[it.rarity] || 0;
    if (colUsedCounts[it.rarity] < lim) {
      colUsedCounts[it.rarity]++;
      colUsedIds[it.id] = it.uid;
    }
  });

  grid.innerHTML = '';
  if (!list.length) {
    grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#7b8494;padding:24px;">Арсенал пуст — забирай предметы в Конфетном караване!</div>';
    return;
  }
  list.forEach(it => {
    const card = document.createElement('div');
    card.className = 'd2-item-card';
    let rightBadge = '';
    if (it.onMarket) {
      rightBadge = '<div class="d2-col-tag mkt">🏪 На рынке</div>';
    } else if (colUsedIds[it.id] === it.uid) {
      rightBadge = '<div class="d2-col-tag">⚡ В коллекции</div>';
    }
    const footHTML = it.onMarket
      ? ('<span style="color:#38bdf8;">На рынке: ' + it.marketPrice + ' ₿</span><button type="button" class="d2-sell-btn" onclick="cancelMarketListing(' + it.marketId + ', true)">Снять</button>')
      : ('<button type="button" class="d2-sell-btn" onclick="sellInventoryItem(' + it.uid + ')">+' + it.price + ' ₿</button><button type="button" class="d2-sell-btn" style="color:#38bdf8;" onclick="listItemOnMarket(' + it.uid + ', ' + it.price + ')">На рынок</button>');
    card.innerHTML =
      '<div class="d2-price-tag">🏷️ ' + it.price + ' ₿</div>' +
      rightBadge +
      '<img class="d2-item-thumb" loading="lazy" src="' + it.img + '" alt="">' +
      '<div class="d2-item-body">' +
        '<div><div class="d2-item-title">' + it.name + '</div><div class="d2-item-slot">' + it.slot + ' · ' + it.rarity.toUpperCase() + '</div></div>' +
        '<div class="d2-item-foot">' + footHTML + '</div>' +
      '</div>' +
      '<div class="d2-rarity-bar r-' + it.rarity + '"></div>';
    grid.appendChild(card);
  });
}

async function sellInventoryItem(uid) {
  try {
    const r = await fetch('/api/inventory/sell', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ uid: uid })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    updateViewerCoinsUI(d.coins);
    loadInventory();
  } catch (e) {
    alert('❌ ' + e.message);
  }
}

async function reforgeItem(itemId) {
  try {
    const r = await fetch('/api/inventory/reforge', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ itemId: itemId })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    inventoryList = d.items || [];
    if (d.collection) collectionStats = d.collection;
    renderCollectionBanner();
    renderArmoryGrid();
    alert('♻️ Перековка успешна! Получен: ' + d.reward.name + ' (' + d.reward.rarity.toUpperCase() + ')');
  } catch (e) {
    alert('❌ ' + e.message);
  }
}

async function listItemOnMarket(uid, basePrice) {
  const raw = prompt('За сколько ₿ выставить предмет на торговую площадку? (от 50 до 100000 ₿, комиссия 10%)', String(Math.max(100, basePrice * 2)));
  if (!raw) return;
  const priceBtc = parseInt(raw.trim(), 10);
  if (isNaN(priceBtc) || priceBtc < 50 || priceBtc > 100000) {
    alert('Укажи цену от 50 до 100 000 ₿');
    return;
  }
  try {
    const r = await fetch('/api/market/list', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ uid: uid, priceBtc: priceBtc })
    });
    if (!r.ok) throw new Error(await r.text());
    loadInventory();
  } catch (e) {
    alert('❌ ' + e.message);
  }
}

async function loadMarket() {
  const grid = document.getElementById('marketGrid');
  if (grid) grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#7b8494;padding:24px;">Загрузка лотов...</div>';
  try {
    const r = await fetch('/api/market', { cache: 'no-store' });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    marketListings = d.listings || [];
    renderMarketGrid();
  } catch (e) {
    if (grid) grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#f87171;padding:24px;">❌ ' + e.message + '</div>';
  }
}

function renderMarketGrid() {
  const grid = document.getElementById('marketGrid');
  if (!grid) return;
  const q = (document.getElementById('marketSearch').value || '').trim().toLowerCase();
  const list = marketListings.filter(m => !q || m.name.toLowerCase().includes(q) || m.sellerName.toLowerCase().includes(q));
  grid.innerHTML = '';
  if (!list.length) {
    grid.innerHTML = '<div style="grid-column:1/-1;text-align:center;color:#7b8494;padding:24px;">Пока никто не выставил предметы на продажу.</div>';
    return;
  }
  list.forEach(m => {
    const card = document.createElement('div');
    card.className = 'd2-item-card';
    const act = m.isMine
      ? ('<button type="button" class="d2-sell-btn" onclick="cancelMarketListing(' + m.id + ', false)">Снять</button>')
      : ('<button type="button" class="d2-sell-btn" style="color:#4ade80;" onclick="buyMarketListing(' + m.id + ')">Купить ' + m.priceBtc + ' ₿</button>');
    card.innerHTML =
      '<div class="d2-price-tag">💰 ' + m.priceBtc + ' ₿</div>' +
      '<img class="d2-item-thumb" loading="lazy" src="' + m.img + '" alt="">' +
      '<div class="d2-item-body">' +
        '<div><div class="d2-item-title">' + m.name + '</div><div class="d2-item-slot">От: ' + (m.sellerName || 'Игрок') + '</div></div>' +
        '<div class="d2-item-foot"><span>' + m.rarity.toUpperCase() + '</span>' + act + '</div>' +
      '</div>' +
      '<div class="d2-rarity-bar r-' + m.rarity + '"></div>';
    grid.appendChild(card);
  });
}

async function buyMarketListing(listingId) {
  try {
    const r = await fetch('/api/market/buy', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ listingId: listingId })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    updateViewerCoinsUI(d.coins);
    loadMarket();
    alert('✅ Предмет куплен и добавлен в твой Арсенал!');
  } catch (e) {
    alert('❌ ' + e.message);
  }
}

async function cancelMarketListing(listingId, fromInv) {
  try {
    const r = await fetch('/api/market/cancel', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ listingId: listingId })
    });
    if (!r.ok) throw new Error(await r.text());
    if (fromInv) loadInventory();
    else loadMarket();
  } catch (e) {
    alert('❌ ' + e.message);
  }
}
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
let wheelInited = false;
let wheelData = {cost: 50, sectors: [], hasModel: false};
let wheelAngle = 0;
let wheelSpinning = false;
let audioCtx = null;

function playTick() {
  try {
    if (!audioCtx) audioCtx = new (window.AudioContext || window.webkitAudioContext)();
    const osc = audioCtx.createOscillator();
    const g = audioCtx.createGain();
    osc.type = 'triangle';
    osc.frequency.value = 620;
    g.gain.setValueAtTime(0.06, audioCtx.currentTime);
    g.gain.exponentialRampToValueAtTime(0.001, audioCtx.currentTime + 0.035);
    osc.connect(g); g.connect(audioCtx.destination);
    osc.start(); osc.stop(audioCtx.currentTime + 0.04);
  } catch (_) {}
}

function drawWheel(ang) {
  const c = document.getElementById('wheelCanvas');
  if (!c || !wheelData.sectors.length) return;
  const ctx = c.getContext('2d');
  const cx = c.width / 2, cy = c.height / 2, R = 258;
  ctx.clearRect(0, 0, c.width, c.height);

  ctx.save();
  ctx.translate(cx, cy);
  ctx.rotate(ang);
  ctx.beginPath(); ctx.arc(0, 0, R, 0, Math.PI * 2);
  ctx.fillStyle = '#252a34'; ctx.fill();
  ctx.lineWidth = 5; ctx.strokeStyle = '#0f172a'; ctx.stroke();

  const n = wheelData.sectors.length;
  const step = (Math.PI * 2) / n;
  for (let i = 0; i < n; i++) {
    const a0 = i * step, a1 = a0 + step;
    ctx.beginPath(); ctx.moveTo(0, 0); ctx.arc(0, 0, R - 4, a0, a1); ctx.closePath();
    ctx.strokeStyle = '#111827'; ctx.lineWidth = 3; ctx.stroke();

    ctx.beginPath(); ctx.moveTo(0, 0); ctx.arc(0, 0, R - 46, a0, a1); ctx.closePath();
    ctx.fillStyle = wheelData.sectors[i].color;
    ctx.fill();
    ctx.strokeStyle = '#0b101b'; ctx.lineWidth = 2.5; ctx.stroke();

    ctx.save();
    ctx.rotate(a0 + step / 2);
    ctx.fillStyle = '#f8fafc';
    ctx.font = 'bold 15px sans-serif';
    ctx.textAlign = 'right';
    ctx.textBaseline = 'middle';
    ctx.fillText(wheelData.sectors[i].label, R - 56, 0);
    ctx.restore();
  }
  ctx.beginPath(); ctx.arc(0, 0, R - 46, 0, Math.PI * 2);
  ctx.strokeStyle = '#38bdf8'; ctx.lineWidth = 3; ctx.stroke();
  ctx.restore();
}

async function initWheel() {
  if (!wheelInited) {
    wheelInited = true;
    try {
      const r = await fetch('/api/wheel');
      wheelData = await r.json();
      document.getElementById('spinBtn').textContent = '❄️ Крутить за ' + (wheelData.cost || 50) + ' ₿';
      drawWheel(wheelAngle);
      if (wheelData.hasModel) {
        if (!document.querySelector('script[data-mv]')) {
          const s = document.createElement('script');
          s.type = 'module';
          s.dataset.mv = '1';
          s.src = 'https://ajax.googleapis.com/ajax/libs/model-viewer/3.5.0/model-viewer.min.js';
          document.head.appendChild(s);
        }
        customElements.whenDefined('model-viewer').then(() => {
          const slot = document.getElementById('cmSlot');
          if (slot.querySelector('model-viewer')) return;
          const mv = document.createElement('model-viewer');
          mv.id = 'cmViewer';
          mv.setAttribute('src', '/assets/cm.glb?v=4');
          mv.setAttribute('animation-name', 'spinwheel_idle');
          mv.setAttribute('autoplay', '');
          mv.setAttribute('camera-orbit', '0deg 78deg 115%');
          mv.setAttribute('disable-zoom', '');
          mv.setAttribute('interaction-prompt', 'none');
          mv.style.cssText = 'width:100%;height:100%;background:transparent;';
          mv.addEventListener('load', () => {
            mv.animationName = 'spinwheel_idle';
            if (typeof mv.play === 'function') mv.play();
          });
          slot.appendChild(mv);
        });
      }
    } catch (_) {}
  } else {
    drawWheel(wheelAngle);
  }
}

async function spinWheel() {
  if (wheelSpinning) return;
  const st = document.getElementById('wheelStatus');
  const sBtn = document.getElementById('spinBtn');
  wheelSpinning = true;
  sBtn.disabled = true;
  st.textContent = '❄️ Крутим колесо ЦМки...';
  st.style.color = '#38bdf8';
  try {
    const r = await fetch('/api/wheel/spin', {method: 'POST'});
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    if (Array.isArray(d.sectors) && d.sectors.length) {
      wheelData.sectors = d.sectors;
    }
    const n = wheelData.sectors.length;
    const step = (Math.PI * 2) / n;
    const targetMod = (Math.PI / 2) - (d.sectorIndex * step + step / 2);
    const curMod = ((wheelAngle % (Math.PI * 2)) + Math.PI * 2) % (Math.PI * 2);
    let delta = ((targetMod - curMod) % (Math.PI * 2) + Math.PI * 2) % (Math.PI * 2);
    const startAng = wheelAngle;
    const endAng = startAng + Math.PI * 2 * 6 + delta;
    const dur = 4500;
    const t0 = performance.now();
    let lastSector = Math.floor(startAng / step);
    const cmEl = document.getElementById('cmSlot');
    cmEl.classList.add('casting');
    const mv = document.getElementById('cmViewer');
    if (mv) {
      mv.animationName = 'freezing_field_spinwheel';
      mv.currentTime = 0;
      if (typeof mv.play === 'function') mv.play();
    }
    const sc = document.getElementById('snowCanvas');
    const sctx = sc.getContext('2d');
    const flakes = Array.from({length: 34}, () => ({
      a: Math.random() * Math.PI * 2,
      r: 25 + Math.random() * 145,
      y: 30 + Math.random() * 210,
      sp: 0.06 + Math.random() * 0.09,
      sz: 1.5 + Math.random() * 2.5
    }));

    function frame(now) {
      const t = Math.min(1, (now - t0) / dur);
      const ease = 1 - Math.pow(1 - t, 3.4);
      wheelAngle = startAng + (endAng - startAng) * ease;
      const curSec = Math.floor(wheelAngle / step);
      if (curSec !== lastSector) {
        lastSector = curSec;
        playTick();
      }
      drawWheel(wheelAngle);
      sctx.clearRect(0, 0, sc.width, sc.height);
      for (const f of flakes) {
        f.a += f.sp;
        const fx = sc.width / 2 + Math.cos(f.a) * f.r;
        const fy = f.y + Math.sin(f.a * 2) * 10;
        sctx.beginPath(); sctx.arc(fx, fy, f.sz, 0, Math.PI * 2);
        sctx.fillStyle = 'rgba(186, 230, 253, 0.85)'; sctx.fill();
      }
      if (t < 1) {
        requestAnimationFrame(frame);
      } else {
        cmEl.classList.remove('casting');
        if (mv) {
          mv.animationName = 'spinwheel_idle';
          mv.currentTime = 0;
          if (typeof mv.play === 'function') mv.play();
        }
        sctx.clearRect(0, 0, sc.width, sc.height);
        wheelSpinning = false;
        sBtn.disabled = false;
        document.getElementById('uCoins').textContent = d.coins;
        if (d.arcana && d.wonItem) {
          st.textContent = '🌟 ДЖЕКПОТ! Выпала реальная Аркана «' + d.wonItem + '» (уже в Арсенале)!';
          st.style.color = '#ade55c';
        } else if (d.randomItem && d.wonItem) {
          st.textContent = '🎁 Выпал предмет: «' + d.wonItem + '» (' + (d.wonItemRarity || '').toUpperCase() + ') — уже в Арсенале!';
          st.style.color = '#4ade80';
        } else if (d.candies > 0) {
          st.textContent = '🍬 Выпало: +' + d.candies + ' случайные конфеты для Каравана!';
          st.style.color = '#f472b6';
        } else if (d.rerolls > 0) {
          st.textContent = '🎲 Выпало: +' + d.rerolls + ' реролл для Конфетного каравана!';
          st.style.color = '#38bdf8';
        } else if (d.spinAgain) {
          st.textContent = '🔄 SPIN AGAIN! Возвращено ' + d.payout + ' ₿ — крути ещё!';
          st.style.color = '#38bdf8';
        } else if (d.payout > 0) {
          st.textContent = '🎉 Выпало: ' + d.label + '!';
          st.style.color = '#4ade80';
        } else {
          st.textContent = '❄️ Увы, ПУСТО! Попробуй ещё раз.';
          st.style.color = '#94a3b8';
        }
      }
    }
    requestAnimationFrame(frame);
  } catch (e) {
    wheelSpinning = false;
    sBtn.disabled = false;
    st.textContent = '❌ ' + e.message;
    st.style.color = '#f87171';
  }
}
es.onmessage = (e) => {
  try {
    queue.push(JSON.parse(e.data));
    next();
  } catch (_) {}
};
</script>
</body>
</html>`
