package main

import (
	"crypto/rand"
	"flag"
	"fmt"
	"os"
)

// resetPassword is the reset-password command: it gives a player a new random password and
// prints it, for players who can't log in (the game's Forgot Password isn't supported). The
// player can then pick their own under Settings > Set Password. It is safe to run while the
// server is running.
func resetPassword(args []string) {
	cmd := flag.NewFlagSet("reset-password", flag.ExitOnError)
	dbPath := cmd.String("db", "data/academic.db", "SQLite database path")
	cmd.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: academic-server reset-password [-db path] <nickname or email>")
		cmd.PrintDefaults()
	}
	cmd.Parse(args)
	if cmd.NArg() != 1 {
		cmd.Usage()
		os.Exit(2)
	}
	who := cmd.Arg(0)

	db, err := openDB(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "opening database:", err)
		os.Exit(1)
	}
	defer db.Close()
	p := playerWhere(db, "nickname = ?", who)
	if p == nil {
		p = playerWhere(db, "username = ?", who)
	}
	if p == nil {
		fmt.Fprintf(os.Stderr, "no player with nickname or email %q\n", who)
		os.Exit(1)
	}

	password := tempPassword(10)
	salt := make([]byte, 16)
	rand.Read(salt)
	// Clearing the auth key also signs out any device still logged in with the old password.
	_, err = db.Exec("UPDATE players SET pw_salt = ?, pw_hash = ?, auth_key = NULL WHERE id = ?",
		salt, hashPassword(password, salt), p.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "updating password:", err)
		os.Exit(1)
	}
	fmt.Printf("New password for %s: %s\n", p.Nickname, password)
}

// tempPassword returns n random characters that are easy to read and type: lowercase letters and
// digits without the look-alikes 0, o, 1, l, and i.
func tempPassword(n int) string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[randIndex(len(alphabet))]
	}
	return string(b)
}

// randIndex returns a uniform random number in [0, n) for n <= 256.
func randIndex(n int) int {
	limit := 256 - 256%n // reject bytes past the last full multiple of n to avoid bias
	var c [1]byte
	for {
		rand.Read(c[:])
		if int(c[0]) < limit {
			return int(c[0]) % n
		}
	}
}
