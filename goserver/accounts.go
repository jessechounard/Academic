package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const build = 1100 // client build (buildVer); minimum protocol we accept

// Inventory IDs from the game's civs.xml / AvatarPacks.xml. Everyone owns everything.
var allInventory = []string{
	"TEAMS_COUNCIL", "TEAMS_DARKELVES", "TEAMS_DWARVES", "TEAMS_ORCS", "TEAMS_SHAOLIN", "TEAMS_TF2A",
	"HA_AVATAR_COUNCIL_FREE", "HA_AVATAR_DE_FREE", "HA_AVATAR_DW_FREE", "HA_AVATAR_SH_FREE", "HA_AVATAR_TR_FREE",
	"AVATARS_COUNCIL_SAMPLER", "AVATARS_COUNCIL_SUPER", "AVATARS_COUNCIL_ELITE",
	"AVATARS_DE_SAMPLER", "AVATARS_DE_SUPER", "AVATARS_DE_ELITE",
	"AVATARS_DW_SAMPLER", "AVATARS_DW_SUPER", "AVATARS_DW_ELITE",
	"AVATARS_SH_SAMPLER", "AVATARS_SH_SUPER", "AVATARS_SH_ELITE",
	"AVATARS_TR_SAMPLER", "AVATARS_TR_SUPER", "AVATARS_TR_ELITE",
	"AVATARS_TF2_BASIC", "AVATARS_TF2_VANITY",
	"UNIFORM_COLORS",  // from PlayerColors.xml; unlocks the team colors screen
	"CHALLENGEPACK_1", // not in the data files; the Challenges screen's buy button sells this
}

const tauntCount = 99 // consumable; nobody runs out

// inventoryXML: the client walks LoginSuccess's first child and reads
// <i i="id" q="qty"/>. The child must exist or the client dereferences null and crashes.
func inventoryXML() string {
	var b strings.Builder
	b.WriteString("<inv>")
	for _, item := range allInventory {
		b.WriteString(`<i i="` + item + `" q="1"/>`)
	}
	b.WriteString(`<i i="TAUNTS" q="` + strconv.Itoa(tauntCount) + `"/></inv>`)
	return b.String()
}

func hashPassword(password string, salt []byte) []byte {
	key, err := pbkdf2.Key(sha256.New, password, salt, 200_000, 32)
	check(err)
	return key
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func now() int64 { return time.Now().Unix() }

func (s *Server) playerByAuth(f fields) *player {
	key := f.get("authKey")
	if key == "" {
		return nil
	}
	return playerWhere(s.db, "auth_key = ?", key)
}

func (s *Server) newAuthKey(playerID int64) string {
	key := randomHex(16)
	_, err := s.db.Exec("UPDATE players SET auth_key = ? WHERE id = ?", key, playerID)
	check(err)
	return key
}

func loginSuccess(p *player) string {
	open := openTag("LoginSuccess", a("r", p.ID), a("n", p.Nickname), a("a", p.AuthKey),
		a("home", p.HomeColor), a("away", p.AwayColor), a("avatar", p.Avatar), a("t", now()))
	return open + inventoryXML() + "</LoginSuccess>"
}

// ---------------------------------------------------------------- news server

func (s *Server) status(f fields) response { return xmlResp("ONLINE") }

func (s *Server) getVersions(f fields) response {
	return xmlResp(element("root", a("protocol", build), a("lowerGame", build), a("upperGame", build)))
}

// newsPost is one entry in static/news.json. IDs must increase with each new post: the client
// remembers the highest ID it has read.
type newsPost struct {
	ID    int           `json:"id"`
	Date  string        `json:"date"`
	Title string        `json:"title"`
	HTML  template.HTML `json:"html"`
}

// loadNews reads static/news.json, newest first. Re-read on every request so posting news needs
// no restart.
func (s *Server) loadNews() []newsPost {
	raw, err := os.ReadFile(filepath.Join(s.staticDir, "news.json"))
	check(err)
	var posts []newsPost
	check(json.Unmarshal(raw, &posts))
	sort.Slice(posts, func(i, j int) bool { return posts[i].ID > posts[j].ID })
	return posts
}

// newsPage is loaded by the menu's embedded browser (Chrome 17) into the News frame, rendered
// from static/news.html (template) and static/news.json (posts).
func (s *Server) newsPage(f fields) response {
	tmpl, err := template.ParseFiles(filepath.Join(s.staticDir, "news.html"))
	check(err)
	var out strings.Builder
	check(tmpl.Execute(&out, s.loadNews()))
	return response{body: out.String(), ctype: "text/html; charset=utf-8"}
}

// newsLargeID drives the unread-news badge on the News button. The client sends key = the
// HighestNewsRead it saved (-1 if never), and stores the reply's key (newest post ID) and
// diff (shown as the badge count). Opening News (markNewsRead) saves that key as
// HighestNewsRead and zeroes the count.
func (s *Server) newsLargeID(f fields) response {
	seen := f.intOr("key", -1)
	newest, unread := 0, 0
	for _, p := range s.loadNews() {
		newest = max(newest, p.ID)
		if p.ID > seen {
			unread++
		}
	}
	return xmlResp(element("root", a("key", newest), a("diff", unread)))
}

// ---------------------------------------------------------------- accounts

func (s *Server) getTime(f fields) response { return xmlResp(element("root", a("t", now()))) }

func (s *Server) registerWithNickname(f fields) response {
	username := strings.TrimSpace(f.get("reqUsername"))
	password := f.get("password")
	nickname := strings.TrimSpace(f.get("nickname"))
	nickLen := utf8.RuneCountInString(nickname)
	switch {
	case username == "" || utf8.RuneCountInString(username) > 254:
		return xmlResp(elementText("RegisterError", "InvalidUsername"))
	case utf8.RuneCountInString(password) < 4:
		return xmlResp(elementText("RegisterError", "InvalidPassword"))
	case nickLen < 1 || nickLen > 32:
		return xmlResp(elementText("RegisterError", "InvalidNickname"))
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	hash := hashPassword(password, salt) // slow on purpose; keep it outside the transaction

	var playerID int64
	result := s.withTx(func(tx *sql.Tx) string {
		if exists(tx, "SELECT 1 FROM players WHERE username = ?", username) {
			return elementText("RegisterError", "DuplicateUser")
		}
		if exists(tx, "SELECT 1 FROM players WHERE nickname = ?", nickname) {
			return elementText("RegisterError", "DuplicateNickname")
		}
		res, err := tx.Exec("INSERT INTO players (username, nickname, pw_salt, pw_hash, created) VALUES (?,?,?,?,?)",
			username, nickname, salt, hash, now())
		check(err)
		playerID, err = res.LastInsertId()
		check(err)
		return ""
	})
	if result != "" {
		return xmlResp(result)
	}
	return xmlResp(element("RegisterSuccess", a("a", s.newAuthKey(playerID))))
}

func (s *Server) login(f fields) response {
	p := playerWhere(s.db, "username = ?", strings.TrimSpace(f.get("username")))
	if p == nil || subtle.ConstantTimeCompare(hashPassword(f.get("password"), p.PwSalt), p.PwHash) != 1 {
		return xmlResp(element("LoginError"))
	}
	return s.loginWithAuthKey(fields{"authKey": s.newAuthKey(p.ID)})
}

func (s *Server) loginWithAuthKey(f fields) response {
	p := s.playerByAuth(f)
	if p == nil {
		return xmlResp(element("LoginError"))
	}
	return xmlResp(loginSuccess(p))
}

func (s *Server) logout(f fields) response { return xmlResp(element("Success")) }

// changePassword is Settings > Set Password (requestPasswordResetByLogin): authKey +
// newpassword. The client only checks the reply's element name, and shows
// "Your password has been successfully changed." for RegisterSuccess. The auth key stays valid,
// so the session carries on.
func (s *Server) changePassword(f fields) response {
	p := s.playerByAuth(f)
	if p == nil {
		return xmlResp(elementText("RegisterError", "NotLoggedIn"))
	}
	password := f.get("newpassword")
	if utf8.RuneCountInString(password) < 4 {
		return xmlResp(elementText("RegisterError", "InvalidPassword"))
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	_, err := s.db.Exec("UPDATE players SET pw_salt = ?, pw_hash = ? WHERE id = ?", salt, hashPassword(password, salt), p.ID)
	check(err)
	return xmlResp(element("RegisterSuccess"))
}

// requestPasswordReset is the login screen's Forgot Password. Resetting by email
// isn't supported, so this always fails; the client shows "Reset Password Request Failed".
func (s *Server) requestPasswordReset(f fields) response {
	return xmlResp(elementText("RegisterError", "NotSupported"))
}

// enumerateOwnedInventory: the client parses this with the same LoginSuccess
// inventory reader as login.
func (s *Server) enumerateOwnedInventory(f fields) response {
	if s.playerByAuth(f) == nil {
		return xmlResp(element("LoginError"))
	}
	return xmlResp("<LoginSuccess>" + inventoryXML() + "</LoginSuccess>")
}

// grantItemsFromSteam: everyone already owns everything, so there is never anything new to grant.
// <Receipt numItems="N"><item inventoryID=".."/>...</Receipt>; 0 = "No new items granted".
func (s *Server) grantItemsFromSteam(f fields) response {
	if s.playerByAuth(f) == nil {
		return notLoggedIn()
	}
	return xmlResp(element("Receipt", a("numItems", 0)))
}

// registerSteam links a Steam ID to the account. Accepted without verification for now.
func (s *Server) registerSteam(f fields) response {
	if s.playerByAuth(f) == nil {
		return notLoggedIn()
	}
	return xmlResp(element("RegisterSuccess"))
}

// queryInventoryIDCount reports consumable counts (only TAUNTS so far).
func (s *Server) queryInventoryIDCount(f fields) response {
	if s.playerByAuth(f) == nil {
		return notLoggedIn()
	}
	item := f.get("inventoryID")
	qty := 0
	if item == "TAUNTS" {
		qty = tauntCount
	}
	return xmlResp(element("Receipt", a("quantity", qty), a("inventoryID", item)))
}

// updateAppearance: the client fires these and does not parse the reply.
func (s *Server) updateAppearance(column, field string, numeric bool) handler {
	return func(f fields) response {
		p := s.playerByAuth(f)
		if p == nil {
			return notLoggedIn()
		}
		raw, ok := f[field]
		if !ok {
			return xmlResp(elementText("Error", "InvalidValue"))
		}
		var value any = raw
		if numeric {
			n, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil {
				return xmlResp(elementText("Error", "InvalidValue"))
			}
			value = n
		}
		_, err := s.db.Exec("UPDATE players SET "+column+" = ? WHERE id = ?", value, p.ID)
		check(err)
		return xmlResp(element("Success"))
	}
}

func notLoggedIn() response { return xmlResp(elementText("Error", "NotLoggedIn")) }

func exists(q querier, query string, args ...any) bool {
	var one int
	err := q.QueryRow(query, args...).Scan(&one)
	if err == sql.ErrNoRows {
		return false
	}
	check(err)
	return true
}
