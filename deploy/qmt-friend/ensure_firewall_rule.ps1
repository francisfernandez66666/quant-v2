# ensure_firewall_rule.ps1 -- restricted inbound rule for the gateway overlay port.
# Default mode is preview (DRYRUN). Only -Apply changes rules.
# Never disables firewall profiles and never removes rules other than our own rule name.
param(
    [Parameter(Mandatory=$true)][int]$Port,
    [string]$RuleName = "",
    [string]$RemoteAddress = "10.77.0.0/24",
    [switch]$Apply
)

$ErrorActionPreference = "Stop"

function Fail-Fw($reason, $step) {
    Write-Host ("FIREWALL_RESULT=ABORT reason=" + $reason + " step=" + $step)
    exit 2
}

function Test-IPv4Text([string]$s) {
    if ($s -notmatch '^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$') { return $false }
    $a = @()
    for ($i = 1; $i -le 4; $i++) {
        $v = [int]$Matches[$i]
        if ($v -lt 0 -or $v -gt 255) { return $false }
        $a += $v
    }
    if ($a[0] -eq 0 -and $a[1] -eq 0 -and $a[2] -eq 0 -and $a[3] -eq 0) { return $false }
    return $true
}

function Test-RemoteSpec([string]$spec) {
    if (-not $spec) { return $false }
    $low = $spec.Trim().ToLowerInvariant()
    if (-not $low) { return $false }
    if ($low -eq "any" -or $low.Contains("*")) { return $false }
    $items = $low -split ','
    $valid = 0
    foreach ($it in $items) {
        $one = $it.Trim()
        if (-not $one) { return $false }
        $parts = $one -split '/'
        if ($parts.Count -gt 2) { return $false }
        if (-not (Test-IPv4Text $parts[0])) { return $false }
        if ($parts.Count -eq 2) {
            if ($parts[1] -notmatch '^\d{1,2}$') { return $false }
            $prefix = [int]$parts[1]
            if ($prefix -lt 1 -or $prefix -gt 32) { return $false }
        }
        $valid++
    }
    return ($valid -ge 1)
}

function Convert-MaskToPrefix([string]$mask) {
    if (-not (Test-IPv4Text $mask)) { return $null }
    $bits = 0
    $seenZero = $false
    foreach ($part in ($mask -split '\.')) {
        $v = [int]$part
        for ($b = 7; $b -ge 0; $b--) {
            if (($v -band (1 -shl $b)) -ne 0) {
                if ($seenZero) { return $null }
                $bits++
            } else {
                $seenZero = $true
            }
        }
    }
    return $bits
}

function Normalize-RemoteList($raw) {
    $out = @()
    foreach ($x in @($raw)) {
        foreach ($piece in ([string]$x -split ',')) {
            $one = $piece.Trim().ToLowerInvariant()
            if (-not $one) { continue }
            if ($one -eq "any") { $out += "any"; continue }
            if ($one -match '^(.+)/(.+)$') {
                $ip = $Matches[1]
                $mask = $Matches[2]
                if ($mask -match '^\d{1,3}(\.\d{1,3}){3}$') {
                    $p = Convert-MaskToPrefix $mask
                    if ($null -eq $p) { $out += $one } else { $out += ($ip + "/" + $p) }
                } else {
                    $out += $one
                }
            } else {
                $out += $one
            }
        }
    }
    return (($out | Sort-Object) -join ',')
}

if ($Port -lt 1 -or $Port -gt 65535) { Fail-Fw "bad_port" 1 }
if (-not $RuleName) { $RuleName = "Quant-Gateway-" + $Port }
if (-not (Test-RemoteSpec $RemoteAddress)) { Fail-Fw "bad_remote" 1 }
$remoteNormIn = Normalize-RemoteList $RemoteAddress
if (-not $remoteNormIn -or $remoteNormIn -eq "any") { Fail-Fw "bad_remote" 1 }

function Get-OurRule {
    return @(Get-NetFirewallRule -DisplayName $RuleName -ErrorAction SilentlyContinue | Where-Object { $_.Direction -eq "Inbound" })
}

try {
    $rules = Get-OurRule
} catch {
    Fail-Fw "rule_query_failed" 2
}
$exists = ($rules.Count -gt 0)
$shapeOk = $false
if ($exists) {
    $r0 = $rules[0]
    try {
        $pf = Get-NetFirewallPortFilter -AssociatedNetFirewallRule $r0 -ErrorAction Stop
        $af = Get-NetFirewallAddressFilter -AssociatedNetFirewallRule $r0 -ErrorAction Stop
        $lp = @($pf.LocalPort | ForEach-Object { [string]$_ })
        $portMatch = ($lp -contains [string]$Port)
        $protoMatch = ([string]$pf.Protocol -eq "TCP")
        $actionMatch = ([string]$r0.Action -eq "Allow")
        $enabledMatch = ([string]$r0.Enabled -eq "True")
        $remoteActual = Normalize-RemoteList $af.RemoteAddress
        $shapeOk = ($portMatch -and $protoMatch -and $actionMatch -and $enabledMatch -and ($rules.Count -eq 1))
    } catch {
        $shapeOk = $false
    }
}

if (-not $Apply) {
    if ($exists) {
        Write-Host ("FIREWALL_ACTION would_update=1 rule=" + $RuleName + " port=" + $Port)
    } else {
        Write-Host ("FIREWALL_ACTION would_add=1 rule=" + $RuleName + " port=" + $Port)
    }
    Write-Host ("FIREWALL_RESULT=DRYRUN rule=" + $RuleName + " port=" + $Port + " remote=" + $RemoteAddress)
    exit 0
}

if ($exists -and $shapeOk) {
    $setOut = (& netsh advfirewall firewall set rule name="$RuleName" new remoteip=$RemoteAddress 2>&1) | Out-String
    if ($LASTEXITCODE -ne 0) { Fail-Fw "netsh_set_failed" 3 }
} else {
    if ($exists) {
        $delOut = (& netsh advfirewall firewall delete rule name="$RuleName" 2>&1) | Out-String
        if ($LASTEXITCODE -ne 0) { Fail-Fw "netsh_delete_failed" 3 }
    }
    $addOut = (& netsh advfirewall firewall add rule name="$RuleName" dir=in action=allow protocol=TCP localport=$Port remoteip=$RemoteAddress profile=any 2>&1) | Out-String
    if ($LASTEXITCODE -ne 0) { Fail-Fw "netsh_add_failed" 3 }
}

# Re-read and verify our rule exists, is enabled, listens on TCP/Port, and remote IP matches.
try {
    $check = @(Get-NetFirewallRule -DisplayName $RuleName -ErrorAction SilentlyContinue | Where-Object {
        $_.Direction -eq "Inbound" -and $_.Action -eq "Allow" -and $_.Enabled -eq "True"
    })
    if ($check.Count -lt 1) { Fail-Fw "reread_mismatch" 4 }
    $pf2 = Get-NetFirewallPortFilter -AssociatedNetFirewallRule $check[0] -ErrorAction Stop
    $af2 = Get-NetFirewallAddressFilter -AssociatedNetFirewallRule $check[0] -ErrorAction Stop
    $lp2 = @($pf2.LocalPort | ForEach-Object { [string]$_ })
    if ($lp2 -notcontains [string]$Port) { Fail-Fw "reread_mismatch" 4 }
    if ([string]$pf2.Protocol -ne "TCP") { Fail-Fw "reread_mismatch" 4 }
    $remoteNormOut = Normalize-RemoteList $af2.RemoteAddress
    if ($remoteNormOut -ne $remoteNormIn) { Fail-Fw "reread_mismatch" 4 }
} catch {
    Fail-Fw "reread_mismatch" 4
}

Write-Host ("FIREWALL_RESULT=OK rule=" + $RuleName + " port=" + $Port + " remote=" + $RemoteAddress)
exit 0
