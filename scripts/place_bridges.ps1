# place_bridges.ps1 - copy new qmt_bridge.py to all candidate sandbox dirs (ASCII source, wildcard-safe)
# §FACAI-ISOLATION（2026-12-22）：-GatewayDir/-QmtRoot 参数化；缺省保持 admin 旧行为；
# 双实例环境必须显式传各自 QMT 根路径，不得用缺省值跑 facai。
param(
    [string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$QmtRoot = ""
)
$root = $QmtRoot
if (-not $root) { $root = (Get-Item 'C:\Program Files (x86)\*QMT*' | Select-Object -First 1).FullName }
$bridgeSrc = Join-Path $GatewayDir 'qmt_bridge.py'
Copy-Item $bridgeSrc (Join-Path $root 'python\qmt_bridge.py') -Force
$sp = Join-Path $root 'bin.x64\lib\site-packages'
if (Test-Path $sp) { Copy-Item $bridgeSrc $sp -Force; Write-Output 'copied to bin site-packages' } else { Write-Output ('site-packages absent: ' + $sp) }
Copy-Item (Join-Path $GatewayDir 'qmt_bridge_strategy.py') (Join-Path $root 'python\新建策略文件.py') -Force
"placed:"
Get-ChildItem (Join-Path $root 'python') -Filter 'qmt_bridge*' | Select-Object Name, Length, LastWriteTime | Format-Table -AutoSize | Out-String -Width 140
