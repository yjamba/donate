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
	caravanBagCostBTC     int64 = 800
	caravanBagCandyCount  int   = 10
	caravanPaidRerollBTC  int64 = 250
	caravanMaxFreeRerolls int   = 10
	marketFeePercent      int64 = 10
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
	From    string `json:"from"`
	FromAmt int    `json:"fn"`
	To      string `json:"to"`
	ToAmt   int    `json:"tn"`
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
	OnMarket  bool   `json:"onMarket"`
	MarketID  int64  `json:"marketId,omitempty"`
	MarketBTC int64  `json:"marketPrice,omitempty"`
}

type CollectionStats struct {
	CommonCount   int   `json:"common"`
	UncommonCount int   `json:"uncommon"`
	RareCount     int   `json:"rare"`
	MythicalCount int   `json:"mythical"`
	ImmortalCount int   `json:"immortal"`
	ArcanaCount   int   `json:"arcana"`
	BonusBTC      int64 `json:"bonusBtc"`
	MiningReward  int64 `json:"miningReward"`
}

type MarketListing struct {
	ID              int64  `json:"id"`
	InventoryItemID int64  `json:"uid"`
	SellerID        string `json:"sellerId"`
	SellerName      string `json:"sellerName"`
	ItemID          string `json:"itemId"`
	Name            string `json:"name"`
	Slot            string `json:"slot"`
	Rarity          string `json:"rarity"`
	Img             string `json:"img"`
	PriceBTC        int64  `json:"priceBtc"`
	IsMine          bool   `json:"isMine"`
}

// Hard Economy Catalog:
// Bag = 800 BTC for 4 candies (~200 BTC/candy).
// Rare: 5-7 candies (sell 140-160 BTC)
// Mythical: 9-12 candies (sell 260-320 BTC)
// Immortal: 15-19 candies (sell 500-650 BTC)
// Arcana: 26-30 candies, 0.5% roll chance (sell 1400-1550 BTC)
var caravanCatalog = []CaravanItem{
	{
		ID: "jug_arcana", Name: "Bladeform Legacy", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1500, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/5c/Cosmetic_icon_Bladeform_Legacy.png",
		Cost: map[string]int{"lime": 6, "swirl": 6, "berry": 6, "mint": 5, "choco": 5},
	},
	{
		ID: "cm_arcana", Name: "Frost Avalanche", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1450, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/2f/Cosmetic_icon_Frost_Avalanche.png",
		Cost: map[string]int{"lime": 5, "swirl": 5, "berry": 7, "mint": 6, "choco": 4},
	},
	{
		ID: "pudge_arcana", Name: "Feast of Abscession", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1500, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/c/c9/Cosmetic_icon_Feast_of_Abscession.png",
		Cost: map[string]int{"lime": 4, "swirl": 7, "berry": 5, "mint": 5, "choco": 7},
	},
	{
		ID: "pa_arcana", Name: "Manifold Paradox", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1550, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/0c/Cosmetic_icon_Manifold_Paradox.png",
		Cost: map[string]int{"lime": 6, "swirl": 5, "berry": 7, "mint": 6, "choco": 5},
	},
	{
		ID: "cult_aktok", Name: "Cult of Aktok", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 560, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/28/Cosmetic_icon_Cult_of_Aktok.png",
		Cost: map[string]int{"lime": 5, "swirl": 4, "berry": 4, "mint": 3},
	},
	{
		ID: "dark_artistry", Name: "Dark Artistry Cape", Slot: "СПИНА", Rarity: "immortal", SellPrice: 640, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1b/Cosmetic_icon_Dark_Artistry_Cape.png",
		Cost: map[string]int{"berry": 6, "mint": 5, "choco": 6},
	},
	{
		ID: "ripper_reel", Name: "Ripper’s Reel", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 540, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/28/Cosmetic_icon_Ripper%27s_Reel.png",
		Cost: map[string]int{"swirl": 6, "choco": 5, "lime": 4},
	},
	{
		ID: "gimlek", Name: "Gimlek Decanter", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 520, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b8/Cosmetic_icon_Gimlek_Decanter.png",
		Cost: map[string]int{"swirl": 5, "choco": 5, "berry": 5},
	},
	{
		ID: "orb_deliv", Name: "Orb of Deliverance", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 500, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/bf/Cosmetic_icon_Orb_of_Deliverance.png",
		Cost: map[string]int{"berry": 5, "mint": 5, "lime": 5},
	},
	{
		ID: "adoring_wingfall", Name: "Adoring Wingfall", Slot: "СПИНА", Rarity: "immortal", SellPrice: 520, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a4/Cosmetic_icon_Adoring_Wingfall.png",
		Cost: map[string]int{"lime": 5, "mint": 5, "swirl": 5},
	},
	{
		ID: "paragon_rebuke", Name: "Paragon’s Rebuke", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 500, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/8d/Cosmetic_icon_Paragon%27s_Rebuke.png",
		Cost: map[string]int{"swirl": 5, "lime": 5, "choco": 5},
	},
	{
		ID: "winds_conq", Name: "Winds of Conquest", Slot: "КОМПЛЕКТ", Rarity: "mythical", SellPrice: 310, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/59/Cosmetic_icon_Winds_of_Conquest.png",
		Cost: map[string]int{"lime": 4, "swirl": 4, "berry": 3},
	},
	{
		ID: "bristle_ann", Name: "Mega-Kills: Bristleback", Slot: "ДИКТОР", Rarity: "mythical", SellPrice: 280, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/9d/Cosmetic_icon_Mega-Kills_Bristleback.png",
		Cost: map[string]int{"swirl": 3, "berry": 3, "choco": 4},
	},
	{
		ID: "pa_taunt", Name: "Насмешка: Deadly Grace", Slot: "НАСМЕШКА", Rarity: "mythical", SellPrice: 260, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/6/64/Cosmetic_icon_Taunt_Deadly_Grace.png",
		Cost: map[string]int{"berry": 4, "choco": 5},
	},
	{
		ID: "wings_paladin", Name: "Wings of the Paladin Set", Slot: "КОМПЛЕКТ", Rarity: "rare", SellPrice: 150, IsSet: true,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1e/Cosmetic_icon_Wings_of_the_Paladin_Set.png",
		Cost: map[string]int{"lime": 3, "swirl": 3},
	},
	{
		ID: "glare_tyrant", Name: "Glare of the Tyrant", Slot: "РУКИ", Rarity: "rare", SellPrice: 140, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/f4/Cosmetic_icon_Glare_of_the_Tyrant.png",
		Cost: map[string]int{"mint": 3, "choco": 2},
	},
	{
		ID: "wuldastron", Name: "Wuldastron the Twin-Blade", Slot: "ОРУЖИЕ", Rarity: "rare", SellPrice: 165, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/6/63/Cosmetic_icon_Wuldastron_the_Twin-Blade_of_Giants.png",
		Cost: map[string]int{"swirl": 3, "berry": 2, "choco": 1},
	},
	{
		ID: "defender_ivory", Name: "Defender of the Ivory Isles", Slot: "МЕЧ", Rarity: "rare", SellPrice: 155, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/3a/Cosmetic_icon_Defender_of_the_Ivory_Isles.png",
		Cost: map[string]int{"lime": 2, "mint": 3},
	},
	{
		ID: "chronite_armor", Name: "Chronite Armor", Slot: "БРОНЯ", Rarity: "rare", SellPrice: 160, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/7d/Chronite_Armor.png",
		Cost: map[string]int{"berry": 3, "mint": 2, "choco": 1},
	},
	{
		ID: "ormr_dragon", Name: "Ormr the Lunar Dragon", Slot: "КУРЬЕР", Rarity: "mythical", SellPrice: 330, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/78/Cosmetic_icon_Ormr_the_Lunar_Dragon.png",
		Cost: map[string]int{"berry": 4, "mint": 4, "lime": 2},
	},
	{
		ID: "bessy_bat", Name: "Bessy the Batmeleon", Slot: "МАУНТ", Rarity: "mythical", SellPrice: 320, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/77/Cosmetic_icon_Bessy_the_Batmeleon.png",
		Cost: map[string]int{"lime": 4, "swirl": 3, "choco": 3},
	},
	{
		ID: "scythe_vyse", Name: "Scythe of Vyse", Slot: "ОРУЖИЕ", Rarity: "mythical", SellPrice: 340, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/54/Cosmetic_icon_Scythe_of_Vyse.png",
		Cost: map[string]int{"mint": 4, "berry": 4, "swirl": 3},
	},
	{
		ID: "exec_axe", Name: "Executioner’s Axe", Slot: "ОРУЖИЕ", Rarity: "uncommon", SellPrice: 95, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/ad/Cosmetic_icon_Executioner%27s_Axe.png",
		Cost: map[string]int{"swirl": 2, "choco": 2},
	},
	{
		ID: "bracer_purist", Name: "Bracer of the Purist", Slot: "РУКИ", Rarity: "uncommon", SellPrice: 90, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/29/Cosmetic_icon_Bracer_of_the_Purist_Champion.png",
		Cost: map[string]int{"mint": 2, "lime": 2},
	},
	{
		ID: "sword_militis", Name: "Sword of the Mono Militis", Slot: "МЕЧ", Rarity: "uncommon", SellPrice: 85, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/f7/Cosmetic_icon_Sword_of_the_Mono_Militis.png",
		Cost: map[string]int{"berry": 2, "swirl": 1},
	},
	{
		ID: "kimono_ebony", Name: "Kimono of the Ebony Tower", Slot: "СПИНА", Rarity: "uncommon", SellPrice: 105, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/03/Cosmetic_icon_Kimono_of_the_Ebony_Tower.png",
		Cost: map[string]int{"choco": 2, "berry": 2},
	},
	{
		ID: "frostiron_axe", Name: "Frostiron Raider Axe", Slot: "ОРУЖИЕ", Rarity: "uncommon", SellPrice: 100, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/9b/Cosmetic_icon_Frostiron_Raider_Axe.png",
		Cost: map[string]int{"berry": 2, "mint": 2},
	},
	{
		ID: "relic_blade", Name: "Relic Blade of Kuur", Slot: "МЕЧ", Rarity: "common", SellPrice: 60, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a3/Cosmetic_icon_Relic_Blade_of_the_Kuur-Ishiminari.png",
		Cost: map[string]int{"lime": 2, "mint": 1},
	},
	{
		ID: "sven_revenge", Name: "Sven’s Revenge", Slot: "МЕЧ", Rarity: "common", SellPrice: 55, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/d8/Cosmetic_icon_Sven%27s_Revenge.png",
		Cost: map[string]int{"berry": 2},
	},
	{
		ID: "mask_freelancer", Name: "Mask of the Freelancer", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 50, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/e/ec/Cosmetic_icon_Mask_of_the_Freelancer.png",
		Cost: map[string]int{"choco": 2},
	},
	{
		ID: "pillar_strength", Name: "Pillar of Strength", Slot: "ОРУЖИЕ", Rarity: "common", SellPrice: 65, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/c/ca/Cosmetic_icon_Pillar_of_Strength.png",
		Cost: map[string]int{"swirl": 2, "choco": 1},
	},
	{
		ID: "cape_cabal", Name: "Cape of Burning Cabal", Slot: "СПИНА", Rarity: "common", SellPrice: 60, IsSet: false,
		Img:  "https://static.wikia.nocookie.net/dota2_gamepedia/images/e/e1/Cosmetic_icon_Cape_of_the_Burning_Cabal.png",
		Cost: map[string]int{"berry": 1, "swirl": 1, "mint": 1},
	},
	{
		ID: "demon_eater", Name: "Demon Eater", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1565, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/81/Cosmetic_icon_Demon_Eater.png",
		Cost: map[string]int{"choco": 6, "berry": 5, "swirl": 6, "mint": 5, "lime": 5},
	},
	{
		ID: "tempest_helm_of_the_thun", Name: "Tempest Helm of the Thundergod", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1455, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/3b/Cosmetic_icon_Tempest_Helm_of_the_Thundergod.png",
		Cost: map[string]int{"swirl": 6, "choco": 6, "mint": 6, "lime": 6, "berry": 5},
	},
	{
		ID: "swine_of_the_sunken_gall", Name: "Swine of the Sunken Galley", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1480, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/ad/Cosmetic_icon_Swine_of_the_Sunken_Galley.png",
		Cost: map[string]int{"berry": 6, "lime": 6, "choco": 6, "swirl": 6, "mint": 5},
	},
	{
		ID: "fiery_soul_of_the_slayer", Name: "Fiery Soul of the Slayer", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1515, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/77/Cosmetic_icon_Fiery_Soul_of_the_Slayer.png",
		Cost: map[string]int{"berry": 6, "lime": 5, "choco": 6, "swirl": 6, "mint": 5},
	},
	{
		ID: "fractal_horns_of_inner_a", Name: "Fractal Horns of Inner Abysm", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1490, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a8/Cosmetic_icon_Fractal_Horns_of_Inner_Abysm.png",
		Cost: map[string]int{"swirl": 6, "choco": 6, "mint": 6, "lime": 6, "berry": 5},
	},
	{
		ID: "blades_of_voth_domosh", Name: "Blades of Voth Domosh", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1530, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b1/Cosmetic_icon_Blades_of_Voth_Domosh.png",
		Cost: map[string]int{"lime": 6, "mint": 5, "berry": 6, "choco": 5, "swirl": 5},
	},
	{
		ID: "great_sage_s_reckoning", Name: "Great Sage's Reckoning", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1535, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/92/Cosmetic_icon_Great_Sage%27s_Reckoning.png",
		Cost: map[string]int{"berry": 6, "lime": 5, "choco": 6, "swirl": 5, "mint": 5},
	},
	{
		ID: "the_magus_cypher", Name: "The Magus Cypher", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1475, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a9/Cosmetic_icon_The_Magus_Cypher.png",
		Cost: map[string]int{"lime": 6, "mint": 5, "berry": 6, "choco": 6, "swirl": 5},
	},
	{
		ID: "planetfall", Name: "Planetfall", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1540, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/3d/Cosmetic_icon_Planetfall.png",
		Cost: map[string]int{"swirl": 6, "choco": 6, "mint": 6, "lime": 6, "berry": 5},
	},
	{
		ID: "flockheart_s_gamble", Name: "Flockheart's Gamble", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1505, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/25/Cosmetic_icon_Flockheart%27s_Gamble.png",
		Cost: map[string]int{"mint": 6, "swirl": 5, "lime": 6, "berry": 5, "choco": 5},
	},
	{
		ID: "compass_of_the_rising_ga", Name: "Compass of the Rising Gale", Slot: "ARCANA", Rarity: "arcana", SellPrice: 1460, IsSet: true,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b5/Cosmetic_icon_Compass_of_the_Rising_Gale.png",
		Cost: map[string]int{"berry": 6, "lime": 6, "choco": 6, "swirl": 6, "mint": 5},
	},
	{
		ID: "golden_basher_blades", Name: "Golden Basher Blades", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 600, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/5e/Cosmetic_icon_Golden_Basher_Blades.png",
		Cost: map[string]int{"lime": 4, "mint": 3, "berry": 4, "choco": 3, "swirl": 3},
	},
	{
		ID: "world_chasm_artifact", Name: "World Chasm Artifact", Slot: "ПЛЕЧИ", Rarity: "immortal", SellPrice: 580, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/5a/Cosmetic_icon_World_Chasm_Artifact.png",
		Cost: map[string]int{"swirl": 4, "choco": 3, "mint": 4, "lime": 3, "berry": 2},
	},
	{
		ID: "shatterblast_crown", Name: "Shatterblast Crown", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 565, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/6/62/Cosmetic_icon_Shatterblast_Crown.png",
		Cost: map[string]int{"mint": 4, "swirl": 3, "lime": 3, "berry": 3, "choco": 2},
	},
	{
		ID: "sea_rake_s_bridle", Name: "Sea Rake's Bridle", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 620, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/29/Cosmetic_icon_Sea_Rake%27s_Bridle.png",
		Cost: map[string]int{"mint": 4, "swirl": 3, "lime": 4, "berry": 3, "choco": 2},
	},
	{
		ID: "mace_of_aeons", Name: "Mace of Aeons", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 630, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/2b/Cosmetic_icon_Mace_of_Aeons.png",
		Cost: map[string]int{"berry": 4, "lime": 3, "choco": 4, "swirl": 3, "mint": 3},
	},
	{
		ID: "sullen_harvest", Name: "Sullen Harvest", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 535, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/2e/Cosmetic_icon_Sullen_Harvest.png",
		Cost: map[string]int{"berry": 4, "lime": 3, "choco": 3, "swirl": 3, "mint": 2},
	},
	{
		ID: "vigil_triumph", Name: "Vigil Triumph", Slot: "МЕЧ", Rarity: "immortal", SellPrice: 520, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/aa/Cosmetic_icon_Vigil_Triumph.png",
		Cost: map[string]int{"lime": 4, "mint": 3, "berry": 4, "choco": 3, "swirl": 3},
	},
	{
		ID: "codicil_of_the_veiled_on", Name: "Codicil of the Veiled Ones", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 565, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/41/Cosmetic_icon_Codicil_of_the_Veiled_Ones.png",
		Cost: map[string]int{"lime": 4, "mint": 3, "berry": 4, "choco": 3, "swirl": 3},
	},
	{
		ID: "masque_of_awaleb", Name: "Masque of Awaleb", Slot: "ГОЛОВА", Rarity: "immortal", SellPrice: 555, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/03/Cosmetic_icon_Masque_of_Awaleb.png",
		Cost: map[string]int{"swirl": 4, "choco": 3, "mint": 4, "lime": 3, "berry": 2},
	},
	{
		ID: "hydrakan_latch", Name: "Hydrakan Latch", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 540, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b5/Cosmetic_icon_Hydrakan_Latch.png",
		Cost: map[string]int{"choco": 4, "berry": 3, "swirl": 3, "mint": 3, "lime": 2},
	},
	{
		ID: "transversant_soul", Name: "Transversant Soul", Slot: "ПЛЕЧИ", Rarity: "immortal", SellPrice: 575, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/41/Cosmetic_icon_Transversant_Soul.png",
		Cost: map[string]int{"swirl": 4, "choco": 3, "mint": 3, "lime": 3, "berry": 2},
	},
	{
		ID: "bracers_of_aeons", Name: "Bracers of Aeons", Slot: "РУКИ", Rarity: "immortal", SellPrice: 510, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/d5/Cosmetic_icon_Bracers_of_Aeons.png",
		Cost: map[string]int{"mint": 4, "swirl": 3, "lime": 4, "berry": 3, "choco": 3},
	},
	{
		ID: "razzil_s_midas_knuckles", Name: "Razzil's Midas Knuckles", Slot: "РУКИ", Rarity: "immortal", SellPrice: 525, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/53/Cosmetic_icon_Razzil%27s_Midas_Knuckles.png",
		Cost: map[string]int{"mint": 4, "swirl": 3, "lime": 4, "berry": 3, "choco": 3},
	},
	{
		ID: "gravelmaw", Name: "Gravelmaw", Slot: "ОРУЖИЕ", Rarity: "immortal", SellPrice: 595, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/0d/Cosmetic_icon_Gravelmaw.png",
		Cost: map[string]int{"swirl": 4, "choco": 3, "mint": 3, "lime": 3, "berry": 2},
	},
	{
		ID: "kunkka_s_shadow_blade", Name: "Kunkka's Shadow Blade", Slot: "МЕЧ", Rarity: "mythical", SellPrice: 280, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/da/Cosmetic_icon_Kunkka%27s_Shadow_Blade.png",
		Cost: map[string]int{"lime": 2, "mint": 2, "berry": 2, "choco": 2, "swirl": 1},
	},
	{
		ID: "dragonclaw_hook", Name: "Dragonclaw Hook", Slot: "ХУК", Rarity: "immortal", SellPrice: 550, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/40/Cosmetic_icon_Dragonclaw_Hook.png",
		Cost: map[string]int{"choco": 4, "berry": 3, "swirl": 4, "mint": 3, "lime": 2},
	},
	{
		ID: "battlefury", Name: "Battlefury", Slot: "ОРУЖИЕ", Rarity: "mythical", SellPrice: 315, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/39/Cosmetic_icon_Battlefury.png",
		Cost: map[string]int{"lime": 3, "mint": 2, "berry": 2, "choco": 2, "swirl": 2},
	},
	{
		ID: "kantusa_the_script_sword", Name: "Kantusa the Script Sword", Slot: "МЕЧ", Rarity: "mythical", SellPrice: 325, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/99/Cosmetic_icon_Kantusa_the_Script_Sword.png",
		Cost: map[string]int{"swirl": 3, "choco": 2, "mint": 2, "lime": 2, "berry": 2},
	},
	{
		ID: "fireborn_odachi", Name: "Fireborn Odachi", Slot: "МЕЧ", Rarity: "mythical", SellPrice: 270, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/81/Cosmetic_icon_Fireborn_Odachi.png",
		Cost: map[string]int{"mint": 2, "swirl": 2, "lime": 2, "berry": 2, "choco": 2},
	},
	{
		ID: "corpsemaker", Name: "Corpsemaker", Slot: "ОРУЖИЕ", Rarity: "mythical", SellPrice: 260, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/0c/Cosmetic_icon_Corpsemaker.png",
		Cost: map[string]int{"lime": 2, "mint": 2, "berry": 2, "choco": 2, "swirl": 1},
	},
	{
		ID: "bloodstained_britches", Name: "Bloodstained Britches", Slot: "НОГИ", Rarity: "rare", SellPrice: 145, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/11/Cosmetic_icon_Bloodstained_Britches.png",
		Cost: map[string]int{"berry": 2, "lime": 1, "choco": 1, "swirl": 1},
	},
	{
		ID: "squiddles", Name: "Squiddles", Slot: "ОРУЖИЕ", Rarity: "mythical", SellPrice: 310, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/93/Cosmetic_icon_Squiddles.png",
		Cost: map[string]int{"berry": 3, "lime": 2, "choco": 2, "swirl": 2, "mint": 2},
	},
	{
		ID: "aether_wings", Name: "Aether-Wings", Slot: "СПИНА", Rarity: "mythical", SellPrice: 285, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/a4/Cosmetic_icon_Aether-Wings.png",
		Cost: map[string]int{"swirl": 3, "choco": 2, "mint": 2, "lime": 2, "berry": 2},
	},
	{
		ID: "flowering_treant", Name: "Flowering Treant", Slot: "ПРИЗЫВ", Rarity: "mythical", SellPrice: 335, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/d1/Cosmetic_icon_Flowering_Treant.png",
		Cost: map[string]int{"choco": 3, "berry": 2, "swirl": 2, "mint": 2, "lime": 2},
	},
	{
		ID: "form_of_the_onyx_grove", Name: "Form of the Onyx Grove", Slot: "ОБЛИК", Rarity: "mythical", SellPrice: 335, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/81/Cosmetic_icon_Form_of_the_Onyx_Grove.png",
		Cost: map[string]int{"choco": 2, "berry": 2, "swirl": 2, "mint": 2, "lime": 2},
	},
	{
		ID: "stumpy_nature_s_attendan", Name: "Stumpy - Nature's Attendant", Slot: "КУРЬЕР", Rarity: "mythical", SellPrice: 300, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/4b/Cosmetic_icon_Stumpy_-_Nature%27s_Attendant.png",
		Cost: map[string]int{"swirl": 3, "choco": 2, "mint": 2, "lime": 2, "berry": 2},
	},
	{
		ID: "speed_demon", Name: "Speed Demon", Slot: "КУРЬЕР", Rarity: "mythical", SellPrice: 265, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/77/Speed_Demon.png",
		Cost: map[string]int{"berry": 3, "lime": 2, "choco": 2, "swirl": 2, "mint": 2},
	},
	{
		ID: "skip_the_delivery_frog", Name: "Skip the Delivery Frog", Slot: "КУРЬЕР", Rarity: "mythical", SellPrice: 275, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b4/Skip_the_Delivery_Frog.png",
		Cost: map[string]int{"swirl": 2, "choco": 2, "mint": 2, "lime": 2, "berry": 2},
	},
	{
		ID: "baby_roshan", Name: "Baby Roshan", Slot: "КУРЬЕР", Rarity: "mythical", SellPrice: 285, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/89/Cosmetic_icon_Baby_Roshan.png",
		Cost: map[string]int{"mint": 2, "swirl": 2, "lime": 2, "berry": 2, "choco": 2},
	},
	{
		ID: "nightmare_blade", Name: "Nightmare Blade", Slot: "ОРУЖИЕ", Rarity: "rare", SellPrice: 160, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1b/Cosmetic_icon_Nightmare_Blade.png",
		Cost: map[string]int{"lime": 2, "mint": 1, "berry": 2, "choco": 1},
	},
	{
		ID: "ruling_sword", Name: "Ruling Sword", Slot: "МЕЧ", Rarity: "rare", SellPrice: 145, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/be/Cosmetic_icon_Ruling_Sword.png",
		Cost: map[string]int{"swirl": 2, "choco": 1, "mint": 1, "lime": 1},
	},
	{
		ID: "demon_claive", Name: "Demon Claive", Slot: "МЕЧ", Rarity: "rare", SellPrice: 165, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/d4/Cosmetic_icon_Demon_Claive.png",
		Cost: map[string]int{"choco": 2, "berry": 1, "swirl": 2, "mint": 1},
	},
	{
		ID: "shoulder_of_the_noble", Name: "Shoulder of the Noble", Slot: "ПЛЕЧИ", Rarity: "rare", SellPrice: 160, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/72/Cosmetic_icon_Shoulder_of_the_Noble.png",
		Cost: map[string]int{"berry": 2, "lime": 1, "choco": 2, "swirl": 1},
	},
	{
		ID: "mask_of_the_many_sighted", Name: "Mask of the Many-Sighted", Slot: "ГОЛОВА", Rarity: "rare", SellPrice: 160, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/e/ef/Cosmetic_icon_Mask_of_the_Many-Sighted.png",
		Cost: map[string]int{"berry": 2, "lime": 1, "choco": 1, "swirl": 1},
	},
	{
		ID: "visage_of_the_ivory_isle", Name: "Visage of the Ivory Isles", Slot: "ГОЛОВА", Rarity: "rare", SellPrice: 165, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/8/8d/Cosmetic_icon_Visage_of_the_Ivory_Isles.png",
		Cost: map[string]int{"mint": 2, "swirl": 1, "lime": 1, "berry": 1},
	},
	{
		ID: "spinal_slicer", Name: "Spinal Slicer", Slot: "МЕЧ", Rarity: "rare", SellPrice: 170, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/4f/Cosmetic_icon_Spinal_Slicer.png",
		Cost: map[string]int{"lime": 2, "mint": 1, "berry": 1, "choco": 1},
	},
	{
		ID: "ancient_mask_of_intimida", Name: "Ancient Mask of Intimidation", Slot: "ГОЛОВА", Rarity: "rare", SellPrice: 155, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/26/Cosmetic_icon_Ancient_Mask_of_Intimidation.png",
		Cost: map[string]int{"swirl": 2, "choco": 1, "mint": 2, "lime": 1},
	},
	{
		ID: "hammer_of_holy_words", Name: "Hammer of Holy Words", Slot: "МОЛОТ", Rarity: "rare", SellPrice: 150, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/7/72/Cosmetic_icon_Hammer_of_Holy_Words.png",
		Cost: map[string]int{"choco": 2, "berry": 1, "swirl": 1, "mint": 1},
	},
	{
		ID: "cuffs_of_oak_and_yew", Name: "Cuffs of Oak and Yew", Slot: "РУКИ", Rarity: "rare", SellPrice: 145, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/fd/Cosmetic_icon_Cuffs_of_Oak_and_Yew.png",
		Cost: map[string]int{"berry": 2, "lime": 1, "choco": 1, "swirl": 1},
	},
	{
		ID: "runed_ailettes", Name: "Runed Ailettes", Slot: "ПЛЕЧИ", Rarity: "rare", SellPrice: 150, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/29/Cosmetic_icon_Runed_Ailettes.png",
		Cost: map[string]int{"choco": 2, "berry": 1, "swirl": 1, "mint": 1},
	},
	{
		ID: "drape_of_foliate_magery", Name: "Drape of Foliate Magery", Slot: "СПИНА", Rarity: "uncommon", SellPrice: 90, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b4/Cosmetic_icon_Drape_of_Foliate_Magery.png",
		Cost: map[string]int{"choco": 2, "berry": 1, "swirl": 1},
	},
	{
		ID: "modestly_braided_beard", Name: "Modestly Braided Beard", Slot: "БОРОДА", Rarity: "uncommon", SellPrice: 95, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/3b/Cosmetic_icon_Modestly_Braided_Beard.png",
		Cost: map[string]int{"lime": 2, "mint": 1, "berry": 1},
	},
	{
		ID: "runestaff_of_verodicia", Name: "Runestaff of Verodicia", Slot: "ПОСОХ", Rarity: "uncommon", SellPrice: 110, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/b/b4/Cosmetic_icon_Runestaff_of_Verodicia.png",
		Cost: map[string]int{"berry": 2, "lime": 1, "choco": 1},
	},
	{
		ID: "circlet_of_the_purist_ch", Name: "Circlet of the Purist Champion", Slot: "ГОЛОВА", Rarity: "uncommon", SellPrice: 90, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/5a/Cosmetic_icon_Circlet_of_the_Purist_Champion.png",
		Cost: map[string]int{"lime": 1, "mint": 1, "berry": 1},
	},
	{
		ID: "armor_of_the_purist_cham", Name: "Armor of the Purist Champion", Slot: "БРОНЯ", Rarity: "uncommon", SellPrice: 105, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/5/58/Cosmetic_icon_Armor_of_the_Purist_Champion.png",
		Cost: map[string]int{"lime": 1, "mint": 1, "berry": 1},
	},
	{
		ID: "stoic_mask_of_the_high_p", Name: "Stoic Mask of the High Plains", Slot: "ГОЛОВА", Rarity: "uncommon", SellPrice: 105, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/26/Stoic_Mask_of_the_High_Plains.png",
		Cost: map[string]int{"swirl": 2, "choco": 1, "mint": 1},
	},
	{
		ID: "wolf_cape_of_the_high_pl", Name: "Wolf Cape of the High Plains", Slot: "СПИНА", Rarity: "uncommon", SellPrice: 100, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/a/ac/Wolf_Cape_of_the_High_Plains.png",
		Cost: map[string]int{"choco": 1, "berry": 1, "swirl": 1},
	},
	{
		ID: "octopus_hat", Name: "Octopus Hat", Slot: "ГОЛОВА", Rarity: "uncommon", SellPrice: 105, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/21/Cosmetic_icon_Octopus_Hat.png",
		Cost: map[string]int{"mint": 1, "swirl": 1, "lime": 1},
	},
	{
		ID: "pirate_slayer_s_tricorn", Name: "Pirate Slayer's Tricorn", Slot: "ГОЛОВА", Rarity: "uncommon", SellPrice: 110, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/e/e5/Cosmetic_icon_Pirate_Slayer%27s_Tricorn.png",
		Cost: map[string]int{"choco": 2, "berry": 1, "swirl": 1},
	},
	{
		ID: "pirate_slayer_s_cutlass", Name: "Pirate Slayer's Cutlass", Slot: "МЕЧ", Rarity: "uncommon", SellPrice: 90, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/ff/Cosmetic_icon_Pirate_Slayer%27s_Cutlass.png",
		Cost: map[string]int{"choco": 1, "berry": 1, "swirl": 1},
	},
	{
		ID: "three_fold_mien_of_the_b", Name: "Three-Fold Mien of the Boar God", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 70, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/e/eb/Cosmetic_icon_Three-Fold_Mien_of_the_Boar_God.png",
		Cost: map[string]int{"choco": 1, "berry": 1, "swirl": 1},
	},
	{
		ID: "grand_claive_of_the_unsh", Name: "Grand Claive of the Unshamed", Slot: "МЕЧ", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/06/Grand_Claive_of_the_Unshamed.png",
		Cost: map[string]int{"berry": 1, "lime": 1, "choco": 1},
	},
	{
		ID: "diadem_of_the_goddess_en", Name: "Diadem of the Goddess Enthroned", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/3/33/Cosmetic_icon_Diadem_of_the_Goddess_Enthroned.png",
		Cost: map[string]int{"swirl": 1, "choco": 1},
	},
	{
		ID: "crest_of_the_burning_cab", Name: "Crest of the Burning Cabal", Slot: "ПЛЕЧИ", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/f2/Cosmetic_icon_Crest_of_the_Burning_Cabal.png",
		Cost: map[string]int{"choco": 1, "berry": 1},
	},
	{
		ID: "bracers_of_the_burning_c", Name: "Bracers of the Burning Cabal", Slot: "РУКИ", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/9/9d/Cosmetic_icon_Bracers_of_the_Burning_Cabal.png",
		Cost: map[string]int{"swirl": 1, "choco": 1},
	},
	{
		ID: "coat_of_the_elder_grove", Name: "Coat of the Elder Grove", Slot: "ПЛЕЧИ", Rarity: "common", SellPrice: 55, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/d/d7/Cosmetic_icon_Coat_of_the_Elder_Grove.png",
		Cost: map[string]int{"swirl": 1, "choco": 1},
	},
	{
		ID: "twin_bull_adornment", Name: "Twin Bull Adornment", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 70, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/4/49/Cosmetic_icon_Twin_Bull_Adornment.png",
		Cost: map[string]int{"lime": 1, "mint": 1},
	},
	{
		ID: "tayrnhelm_of_the_swordma", Name: "Tayrnhelm of the Swordmaster", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/0/01/Cosmetic_icon_Tayrnhelm_of_the_Swordmaster.png",
		Cost: map[string]int{"berry": 1, "lime": 1},
	},
	{
		ID: "fluted_guard_of_the_swor", Name: "Fluted Guard of the Swordmaster", Slot: "РУКИ", Rarity: "common", SellPrice: 55, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/1/1f/Cosmetic_icon_Fluted_Guard_of_the_Swordmaster.png",
		Cost: map[string]int{"mint": 1, "swirl": 1, "lime": 1},
	},
	{
		ID: "girth_of_the_swordmaster", Name: "Girth of the Swordmaster", Slot: "ПОЯС", Rarity: "common", SellPrice: 60, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/f/f2/Cosmetic_icon_Girth_of_the_Swordmaster.png",
		Cost: map[string]int{"lime": 1, "mint": 1},
	},
	{
		ID: "helm_of_the_radiant_crus", Name: "Helm of the Radiant Crusader", Slot: "ГОЛОВА", Rarity: "common", SellPrice: 70, IsSet: false,
		Img: "https://static.wikia.nocookie.net/dota2_gamepedia/images/2/23/Cosmetic_icon_Helm_of_the_Radiant_Crusader.png",
		Cost: map[string]int{"choco": 1, "berry": 1},
	},
}

var (
	caravanMu    sync.Mutex
	caravanMem   = make(map[string]*CaravanState)
	inventoryMem = make(map[string][]InventoryItem)
	marketMem    = make([]MarketListing, 0)
	invNextUID   int64 = 1
	mktNextID    int64 = 1
)

func catalogByID(id string) (CaravanItem, bool) {
	for _, it := range caravanCatalog {
		if it.ID == id {
			return it, true
		}
	}
	return CaravanItem{}, false
}

func catalogByRarity(rarity string) []CaravanItem {
	out := make([]CaravanItem, 0)
	for _, it := range caravanCatalog {
		if it.Rarity == rarity {
			out = append(out, it)
		}
	}
	return out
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

// Hard drop rates (sum = 2000):
// 0.15% Arcana   (3 / 2000)   -> ~0.45% per 3-slot reroll (~1 in 222 rerolls)
// 3.50% Immortal (70 / 2000)  -> ~10.1% per 3-slot reroll
// 10.00% Mythical (200 / 2000)
// 20.00% Rare     (400 / 2000)
// 30.00% Uncommon (600 / 2000)
// 36.35% Common   (727 / 2000)
func rollDistinctShelf(exclude map[string]bool) []string {
	used := make(map[string]bool)
	for k, v := range exclude {
		used[k] = v
	}
	shelf := make([]string, 0, 3)
	for len(shelf) < 3 {
		roll := cryptoRandInt(2000)
		targetRarity := "common"
		switch {
		case roll < 3:
			targetRarity = "arcana"
		case roll < 73:
			targetRarity = "immortal"
		case roll < 273:
			targetRarity = "mythical"
		case roll < 673:
			targetRarity = "rare"
		case roll < 1273:
			targetRarity = "uncommon"
		default:
			targetRarity = "common"
		}
		pool := catalogByRarity(targetRarity)
		candidates := make([]CaravanItem, 0, len(pool))
		for _, it := range pool {
			if !used[it.ID] {
				candidates = append(candidates, it)
			}
		}
		if len(candidates) == 0 {
			for _, it := range caravanCatalog {
				if it.Rarity != "arcana" && !used[it.ID] {
					candidates = append(candidates, it)
				}
			}
		}
		if len(candidates) == 0 {
			candidates = caravanCatalog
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
		Candies: map[string]int{"lime": 1, "swirl": 1, "berry": 1, "mint": 1, "choco": 1},
		Shelf:   rollDistinctShelf(nil),
		Recipes: defaultRecipes(),
	}
}

func normalizeCaravanState(st *CaravanState) {
	if st.Rerolls < 0 {
		st.Rerolls = 0
	}
	if st.Rerolls > caravanMaxFreeRerolls {
		st.Rerolls = caravanMaxFreeRerolls
	}
	if st.Candies == nil {
		st.Candies = map[string]int{}
	}
	for _, k := range candyOrder {
		if st.Candies[k] < 0 {
			st.Candies[k] = 0
		}
	}
	if len(st.Shelf) != 3 {
		prevShelf := make(map[string]bool, len(st.Shelf))
		for _, s := range st.Shelf {
			prevShelf[s] = true
		}
		st.Shelf = rollDistinctShelf(prevShelf)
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
		for i := range out {
			for _, m := range marketMem {
				if m.InventoryItemID == out[i].ID {
					out[i].OnMarket = true
					out[i].MarketID = m.ID
					out[i].MarketBTC = m.PriceBTC
					break
				}
			}
		}
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := dbPool.QueryContext(ctx, `
		SELECT i.id, i.item_id, i.item_name, i.rarity, i.sell_price, EXTRACT(EPOCH FROM i.created_at)::BIGINT,
		       COALESCE(m.id, 0), COALESCE(m.price_btc, 0)
		FROM inventory_items i
		LEFT JOIN market_listings m ON m.inventory_item_id = i.id
		WHERE i.viewer_id = $1
		ORDER BY i.id DESC
	`, viewerID)
	if err != nil {
		log.Printf("⚠️ Neon loadInventoryForViewer(%s) error: %v", viewerID, err)
		return []InventoryItem{}
	}
	defer rows.Close()
	out := make([]InventoryItem, 0)
	for rows.Next() {
		var dbID, sellPrice, createdAt, mktID, mktPrice int64
		var itemID, itemName, rarity string
		if err := rows.Scan(&dbID, &itemID, &itemName, &rarity, &sellPrice, &createdAt, &mktID, &mktPrice); err != nil {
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
			OnMarket:  mktID > 0,
			MarketID:  mktID,
			MarketBTC: mktPrice,
		})
	}
	return out
}

func getCollectionStatsForViewer(viewerID string) CollectionStats {
	items := loadInventoryForViewer(viewerID)
	var st CollectionStats
	seen := make(map[string]bool)
	for _, it := range items {
		if it.OnMarket || seen[it.ItemID] {
			continue
		}
		seen[it.ItemID] = true
		switch it.Rarity {
		case "common":
			st.CommonCount++
		case "uncommon":
			st.UncommonCount++
		case "rare":
			st.RareCount++
		case "mythical":
			st.MythicalCount++
		case "immortal":
			st.ImmortalCount++
		case "arcana":
			st.ArcanaCount++
		}
	}
	if st.CommonCount >= 10 {
		st.BonusBTC += 5
	}
	if st.UncommonCount >= 10 {
		st.BonusBTC += 10
	}
	if st.RareCount >= 10 {
		st.BonusBTC += 15
	}
	if st.MythicalCount >= 10 {
		st.BonusBTC += 20
	}
	if st.ImmortalCount >= 5 {
		st.BonusBTC += 25
	}
	if st.ArcanaCount >= 3 {
		st.BonusBTC += 35
	}
	st.MiningReward = 50 + st.BonusBTC
	return st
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
			st.Rerolls += 1
		}
		for i := 0; i < 2; i++ {
			c := candyOrder[cryptoRandInt(len(candyOrder))]
			st.Candies[c]++
		}
		saveCaravanStateDB(id, st)
	}
	if len(ids) > 0 {
		log.Printf("🍬 Начислен бонус Каравана (+1 реролл, +2 конфеты) %d зрителям за победу!", len(ids))
	}
}

func grantWheelCaravanReward(viewerID string, candies, rerolls int, grantArcana, grantItem bool) (string, string) {
	caravanMu.Lock()
	defer caravanMu.Unlock()

	if candies > 0 || rerolls > 0 {
		st := getOrCreateCaravanState(viewerID)
		for i := 0; i < candies; i++ {
			ck := candyOrder[cryptoRandInt(len(candyOrder))]
			st.Candies[ck]++
		}
		if rerolls > 0 {
			st.Rerolls += rerolls
			if st.Rerolls > caravanMaxFreeRerolls {
				st.Rerolls = caravanMaxFreeRerolls
			}
		}
		saveCaravanStateDB(viewerID, st)
	}

	if !grantArcana && !grantItem {
		return "", ""
	}
	var pool []CaravanItem
	if grantArcana {
		pool = catalogByRarity("arcana")
	} else {
		roll := cryptoRandInt(100)
		rar := "common"
		switch {
		case roll < 3:
			rar = "immortal"
		case roll < 12:
			rar = "mythical"
		case roll < 30:
			rar = "rare"
		case roll < 60:
			rar = "uncommon"
		default:
			rar = "common"
		}
		pool = catalogByRarity(rar)
	}
	if len(pool) == 0 {
		return "", ""
	}
	picked := pool[cryptoRandInt(len(pool))]
	if dbPool != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_, _ = dbPool.ExecContext(ctx, `
			INSERT INTO inventory_items (viewer_id, item_id, item_name, rarity, chest_id, sell_price)
			VALUES ($1, $2, $3, $4, 'wheel', $5)
		`, viewerID, picked.ID, picked.Name, picked.Rarity, picked.SellPrice)
		cancel()
	} else {
		newID := invNextUID
		invNextUID++
		inventoryMem[viewerID] = append([]InventoryItem{{
			ID:        newID,
			ItemID:    picked.ID,
			Name:      picked.Name,
			Slot:      picked.Slot,
			Rarity:    picked.Rarity,
			SellPrice: picked.SellPrice,
			IsSet:     picked.IsSet,
			Img:       picked.Img,
			CreatedAt: time.Now().Unix(),
		}}, inventoryMem[viewerID]...)
	}
	return picked.Name, picked.Rarity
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

		prevShelf := make(map[string]bool, len(st.Shelf))
		for _, s := range st.Shelf {
			prevShelf[s] = true
		}
		st.Shelf = rollDistinctShelf(prevShelf)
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
		stats := getCollectionStatsForViewer(uid)
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "coins": coins, "collection": stats})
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
				  AND NOT EXISTS (SELECT 1 FROM market_listings m WHERE m.inventory_item_id = $1)
				RETURNING sell_price
			`, req.UID, uid).Scan(&sellPrice)
			cancel()
			if err == sql.ErrNoRows {
				caravanMu.Unlock()
				http.Error(w, "Предмет не найден или выставлен на торговую площадку", http.StatusBadRequest)
				return
			}
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "Ошибка базы данных", http.StatusInternalServerError)
				return
			}
		} else {
			for _, m := range marketMem {
				if m.InventoryItemID == req.UID {
					caravanMu.Unlock()
					http.Error(w, "Сначала сними предмет с торговой площадки", http.StatusBadRequest)
					return
				}
			}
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

	// Reforge 3 identical items -> 1 higher rarity item
	mux.HandleFunc("/api/inventory/reforge", func(w http.ResponseWriter, r *http.Request) {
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
			ItemID string `json:"itemId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ItemID == "" {
			http.Error(w, "Invalid itemId", http.StatusBadRequest)
			return
		}
		srcCat, ok := catalogByID(req.ItemID)
		if !ok || srcCat.Rarity == "arcana" {
			http.Error(w, "Аркану нельзя перековать", http.StatusBadRequest)
			return
		}

		nextRarity := srcCat.Rarity
		switch srcCat.Rarity {
		case "common":
			if cryptoRandInt(100) < 45 { // 45% Common -> Uncommon
				nextRarity = "uncommon"
			}
		case "uncommon":
			if cryptoRandInt(100) < 40 { // 40% Uncommon -> Rare
				nextRarity = "rare"
			}
		case "rare":
			if cryptoRandInt(100) < 35 { // 35% Rare -> Mythical
				nextRarity = "mythical"
			}
		case "mythical":
			if cryptoRandInt(100) < 20 { // 20% Mythical -> Immortal
				nextRarity = "immortal"
			}
		case "immortal":
			if cryptoRandInt(100) < 10 { // 10% Immortal -> Arcana
				nextRarity = "arcana"
			}
		}
		pool := catalogByRarity(nextRarity)
		candidates := make([]CaravanItem, 0, len(pool))
		for _, it := range pool {
			if it.ID != srcCat.ID {
				candidates = append(candidates, it)
			}
		}
		if len(candidates) == 0 {
			candidates = pool
		}
		reward := candidates[cryptoRandInt(len(candidates))]

		authMu.Lock()
		uid := v.ID
		authMu.Unlock()

		caravanMu.Lock()
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			tx, err := dbPool.BeginTx(ctx, nil)
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			rows, err := tx.QueryContext(ctx, `
				SELECT i.id FROM inventory_items i
				WHERE i.viewer_id = $1 AND i.item_id = $2
				  AND NOT EXISTS (SELECT 1 FROM market_listings m WHERE m.inventory_item_id = i.id)
				ORDER BY i.id ASC
				LIMIT 3
				FOR UPDATE
			`, uid, req.ItemID)
			if err != nil {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			ids := make([]int64, 0, 3)
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
			if len(ids) < 3 {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "Нужно минимум 3 одинаковых предмета (не на рынке)", http.StatusBadRequest)
				return
			}
			for _, delID := range ids {
				if _, err := tx.ExecContext(ctx, `DELETE FROM inventory_items WHERE id = $1`, delID); err != nil {
					_ = tx.Rollback()
					caravanMu.Unlock()
					http.Error(w, "DB error", http.StatusInternalServerError)
					return
				}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO inventory_items (viewer_id, item_id, item_name, rarity, chest_id, sell_price)
				VALUES ($1, $2, $3, $4, 'reforge', $5)
			`, uid, reward.ID, reward.Name, reward.Rarity, reward.SellPrice); err != nil {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			if err := tx.Commit(); err != nil {
				caravanMu.Unlock()
				http.Error(w, "DB commit error", http.StatusInternalServerError)
				return
			}
		} else {
			list := inventoryMem[uid]
			onMkt := map[int64]bool{}
			for _, m := range marketMem {
				onMkt[m.InventoryItemID] = true
			}
			delIndices := make([]int, 0, 3)
			for i, it := range list {
				if it.ItemID == req.ItemID && !onMkt[it.ID] {
					delIndices = append(delIndices, i)
					if len(delIndices) == 3 {
						break
					}
				}
			}
			if len(delIndices) < 3 {
				caravanMu.Unlock()
				http.Error(w, "Нужно минимум 3 одинаковых предмета (не на рынке)", http.StatusBadRequest)
				return
			}
			delSet := map[int]bool{delIndices[0]: true, delIndices[1]: true, delIndices[2]: true}
			nextList := make([]InventoryItem, 0, len(list)-2)
			for i, it := range list {
				if !delSet[i] {
					nextList = append(nextList, it)
				}
			}
			newID := invNextUID
			invNextUID++
			inventoryMem[uid] = append([]InventoryItem{{
				ID:        newID,
				ItemID:    reward.ID,
				Name:      reward.Name,
				Slot:      reward.Slot,
				Rarity:    reward.Rarity,
				SellPrice: reward.SellPrice,
				IsSet:     reward.IsSet,
				Img:       reward.Img,
				CreatedAt: time.Now().Unix(),
			}}, nextList...)
		}
		items := loadInventoryForViewer(uid)
		stats := getCollectionStatsForViewer(uid)
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "reward": reward, "items": items, "collection": stats})
	})

	// P2P Market
	mux.HandleFunc("/api/market", func(w http.ResponseWriter, r *http.Request) {
		v := getSessionViewer(r)
		uid := ""
		if v != nil {
			uid = v.ID
		}
		caravanMu.Lock()
		listings := make([]MarketListing, 0)
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			rows, err := dbPool.QueryContext(ctx, `
				SELECT id, inventory_item_id, seller_id, seller_name, item_id, price_btc
				FROM market_listings
				ORDER BY created_at DESC
				LIMIT 100
			`)
			if err == nil {
				for rows.Next() {
					var ml MarketListing
					if rows.Scan(&ml.ID, &ml.InventoryItemID, &ml.SellerID, &ml.SellerName, &ml.ItemID, &ml.PriceBTC) == nil {
						if cat, ok := catalogByID(ml.ItemID); ok {
							ml.Name = cat.Name
							ml.Slot = cat.Slot
							ml.Rarity = cat.Rarity
							ml.Img = cat.Img
						}
						ml.IsMine = (uid != "" && ml.SellerID == uid)
						listings = append(listings, ml)
					}
				}
				rows.Close()
			}
			cancel()
		} else {
			for _, m := range marketMem {
				cp := m
				cp.IsMine = (uid != "" && cp.SellerID == uid)
				listings = append(listings, cp)
			}
		}
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"listings": listings, "feePercent": marketFeePercent})
	})

	mux.HandleFunc("/api/market/list", func(w http.ResponseWriter, r *http.Request) {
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
			UID      int64 `json:"uid"`
			PriceBTC int64 `json:"priceBtc"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UID <= 0 || req.PriceBTC < 50 || req.PriceBTC > 100000 {
			http.Error(w, "Укажи цену от 50 до 100 000 ₿", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		uid, uname := v.ID, v.Name
		authMu.Unlock()

		caravanMu.Lock()
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			var itemID string
			err := dbPool.QueryRowContext(ctx, `SELECT item_id FROM inventory_items WHERE id = $1 AND viewer_id = $2`, req.UID, uid).Scan(&itemID)
			if err != nil {
				cancel()
				caravanMu.Unlock()
				http.Error(w, "Предмет не найден", http.StatusNotFound)
				return
			}
			_, err = dbPool.ExecContext(ctx, `
				INSERT INTO market_listings (inventory_item_id, seller_id, seller_name, item_id, price_btc)
				VALUES ($1, $2, $3, $4, $5)
			`, req.UID, uid, uname, itemID, req.PriceBTC)
			cancel()
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "Предмет уже выставлен на продажу", http.StatusBadRequest)
				return
			}
		} else {
			var found *InventoryItem
			for i := range inventoryMem[uid] {
				if inventoryMem[uid][i].ID == req.UID {
					found = &inventoryMem[uid][i]
					break
				}
			}
			if found == nil {
				caravanMu.Unlock()
				http.Error(w, "Предмет не найден", http.StatusNotFound)
				return
			}
			for _, m := range marketMem {
				if m.InventoryItemID == req.UID {
					caravanMu.Unlock()
					http.Error(w, "Предмет уже выставлен на продажу", http.StatusBadRequest)
					return
				}
			}
			id := mktNextID
			mktNextID++
			marketMem = append([]MarketListing{{
				ID:              id,
				InventoryItemID: req.UID,
				SellerID:        uid,
				SellerName:      uname,
				ItemID:          found.ItemID,
				Name:            found.Name,
				Slot:            found.Slot,
				Rarity:          found.Rarity,
				Img:             found.Img,
				PriceBTC:        req.PriceBTC,
			}}, marketMem...)
		}
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/market/cancel", func(w http.ResponseWriter, r *http.Request) {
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
			ListingID int64 `json:"listingId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ListingID <= 0 {
			http.Error(w, "Invalid listingId", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		uid := v.ID
		authMu.Unlock()

		caravanMu.Lock()
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			res, err := dbPool.ExecContext(ctx, `DELETE FROM market_listings WHERE id = $1 AND seller_id = $2`, req.ListingID, uid)
			cancel()
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				caravanMu.Unlock()
				http.Error(w, "Лот не найден", http.StatusNotFound)
				return
			}
		} else {
			idx := -1
			for i, m := range marketMem {
				if m.ID == req.ListingID && m.SellerID == uid {
					idx = i
					break
				}
			}
			if idx < 0 {
				caravanMu.Unlock()
				http.Error(w, "Лот не найден", http.StatusNotFound)
				return
			}
			marketMem = append(marketMem[:idx], marketMem[idx+1:]...)
		}
		caravanMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/market/buy", func(w http.ResponseWriter, r *http.Request) {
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
			ListingID int64 `json:"listingId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ListingID <= 0 {
			http.Error(w, "Invalid listingId", http.StatusBadRequest)
			return
		}
		authMu.Lock()
		buyerID, buyerName, buyerAv := v.ID, v.Name, v.AvatarURL
		authMu.Unlock()

		caravanMu.Lock()
		var sellerID string
		var invItemID, priceBTC int64
		if dbPool != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			tx, err := dbPool.BeginTx(ctx, nil)
			if err != nil {
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			err = tx.QueryRowContext(ctx, `
				SELECT inventory_item_id, seller_id, price_btc
				FROM market_listings
				WHERE id = $1
				FOR UPDATE
			`, req.ListingID).Scan(&invItemID, &sellerID, &priceBTC)
			if err != nil {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "Лот уже куплен или снят с продажи", http.StatusNotFound)
				return
			}
			if sellerID == buyerID {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "Нельзя купить свой собственный лот", http.StatusBadRequest)
				return
			}
			authMu.Lock()
			if v.Coins < priceBTC {
				have := v.Coins
				authMu.Unlock()
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, fmt.Sprintf("Не хватает биткоинов! Нужно %d ₿, у тебя %d ₿", priceBTC, have), http.StatusPaymentRequired)
				return
			}
			authMu.Unlock()

			if _, err := tx.ExecContext(ctx, `DELETE FROM market_listings WHERE id = $1`, req.ListingID); err != nil {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			if _, err := tx.ExecContext(ctx, `UPDATE inventory_items SET viewer_id = $1 WHERE id = $2`, buyerID, invItemID); err != nil {
				_ = tx.Rollback()
				caravanMu.Unlock()
				http.Error(w, "DB error", http.StatusInternalServerError)
				return
			}
			if err := tx.Commit(); err != nil {
				caravanMu.Unlock()
				http.Error(w, "DB commit error", http.StatusInternalServerError)
				return
			}
		} else {
			idx := -1
			for i, m := range marketMem {
				if m.ID == req.ListingID {
					idx = i
					invItemID = m.InventoryItemID
					sellerID = m.SellerID
					priceBTC = m.PriceBTC
					break
				}
			}
			if idx < 0 {
				caravanMu.Unlock()
				http.Error(w, "Лот уже куплен или снят", http.StatusNotFound)
				return
			}
			if sellerID == buyerID {
				caravanMu.Unlock()
				http.Error(w, "Нельзя купить свой лот", http.StatusBadRequest)
				return
			}
			authMu.Lock()
			if v.Coins < priceBTC {
				have := v.Coins
				authMu.Unlock()
				caravanMu.Unlock()
				http.Error(w, fmt.Sprintf("Не хватает биткоинов! Нужно %d ₿, у тебя %d ₿", priceBTC, have), http.StatusPaymentRequired)
				return
			}
			authMu.Unlock()

			marketMem = append(marketMem[:idx], marketMem[idx+1:]...)
			sList := inventoryMem[sellerID]
			for i, it := range sList {
				if it.ID == invItemID {
					inventoryMem[sellerID] = append(sList[:i], sList[i+1:]...)
					inventoryMem[buyerID] = append([]InventoryItem{it}, inventoryMem[buyerID]...)
					break
				}
			}
		}
		caravanMu.Unlock()

		sellerGain := priceBTC - (priceBTC*marketFeePercent)/100
		var buyerCoins, sellerCoins int64
		var sellerName, sellerAv string
		var hasSeller bool

		authMu.Lock()
		v.Coins -= priceBTC
		v.Modified = true
		buyerCoins = v.Coins
		if sv, ok := viewers[sellerID]; ok {
			sv.Coins += sellerGain
			sv.Modified = true
			sellerCoins = sv.Coins
			sellerName = sv.Name
			sellerAv = sv.AvatarURL
			hasSeller = true
		}
		authMu.Unlock()

		dbSaveViewer(buyerID, buyerName, buyerAv, buyerCoins)
		if hasSeller {
			dbSaveViewer(sellerID, sellerName, sellerAv, sellerCoins)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "coins": buyerCoins, "sellerGain": sellerGain})
	})
}
