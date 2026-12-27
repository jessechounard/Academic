# Deploying the Academic server

The server runs in Docker on a host where Caddy already owns ports 80/443 and terminates TLS.
It speaks plain HTTP on a private Docker network shared only with Caddy; nothing is published.

## Layout on the host

```
/opt/academic/
  Dockerfile, docker-compose.yml   (from deploy/)
  academic-server                  (Linux binary, built below)
  static/news.html, news.json      (from goserver/static/; edit news.json to post news)
  data/                            (SQLite database + request logs; owned by uid 10001; back up)
```

## Build the binary (on the dev machine)

```
cd goserver
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o ../deploy/academic-server .
```

## First install

1. Copy `deploy/` contents, the binary and `goserver/static/` to `/opt/academic/`.
2. `mkdir -p /opt/academic/data && chown 10001:10001 /opt/academic/data`
3. `docker network create academic-edge`
4. `cd /opt/academic && docker compose up -d --build`
5. Connect Caddy to the network without restarting it: `docker network connect academic-edge caddy-caddy-1`,
   and add `academic-edge` (external) to Caddy's compose file so it persists.
6. Back up the Caddyfile, append `Caddyfile.snippet`, then
   `caddy validate` and `caddy reload` inside the Caddy container.
7. Add the DNS A record for `academic.chounard.cloud`.

## Updating

Rebuild the binary, copy it over `/opt/academic/academic-server`, run
`chmod 755 academic-server` (a copy from Windows arrives without the executable bit, and the
container then fails to start), then `docker compose up -d --build` in `/opt/academic`. Only this
container restarts.

## Resetting a password

The game's Forgot Password isn't supported, so a player who can't log in needs a reset by hand.
This gives them a random password and prints it; it is safe while the server runs:

```
docker exec academic-server /app/academic-server reset-password -db /data/academic.db <nickname or email>
```

Send the player the new password and suggest they choose their own under Settings > Set Password.
Any device still logged in to that account is signed out.

## Backups

The server snapshots its database once per UTC day into `data/backups/academic-YYYY-MM-DD.db`
(`VACUUM INTO`, safe while it runs) and keeps the newest 14 (`-keep-backups`). It also deletes
request logs older than 30 days (`-log-days`). Each snapshot is a complete, standalone database.

Snapshots on the VPS don't survive losing the VPS, so copy them off it too. On a Windows machine:

```
powershell -File deploy\pull-backups.ps1 -Server root@your-vps
```

fetches any snapshots not already in `Documents\AcademicBackups` (keeping the newest 90) and
appends to `pull.log` there. To run it daily, catching up after the machine was off:

```
$a = New-ScheduledTaskAction -Execute powershell.exe -Argument '-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "<repo>\deploy\pull-backups.ps1" -Server root@your-vps'
$t = New-ScheduledTaskTrigger -Daily -At 9am
$s = New-ScheduledTaskSettingsSet -StartWhenAvailable
Register-ScheduledTask AcademicBackupPull -Action $a -Trigger $t -Settings $s
```

### Restoring

```
cd /opt/academic
docker compose stop
cp data/academic.db data/academic.db.before-restore
rm -f data/academic.db-wal data/academic.db-shm
cp data/backups/academic-YYYY-MM-DD.db data/academic.db
chown 10001:10001 data/academic.db
docker compose start
```

## Client config

The client DLL connects to `https://academic.chounard.cloud/` unless the game folder has an
`academic.ini` naming another server:

```
server = https://example.net/
```

A server run by someone else can also be built in: compile `client/academic.c` with
`-DDEFAULT_SERVER='"https://example.net/"'`.
