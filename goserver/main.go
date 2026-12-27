// Command server is Academic, a community replacement for the game's defunct game and news servers.
//
// The client (build 1100) talks to https://prod-ha-server.robotentertainment.com/ and
// https://prod-ha-news.robotentertainment.com/ with multipart POSTs and expects small XML replies.
package main

import (
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type fields map[string]string

func (f fields) get(name string) string { return f[name] }

// getOr returns def when the field is missing or empty (Python's `fields.get(x) or def`).
func (f fields) getOr(name, def string) string {
	if v := f[name]; v != "" {
		return v
	}
	return def
}

type badRequest struct{ err error }

// intOr parses an integer field, returning def when it is missing or empty. A malformed value is
// a bad request (HTTP 500, matching the Python server).
func (f fields) intOr(name string, def int) int {
	v := strings.TrimSpace(f[name])
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		panic(badRequest{fmt.Errorf("field %s: %w", name, err)})
	}
	return n
}

// int64Of parses the first non-empty of the given fields (the client spells gameid/gameID both
// ways), or 0.
func (f fields) int64Of(names ...string) int64 {
	for _, name := range names {
		if f[name] != "" {
			return int64(f.intOr(name, 0))
		}
	}
	return 0
}

type response struct {
	body  string
	ctype string
}

func xmlResp(body string) response { return response{body: body, ctype: "text/xml"} }

type handler func(fields) response

type Server struct {
	db         *sql.DB
	staticDir  string
	logPolls   bool // also log the routine polling requests (very chatty)
	trustProxy bool // take the client address from X-Forwarded-For (set when behind Caddy)
	routes     map[string]handler
	logMu      sync.Mutex
	logFile    *os.File
}

func (s *Server) registerRoutes() {
	s.routes = map[string]handler{
		// news server
		"status.html":                       s.status,
		"Version/getHeroAcademyVersions":    s.getVersions,
		"News/getHeroAcademyNewsGetLargeID": s.newsLargeID,
		"News/getHeroAcademyNews":           s.newsPage,
		// accounts and inventory
		"Accounts/getTime":                        s.getTime,
		"Accounts/registerWithNickname":           s.registerWithNickname,
		"Accounts/login":                          s.login,
		"Accounts/loginWithAuthKey":               s.loginWithAuthKey,
		"Accounts/logout":                         s.logout,
		"Accounts/requestPasswordResetByLogin":    s.changePassword,
		"Accounts/requestPasswordReset":           s.requestPasswordReset,
		"Accounts/registerSteam":                  s.registerSteam,
		"Accounts/updatePlayerHomeColorByRobotID": s.updateAppearance("home_color", "homeColor", true),
		"Accounts/updatePlayerAwayColorByRobotID": s.updateAppearance("away_color", "awayColor", true),
		"Accounts/updatePlayerAvatarByRobotID":    s.updateAppearance("avatar", "avatar", false),
		"Order/enumerateOwnedInventory":           s.enumerateOwnedInventory,
		"Order/grantItemsFromSteam":               s.grantItemsFromSteam,
		"Order/processQueryInventoryIDCount":      s.queryInventoryIDCount,
		// games
		"Game/getUserRecordByNickname": s.getUserRecord,
		"Game/createGame":              s.createGame,
		"Match/matchmake":              s.matchmake,
		"Game/getGameList":             s.getGameList,
		"Game/getGameState":            s.getGameState,
		"Game/submitTurn":              s.submitTurn,
		"Game/matchAccepted":           s.matchAccepted,
		"Game/updatePlayerStatus":      s.updatePlayerStatus,
		"Chat/getGameChats":            s.getGameChats,
		"Chat/addGameChat":             s.addGameChat,
	}
}

// parseFields decodes multipart/form-data (what the client sends) or urlencoded bodies.
// Repeated names keep the last value.
func parseFields(r *http.Request) fields {
	f := fields{}
	if err := r.ParseMultipartForm(1 << 20); err == nil {
		for k, v := range r.MultipartForm.Value {
			f[k] = v[len(v)-1]
		}
	} else if err == http.ErrNotMultipart {
		if r.ParseForm() == nil {
			for k, v := range r.PostForm {
				if v[len(v)-1] != "" {
					f[k] = v[len(v)-1]
				}
			}
		}
	}
	return f
}

// Routine requests every client repeats every ~30 seconds; not logged unless -log-polls.
var pollPaths = map[string]bool{
	"status.html": true, "Version/getHeroAcademyVersions": true, "Accounts/getTime": true,
	"Game/getGameList": true, "News/getHeroAcademyNewsGetLargeID": true, "static/Server.cfg": true,
}

// Fields never written to the log.
var secretFields = map[string]bool{"password": true, "newpassword": true, "steamAuthTicket": true, "h": true}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Clean the path: the client's patched news base is padded with "./" segments.
	path := strings.TrimPrefix(pathpkg.Clean("/"+r.URL.Path), "/")
	f := parseFields(r)
	source := "handler"
	resp := response{ctype: "text/plain"}
	status := http.StatusOK

	limit, limited := rateLimits[path]
	client := s.clientKey(r)

	if h, ok := s.routes[path]; ok && limited && !limit.limiter.take(client) {
		resp, source = xmlResp(limit.tooMany), "RATE LIMITED"
	} else if ok {
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					status, resp, source = http.StatusInternalServerError, response{ctype: "text/plain"},
						fmt.Sprint("handler error: ", rec)
					log.Printf("ERROR %s: %v", path, rec)
				}
			}()
			resp = h(f)
		}()
		if limited && limit.failed != nil && !limit.failed(resp.body) {
			limit.limiter.refund(client)
		}
	} else {
		source = "UNHANDLED"
	}

	w.Header().Set("Content-Type", resp.ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(resp.body)))
	w.WriteHeader(status)
	w.Write([]byte(resp.body))
	s.logRequest(r, path, f, status, source, len(resp.body))
}

func (s *Server) clientAddr(r *http.Request) string {
	if s.trustProxy {
		// Caddy (with no trusted proxies of its own) replaces X-Forwarded-For with the real peer.
		if fwd := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); fwd != "" {
			return fwd
		}
	}
	return r.RemoteAddr
}

func (s *Server) logRequest(r *http.Request, path string, f fields, status int, source string, size int) {
	if pollPaths[path] && status == http.StatusOK && !s.logPolls {
		return
	}
	logged := map[string]string{}
	for k, v := range f {
		if secretFields[k] {
			v = "<redacted>"
		} else if len(v) > 200 {
			v = fmt.Sprintf("<%d chars>", len(v))
		}
		logged[k] = v
	}
	event := map[string]any{
		"time": time.Now().Format("2006-01-02T15:04:05.000"), "client": s.clientAddr(r),
		"method": r.Method, "host": r.Host, "path": r.URL.Path, "fields": logged,
		"source": source, "response_status": status, "response_bytes": size,
	}
	if r.TLS != nil {
		event["tls"] = tls.VersionName(r.TLS.Version)
		event["cipher"] = tls.CipherSuiteName(r.TLS.CipherSuite)
	}
	line, _ := json.Marshal(event)
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.logFile.Write(append(line, '\n'))
	fmt.Printf("%s %-4s %s%s -> %d %dB (%s)\n", time.Now().Format("15:04:05"), r.Method, r.Host, r.URL.Path,
		status, size, source)
}

// tlsConfig accepts the client's libcurl + OpenSSL 0.9.8t (2012): TLS 1.0, which offers at best
// AES-CBC with RSA key exchange. Modern ECDHE suites come first and are used by anything newer.
func tlsConfig(certFile, keyFile string) *tls.Config {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		log.Fatalf("loading certificate: %v", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS10,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			tls.TLS_RSA_WITH_AES_256_CBC_SHA,
			tls.TLS_RSA_WITH_AES_128_CBC_SHA,
		},
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "reset-password" {
		resetPassword(os.Args[2:])
		return
	}

	httpsAddr := flag.String("https", "", "HTTPS listen address, using -certs (empty to disable)")
	httpAddr := flag.String("http", "127.0.0.1:8080", "plain HTTP listen address; this machine only by default (empty to disable)")
	dbPath := flag.String("db", "data/academic.db", "SQLite database path")
	certDir := flag.String("certs", "certs", "directory containing server.crt and server.key")
	staticDir := flag.String("static", "goserver/static", "directory containing news.html")
	logDir := flag.String("logs", "logs", "directory for request logs")
	logPolls := flag.Bool("log-polls", false, "also log routine polling requests")
	trustProxy := flag.Bool("trust-proxy", false, "use X-Forwarded-For as the client address (behind a reverse proxy)")
	backupDir := flag.String("backups", "", "directory for daily database snapshots (empty to disable)")
	keepBackups := flag.Int("keep-backups", 14, "number of daily snapshots to keep")
	logDays := flag.Int("log-days", 30, "delete request logs older than this many days (0 to keep forever)")
	flag.Parse()

	db, err := openDB(*dbPath)
	if err != nil {
		log.Fatalf("opening database: %v", err)
	}
	check(os.MkdirAll(*logDir, 0o755))
	logPath := filepath.Join(*logDir, "requests-"+time.Now().Format("20060102-150405")+".jsonl")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatalf("opening log: %v", err)
	}
	s := &Server{db: db, staticDir: *staticDir, logFile: logFile, logPolls: *logPolls, trustProxy: *trustProxy}
	s.registerRoutes()
	fmt.Println("Logging to", logPath)
	go housekeeping(db, *backupDir, *keepBackups, *logDir, logPath, *logDays)

	errs := make(chan error, 2)
	newServer := func(addr string) *http.Server {
		return &http.Server{
			Addr: addr, Handler: s,
			ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second,
			ErrorLog:     log.New(os.Stderr, "http: ", log.LstdFlags),
			TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}, // HTTP/1.1 only
		}
	}
	if *httpsAddr != "" {
		srv := newServer(*httpsAddr)
		srv.TLSConfig = tlsConfig(filepath.Join(*certDir, "server.crt"), filepath.Join(*certDir, "server.key"))
		fmt.Println("HTTPS listening on", *httpsAddr)
		go func() { errs <- srv.ListenAndServeTLS("", "") }()
	}
	if *httpAddr != "" {
		srv := newServer(*httpAddr)
		fmt.Println("HTTP  listening on", *httpAddr)
		go func() { errs <- srv.ListenAndServe() }()
	}
	log.Fatal(<-errs)
}
