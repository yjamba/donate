package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"sync"
	"time"
)

const (
	caravanBagCostBTC     int64 = 500
	caravanBagCandyCount  int   = 5
	caravanPaidRerollBTC  int64 = 150
	caravanMaxFreeRerolls int   = 10
)

var candyOrder = []string{"lime", "swirl", "berry", "mint", "choco"}

type CaravanItem struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Slot      string         `json:"slot"`
	Rarity    string         `json:"rarity"` // rare, mythical, immortal, arcana
	SellPrice int64          `json:"price"`
	IsSet     bool           `json:"isSet"`
	Img       string         `json:"img"`
	Cost      map[string]int `json:"cost"`
}

type CandyRecipe struct {
	From     string `json:"from"`
	FromAmt  int    `json:"fn"`
	To       string `json:"to"`
	ToAmt    int    `json:"tn"`
}

type CaravanState struct {
	Rerolls int            `json:"rerolls"`
	Candies map[string]int `json:"candies"`
	Shelf   []string       `json:"shelf"`
	Recipes []CandyRecipe  `json:"recipes"`
}

type InventoryItem struct {
	ID        int64  `json:"uid"`
	ItemID    string `json:"id"`
	Name      string `json:"name"`
	Slot      string `json:"slot"`
	Rarity    string `json:"rarity"`
	SellPrice int64  `json:"price"`
	IsSet     bool   `json:"isSet"`
	Img       string `json:"img"`
	CreatedAt int64  `json:"createdAt"`
}

var caravanCatalog = []CaravanItem{
	{
		ID: "jug_arcana", Name: "Bladeform Legacy", Slot: "ARCANA", Rarity: "arcana", SellPrice: 950, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/5c/Cosmetic_icon_Bladeform_Legacy.png",
		Cost: map[string]int{"lime": 4, "swirl": 5, "berry": 4, "mint": 4, "choco": 3},
	},
	{
		ID: "cm_arcana", Name: "Frost Avalanche", Slot: "ARCANA", Rarity: "arcana", SellPrice: 920, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/2f/Cosmetic_icon_Frost_Avalanche.png",
		Cost: map[string]int{"lime": 3, "swirl": 4, "berry": 5, "mint": 5, "choco": 3},
	},
	{
		ID: "pudge_arcana", Name: "Feast of Abscession", Slot: "ARCANA", Rarity: "arcana", SellPrice: 950, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/c/c9/Cosmetic_icon_Feast_of_Abscession.png",
		Cost: map[string]int{"lime": 3, "swirl": 5, "berry": 3, "mint": 4, "choco": 5},
	},
	{
		ID: "pa_arcana", Name: "Manifold Paradox", Slot: "ARCANA", Rarity: "arcana", SellPrice: 980, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/0c/Cosmetic_icon_Manifold_Paradox.png",
		Cost: map[string]int{"lime": 4, "swirl": 4, "berry": 5, "mint": 4, "choco": 3},
	},
	{
		ID: "cult_aktok", Name: "Cult of Aktok", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 450, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/28/Cosmetic_icon_Cult_of_Aktok.png",
		Cost: map[string]int{"lime": 3, "swirl": 2, "berry": 2, "mint": 2},
	},
	{
		ID: "dark_artistry", Name: "Dark Artistry Cape", Slot: "СПИНА", Rarity: "immortal", SellPrice: 520, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1b/Cosmetic_icon_Dark_Artistry_Cape.png",
		Cost: map[string]int{"berry": 4, "mint": 3, "choco": 3},
	},
	{
		ID: "ripper_reel", Name: "Ripper’s Reel", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 420, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/28/Cosmetic_icon_Ripper%27s_Reel.png",
		Cost: map[string]int{"swirl": 4, "choco": 3, "lime": 2},
	},
	{
		ID: "gimlek", Name: "Gimlek Decanter", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 400, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b8/Cosmetic_icon_Gimlek_Decanter.png",
		Cost: map[string]int{"swirl": 3, "choco": 3, "berry": 2},
	},
	{
		ID: "orb_deliv", Name: "Orb of Deliverance", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 380, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/bf/Cosmetic_icon_Orb_of_Deliverance.png",
		Cost: map[string]int{"berry": 3, "mint": 3, "lime": 2},
	},
	{
		ID: "adoring_wingfall", Name: "Adoring Wingfall", Slot: "СПИНА", Rarity: "immortal", SellPrice: 400, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a4/Cosmetic_icon_Adoring_Wingfall.png",
		Cost: map[string]int{"lime": 3, "mint": 3, "swirl": 2},
	},
	{
		ID: "paragon_rebuke", Name: "Paragon’s Rebuke", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 380, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/8d/Cosmetic_icon_Paragon%27s_Rebuke.png",
		Cost: map[string]int{"swirl": 3, "lime": 2, "choco": 3},
	},
	{
		ID: "winds_conq", Name: "Winds of Conquest", Slot: "КОМПЛЕКТ", Rarity: "mythical", SellPrice: 320, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/59/Cosmetic_icon_Winds_of_Conquest.png",
		Cost: map[string]int{"lime": 2, "swirl": 3, "berry": 2},
	},
	{
		ID: "bristle_ann", Name: "Mega-Kills: Bristleback", Slot: "ДИКТОР", Rarity: "mythical", SellPrice: 300, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/9d/Cosmetic_icon_Mega-Kills_Bristleback.png",
		Cost: map[string]int{"swirl": 2, "berry": 2, "choco": 2},
	},
	{
		ID: "pa_taunt", Name: "Насмешка: Deadly Grace", Slot: "НАСМЕШКА", Rarity: "mythical", SellPrice: 280, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/6/64/Cosmetic_icon_Taunt_Deadly_Grace.png",
		Cost: map[string]int{"berry": 3, "choco": 3},
	},
	{
		ID: "wings_paladin", Name: "Wings of the Paladin Set", Slot: "КОМПЛЕКТ", Rarity: "rare", SellPrice: 220, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1e/Cosmetic_icon_Wings_of_the_Paladin_Set.png",
		Cost: map[string]int{"lime": 2, "swirl": 2},
	},
	{
		ID: "glare_tyrant", Name: "Glare of the Tyrant", Slot: "РУКИ", Rarity: "rare", SellPrice: 210, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/f4/Cosmetic_icon_Glare_of_the_Tyrant.png",
		Cost: map[string]int{"mint": 2, "choco": 2},
	},
}

var (
	caravanMu    sync.Mutex
	caravanMem   = make(map[string]*CaravanState)
	inventoryMem = make(map[string][]InventoryItem)
	invNextUID   int64 = 1
)

func catalogByID(id string) (CaravanItem, bool) {
	for _, it := range caravanCatalog {
		if it.ID == id {
			return it, true
		}
	}
	return CaravanItem{}, false
}

func cryptoRandInt(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return int(time.Now().UnixNano() % int64(n))
	}
	return int(v.Int64())
}

func rollDistinctShelf(exclude map[string]bool) []string {
	arcanas := make([]CaravanItem, 0)
	regular := make([]CaravanItem, 0)
	for _, it := range caravanCatalog {
		if it.Rarity == "arcana" {
			arcanas = append(arcanas, it)
		} else {
			regular = append(regular, it)
		}
	}
	used := make(map[string]bool)
	for k, v := range exclude {
		used[k] = v
	}
	shelf := make([]string, 0, 3)
	for len(shelf) < 3 {
		isArcana := cryptoRandInt(100) < 3 // ~3% per slot
		pool := regular
		if isArcana && len(arcanas) > 0 {
			pool = arcanas
		}
		candidates := make([]CaravanItem, 0, len(pool))
		for _, it := range pool {
			if !used[it.ID] {
				candidates = append(candidates, it)
			}
		}
		if len(candidates) == 0 {
			candidates = regular
		}
		picked := candidates[cryptoRandInt(len(candidates))]
		used[picked.ID] = true
		shelf = append(shelf, picked.ID)
	}
	return shelf
}

func defaultRecipes() []CandyRecipe {
	return []CandyRecipe{
		{From: "lime", FromAmt: 2, To: "swirl", ToAmt: 2},
		{From: "berry", FromAmt: 1, To: "choco", ToAmt: 1},
		{From: "mint", FromAmt: 2, To: "lime", ToAmt: 3},
		{From: "swirl", FromAmt: 1, To: "mint", ToAmt: 1},
	}
}

func newDefaultCaravanState() *CaravanState {
	return &CaravanState{
		Rerolls: caravanMaxFreeRerolls,
		Candies: map[string]int{"lime": 2, "swirl": 2, "berry": 2, "mint": 2, "choco": 2},
		Shelf:   rollDistinctShelf(nil),
		Recipes: defaultRecipes(),
	}
}

func normalizeCaravanState(st *CaravanState) {
	if st.Candies == nil {
		st.Candies = map[string]int{}
	}
	for _, k := range candyOrder {
		if st.Candies[k] < 0 {
			st.Candies[k] = 0
		}
	}
	if len(st.Shelf) != 3 {
		st.Shelf = rollDistinctShelf(nil)
	}
	if len(st.Recipes) == 0 {
		st.Recipes = defaultRecipes()
	}
}

func getOrCreateCaravanState(viewerID string) *CaravanState {
	if st, ok := caravanMem[viewerID]; ok {
		normalizeCaravanState(st)
		return st
	}
	if dbPool != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		var rerolls int
		var cJSON, sJSON, rJSON string
		err := dbPool.QueryRowContext(ctx, `SELECT rerolls, candies_json, shelf_json, recipes_json FROM caravan_state WHERE viewer_id = $1`, viewerID).
			Scan(&rerolls, &cJSON, &sJSON, &rJSON)
		if err == nil {
			st := &CaravanState{Rerolls: rerolls}
			_ = json.Unmarshal([]byte(cJSON), &st.Candies)
			_ = json.Unmarshal([]byte(sJSON), &st.Shelf)
			_ = json.Unmarshal([]byte(rJSON), &st.Recipes)
			normalizeCaravanState(st)
			caravanMem[viewerID] = st
			return st
		}
	}
	st := newDefaultCaravanState()
	caravanMem[viewerID] = st
	saveCaravanStateDB(viewerID, st)
	return st
}

func saveCaravanStateDB(viewerID string, st *CaravanState) {
	if dbPool == nil || viewerID == "" || st == nil {
		return
	}
	cJSON, _ := json.Marshal(st.Candies)
	sJSON, _ := json.Marshal(st.Shelf)
	rJSON, _ := json.Marshal(st.Recipes)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := dbPool.ExecContext(ctx, `
		INSERT INTO caravan_state (viewer_id, rerolls, candies_json, shelf_json, recipes_json, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (viewer_id) DO UPDATE SET
			rerolls = EXCLUDED.rerolls,
			candies_json = EXCLUDED.candies_json,
			shelf_json = EXCLUDED.shelf_json,
			recipes_json = EXCLUDED.recipes_json,
			updated_at = NOW()
	`, viewerID, st.Rerolls, string(cJSON), string(sJSON), string(rJSON))
	if err != nil {
		log.Printf("⚠️ Neon saveCaravanStateDB(%s) error: %v", viewerID, err)
	}
}

func loadInventoryForViewer(viewerID string) []InventoryItem {
	if dbPool == nil {
		list := inventoryMem[viewerID]
		if list == nil {
			return []InventoryItem{}
		}
		out := make([]InventoryItem, len(list))
		copy(out, list)
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := dbPool.QueryContext(ctx, `
		SELECT id, item_id, item_name, rarity, sell_price, EXTRACT(EPOCH FROM created_at)::BIGINT
		FROM inventory_items
		WHERE viewer_id = $1
		ORDER BY id DESC
	`, viewerID)
	if err != nil {
		log.Printf("⚠️ Neon loadInventoryForViewer(%s) error: %v", viewerID, err)
		return []InventoryItem{}
	}
	defer rows.Close()
	out := make([]InventoryItem, 0)
	for rows.Next() {
		var dbID, sellPrice, createdAt int64
		var itemID, itemName, rarity string
		if err := rows.Scan(&dbID, &itemID, &itemName, &rarity, &sellPrice, &createdAt); err != nil {
			continue
		}
		cat, ok := catalogByID(itemID)
		slot := "ПРЕДМЕТ"
		img := ""
		isSet := false
		if ok {
			slot = cat.Slot
			img = cat.Img
			isSet = cat.IsSet
			if itemName == "" {
				itemName = cat.Name
			}
			if rarity == "" {
				rarity = cat.Rarity
			}
		}
		out = append(out, InventoryItem{
			ID:        dbID,
			ItemID:    itemID,
			Name:      itemName,
			Slot:      slot,
			Rarity:    rarity,
			SellPrice: sellPrice,
			IsSet:     isSet,
			Img:       img,
			CreatedAt: createdAt,
		})
	}
	return out
}

func grantVictoryCaravanBonus() {
	authMu.Lock()
	ids := make([]string, 0, len(viewers))
	for id := range viewers {
		ids = append(ids, id)
	}
	authMu.Unlock()

	caravanMu.Lock()
	defer caravanMu.Unlock()
	for _, id := range ids {
		st := getOrCreateCaravanState(id)
		if st.Rerolls < caravanMaxFreeRerolls {
			st.Rerolls += 2
			if st.Rerolls > caravanMaxFreeRerolls {
				st.Rerolls = caravanMaxFreeRerolls
			}
		}
		for i := 0; i < 3; i++ {
			c := candyOrder[cryptoRandInt(len(candyOrder))]
			st.Candies[c]++
		}
		saveCaravanStateDB(id, st)
	}
	if len(ids) > 0 {
		log.Printf("🍬 Начислен бонус Каравана (+2 реролла, +3 конфеты) %d зрителям за победу!", len(ids))
	}
}

func buildCaravanPayload(st *CaravanState, coins int64) map[string]any {
	shelfItems := make([]CaravanItem, 0, len(st.Shelf))
	for _, id := range st.Shelf {
		if it, ok := catalogByID(id); ok {
			shelfItems = append(shelfItems, it)
		}
	}
	return map[string]any{
		"rerolls":     st.Rerolls,
		"candies":     st.Candies,
		"shelf":       shelfItems,
		"recipes":     st.Recipes,
		"coins":       coins,
		"bagPrice":    caravanBagCostBTC,
		"bagCandies":  caravanBagCandyCount,
		"rerollPrice": caravanPaidRerollBTC,
	}
}

func registerCaravanRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/caravan/state", func(w http.ResponseWriter, r *http.Request) {
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		authMu.Lock()
		coins := v.Coins
		uid := v.ID
		authMu.Unlock()

		caravanMu.Lock()
		st := getOrCreateCaravanState(uid)
		payload := buildCaravanPayload(st, coins)
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("/api/caravan/buy-bag", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		authMu.Lock()
		if v.Coins < caravanBagCostBTC {
			have := v.Coins
			authMu.Unlock()
			http.Error(w, fmt.Sprintf("Не хватает биткоинов! Мешочек стоит %d ₿, у тебя %d ₿", caravanBagCostBTC, have), http.StatusPaymentRequired)
			return
		}
		v.Coins -= caravanBagCostBTC
		v.Modified = true
		coins := v.Coins
		uid, uname, uav := v.ID, v.Name, v.AvatarURL
		authMu.Unlock()
		dbSaveViewer(uid, uname, uav, coins)

		caravanMu.Lock()
		st := getOrCreateCaravanState(uid)
		added := make(map[string]int)
		for i := 0; i < caravanBagCandyCount; i++ {
			c := candyOrder[cryptoRandInt(len(candyOrder))]
			st.Candies[c]++
			added[c]++
		}
		saveCaravanStateDB(uid, st)
		payload := buildCaravanPayload(st, coins)
		payload["added"] = added
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("/api/caravan/reroll", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		caravanMu.Lock()
		st := getOrCreateCaravanState(v.ID)
		paid := false
		if st.Rerolls > 0 {
			st.Rerolls--
		} else {
			paid = true
		}

		var coins int64
		if paid {
			authMu.Lock()
			if v.Coins < caravanPaidRerollBTC {
				have := v.Coins
				authMu.Unlock()
				caravanMu.Unlock()
				http.Error(w, fmt.Sprintf("Бесплатные рероллы закончились! Платный реролл стоит %d ₿ (у тебя %d ₿)", caravanPaidRerollBTC, have), http.StatusPaymentRequired)
				return
			}
			v.Coins -= caravanPaidRerollBTC
			v.Modified = true
			coins = v.Coins
			uid, uname, uav := v.ID, v.Name, v.AvatarURL
			authMu.Unlock()
			dbSaveViewer(uid, uname, uav, coins)
		} else {
			authMu.Lock()
			coins = v.Coins
			authMu.Unlock()
		}

		st.Shelf = rollDistinctShelf(nil)
		saveCaravanStateDB(v.ID, st)
		payload := buildCaravanPayload(st, coins)
		payload["paidReroll"] = paid
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("/api/caravan/exchange", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		var req struct {
			RecipeIdx *int   `json:"recipeIdx"`
			Custom    bool   `json:"custom"`
			From      string `json:"from"`
			To        string `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}

		authMu.Lock()
		coins := v.Coins
		uid := v.ID
		authMu.Unlock()

		caravanMu.Lock()
		st := getOrCreateCaravanState(uid)
		if req.Custom {
			validFrom, validTo := false, false
			for _, k := range candyOrder {
				if k == req.From {
					validFrom = true
				}
				if k == req.To {
					validTo = true
				}
			}
			if !validFrom || !validTo || req.From == req.To {
				caravanMu.Unlock()
				http.Error(w, "Выбери разные виды конфет", http.StatusBadRequest)
				return
			}
			if st.Candies[req.From] < 3 {
				caravanMu.Unlock()
				http.Error(w, "Нужно минимум 3 конфеты для своего обмена", http.StatusBadRequest)
				return
			}
			st.Candies[req.From] -= 3
			st.Candies[req.To]++
		} else if req.RecipeIdx != nil {
			idx := *req.RecipeIdx
			if idx < 0 || idx >= len(st.Recipes) {
				caravanMu.Unlock()
				http.Error(w, "Неверный рецепт", http.StatusBadRequest)
				return
			}
			rp := st.Recipes[idx]
			if st.Candies[rp.From] < rp.FromAmt {
				caravanMu.Unlock()
				http.Error(w, "Не хватает конфет для этого обмена", http.StatusBadRequest)
				return
			}
			st.Candies[rp.From] -= rp.FromAmt
			st.Candies[rp.To] += rp.ToAmt
		} else {
			caravanMu.Unlock()
			http.Error(w, "Укажи рецепт", http.StatusBadRequest)
			return
		}

		saveCaravanStateDB(uid, st)
		payload := buildCaravanPayload(st, coins)
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("/api/caravan/claim", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		var req struct {
			SlotIdx int `json:"slotIdx"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}

		authMu.Lock()
		coins := v.Coins
		uid := v.ID
		authMu.Unlock()

		caravanMu.Lock()
		st := getOrCreateCaravanState(uid)
		if req.SlotIdx < 0 || req.SlotIdx >= len(st.Shelf) {
			caravanMu.Unlock()
			http.Error(w, "Неверный слот", http.StatusBadRequest)
			return
		}
		itemID := st.Shelf[req.SlotIdx]
		cat, ok := catalogByID(itemID)
		if !ok {
			caravanMu.Unlock()
			http.Error(w, "Предмет не найден", http.StatusNotFound)
			return
		}
		for k, need := range cat.Cost {
			if st.Candies[k] < need {
				caravanMu.Unlock()
				http.Error(w, "Не хватает конфет для обмена", http.StatusBadRequest)
				return
			}
		}
		for k, need := range cat.Cost {
			st.Candies[k] -= need
		}

		var newInvID int64
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			err := dbPool.QueryRowContext(ctx, `
				INSERT INTO inventory_items (viewer_id, item_id, item_name, rarity, chest_id, sell_price)
				VALUES ($1, $2, $3, $4, 'caravan', $5)
				RETURNING id
			`, uid, cat.ID, cat.Name, cat.Rarity, cat.SellPrice).Scan(&newInvID)
			cancel()
			if err != nil {
				for k, need := range cat.Cost {
					st.Candies[k] += need
				}
				caravanMu.Unlock()
				http.Error(w, "Ошибка сохранения в базу", http.StatusInternalServerError)
				return
			}
		} else {
			newInvID = invNextUID
			invNextUID++
			inventoryMem[uid] = append([]InventoryItem{{
				ID:        newInvID,
				ItemID:    cat.ID,
				Name:      cat.Name,
				Slot:      cat.Slot,
				Rarity:    cat.Rarity,
				SellPrice: cat.SellPrice,
				IsSet:     cat.IsSet,
				Img:       cat.Img,
				CreatedAt: time.Now().Unix(),
			}}, inventoryMem[uid]...)
		}

		exclude := make(map[string]bool)
		for _, s := range st.Shelf {
			exclude[s] = true
		}
		replacement := rollDistinctShelf(exclude)
		st.Shelf[req.SlotIdx] = replacement[0]
		saveCaravanStateDB(uid, st)
		payload := buildCaravanPayload(st, coins)
		payload["claimed"] = cat
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("/api/inventory", func(w http.ResponseWriter, r *http.Request) {
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		authMu.Lock()
		uid := v.ID
		coins := v.Coins
		authMu.Unlock()

		caravanMu.Lock()
		items := loadInventoryForViewer(uid)
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "coins": coins})
	})

	mux.HandleFunc("/api/inventory/sell", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v := getSessionViewer(r)
		if v == nil {
			http.Error(w, "Нужно войти через Discord", http.StatusUnauthorized)
			return
		}
		var req struct {
			UID int64 `json:"uid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UID <= 0 {
			http.Error(w, "Invalid item ID", http.StatusBadRequest)
			return
		}

		authMu.Lock()
		uid, uname, uav := v.ID, v.Name, v.AvatarURL
		authMu.Unlock()

		caravanMu.Lock()
		var sellPrice int64
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			err := dbPool.QueryRowContext(ctx, `
				DELETE FROM inventory_items
				WHERE id = $1 AND viewer_id = $2
				RETURNING sell_price
			`, req.UID, uid).Scan(&sellPrice)
			cancel()
			if err == sql.ErrNoRows {
				caravanMu.Unlock()
				http.Error(w, "Предмет уже продан или не найден", http.StatusNotFound)
				return
			}
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "Ошибка базы данных", http.StatusInternalServerError)
				return
			}
		} else {
			list := inventoryMem[uid]
			foundIdx := -1
			for i, it := range list {
				if it.ID == req.UID {
					foundIdx = i
					sellPrice = it.SellPrice
					break
				}
			}
			if foundIdx < 0 {
				caravanMu.Unlock()
				http.Error(w, "Предмет не найден", http.StatusNotFound)
				return
			}
			inventoryMem[uid] = append(list[:foundIdx], list[foundIdx+1:]...)
		}
		caravanMu.Unlock()

		authMu.Lock()
		v.Coins += sellPrice
		v.Modified = true
		coins := v.Coins
		authMu.Unlock()
		dbSaveViewer(uid, uname, uav, coins)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "soldPrice": sellPrice, "coins": coins})
	})
}
