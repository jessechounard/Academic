# Copies the server's daily database snapshots to this machine, fetching only ones not already here.
# Run it by hand or from Task Scheduler (see deploy.md). Uses Windows OpenSSH, so the key
# must be loaded in the Windows ssh-agent.
param(
    [Parameter(Mandatory)][string]$Server,              # e.g. root@your-vps (a name already in known_hosts)
    [string]$RemoteDir = "/opt/academic/data/backups",
    [string]$Dest = "$env:USERPROFILE\Documents\AcademicBackups",
    [int]$Keep = 90                                      # local snapshots to keep (0 = all)
)
$ErrorActionPreference = "Stop"
$ssh = "$env:SystemRoot\System32\OpenSSH\ssh.exe"
$scp = "$env:SystemRoot\System32\OpenSSH\scp.exe"

New-Item -ItemType Directory -Force $Dest | Out-Null
$log = Join-Path $Dest "pull.log"
function Say($msg) { "$(Get-Date -Format s)  $msg" | Tee-Object -FilePath $log -Append }

try {
    $remote = @(& $ssh -o BatchMode=yes $Server "ls -1 $RemoteDir" | Where-Object { $_ -match '^academic-\d{4}-\d{2}-\d{2}\.db$' })
    if ($LASTEXITCODE -ne 0) { throw "ssh exited with $LASTEXITCODE" }
    if ($remote.Count -eq 0) { throw "no snapshots found in $RemoteDir" }

    $fetched = 0
    foreach ($name in $remote) {
        $target = Join-Path $Dest $name
        if (Test-Path $target) { continue }
        & $scp -q -o BatchMode=yes "${Server}:$RemoteDir/$name" "$target.part"
        if ($LASTEXITCODE -ne 0) { throw "scp of $name exited with $LASTEXITCODE" }
        Move-Item "$target.part" $target
        $fetched++
    }

    if ($Keep -gt 0) {
        Get-ChildItem $Dest -Filter "academic-*.db" | Sort-Object Name -Descending |
            Select-Object -Skip $Keep | Remove-Item
    }
    Say "ok: fetched $fetched new, newest on server is $($remote | Sort-Object | Select-Object -Last 1)"
} catch {
    Say "FAILED: $_"
    exit 1
}
