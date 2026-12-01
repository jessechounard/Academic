package main

// Game XML, as the client parses it:
//
//	<Game id= turn_count= was_matchmade= is_complete= creation_datetime= creation_player=
//	      creation_method= current_turn_player= last_turn_datetime=>
//	  <players><player name= civ_name= status= substatus= new_chat_count= play_taunt=
//	                   build_ver= notify_own_status_change= home_color= away_color= avatar=/>...</players>
//	  <chats><chat from= sent_datetime=>text</chat>...</chats>
//	  <state>opaque client blob</state>
//	</Game>
//
// Booleans are "true"/"false" (except was_matchmade: 0/1); datetimes "YYYY-MM-DD HH:MM:SS".

import (
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"strings"
	"time"
)

const maxActiveGames = 50

func dt(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04:05") }

func nickname(q querier, playerID sql.NullInt64) string {
	if !playerID.Valid {
		return ""
	}
	var name string
	err := q.QueryRow("SELECT nickname FROM players WHERE id = ?", playerID.Int64).Scan(&name)
	if err == sql.ErrNoRows {
		return ""
	}
	check(err)
	return name
}

func id(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

type game struct {
	ID, CreationPlayer, Created, LastTurn, TurnCount int64
	CreationMethod, State                            string
	WasMatchmade, IsComplete                         bool
	CurrentTurnPlayer                                sql.NullInt64
}

func loadGame(q querier, gameID int64) *game {
	var g game
	err := q.QueryRow(`SELECT id, creation_player, creation_method, was_matchmade, created, last_turn,
		turn_count, current_turn_player, is_complete, state FROM games WHERE id = ?`, gameID).Scan(
		&g.ID, &g.CreationPlayer, &g.CreationMethod, &g.WasMatchmade, &g.Created, &g.LastTurn,
		&g.TurnCount, &g.CurrentTurnPlayer, &g.IsComplete, &g.State)
	if err == sql.ErrNoRows {
		return nil
	}
	check(err)
	return &g
}

func gameXML(q querier, gameID, viewerID int64, includeState, includeChats bool) string {
	g := loadGame(q, gameID)
	if g == nil {
		return ""
	}
	var b strings.Builder
	matchmade := 0
	if g.WasMatchmade {
		matchmade = 1
	}
	// was_matchmade is parsed with strtol (0/1), unlike is_complete ("true"/"false"). The client
	// builds the initial board itself for a stateless game only when was_matchmade == 1.
	b.WriteString(openTag("Game", a("id", g.ID), a("turn_count", g.TurnCount), a("was_matchmade", matchmade),
		a("is_complete", boolText(g.IsComplete)), a("creation_datetime", dt(g.Created)),
		a("creation_player", nickname(q, id(g.CreationPlayer))), a("creation_method", g.CreationMethod),
		a("current_turn_player", nickname(q, g.CurrentTurnPlayer)), a("last_turn_datetime", dt(g.LastTurn))))

	b.WriteString("<players>")
	rows, err := q.Query(`SELECT gp.player_id, p.nickname, gp.civ_name, gp.status, gp.substatus,
		gp.new_chat_count, gp.play_taunt, gp.build_ver, p.home_color, p.away_color, p.avatar
		FROM game_players gp JOIN players p ON p.id = gp.player_id
		WHERE gp.game_id = ? ORDER BY gp.seat`, gameID)
	check(err)
	for rows.Next() {
		var pid, chats, taunt, buildVer, home, away int64
		var name, civ, status, substatus, avatar string
		check(rows.Scan(&pid, &name, &civ, &status, &substatus, &chats, &taunt, &buildVer, &home, &away, &avatar))
		if pid != viewerID {
			chats = 0
		}
		b.WriteString(element("player", a("name", name), a("civ_name", civ), a("status", status),
			a("substatus", substatus), a("new_chat_count", chats), a("play_taunt", taunt),
			a("build_ver", buildVer), a("notify_own_status_change", "false"),
			a("home_color", home), a("away_color", away), a("avatar", avatar)))
	}
	check(rows.Err())
	rows.Close()
	b.WriteString("</players>")

	if includeChats {
		b.WriteString("<chats>")
		rows, err := q.Query("SELECT player_id, sent, text FROM chats WHERE game_id = ? ORDER BY id", gameID)
		check(err)
		type chat struct {
			from int64
			sent int64
			text string
		}
		var list []chat
		for rows.Next() {
			var c chat
			check(rows.Scan(&c.from, &c.sent, &c.text))
			list = append(list, c)
		}
		check(rows.Err())
		rows.Close()
		for _, c := range list {
			b.WriteString(elementText("chat", c.text, a("from", nickname(q, id(c.from))), a("sent_datetime", dt(c.sent))))
		}
		b.WriteString("</chats>")
	}
	if includeState && g.State != "" {
		b.WriteString("<state>" + escapeText(g.State) + "</state>")
	}
	b.WriteString("</Game>")
	return b.String()
}

func otherPlayer(q querier, gameID, playerID int64) sql.NullInt64 {
	var opp sql.NullInt64
	err := q.QueryRow("SELECT player_id FROM game_players WHERE game_id = ? AND player_id != ?",
		gameID, playerID).Scan(&opp)
	if err != sql.ErrNoRows {
		check(err)
	}
	return opp
}

func inGame(q querier, gameID, playerID int64) bool {
	return exists(q, "SELECT 1 FROM game_players WHERE game_id = ? AND player_id = ?", gameID, playerID)
}

func newGame(tx *sql.Tx, creator, opponent int64, method, civCreator, civOpponent, state string,
	buildVer int, opponentStatus string) int64 {
	t := now()
	matchmade := 0
	if method == "MATCHMADE" {
		matchmade = 1
	}
	res, err := tx.Exec(`INSERT INTO games (creation_player, creation_method, was_matchmade, created,
		last_turn, current_turn_player, state) VALUES (?,?,?,?,?,?,?)`,
		creator, method, matchmade, t, t, creator, state)
	check(err)
	gid, err := res.LastInsertId()
	check(err)
	_, err = tx.Exec("INSERT INTO game_players (game_id, player_id, seat, civ_name, build_ver) VALUES (?,?,0,?,?)",
		gid, creator, civCreator, buildVer)
	check(err)
	_, err = tx.Exec("INSERT INTO game_players (game_id, player_id, seat, civ_name, status) VALUES (?,?,1,?,?)",
		gid, opponent, civOpponent, opponentStatus)
	check(err)
	return gid
}

// ---------------------------------------------------------------- endpoints

func (s *Server) getUserRecord(f fields) response {
	if s.playerByAuth(f) == nil {
		return notLoggedIn()
	}
	p := playerWhere(s.db, "nickname = ?", f.get("invAccount"))
	if p == nil {
		return xmlResp(elementText("Error", "InvalidPlayer"))
	}
	return xmlResp(element("player", a("nickname", p.Nickname), a("home_color", p.HomeColor),
		a("away_color", p.AwayColor), a("avatar", p.Avatar)))
}

func (s *Server) createGame(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		opp := playerWhere(tx, "nickname = ?", f.get("invAccount"))
		if opp == nil {
			return elementText("Error", "InvalidPlayer")
		}
		if opp.ID == me.ID {
			return elementText("Error", "DuplicatePlayer")
		}
		var active int
		check(tx.QueryRow(`SELECT COUNT(*) FROM game_players gp JOIN games g ON g.id = gp.game_id
			WHERE gp.player_id = ? AND g.is_complete = 0`, me.ID).Scan(&active))
		if active >= maxActiveGames {
			return elementText("Error", "TooManyGamesAlready")
		}
		gid := newGame(tx, me.ID, opp.ID, f.getOr("creationMethod", "CUSTOM"), f.get("civName"), "",
			f.get("state"), f.intOr("clientBuildVersion", 0), "active")
		return element("Game", a("id", gid))
	}))
}

func (s *Server) matchmake(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	civ := f.get("civName")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if exists(tx, "SELECT 1 FROM matchmaking WHERE player_id = ?", me.ID) {
			return elementText("Error", "AlreadyQueued")
		}
		var waitingID int64
		var waitingCiv string
		err := tx.QueryRow("SELECT player_id, civ_name FROM matchmaking WHERE player_id != ? ORDER BY queued LIMIT 1",
			me.ID).Scan(&waitingID, &waitingCiv)
		if err == sql.ErrNoRows {
			_, err := tx.Exec("INSERT INTO matchmaking (player_id, civ_name, queued) VALUES (?,?,?)", me.ID, civ, now())
			check(err)
			return elementText("Success", "Queued")
		}
		check(err)
		_, err = tx.Exec("DELETE FROM matchmaking WHERE player_id = ?", waitingID)
		check(err)
		// The player who completes the match goes first; their client builds the initial board.
		gid := newGame(tx, me.ID, waitingID, "MATCHMADE", civ, waitingCiv, "", 0, "active")
		// The client runs this through the full Game parser and adds it to its list.
		return gameXML(tx, gid, me.ID, false, false)
	}))
}

func (s *Server) getGameList(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	rows, err := s.db.Query(`SELECT g.id FROM games g JOIN game_players gp ON gp.game_id = g.id
		WHERE gp.player_id = ? AND gp.status != 'deleted' ORDER BY g.last_turn DESC, g.id DESC`, me.ID)
	check(err)
	var ids []int64
	for rows.Next() {
		var gid int64
		check(rows.Scan(&gid))
		ids = append(ids, gid)
	}
	check(rows.Err())
	rows.Close()
	var body strings.Builder
	for _, gid := range ids {
		body.WriteString(gameXML(s.db, gid, me.ID, false, false))
	}
	sum := sha1.Sum([]byte(body.String()))
	return xmlResp(`<Games hash="` + hex.EncodeToString(sum[:]) + `">` + body.String() + "</Games>")
}

func (s *Server) getGameState(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameid", "gameID")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		_, err := tx.Exec("UPDATE game_players SET new_chat_count = 0 WHERE game_id = ? AND player_id = ?", gid, me.ID)
		check(err)
		return gameXML(tx, gid, me.ID, true, true)
	}))
}

func (s *Server) submitTurn(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameid", "gameID")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		g := loadGame(tx, gid)
		if g == nil || !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		if !g.CurrentTurnPlayer.Valid || g.CurrentTurnPlayer.Int64 != me.ID {
			return elementText("Error", "InvalidCurrentTurnPlayer")
		}
		opp := otherPlayer(tx, gid, me.ID)
		complete := isTrue(f.getOr("iscomplete", "false"))
		// Normal turns send status=none ("no change") and no substatus; the winning turn sends
		// status=inactive, substatus=won, iscomplete=0 and the turn still passes to the loser so
		// they watch it. The loser's client never reports the loss itself: the server gives them
		// "lostnotseen", and their client acks with updatePlayerStatus(inactive) after viewing.
		status := f.get("status")
		substatus := f.getOr("substatus", "none")
		decided := substatus == "won" || substatus == "lost"
		turnCount := int64(f.intOr("currentTurnCount", int(g.TurnCount+1)))
		state := g.State
		if v, ok := f["state"]; ok {
			state = v
		}
		var current sql.NullInt64
		if !complete {
			current = opp
		}
		_, err := tx.Exec(`UPDATE games SET state = ?, turn_count = ?, last_turn = ?, is_complete = ?,
			current_turn_player = ? WHERE id = ?`, state, turnCount, now(), complete || decided, current, gid)
		check(err)
		// play_taunt flags the *receiving* player; the client never acks seeing it, so clear it
		// once that player takes their own turn.
		_, err = tx.Exec(`UPDATE game_players SET substatus = ?, build_ver = ?, play_taunt = 0
			WHERE game_id = ? AND player_id = ?`, substatus, f.intOr("clientBuildVersion", 0), gid, me.ID)
		check(err)
		if status == "active" || status == "inactive" || status == "deleted" {
			_, err = tx.Exec("UPDATE game_players SET status = ? WHERE game_id = ? AND player_id = ?", status, gid, me.ID)
			check(err)
		}
		if decided {
			oppResult := "won"
			if substatus == "won" {
				oppResult = "lostnotseen"
			}
			_, err = tx.Exec("UPDATE game_players SET substatus = ? WHERE game_id = ? AND player_id = ?", oppResult, gid, opp)
			check(err)
		}
		if t := f.get("tauntRequest"); t != "" && t != "0" {
			_, err = tx.Exec("UPDATE game_players SET play_taunt = ? WHERE game_id = ? AND player_id = ?",
				f.intOr("tauntRequest", 0), gid, opp)
			check(err)
		}
		if _, ok := f["serverTurn"]; ok {
			return element("Success")
		}
		next := ""
		if !complete {
			next = nickname(tx, opp)
		}
		return element("Game", a("id", gid), a("current_turn_player", next), a("play_taunt", 0))
	}))
}

func (s *Server) matchAccepted(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameid")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		if g := loadGame(tx, gid); g.IsComplete {
			return element("Success") // finished (e.g. already declined): never revive it
		}
		_, err := tx.Exec("UPDATE game_players SET civ_name = ?, status = 'active' WHERE game_id = ? AND player_id = ?",
			f.get("civName"), gid, me.ID)
		check(err)
		if state := f.get("state"); state != "" {
			_, err = tx.Exec("UPDATE games SET state = ? WHERE id = ?", state, gid)
			check(err)
		}
		return element("Success")
	}))
}

func (s *Server) updatePlayerStatus(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameid")
	status := f.getOr("status", "active")
	substatus := f.getOr("substatus", "none")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		if substatus == "declined" {
			// The decliner never picked a team, so the client would keep offering team select
			// for this game (and accepting would revive it). Hide it from their list instead.
			status = "deleted"
		}
		_, err := tx.Exec(`UPDATE game_players SET status = ?, substatus = ?, play_taunt = 0
			WHERE game_id = ? AND player_id = ?`, status, substatus, gid, me.ID)
		check(err)
		if substatus == "resigned" || substatus == "declined" {
			_, err = tx.Exec("UPDATE games SET is_complete = 1, current_turn_player = NULL WHERE id = ?", gid)
			check(err)
			// The game list files a game under Completed only when the viewer's *status* is not
			// active, and the client shows "%@ resigned!" / "%@ declined your
			// invitation." from the other player's substatus. A resignation's winner views the
			// result and acks with updatePlayerStatus(inactive) itself; a declined invite has
			// nothing to view, so the inviter is set inactive here.
			oppStatus := "active"
			if substatus == "declined" {
				oppStatus = "inactive"
			}
			_, err = tx.Exec("UPDATE game_players SET status = ?, substatus = 'won' WHERE game_id = ? AND player_id = ?",
				oppStatus, gid, otherPlayer(tx, gid, me.ID))
			check(err)
		} else if isTrue(f.get("iscomplete")) {
			_, err = tx.Exec("UPDATE games SET is_complete = 1 WHERE id = ?", gid)
			check(err)
		}
		return element("Success")
	}))
}

func (s *Server) getGameChats(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameID", "gameid")
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		_, err := tx.Exec("UPDATE game_players SET new_chat_count = 0 WHERE game_id = ? AND player_id = ?", gid, me.ID)
		check(err)
		return gameXML(tx, gid, me.ID, false, true)
	}))
}

func (s *Server) addGameChat(f fields) response {
	me := s.playerByAuth(f)
	if me == nil {
		return notLoggedIn()
	}
	gid := f.int64Of("gameid")
	text := []rune(f.get("chat"))
	if len(text) > 500 {
		text = text[:500]
	}
	return xmlResp(s.withTx(func(tx *sql.Tx) string {
		if !inGame(tx, gid, me.ID) {
			return elementText("Error", "InvalidPlayer")
		}
		_, err := tx.Exec("INSERT INTO chats (game_id, player_id, sent, text) VALUES (?,?,?,?)",
			gid, me.ID, now(), string(text))
		check(err)
		_, err = tx.Exec(`UPDATE game_players SET new_chat_count = new_chat_count + 1
			WHERE game_id = ? AND player_id != ?`, gid, me.ID)
		check(err)
		return element("Success")
	}))
}

func isTrue(v string) bool {
	v = strings.ToLower(v)
	return v == "true" || v == "1"
}
