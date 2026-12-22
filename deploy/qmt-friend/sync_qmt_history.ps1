# sync_qmt_history.ps1 - incremental market history sync admin datadir -> facai datadir.
#
# Scope (FACAI migration 2026-12-22 section 10):
#   * Copy ONLY whitelisted market subtrees (SH/SZ/BJ) under the QMT datadir.
#   * Never touch userdata, config, tokens or download queues.
#   * Newer-only incremental copy; occupied/failed files are skipped and the destination
#     is never deleted.
#   * Pure ASCII source. The default QMT folder name (Chinese) is built from char codes
#     so the script stays ASCII-only on any Windows code page.
# Anchors (ASCII):
#   HISTORY-SYNC RESULT=OK copied=... skipped=...
#   HISTORY-SYNC RESULT=SKIP copied=... skipped=... reason=...
param(
    [string]$SourceDataDir = "",
    [string]$TargetDataDir = "",
    [string]$Markets = "SH,SZ,BJ",
    [switch]$WhatIf
)

$ErrorActionPreference = "Stop"

# U+4E1C U+839E U+8BC1 U+5238 Q M T U+5B9E U+76D8 U+4EA4 U+6613 U+7AEF
$qmtDir = -join [char[]]@(0x4E1C, 0x839E, 0x8BC1, 0x5238, 0x51, 0x4D, 0x54, 0x5B9E, 0x76D8, 0x4EA4, 0x6613, 0x7AEF)
if (-not $SourceDataDir) { $SourceDataDir = "D:\" + $qmtDir + "\datadir" }
if (-not $TargetDataDir) { $TargetDataDir = "C:\" + $qmtDir + "\datadir" }

$allowed = @("SH", "SZ", "BJ")
$wanted = @()
foreach ($m in ($Markets -split ",")) {
    $t = $m.Trim().ToUpperInvariant()
    if (-not $t) { continue }
    if ($allowed -notcontains $t) {
        Write-Host ("HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 reason=bad_market market=" + $t)
        exit 2
    }
    if ($wanted -notcontains $t) { $wanted += $t }
}
if ($wanted.Count -eq 0) {
    Write-Host "HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 reason=no_markets"
    exit 2
}

Write-Host ("HISTORY-SYNC START source=" + $SourceDataDir + " target=" + $TargetDataDir + " markets=" + ($wanted -join ",") + " whatif=" + $(if ($WhatIf) { 1 } else { 0 }))
if (-not (Test-Path -LiteralPath $SourceDataDir)) {
    Write-Host "HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 reason=source_absent"
    exit 0
}

$copied = 0
$skipped = 0
$would = 0
$unchanged = 0
foreach ($mk in $wanted) {
    $srcRoot = Join-Path $SourceDataDir $mk
    if (-not (Test-Path -LiteralPath $srcRoot)) {
        Write-Host ("HISTORY-SYNC MARKET " + $mk + " source_absent=1")
        continue
    }
    $srcFull = (Resolve-Path -LiteralPath $srcRoot).Path
    if (-not $srcFull.EndsWith("\")) { $srcFull = $srcFull + "\" }
    $dstRoot = Join-Path $TargetDataDir $mk
    $files = @(Get-ChildItem -LiteralPath $srcFull -Recurse -File -ErrorAction SilentlyContinue)
    foreach ($f in $files) {
        $rel = $f.FullName.Substring($srcFull.Length)
        if (-not $rel) { continue }
        $dst = Join-Path $dstRoot $rel
        $need = $false
        if (-not (Test-Path -LiteralPath $dst)) {
            $need = $true
        } else {
            try {
                $cur = Get-Item -LiteralPath $dst -Force -ErrorAction Stop
                if ($f.LastWriteTimeUtc -gt $cur.LastWriteTimeUtc) { $need = $true }
                elseif ($f.LastWriteTimeUtc -eq $cur.LastWriteTimeUtc -and $f.Length -ne $cur.Length) { $need = $true }
            } catch {
                $need = $true
            }
        }
        if (-not $need) { $unchanged++; continue }
        if ($WhatIf) {
            Write-Host ("HISTORY-SYNC WOULD_COPY rel=" + $mk + "\" + $rel)
            $would++
            continue
        }
        try {
            $dstDir = Split-Path -Parent $dst
            if (-not (Test-Path -LiteralPath $dstDir)) {
                New-Item -ItemType Directory -Path $dstDir -Force | Out-Null
            }
            Copy-Item -LiteralPath $f.FullName -Destination $dst -Force -ErrorAction Stop
            $copied++
        } catch {
            $skipped++
            Write-Host ("HISTORY-SYNC SKIP_FILE rel=" + $mk + "\" + $rel + " reason=copy_failed")
        }
    }
}

if ($WhatIf) {
    Write-Host ("HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 would_copy=" + $would + " unchanged=" + $unchanged + " reason=whatif")
    exit 0
}
if ($copied -gt 0) {
    Write-Host ("HISTORY-SYNC RESULT=OK copied=" + $copied + " skipped=" + $skipped + " unchanged=" + $unchanged)
    exit 0
}
if ($skipped -gt 0) {
    Write-Host ("HISTORY-SYNC RESULT=SKIP copied=0 skipped=" + $skipped + " unchanged=" + $unchanged + " reason=all_skipped")
    exit 0
}
Write-Host ("HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 unchanged=" + $unchanged + " reason=up_to_date")
exit 0
