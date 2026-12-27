# Academic

Academic brings back online play for a 2012
[turn-based tactics game on Steam](https://store.steampowered.com/app/209270/) whose official
servers were shut down.
It is a community-run replacement server, plus a small client file that points the game at it.

Academic is an unofficial fan project. It is not affiliated with or endorsed by the game's
developers or publisher, and it includes no game files: you need your own copy of the game.

## Playing

You need the game installed through Steam on Windows.

1. Download `AcademicSetup.exe` from the [latest release](https://github.com/jessechounard/Academic/releases/latest).
2. Run it. It finds the game through Steam and shows the folder; click **Install**.
3. Start the game from Steam as usual, and create a new account in the game. Accounts from the
   official servers no longer exist, so everyone starts fresh.

Everything that used to be sold in the game (teams, avatars, uniform colors, the challenge pack)
is unlocked for everyone.

### "Windows protected your PC"

Windows shows this warning for programs from publishers it doesn't know yet, and the installer
isn't code-signed. Click **More info**, then **Run anyway**. If you'd rather check the file first,
see [Verifying a download](#verifying-a-download), or install by hand as below.

### Installing by hand

The installer only replaces one file in the game folder, so you can do the same yourself:

1. Download `libcurl.dll` from the [latest release](https://github.com/jessechounard/Academic/releases/latest).
2. In Steam, right-click the game, then **Manage > Browse local files**.
3. Optionally, copy the existing `libcurl.dll` somewhere safe. Then put the downloaded
   `libcurl.dll` in that folder, replacing the existing one.

### Uninstalling

Run `AcademicSetup.exe` and click **Uninstall**, which puts the game's original file back. Or, in
Steam, right-click the game, then **Properties > Installed Files > Verify integrity of game files**.

Steam's file check also removes Academic if you run it for any other reason. If the game stops
connecting after that, run the installer again.

### Known limitations

- Forgotten passwords can't be reset yet. Settings > Set Password works while you're logged in.
- Inviting Steam friends from the new game screen doesn't find anyone yet. Invite players by
  their in-game name instead, or use random matchmaking.
- Taunts are unlimited.
- Not yet tested on Steam Deck or Linux.

## Privacy

The server stores what the game needs: your account email, in-game name, a salted PBKDF2 hash of
your password (never the password itself), your games and their chat. Request logs, which record
IP addresses and request details but never passwords, are kept for 30 days to diagnose problems.

All game traffic is encrypted (HTTPS). The one exception is the News page, which the game's
built-in browser loads over plain HTTP because it is too old for modern encryption; it carries no
account information.

## Verifying a download

Release files are built from this repository by GitHub Actions; the build log is linked from each
release. Each file has a signed build attestation tying it to the exact commit and workflow that
produced it. With the [GitHub CLI](https://cli.github.com/):

```
gh attestation verify AcademicSetup.exe --repo jessechounard/Academic
```

The builds are reproducible, so you can also build the files yourself (below) and compare
SHA-256 checksums with the ones listed in the release.

## Building

The client is built with [Zig](https://ziglang.org/) 0.16.0 (used as a C compiler) and the server
with [Go](https://go.dev/) (version in `goserver/go.mod`). Both build on Windows, Linux or macOS.

```
cd client
zig cc -target x86-windows-gnu -shared -O2 -s -o libcurl.dll academic.c -lwinhttp
zig cc -target x86-windows-gnu -O2 -s -municode -Wl,--subsystem,windows -DVERSION="\"v0.1.1\"" \
    -o AcademicSetup.exe setup.c setup.rc -lshell32 -lole32
```

The installer embeds `libcurl.dll`, so build that first. To reproduce a release exactly, use the
release's tag as `VERSION`.

```
cd goserver
go build -o academic-server .
```

## Running your own server

From the repository root, `goserver/academic-server` starts a server on `http://127.0.0.1:8080`
with its database in `data/`. Players' game traffic must reach it over HTTPS, so on a public host
put it behind a TLS reverse proxy. [deploy/deploy.md](deploy/deploy.md) shows a complete setup
with Docker and Caddy, including backups.

| Flag | Default | Meaning |
|---|---|---|
| `-http` | `127.0.0.1:8080` | Plain HTTP listen address (empty to disable) |
| `-https` | (off) | HTTPS listen address, using `server.crt` and `server.key` from `-certs` |
| `-trust-proxy` | off | Take client addresses from `X-Forwarded-For` (behind a proxy) |
| `-db` | `data/academic.db` | SQLite database |
| `-static` | `goserver/static` | News page template and posts (`news.json`) |
| `-logs` | `logs` | Request logs |
| `-log-days` | 30 | Delete request logs older than this (0 keeps them) |
| `-backups` | (off) | Directory for daily database snapshots |
| `-keep-backups` | 14 | Snapshots to keep |

To post news, add an entry to `news.json` with the next `id`; no restart is needed.

To reset a player's forgotten password, run `goserver/academic-server reset-password <nickname>`
(add `-db` if the database isn't at the default path). It prints a new random password to send
them.

To point a game at your server, create `academic.ini` in the game folder (next to the game's exe):

```
server = https://your-server.example/
```

The client only allows plain `http://` for a server on the same machine. To ship a client that
uses your server without an ini file, build the DLL with
`-DDEFAULT_SERVER='"https://your-server.example/"'`.

## License

[MIT](LICENSE).
