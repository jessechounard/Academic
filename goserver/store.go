package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS players (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    username   TEXT UNIQUE COLLATE NOCASE NOT NULL,
    nickname   TEXT UNIQUE COLLATE NOCASE NOT NULL,
    pw_salt    BLOB NOT NULL,
    pw_hash    BLOB NOT NULL,
    auth_key   TEXT UNIQUE,
    home_color INTEGER NOT NULL DEFAULT 0,
    away_color INTEGER NOT NULL DEFAULT 1,
    avatar     TEXT NOT NULL DEFAULT 'AVATAR_COUNCIL_FREE',
    created    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS games (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    creation_player     INTEGER NOT NULL,
    creation_method     TEXT NOT NULL,            -- CUSTOM / MATCHMADE / FACEBOOK
    was_matchmade       INTEGER NOT NULL DEFAULT 0,
    created             INTEGER NOT NULL,
    last_turn           INTEGER NOT NULL,
    turn_count          INTEGER NOT NULL DEFAULT 0,
    current_turn_player INTEGER,
    is_complete         INTEGER NOT NULL DEFAULT 0,
    state               TEXT NOT NULL DEFAULT ''  -- opaque client blob, stored verbatim
);
CREATE TABLE IF NOT EXISTS game_players (
    game_id        INTEGER NOT NULL,
    player_id      INTEGER NOT NULL,
    seat           INTEGER NOT NULL,
    civ_name       TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'active',   -- active/inactive/deleted/unknown
    substatus      TEXT NOT NULL DEFAULT 'none',     -- none/won/lost/resigned/declined/lostnotseen
    new_chat_count INTEGER NOT NULL DEFAULT 0,
    play_taunt     INTEGER NOT NULL DEFAULT 0,
    build_ver      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (game_id, player_id)
);
CREATE TABLE IF NOT EXISTS chats (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    game_id   INTEGER NOT NULL,
    player_id INTEGER NOT NULL,
    sent      INTEGER NOT NULL,
    text      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS matchmaking (
    player_id INTEGER PRIMARY KEY,
    civ_name  TEXT NOT NULL,
    queued    INTEGER NOT NULL
);
`

// openDB opens (creating if needed) the SQLite database. WAL lets reads run alongside a write;
// _txlock=immediate makes every transaction take the write lock up front, so read-then-write
// handlers (matchmaking, turns) can't interleave.
func openDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_txlock=immediate",
		filepath.ToSlash(path))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// querier is satisfied by both *sql.DB and *sql.Tx.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Server) withTx(fn func(tx *sql.Tx) string) string {
	tx, err := s.db.Begin()
	check(err)
	defer tx.Rollback() // no-op after Commit
	out := fn(tx)
	check(tx.Commit())
	return out
}

type player struct {
	ID        int64
	Nickname  string
	AuthKey   string
	HomeColor int64
	AwayColor int64
	Avatar    string
	PwSalt    []byte
	PwHash    []byte
}

const playerCols = "id, nickname, COALESCE(auth_key, ''), home_color, away_color, avatar, pw_salt, pw_hash"

func scanPlayer(row *sql.Row) *player {
	var p player
	err := row.Scan(&p.ID, &p.Nickname, &p.AuthKey, &p.HomeColor, &p.AwayColor, &p.Avatar, &p.PwSalt, &p.PwHash)
	if err == sql.ErrNoRows {
		return nil
	}
	check(err)
	return &p
}

func playerWhere(q querier, where string, arg any) *player {
	return scanPlayer(q.QueryRow("SELECT "+playerCols+" FROM players WHERE "+where, arg))
}

// check panics on unexpected database errors; the dispatcher turns panics into HTTP 500.
func check(err error) {
	if err != nil {
		panic(err)
	}
}
