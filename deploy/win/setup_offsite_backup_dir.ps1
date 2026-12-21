# setup_offsite_backup_dir.ps1 - one-time (idempotent) Windows target for the
# Guangzhou offsite backup leg (see docs/REMAINING_SPLIT_HANDOFF_20261221.md section 11).
#
# Run as Administrator on the admin Windows box (10.77.0.2):
#   powershell -NoProfile -ExecutionPolicy Bypass -File setup_offsite_backup_dir.ps1 `
#       -WinRoot 'D:\backups\quant' -PushUser '57516' -PublicKeyPath 'C:\temp\win_backup_key.pub'
#
# What it does:
#   - creates incoming/latest/prev (no SMB share, never under the QMT install dir);
#   - removes NTFS inheritance and grants only SYSTEM, Administrators and the push
#     account; Users/Everyone cannot read the archive;
#   - optionally appends the dedicated Guangzhou push public key to the Windows
#     OpenSSH administrators_authorized_keys file (ACL stays SYSTEM+Administrators).
# It never touches sshd/firewall settings (enable_remote_admin.ps1 owns those) and
# never prints private key material.

param(
    [string]$WinRoot = 'D:\backups\quant',
    [string]$PushUser = '57516',
    [string]$PublicKeyPath = ''
)

$ErrorActionPreference = 'Stop'

function Test-IsAdmin {
    try {
        $id = [Security.Principal.WindowsIdentity]::GetCurrent()
        if ($null -eq $id) { return $false }
        $pr = New-Object Security.Principal.WindowsPrincipal($id)
        if ($null -eq $pr) { return $false }
        if ($pr.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { return $true }
    } catch { }
    try {
        $g = whoami /groups 2>$null | Select-String 'S-1-5-32-544'
        if ($g -match 'Enabled') { return $true }
    } catch { }
    return $false
}
if (-not (Test-IsAdmin)) {
    Write-Output 'OFFSITE_DIR_ABORT reason=administrator_required'
    exit 2
}

if ($WinRoot -notmatch '^[A-Za-z]:\\' -or $WinRoot -match '(?i)qmt') {
    Write-Output 'OFFSITE_DIR_ABORT reason=invalid_win_root (must be a drive path outside the QMT install dir)'
    exit 3
}

try {
    $user = Get-LocalUser -Name $PushUser -ErrorAction Stop
} catch {
    Write-Output ("OFFSITE_DIR_ABORT reason=push_user_not_found user=" + $PushUser)
    exit 4
}
$pushSid = $user.SID.Value
if (-not $pushSid) {
    Write-Output 'OFFSITE_DIR_ABORT reason=push_user_sid_missing'
    exit 5
}

$root = $WinRoot.TrimEnd('\')
$dirs = @($root, (Join-Path $root 'incoming'), (Join-Path $root 'latest'), (Join-Path $root 'prev'))
foreach ($d in $dirs) {
    if (-not (Test-Path -LiteralPath $d)) {
        New-Item -ItemType Directory -Path $d -Force | Out-Null
    }
    # Replace inherited ACL with explicit least privilege.
    icacls $d /inheritance:r /grant:r 'SYSTEM:(OI)(CI)F' /grant:r 'Administrators:(OI)(CI)F' /grant:r ("*" + $pushSid + ":(OI)(CI)F") | Out-Null
    if ($LASTEXITCODE -ne 0) {
        Write-Output ("OFFSITE_DIR_ABORT reason=icacls_failed path=" + $d)
        exit 6
    }
}

if ($PublicKeyPath -ne '') {
    if (-not (Test-Path -LiteralPath $PublicKeyPath)) {
        Write-Output 'OFFSITE_DIR_ABORT reason=public_key_file_missing'
        exit 7
    }
    $pub = (Get-Content -LiteralPath $PublicKeyPath -Raw -ErrorAction Stop).Trim()
    if ($pub -notmatch '^ssh-ed25519 [A-Za-z0-9+/=]+( .*)?$') {
        Write-Output 'OFFSITE_DIR_ABORT reason=public_key_invalid'
        exit 8
    }
    $sshDir = 'C:\ProgramData\ssh'
    $authFile = Join-Path $sshDir 'administrators_authorized_keys'
    if (-not (Test-Path -LiteralPath $sshDir)) {
        New-Item -ItemType Directory -Path $sshDir -Force | Out-Null
    }
    $existing = ''
    if (Test-Path -LiteralPath $authFile) {
        $existing = Get-Content -LiteralPath $authFile -Raw -ErrorAction SilentlyContinue
    }
    if ($existing -notlike "*$pub*") {
        Add-Content -LiteralPath $authFile -Value $pub -Encoding ascii
    }
    icacls $authFile /inheritance:r /grant 'SYSTEM:F' /grant 'Administrators:F' | Out-Null
}

Write-Output ("OFFSITE_DIR_OK root=" + $root + " push_user=" + $PushUser + " dirs=4")
