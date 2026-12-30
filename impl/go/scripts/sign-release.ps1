# sign-release.ps1: PowerShell version of sign-release (same steps, same result).
#
#   impl/go/scripts/sign-release.ps1 r123
#
# Downloads ciabot-linux-amd64 and its .sha256 from release r123, checks the checksum,
# verifies the GitHub build provenance attestation (built by this repo's release workflow
# on main, in the run whose number is the tag), shows what it is about to sign and asks,
# signs with minisign, checks the signature against the committed public key
# (impl/go/deploy/minisign.pub) and uploads the .minisig.
#
# With $env:CIABOT_UPDATER_SSH set to a host running ciabot-updater (an SSH alias or user@host), it then
# prints when that host next looks for a release. $env:CIABOT_UPDATER_TIMER is the timer's name there
# (default: ciabot-updater.timer).
#
# Needs: gh (signed in, with write access to the repo) and minisign on PATH.
# The secret key path comes from $env:MINISIGN_SECRET_KEY (default: minisign's own default,
# ~/.minisign/minisign.key). Never commit the secret key or put it anywhere else.
#Requires -Version 7
param(
    [Parameter(Mandatory = $true)][string]$Tag
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$Repo = if ($env:CIABOT_REPO) { $env:CIABOT_REPO } else { 'nullposters/ciabot' }
$Asset = 'ciabot-linux-amd64'
$Workflow = "$Repo/.github/workflows/release.yml"

function Stop-Signing([string]$Message) {
    Write-Error "sign-release: $Message" -ErrorAction Continue
    exit 1
}

# Native commands don't throw on failure; check every exit code.
function Invoke-Checked([scriptblock]$Command) {
    & $Command
    if ($LASTEXITCODE -ne 0) { Stop-Signing "$Command failed (exit $LASTEXITCODE)" }
}

# Prints when the updater host next looks for a release. The release is signed by then, so a host
# that can't be asked is only worth a warning.
function Show-NextCheck {
    $target = $env:CIABOT_UPDATER_SSH
    $timer = if ($env:CIABOT_UPDATER_TIMER) { $env:CIABOT_UPDATER_TIMER } else { 'ciabot-updater.timer' }
    if (-not $target) {
        Write-Host 'Set CIABOT_UPDATER_SSH to see when the host next checks for releases.'
        return
    }
    if ($timer -notmatch '^[A-Za-z0-9@_.:-]+$') {
        Write-Warning "CIABOT_UPDATER_TIMER isn't a timer name: $timer"
        return
    }
    try {
        $line = "$(ssh -n -T -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=5 `
            -o ServerAliveInterval=5 -o ServerAliveCountMax=1 -- $target `
            "LC_ALL=C systemctl list-timers --all --no-legend --no-pager $timer")"
        if ($LASTEXITCODE -ne 0) { throw "ssh exited with $LASTEXITCODE" }
    }
    catch {
        Write-Warning "signed, but couldn't ask $target when it next checks: $_"
        return
    }
    # NEXT (day, date, time, zone), LEFT, LAST, ... NEXT is a dash while the updater runs.
    if ($line -cmatch '^\s*([A-Z][a-z]{2} [0-9-]+ [0-9:]+ \S+)\s+(.+?)\s+([A-Z][a-z]{2} [0-9]|-)') {
        Write-Host "Next updater check on ${target}: $($Matches[1]) (in $($Matches[2]))"
    }
    elseif ($line -match '^\s*-') {
        Write-Host "The updater on $target is checking right now, or its timer is stopped."
    }
    else {
        Write-Warning "signed, but $target has no $timer (set CIABOT_UPDATER_TIMER)"
    }
}

if ($Tag -notmatch '^r[1-9][0-9]*$') { Stop-Signing 'usage: sign-release.ps1 r<run number>   (e.g. r123)' }

$PubKey = Join-Path $PSScriptRoot '..' 'deploy' 'minisign.pub'
$SecKey = if ($env:MINISIGN_SECRET_KEY) { $env:MINISIGN_SECRET_KEY } else { Join-Path $HOME '.minisign' 'minisign.key' }

foreach ($cmd in 'gh', 'minisign') {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) { Stop-Signing "$cmd is not installed" }
}
if (-not (Test-Path -LiteralPath $PubKey)) { Stop-Signing "missing $PubKey" }
if ((Get-Content -Raw -LiteralPath $PubKey) -match 'PLACEHOLDER') {
    Stop-Signing 'impl/go/deploy/minisign.pub is still the placeholder; commit your public key first (see impl/go/deploy/PULL-DEPLOY.md)'
}
if (-not (Test-Path -LiteralPath $SecKey)) { Stop-Signing "no secret key at $SecKey (set MINISIGN_SECRET_KEY)" }

$existing = gh release view $Tag --repo $Repo --json assets --jq '.assets[].name'
if ($LASTEXITCODE -ne 0) { Stop-Signing "cannot read release $Tag" }
if (@($existing) -contains "$Asset.minisig") { Stop-Signing "$Tag already has $Asset.minisig" }

$work = Join-Path ([System.IO.Path]::GetTempPath()) ("sign-release-" + [System.Guid]::NewGuid())
New-Item -ItemType Directory -Path $work | Out-Null
Push-Location $work
try {
    Write-Host "Downloading $Asset from $Repo release $Tag"
    Invoke-Checked { gh release download $Tag --repo $Repo --pattern $Asset --pattern "$Asset.sha256" }

    $line = "$(Get-Content -LiteralPath "$Asset.sha256" -TotalCount 1)".Trim()
    if ($line -notmatch '^([0-9a-fA-F]{64})\s+\*?(\S+)$') { Stop-Signing "$Asset.sha256 is malformed" }
    $want, $name = $Matches[1], $Matches[2]
    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $Asset).Hash.ToLowerInvariant()
    if ($name -ne $Asset) { Stop-Signing "$Asset.sha256 is for '$name'" }
    if ($want.ToLowerInvariant() -ne $got) { Stop-Signing "checksum mismatch: $Asset.sha256 says $want, file is $got" }
    Write-Host "Checksum OK: $got"

    Write-Host 'Verifying the build provenance attestation'
    # Only release.yml runs on main count: a run from another branch could build anything.
    # For each matching attestation, print the workflow run that made it and its source commit.
    $attested = gh attestation verify $Asset --repo $Repo --signer-workflow $Workflow `
        --source-ref refs/heads/main --format json `
        --jq '.[].verificationResult.signature.certificate | [.runInvocationURI, .sourceRepositoryDigest] | @tsv'
    if ($LASTEXITCODE -ne 0) { Stop-Signing "the build provenance attestation doesn't verify" }

    # Bind the tag to the attested build: release.yml tags its release r<run number>, so the
    # run behind the attestation must have that run number. Otherwise an old attested binary
    # could be uploaded under a new, higher tag.
    $runsUrl = "https://github.com/$Repo/actions/runs/"
    $commit = $null
    $runs = @()
    foreach ($line in @($attested)) {
        $uri, $digest = "$line".Trim() -split '\s+', 2
        if (-not $uri.StartsWith($runsUrl, [System.StringComparison]::Ordinal)) { continue }
        $runId = $uri.Substring($runsUrl.Length).Split('/')[0]
        if ($runId -notmatch '^[0-9]+$') { continue }
        $runNumber = gh api "repos/$Repo/actions/runs/$runId" --jq '.run_number'
        if ($LASTEXITCODE -ne 0) { Stop-Signing "cannot look up workflow run $runId" }
        $runs += "r$runNumber"
        if ("r$runNumber" -ceq $Tag -and "$digest" -cmatch '^[0-9a-f]{40}$') {
            $commit = $digest
            break
        }
    }
    if (-not $commit) {
        $seen = if ($runs) { $runs -join ' ' } else { 'none' }
        Stop-Signing "$Asset in $Tag was not built by release.yml run $Tag (attested runs: $seen)"
    }
    Write-Host "Attested: built by release.yml run $Tag from commit $commit"

    # ciabot-updater only accepts a signature whose trusted comment is exactly this.
    $comment = "ciabot-release tag=$Tag file=$Asset sha256=$got"

    Write-Host ''
    Write-Host 'About to sign:'
    Write-Host "  release  $Tag"
    Write-Host "  file     $Asset"
    Write-Host "  sha256   $got"
    Write-Host "  commit   $commit (main)"
    Write-Host 'Once uploaded, every host running ciabot-updater deploys it.'
    $answer = Read-Host 'Sign and upload? [y/N]'
    if ($answer -notmatch '^[yY]$') { Stop-Signing 'not signed' }

    Invoke-Checked { minisign -S -s $SecKey -m $Asset -x "$Asset.minisig" -t $comment }
    minisign -V -p $PubKey -m $Asset -x "$Asset.minisig" | Out-Null
    if ($LASTEXITCODE -ne 0) { Stop-Signing "the signature doesn't verify with impl/go/deploy/minisign.pub: wrong secret key?" }

    Invoke-Checked { gh release upload $Tag "$Asset.minisig" --repo $Repo }
    Write-Host "Signed $Tag. Hosts pick it up on their next updater run."
    Show-NextCheck

    # The release page said "unsigned" until now. Hosts only look at the signature, so a failure
    # here doesn't undo anything: say so and leave the page as it is.
    $keyId = ((Get-Content -LiteralPath $PubKey -TotalCount 1) -split ' ')[-1]
    $fence = '```'
    $notes = @(
        "**Signed.** Built from $commit (``$Tag``). ``$Asset.minisig`` is the maintainer's signature (minisign key ``$keyId``): hosts running ciabot-updater deploy this release."
        ''
        'Verify the build provenance, the checksum and the signature:'
        ''
        "${fence}sh"
        "gh attestation verify $Asset --repo $Repo"
        "sha256sum -c $Asset.sha256"
        "minisign -V -p impl/go/deploy/minisign.pub -m $Asset"
        $fence
    ) -join "`n"
    gh release edit $Tag --repo $Repo --title "$Tag (signed)" --notes $notes | Out-Null
    if ($LASTEXITCODE -ne 0) {
        Write-Warning 'signed, but the release page still says unsigned (gh release edit failed)'
    }
}
finally {
    Pop-Location
    Remove-Item -Recurse -Force -LiteralPath $work
}
