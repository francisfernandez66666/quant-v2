# setup_flow_collector.ps1 - write flow_collector.json + flow_collector_token (FLOW-INGEST-PUSH Stage 1).
#
# Boundaries:
#   1) token comes only from stdin (never argv/env/log); printed summary only has lengths/flags.
#   2) dry-run by default; -Apply writes config + token, backs up old config.
#   3) token ACL is tightened with icacls /inheritance:r to Administrators+SYSTEM+current user.
#   4) config still requires max_body_bytes=49152 and an https cloud_url (no credentials/query).
#
# Anchors (ASCII): FLOW_COLLECTOR_SETUP_RESULT=DRYRUN|OK|ABORT reason=ascii

param(
    [Parameter(Mandatory = $true)][string]$CloudUrl,
    [string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$ConfigPath = "",
    [string]$TokenFile = "",
    [string]$StateDir = "",
    [string]$TemplatePath = "",
    [string]$SourceCollector = "",
    [switch]$Apply
)

$ErrorActionPreference = "Stop"

function Info($m) { Write-Host "[INFO] $m" }
function Fail($m, $code) {
    Write-Host "[FAIL] $m"
    Write-Host ("FLOW_COLLECTOR_SETUP_RESULT=ABORT reason=" + $code)
    exit 2
}

if (-not $TemplatePath) { $TemplatePath = Join-Path $PSScriptRoot "flow_collector.template.json" }
if (-not (Test-Path $TemplatePath)) { Fail "template not found: $TemplatePath" "NO_TEMPLATE" }
if (-not $ConfigPath) { $ConfigPath = Join-Path $GatewayDir "flow_collector.json" }
if (-not $TokenFile) { $TokenFile = Join-Path $GatewayDir "flow_collector_token" }
if (-not $StateDir) { $StateDir = Join-Path $GatewayDir "collector_state" }

$u = $null
try { $u = [System.Uri]$CloudUrl } catch { Fail "cloud_url not a URI" "BAD_CLOUD_URL" }
if (-not $u -or $u.Scheme -ne "https" -or -not $u.Host) { Fail "cloud_url must be https://host" "BAD_CLOUD_URL" }
if ($u.UserInfo -or $u.Query -or $u.Fragment) { Fail "cloud_url must not carry credentials/query/fragment" "BAD_CLOUD_URL" }

$cfg = Get-Content -Raw -Encoding UTF8 -Path $TemplatePath | ConvertFrom-Json
if ([int]$cfg.max_body_bytes -ne 49152) { Fail "template max_body_bytes must be 49152" "BAD_TEMPLATE" }
$cfg.cloud_url = $CloudUrl.TrimEnd("/")
$cfg.token_file = $TokenFile
$cfg.state_dir = $StateDir

$collectorDst = Join-Path $GatewayDir "flow_collector.py"
if ($SourceCollector) {
    if (-not (Test-Path $SourceCollector)) { Fail "source collector absent: $SourceCollector" "NO_SOURCE_COLLECTOR" }
}

if (-not $Apply) {
    Info ("would write config=" + $ConfigPath + " token_file=" + $TokenFile + " state_dir=" + $StateDir)
    Info ("would tighten ACL on token_file via icacls /inheritance:r (Administrators+SYSTEM+current user)")
    Write-Host "FLOW_COLLECTOR_SETUP_RESULT=DRYRUN"
    exit 0
}

# Token only from stdin: never command line, env or transcript.
$Token = ([Console]::In.ReadToEnd() -replace "`r|`n", "").Trim()
if ($Token.Length -lt 16) { Fail "token from stdin too short (len=$($Token.Length))" "TOKEN_SHORT" }
if ($Token -eq "change-me" -or $Token -eq "__TOKEN__") { Fail "placeholder token refused" "TOKEN_PLACEHOLDER" }

if (-not (Test-Path $GatewayDir)) { Fail "gateway dir absent: $GatewayDir" "NO_GATEWAY_DIR" }
if (-not (Test-Path $StateDir)) { New-Item -ItemType Directory -Path $StateDir -Force | Out-Null }
if ($SourceCollector) {
    Copy-Item -Force $SourceCollector $collectorDst
    Info ("copied collector -> " + $collectorDst)
}
if (-not (Test-Path $collectorDst)) { Fail "flow_collector.py absent in gateway dir" "NO_COLLECTOR" }

$stamp = Get-Date -Format "yyyyMMddHHmmss"
if (Test-Path $ConfigPath) { Copy-Item -Force $ConfigPath ($ConfigPath + ".pre-flowcfg-" + $stamp) }
$json = $cfg | ConvertTo-Json -Depth 6
[System.IO.File]::WriteAllText($ConfigPath, $json, (New-Object System.Text.UTF8Encoding($false)))

$tokenDir = Split-Path -Parent $TokenFile
if ($tokenDir -and -not (Test-Path $tokenDir)) { New-Item -ItemType Directory -Path $tokenDir -Force | Out-Null }
[System.IO.File]::WriteAllText($TokenFile, $Token, (New-Object System.Text.ASCIIEncoding))
# Token ACL: only Administrators, SYSTEM and the running account may read it.
$sid = [System.Security.Principal.WindowsIdentity]::GetCurrent().User.Value
icacls $TokenFile /inheritance:r /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F" /grant "*${sid}:(F)" | Out-Null
icacls $ConfigPath /inheritance:r /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F" /grant "*${sid}:(F)" | Out-Null

$back = Get-Content -Raw -Encoding UTF8 -Path $ConfigPath | ConvertFrom-Json
if ([int]$back.max_body_bytes -ne 49152 -or $back.cloud_url -ne $cfg.cloud_url -or $back.token_file -ne $TokenFile) {
    Fail "config reread mismatch" "REREAD_MISMATCH"
}
$tokLen = (Get-Item $TokenFile).Length
if ($tokLen -lt 16) { Fail "written token too short" "TOKEN_WRITE_FAILED" }
Info ("config=" + $ConfigPath + " token_file=" + $TokenFile + " token_len=" + $tokLen + " acl=restricted")
Write-Host "FLOW_COLLECTOR_SETUP_RESULT=OK"
