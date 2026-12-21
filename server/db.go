package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

var dbPool *sql.DB

func initDB() {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		log.Printf("ℹ️ DATABASE_URL не задан — балансы и настройки хранятся только в памяти")
		return
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Printf("⚠️ Ошибка открытия Neon PostgreSQL: %v", err)
		return
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		log.Printf("⚠️ Не удалось подключиться к Neon PostgreSQL: %v", err)
		_ = db.Close()
		return
	}

	schema := `
	CREATE TABLE IF NOT EXISTS viewers (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		avatar_url TEXT NOT NULL DEFAULT '',
		coins BIGINT NOT NULL DEFAULT 100,
		last_grant_at TIMESTAMPTZ,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS app_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS inventory_items (
		id BIGSERIAL PRIMARY KEY,
		viewer_id TEXT NOT NULL REFERENCES viewers(id) ON DELETE CASCADE,
		item_id TEXT NOT NULL,
		item_name TEXT NOT NULL,
		rarity TEXT NOT NULL DEFAULT 'common',
		chest_id TEXT NOT NULL DEFAULT '',
		sell_price BIGINT NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_inventory_viewer ON inventory_items(viewer_id);
	CREATE TABLE IF NOT EXISTS caravan_state (
		viewer_id TEXT PRIMARY KEY REFERENCES viewers(id) ON DELETE CASCADE,
		rerolls INT NOT NULL DEFAULT 10,
		candies_json TEXT NOT NULL DEFAULT '{}',
		shelf_json TEXT NOT NULL DEFAULT '[]',
		recipes_json TEXT NOT NULL DEFAULT '[]',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS market_listings (
		id BIGSERIAL PRIMARY KEY,
		inventory_item_id BIGINT NOT NULL UNIQUE REFERENCES inventory_items(id) ON DELETE CASCADE,
		seller_id TEXT NOT NULL REFERENCES viewers(id) ON DELETE CASCADE,
		seller_name TEXT NOT NULL DEFAULT '',
		item_id TEXT NOT NULL,
		price_btc BIGINT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_market_created ON market_listings(created_at DESC);
	`
	if _, err := db.ExecContext(ctx, schema); err != nil {
		log.Printf("⚠️ Ошибка создания таблиц Neon PostgreSQL: %v", err)
		_ = db.Close()
		return
	}

	dbPool = db
	dbLoadInitialState()
}

func dbLoadInitialState() {
	if dbPool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	rows, err := dbPool.QueryContext(ctx, `SELECT id, name, avatar_url, coins, last_grant_at FROM viewers`)
	if err != nil {
		log.Printf("⚠️ Ошибка чтения viewers из Neon: %v", err)
		return
	}
	defer rows.Close()

	loaded := 0
	authMu.Lock()
	for rows.Next() {
		var id, name, avatar string
		var coins int64
		var grantAt sql.NullTime
		if err := rows.Scan(&id, &name, &avatar, &coins, &grantAt); err != nil {
			continue
		}
		if id == "" {
			continue
		}
		viewers[id] = &Viewer{
			ID:        id,
			Name:      name,
			AvatarURL: avatar,
			Coins:     coins,
		}
		if grantAt.Valid {
			lastStreamerGrant[id] = grantAt.Time
		}
		loaded++
	}
	if loaded > 0 {
		balancesRestored = true
	}

	if streamerDiscordID == "" {
		var val string
		if err := dbPool.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = 'streamer_discord_id'`).Scan(&val); err == nil {
			streamerDiscordID = strings.TrimSpace(val)
		}
	}
	sid := streamerDiscordID
	authMu.Unlock()

	log.Printf("✅ Neon PostgreSQL подключен: загружено зрителей=%d, streamerDiscordId=%q", loaded, sid)
}

func dbSaveViewer(id, name, avatarURL string, coins int64) {
	if dbPool == nil || id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := dbPool.ExecContext(ctx, `
		INSERT INTO viewers (id, name, avatar_url, coins, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			avatar_url = EXCLUDED.avatar_url,
			coins = EXCLUDED.coins,
			updated_at = NOW()
	`, id, name, avatarURL, coins)
	if err != nil {
		log.Printf("⚠️ Neon dbSaveViewer(%s) error: %v", id, err)
	}
}

func dbSaveViewerGrant(id, name, avatarURL string, coins int64, grantAt time.Time) {
	if dbPool == nil || id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := dbPool.ExecContext(ctx, `
		INSERT INTO viewers (id, name, avatar_url, coins, last_grant_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			avatar_url = EXCLUDED.avatar_url,
			coins = EXCLUDED.coins,
			last_grant_at = EXCLUDED.last_grant_at,
			updated_at = NOW()
	`, id, name, avatarURL, coins, grantAt)
	if err != nil {
		log.Printf("⚠️ Neon dbSaveViewerGrant(%s) error: %v", id, err)
	}
}

func dbSaveViewersBatch(list []BalanceRecord) {
	if dbPool == nil || len(list) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	tx, err := dbPool.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("⚠️ Neon dbSaveViewersBatch begin error: %v", err)
		return
	}
	for _, b := range list {
		if b.ID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO viewers (id, name, avatar_url, coins, updated_at)
			VALUES ($1, $2, $3, $4, NOW())
			ON CONFLICT (id) DO UPDATE SET
				name = EXCLUDED.name,
				avatar_url = EXCLUDED.avatar_url,
				coins = EXCLUDED.coins,
				updated_at = NOW()
		`, b.ID, b.Name, b.AvatarURL, b.Coins); err != nil {
			_ = tx.Rollback()
			log.Printf("⚠️ Neon dbSaveViewersBatch exec(%s) error: %v", b.ID, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Neon dbSaveViewersBatch commit error: %v", err)
	}
}

func dbSaveSetting(key, value string) {
	if dbPool == nil || key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := dbPool.ExecContext(ctx, `
		INSERT INTO app_settings (key, value)
		VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`, key, value)
	if err != nil {
		log.Printf("⚠️ Neon dbSaveSetting(%s) error: %v", key, err)
	}
}
