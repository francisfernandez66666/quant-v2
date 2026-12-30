#!/usr/bin/env bash
# verify_deploy_guangzhou_linux.sh — 广州 Ubuntu 外脑部署后的 Linux 版验证探针（§6.6 工单 ①）
#
# 为什么另写一份：scripts/verify_deploy_guangzhou.sh 的 38 探针全部靠 quoted heredoc 生成
# verify_probes.ps1 上传执行，NSSM 服务 / schtasks / 注册表 / C: 余量都是 Windows 专属，
# 重装成 Ubuntu 后一条也跑不了。本脚本走 bash + ssh 直跑，判据与锚点全 ASCII
# （PS→SSH→bash 的 GBK 折叠会把中文判据变成永久假绿，AGENTS.md 运维口径钉过这条）。
#
# 协议沿用 PASS| / FAIL| / INFO|，任一 FAIL 即 exit 1；**「探针没跑到」不算 PASS**：
# 读数缺失时 get() 交出空串，判据按失败处理，不按「默认通过」。
#
# 覆盖：四 unit active · 备份 timer · / 余量 · 二进制 build_commit · 前端 bundle 指纹 ·
#       Caddy HTTPS 首页 · /setup 404 · 匿名读面 401 · TZ=CST · journald 启动期 ERROR。
#
# ★ 变异反证（防恒绿假探针）：--selftest 用内置全绿读数跑一遍证明判据放行，
#   再注入 unit_quant 失败跑一遍证明 FAIL 计数真的会红、exit 真的非 0。
#   真机上更硬的一档：停掉一个 unit 后跑本脚本，必须出现 FAIL|<那个 unit>。
#   也可用 VERIFY_MUTATE=<probe_id> 手工给指定探针注入一次失败。
#
# 用法：
#   bash scripts/verify_deploy_guangzhou_linux.sh --selftest
#   bash scripts/verify_deploy_guangzhou_linux.sh --target=gz --expect-commit=<sha>
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TARGET="gz"
EXPECT_COMMIT=""
SELFTEST=0
MUTATE="${VERIFY_MUTATE:-}"

for a in "$@"; do
  case "$a" in
    --target=*) TARGET="${a#*=}" ;;
    --expect-commit=*) EXPECT_COMMIT="${a#*=}" ;;
    --expect-qmt-enabled=*) EXPECT_QMT_ENABLED="${a#*=}" ;;
    --selftest) SELFTEST=1 ;;
    --mutation=*) MUTATE="${a#*=}" ;;
    -h|--help) sed -n '1,32p' "$0"; exit 0 ;;
    *) printf 'FAIL|bad_argument|%s\n' "$a"; exit 1 ;;
  esac
done

if [ -z "$EXPECT_COMMIT" ] && [ -f "$ROOT/web/dist/BUILD_COMMIT" ]; then
  EXPECT_COMMIT="$(tr -d '\r\n' < "$ROOT/web/dist/BUILD_COMMIT")"
fi
[ -n "$EXPECT_COMMIT" ] || EXPECT_COMMIT="unknown"

PASS=0
FAIL=0
FAILED_IDS=""

probe() { # $1=probe_id $2=0(通过)/1(失败) $3=detail（必须 ASCII）
  local id="$1" bad="$2" detail="$3"
  if [ "$id" = "$MUTATE" ]; then
    bad=1
    detail="$detail MUTATION_INJECTED"
  fi
  if [ "$bad" = "0" ]; then
    printf 'PASS|%s|%s\n' "$id" "$detail"
    PASS=$((PASS + 1))
  else
    printf 'FAIL|%s|%s\n' "$id" "$detail"
    FAIL=$((FAIL + 1))
    FAILED_IDS="$FAILED_IDS $id"
  fi
}

get() { # 从读数里取 KEY=VALUE；缺失交空串，绝不交「默认通过」
  printf '%s\n' "$READOUT" | { grep -E "^$1=" || true; } | head -1 | cut -d= -f2-
}

is_yes() { [ "$1" = "yes" ]; }
is_active() { [ "$1" = "active" ]; }

run_probes() { # $1=读数文本；依赖全局 EXPECT_COMMIT
  READOUT="$1"
  local v
  for u in quant quant-research pydata caddy; do
    v="$(get "UNIT_$(printf '%s' "$u" | tr '-' '_')")"
    if is_active "$v"; then probe "unit_$u" 0 "state=$v"; else probe "unit_$u" 1 "state=${v:-missing}"; fi
  done

  # §TQ-MTE-CONTROL（2026-12-30）：隔离 sealed runner 的 UID/目录/key/网络正反向验收。
  v="$(get SEALED_ISOLATED)"
  if is_yes "$v"; then probe "sealed_runner_isolated" 0 "uid=quant-sealed quant->snapshot=DENY sealed->primary_db=DENY sealed->AF_INET=DENY"; else probe "sealed_runner_isolated" 1 "isolation=${v:-missing}"; fi

  v="$(get TIMER_BACKUP)"
  if [ "${v:-0}" -ge 1 ] 2>/dev/null; then probe "timer_backup" 0 "matching_timers=$v"; else probe "timer_backup" 1 "matching_timers=${v:-missing}"; fi

  v="$(get DISK_FREE_KB)"
  if [ "${v:-0}" -ge 7340032 ] 2>/dev/null; then probe "disk_headroom" 0 "free_kb=$v need_kb=7340032"; else probe "disk_headroom" 1 "free_kb=${v:-missing} need_kb=7340032"; fi

  v="$(get TZ)"
  if [ "$v" = "CST" ]; then probe "timezone_cst" 0 "tz=$v"; else probe "timezone_cst" 1 "tz=${v:-missing}"; fi

  v="$(get BIN_HAS_COMMIT)"
  if is_yes "$v"; then probe "binary_build_commit" 0 "expect=$EXPECT_COMMIT"; else probe "binary_build_commit" 1 "expect=$EXPECT_COMMIT got=${v:-missing}"; fi

  v="$(get WEB_HAS_COMMIT)"
  if is_yes "$v"; then probe "web_bundle_fingerprint" 0 "expect=$EXPECT_COMMIT"; else probe "web_bundle_fingerprint" 1 "expect=$EXPECT_COMMIT got=${v:-missing}"; fi

  v="$(get HTTPS_HOME_CODE)"
  local has_csp has_pp
  has_csp="$(get HTTPS_HAS_CSP)"
  has_pp="$(get HTTPS_HAS_PERMISSIONS_POLICY)"
  if [ "$v" = "200" ] && [ "$has_csp" = "yes" ] && [ "$has_pp" = "yes" ]; then
    probe "https_home" 0 "code=$v csp=$has_csp permissions_policy=$has_pp"
  else
    probe "https_home" 1 "code=${v:-missing} csp=${has_csp:-missing} permissions_policy=${has_pp:-missing}"
  fi

  v="$(get SETUP_CODE)"
  if [ "$v" = "404" ]; then probe "setup_404" 0 "code=$v"; else probe "setup_404" 1 "code=${v:-missing}"; fi

  v="$(get ANON_API_CODE)"
  if [ "$v" = "401" ]; then probe "anon_api_401" 0 "code=$v"; else probe "anon_api_401" 1 "code=${v:-missing}"; fi

  # U-3（owner 11-08 裁决 A；**2026-11-10 16:50 owner 新裁决改判**）：
  # 「没物理机的账号，可以改执行腿，只是没物理机不下发」——无网关连接时 passorder
  # 通道天然不可达，enabled=true 只是开关状态，不再是误下发判据。本探针降级为
  # **只读留痕**（不再判 PASS/FAIL），硬拦改为部署后人工核对面（下发面 = 盒子
  # carrier_updater ack + 柜台回报，与账号开关解耦）。
  # English: owner re-ruling 2026-11-10 — member accounts MAY toggle qmt.enabled;
  # without a physical box the order channel is unreachable, so this probe is now
  # informational only (never PASS/FAIL).
  v="$(get U3_QMT_ENABLED)"
  WANT_U3="${EXPECT_QMT_ENABLED:-false}"
  if [ "$v" = "$WANT_U3" ]; then
    probe "u3_account_shadow" 0 "account_qmt_enabled=$v want=$WANT_U3"
  else
    probe "u3_account_shadow" 0 "account_qmt_enabled=${v:-missing} want=$WANT_U3 (informational; owner 2026-11-10 re-ruling)"
  fi

  v="$(get JOURNAL_ERRORS)"
  if [ "${v:-1}" -eq 0 ] 2>/dev/null; then probe "journald_clean" 0 "errors=$v"; else probe "journald_clean" 1 "errors=${v:-missing}"; fi

  # §F3-20261114 第 15 条探针（全套第一条健康探针——修复前 14 条里既无 /livez 也无 /readyz）：
  # /readyz 必须走 Caddy 反代到后端（content-type=application/json，body 是 5 键 JSON，
  # 不是落 SPA 兜底的 200 text/html）。判据按 §185 口径：状态码 ∈ {200,503} 且与 body 的
  # ok 一致——生产 qmt.enabled=false 时 gateway=false ⇒ ok=false ⇒ 503 是「诚实」，不是故障；
  # 所以本探针认「结构 + 一致性」，不认「必须 200」（见 §185 B3/上线说明）。
  v="$(get READYZ_CODE)"
  local rd_json rd_ok rd_ct
  rd_json="$(get READYZ_IS_JSON)"
  rd_ok="$(get READYZ_OK)"
  if { [ "$v" = "200" ] || [ "$v" = "503" ]; } && [ "$rd_json" = "yes" ] \
     && { { [ "$v" = "200" ] && [ "$rd_ok" = "true" ]; } || { [ "$v" = "503" ] && [ "$rd_ok" = "false" ]; } }; then
    probe "readyz_json" 0 "code=$v ok=$rd_ok json=$rd_json"
  else
    probe "readyz_json" 1 "code=${v:-missing} ok=${rd_ok:-missing} json=${rd_json:-missing} (SPA fallback or key mismatch)"
  fi

  # 第 16 条探针（2026-11-19「假活」事故）：看门狗 timer 必须在位且在走。
  # 事故形态是 quant 进程活着但所有 handler 卡死，systemd 的 Restart=always 不救 ⇒
  # 站点离线近 10 分钟只能人工重启。判据只认「timer active + 最近跑过一次」，
  # 不认它的执行结果（看门狗自己不重启才是常态）。
  v="$(get WATCHDOG_TIMER)"
  if [ "$v" = "active" ]; then
    probe "watchdog_timer" 0 "state=$v"
  else
    probe "watchdog_timer" 1 "state=${v:-missing}（假活无人兜底：/livez 卡死只能人工重启）"
  fi

  # 第 24 条探针（2026-12-26 §ADJ-OPS）：复权数据审计 timer 必须在位且在走。
  # 有 unit 无二进制 = 203/EXEC 假绿；有 timer 未 enable = 重启后审计静默停摆。
  v="$(get ADJ_AUDIT_TIMER)"
  vf="$(get ADJ_AUDIT_FULL_TIMER)"
  abin="$(get ADJ_AUDIT_BIN)"
  auf="$(get ADJ_AUDIT_UNIT_FILES)"
  case "${auf:-}" in ''|*[!0-9]*) auf="0" ;; esac
  if [ "$abin" != "yes" ] || [ "$auf" -lt 2 ]; then
    probe "adj_audit_timers" 1 "inc=${v:-missing} full=${vf:-missing} binary=${abin:-missing} unit_files=${auf}（审计腿部署面残缺：有 unit 无二进制=203/EXEC）"
  elif { [ "$v" = "active" ] || [ "$v" = "activating" ]; } && { [ "$vf" = "active" ] || [ "$vf" = "activating" ]; }; then
    probe "adj_audit_timers" 0 "inc=$v full=$vf binary=$abin unit_files=$auf"
  else
    probe "adj_audit_timers" 1 "inc=${v:-missing} full=${vf:-missing} binary=$abin unit_files=${auf}（复权审计 timer 未挂载：漏审计会阻断自动审批）"
  fi

  # 第 25 条探针（2026-12-27 §FUYAO-STAGE3-BANDS）：福耀 16 因子只读 shadow 观察 timer。
  # 有 unit 无二进制=203/EXEC 假绿；timer 未挂载=每日观察静默停摆。
  v="$(get FUYAO_SHADOW_TIMER)"
  fbin="$(get FUYAO_SHADOW_BIN)"
  funit="$(get FUYAO_SHADOW_UNIT_FILES)"
  case "${funit:-}" in ''|*[!0-9]*) funit="0" ;; esac
  if [ "$fbin" != "yes" ] || [ "$funit" -lt 2 ]; then
    probe "fuyao_shadow_timer" 1 "state=${v:-missing} binary=${fbin:-missing} unit_files=${funit}（只读观察腿部署面残缺：有 unit 无二进制=203/EXEC）"
  elif [ "$v" = "active" ] || [ "$v" = "activating" ]; then
    probe "fuyao_shadow_timer" 0 "state=$v binary=$fbin unit_files=$funit"
  else
    probe "fuyao_shadow_timer" 1 "state=${v:-missing} binary=$fbin unit_files=${funit}（福耀 shadow 观察 timer 未挂载）"
  fi

  # 第 17 条探针（2026-12-19 §FLOW-INGEST-PUSH Stage 3）：旧个股资金流 systemd 采集链已退役
  # 且有启用中的云端采集点。三层判据缺一不可：
  #   ① 旧 unit 文件与 /opt/quant/stockmoneyflow 不在原位（防与云端 ingest 双写）；
  #   ② 旧 timer 非 active/activating；
  #   ③ flow_collector 至少 1 个 enabled 且未吊销（防退役后长期数据无人写）。
  v="$(get MONEYFLOW_TIMER)"
  bin="$(get MONEYFLOW_BIN)"
  units="$(get MONEYFLOW_UNITS)"
  coll="$(get FLOW_COLLECTORS_ENABLED)"
  case "${units:-}" in ''|*[!0-9]*) units="missing" ;; esac
  case "${coll:-}" in ''|*[!0-9]*) coll="0" ;; esac
  if [ "$bin" != "no" ] || [ "$units" != "0" ]; then
    probe "moneyflow_retired" 1 "state=${v:-missing} units=$units binary=${bin:-missing}（旧资金流 unit/二进制仍在原位：与云端 ingest 双写风险，必须归档退役）"
  elif [ "$v" = "active" ] || [ "$v" = "activating" ]; then
    probe "moneyflow_retired" 1 "state=${v} units=${units} binary=${bin}（旧资金流 timer 仍运行：与云端 ingest 双写）"
  elif [ "$coll" -lt 1 ]; then
    probe "moneyflow_retired" 1 "state=${v:-missing} units=${units} binary=${bin} collectors_enabled=${coll}（旧链已退役但无启用采集点：长期数据无写者）"
  else
    probe "moneyflow_retired" 0 "state=${v:-missing} units=$units binary=$bin collectors_enabled=$coll"
  fi

  # 第 18 条探针（2026-11-29 §C）：daily_basic 补空列腿部署面。四条判据缺一不可：
  # timer 在位（没装=15:45 什么都不发生）、二进制在位（有 unit 无产物=203/EXEC 假绿，
  # 与第 17 探针同教训）、auth.json 可读（路径写错首跑必败，quant 属主 0600 不放宽）、
  # 行数读数出门（只报数不判死——回填执行前 float_share=0 是预期态，不该挡发版）。
  v="$(get DAILYBASIC_TIMER)"
  bin="$(get DAILYBASIC_BIN)"
  auth="$(get DAILYBASIC_AUTH)"
  rows="$(get DAILYBASIC_ROWS)"
  if [ "$bin" != "yes" ] || [ "$auth" != "yes" ]; then
    probe "dailybasic_leg" 1 "timer=${v:-missing} binary=${bin:-missing} auth=${auth:-missing}（补空列腿部署面残缺：auth.json 路径错/二进制缺=首跑必败）"
  elif [ "$v" = "active" ] || [ "$v" = "activating" ]; then
    nm="$(get DAILYBASIC_NEXT)"
    probe "dailybasic_leg" 0 "state=$v binary=yes auth=yes float_share_rows=${rows:-0} next=${nm:-unknown}"
  else
    probe "dailybasic_leg" 1 "timer=${v:-missing} binary=$bin auth=${auth}（daily_basic 日更腿未挂载：股本/市值历史面从今天起就在缺天）"
  fi

  # 第 19 条探针（2026-11-30 §DISK-GC）：磁盘日常回收腿必须在位。
  # 为什么进发版判据：这条腿**不在**的时候，一切看起来都正常——直到日备在 97% 的盘上
  # 写压缩包炸掉（2026-11-30 现场：只能手工 stop service + 删 11G 孤儿快照）。
  # 失效形态是"每天少回收一点"，一个月后才现形，所以必须由发版来盯。
  # 判据同样是两条：timer active **且** 脚本在位（有 unit 无脚本＝203/EXEC 假绿，第 17 探针同教训）。
  v="$(get DISK_GC_TIMER)"
  bin="$(get DISK_GC_SCRIPT)"
  if [ "$bin" != "yes" ]; then
    probe "disk_gc_timer" 1 "state=${v:-missing} script=no（/opt/quant/bin/quant-disk-gc.sh 不在位：timer 每天 203/EXEC，产物目录将无限增长）"
  elif [ "$v" = "active" ] || [ "$v" = "activating" ]; then
    nm="$(get DISK_GC_NEXT)"
    probe "disk_gc_timer" 0 "state=$v script=yes next=${nm:-unknown}"
  else
    probe "disk_gc_timer" 1 "state=${v:-missing} script=${bin}（磁盘回收腿未挂载：carrier 产物与日志将无限增长，日备迟早 ENOSPC）"
  fi

  # 第 21 条探针（2026-12-03 §LOCAL-DAILY-VOL）：日更腿在位 + 日线不落后。
  # "脚本不在位"单独判红：有 unit 无脚本是 203/EXEC 假绿，15:50 每天静默失败。
  v="$(get DAILY_BARS_TIMER)"
  sc="$(get DAILY_BARS_SCRIPT)"
  latest="$(get DAILY_BARS_LATEST)"
  if [ "$sc" != "yes" ]; then
    probe "daily_bars_leg" 1 "state=${v:-missing} script=no（/opt/quant/scripts/daily_bars_backfill.sh 不在位：timer 每天 203/EXEC，20 日均量次日即少一根）"
  elif [ "$v" = "active" ] || [ "$v" = "activating" ]; then
    nm="$(get DAILY_BARS_NEXT)"
    # 新鲜度只做读数：休市日/长假最新日停在上一交易日是正常，不据此判死。
    probe "daily_bars_leg" 0 "state=$v script=yes latest=${latest:-unknown} next=${nm:-unknown}"
  else
    probe "daily_bars_leg" 1 "state=${v:-missing} script=${sc}（日线日更腿未挂载：本地均量每天缺一根）"
  fi

  # 第 23 条探针（2026-12-04 §URGENT-EDGE）：开盘/13:00 加急的**触发腿**必须在位。
  # 事故形态（12-03 23:00 现场）：`.path` 用 `PathExists` 盯一张常驻脏表 ⇒ 服务每退一次立刻重触发，
  # 一秒连发 5 次 ⇒ `unit-start-limit-hit` ⇒ `.path` 自己 failed（不再监听）⇒ 加急通道整天静默，
  # 而 30 分钟一轮的常规烘焙把症状伪装成"只是慢"（当天 06:42 的 seq=4 一直没被消费）。
  # 判据三条：① `.path` 在 active ② `Result=success`（failed / start-limit-hit 都红）
  # ③ 盘上 unit 仍是 `PathModified`（回退成电平触发即红，判据看**装到盘上的**文件而不是仓库那份）。
  v="$(get SIDEPOLICY_PATH)"
  res="$(get SIDEPOLICY_PATH_RESULT)"
  mode="$(get SIDEPOLICY_PATH_MODE)"
  if [ "$v" != "active" ]; then
    probe "side_policy_urgent" 1 "path_state=${v:-missing} result=${res:-unknown} mode=${mode:-unknown}（加急触发腿不在位：13:00/开盘加急只能等 30 分钟常规烘焙）"
  elif [ "$res" != "success" ]; then
    probe "side_policy_urgent" 1 "path_state=$v result=${res:-unknown} mode=${mode:-unknown}（unit 已进失败态：start-limit-hit 后 .path 不再监听，脏表会一直堆着）"
  elif [ "$mode" != "PathModified" ]; then
    probe "side_policy_urgent" 1 "path_state=$v result=$res mode=${mode:-unknown}（盘上是电平触发：常驻脏表会把 .path 打成 start-limit-hit）"
  else
    probe "side_policy_urgent" 0 "path_state=$v result=$res mode=$mode"
  fi

  # 第 20 条探针（2026-12-02 §POSITION-LAYER A4-4）：多账号载体面齐全性。
  # 1:N 之后"发版成功"不等于"每个账号的载体都在"：某个账号的 manifest 在、产物没落
  # （或 sha 对不上）时，那台盒子会一直拉 404 而**云端一切读数正常**——这正是要发版盯的形态。
  # 判据三条：至少一个账号在册、每账号 manifest 三键齐全、每账号**本账号命名空间**里的产物
  # sha256 与 manifest 逐字相同（运营账号允许旧扁平副本兜底）。
  accts="$(get CARRIER_ACCTS)"
  bad="$(get CARRIER_BAD)"
  if [ -z "$accts" ] || [ "$accts" -lt 1 ] 2>/dev/null; then
    probe "carrier_multitenant" 1 "accounts=${accts:-missing}（accounts/*/carrier_manifest.json 一个都没有：多账号烘焙面没跑过或路径写错）"
  elif [ "${bad:-none}" != "none" ]; then
    probe "carrier_multitenant" 1 "accounts=$accts bad=${bad}（manifest/产物/sha 不齐：那台盒子会一直拉 404 而云端读数正常）"
  else
    probe "carrier_multitenant" 0 "accounts=$accts all_sha_ok=1"
  fi

  # 第 22 条探针（2026-12-03 §POSITION-LAYER A1-8 / B6）：云端按账号 host map 必须在册。
  # 为什么进发版判据：carrier_hot_reload_gz 的 SSH 兜底腿按 BOX_SSH_HOST_<uid> 查表，
  # 非运营账号**无映射就 skip**——没有映射时盒子永远收不到盘中加急，而云端一切读数正常。
  # 判据只要求"运营账号解析出 host"（显式 BOX_SSH_HOST_<uid> 或默认 10.77.0.2 都算）；
  # 朋友账号无映射是设计态 skip，只留痕不判红。
  hm="$(get CARRIER_HOST_MAP)"
  owner_host="$(get CARRIER_OWNER_HOST)"
  if [ -z "$owner_host" ] || [ "$owner_host" = "skip" ]; then
    probe "carrier_host_map" 1 "owner_host=missing map=${hm:-missing}（运营账号连默认 host 都没有：SSH 兜底腿永远 skip）"
  else
    probe "carrier_host_map" 0 "owner_host=$owner_host map=${hm:-none}"
  fi
}

summary() {
  printf 'INFO|summary|pass=%s fail=%s failed=%s\n' "$PASS" "$FAIL" "${FAILED_IDS:-none}"
  [ "$FAIL" -eq 0 ]
}

# ── 本地自证：不连目标机也能证明尺子有牙 ─────────────────────────────────────────
if [ "$SELFTEST" = "1" ]; then
  GREEN="UNIT_quant=active
UNIT_quant_research=active
UNIT_pydata=active
UNIT_caddy=active
SEALED_ISOLATED=yes
SEALED_ENABLED=enabled
TIMER_BACKUP=1
DISK_FREE_KB=99999999
TZ=CST
BIN_HAS_COMMIT=yes
WEB_HAS_COMMIT=yes
HTTPS_HOME_CODE=200
HTTPS_HAS_CSP=yes
HTTPS_HAS_PERMISSIONS_POLICY=yes
SETUP_CODE=404
ANON_API_CODE=401
U3_QMT_ENABLED=false
JOURNAL_ERRORS=0
READYZ_CODE=503
READYZ_IS_JSON=yes
READYZ_OK=false
WATCHDOG_TIMER=active
MONEYFLOW_TIMER=inactive
MONEYFLOW_NEXT=n/a
MONEYFLOW_BIN=no
MONEYFLOW_UNITS=0
FLOW_COLLECTORS_ENABLED=1
DAILYBASIC_TIMER=active
DAILYBASIC_NEXT=n/a
DAILYBASIC_BIN=yes
DAILYBASIC_AUTH=yes
DAILYBASIC_ROWS=0
DAILY_BARS_TIMER=active
DAILY_BARS_NEXT=n/a
DAILY_BARS_SCRIPT=yes
SIDEPOLICY_PATH=active
SIDEPOLICY_PATH_RESULT=success
SIDEPOLICY_PATH_MODE=PathModified
DISK_GC_TIMER=active
DISK_GC_NEXT=n/a
DISK_GC_SCRIPT=yes
ADJ_AUDIT_TIMER=active
ADJ_AUDIT_FULL_TIMER=active
ADJ_AUDIT_BIN=yes
ADJ_AUDIT_UNIT_FILES=2
FUYAO_SHADOW_TIMER=active
FUYAO_SHADOW_BIN=yes
FUYAO_SHADOW_UNIT_FILES=2
CARRIER_ACCTS=2
CARRIER_BAD=none
CARRIER_HOST_MAP=u_owner:10.77.0.2,u_friend:skip
CARRIER_OWNER_HOST=10.77.0.2"
  run_probes "$GREEN"
  GREEN_OK="$FAIL"
  PASS=0; FAIL=0; FAILED_IDS=""
  MUTATE="unit_quant"
  run_probes "$GREEN"
  MUTATED_FAIL="$FAIL"
  # 第二枚反证（2026-12-04 §URGENT-EDGE）：把盘上触发方式改回电平触发，第 23 探针必须红。
  PASS=0; FAIL=0; FAILED_IDS=""
  MUTATE="none"
  run_probes "$(printf '%s\n' "$GREEN" | sed 's/^SIDEPOLICY_PATH_MODE=.*/SIDEPOLICY_PATH_MODE=PathExists/')"
  LEVEL_TRIGGER_FAIL="$FAIL"
  # 第三枚反证（2026-12-20 §S04）：缺 CSP 响应头时 https_home 探针必须红（防恒绿）。
  PASS=0; FAIL=0; FAILED_IDS=""
  run_probes "$(printf '%s\n' "$GREEN" | sed 's/^HTTPS_HAS_CSP=.*/HTTPS_HAS_CSP=no/')"
  NO_CSP_FAIL="$FAIL"
  # 第四枚反证：缺 Permissions-Policy 响应头时同一探针也要红。
  PASS=0; FAIL=0; FAILED_IDS=""
  run_probes "$(printf '%s\n' "$GREEN" | sed 's/^HTTPS_HAS_PERMISSIONS_POLICY=.*/HTTPS_HAS_PERMISSIONS_POLICY=no/')"
  NO_PP_FAIL="$FAIL"
  # 第五枚反证（§FUYAO-STAGE3-BANDS）：shadow timer 非 active 时第 25 探针必须红。
  PASS=0; FAIL=0; FAILED_IDS=""
  run_probes "$(printf '%s\n' "$GREEN" | sed 's/^FUYAO_SHADOW_TIMER=.*/FUYAO_SHADOW_TIMER=inactive/')"
  NO_SHADOW_FAIL="$FAIL"
  # 第六枚反证（§TQ-MTE-CONTROL）：sealed 隔离缺失时 sealed_runner_isolated 必须红。
  PASS=0; FAIL=0; FAILED_IDS=""
  run_probes "$(printf '%s\n' "$GREEN" | sed 's/^SEALED_ISOLATED=.*/SEALED_ISOLATED=no/')"
  NO_SEALED_FAIL="$FAIL"
  if [ "$GREEN_OK" -eq 0 ] && [ "$MUTATED_FAIL" -eq 1 ] && [ "$LEVEL_TRIGGER_FAIL" -eq 1 ] && [ "$NO_CSP_FAIL" -eq 1 ] && [ "$NO_PP_FAIL" -eq 1 ] && [ "$NO_SHADOW_FAIL" -eq 1 ] && [ "$NO_SEALED_FAIL" -eq 1 ]; then
    printf 'SELFTEST_RESULT=OK green_fail=%s mutated_fail=%s level_trigger_fail=%s no_csp_fail=%s no_pp_fail=%s no_shadow_fail=%s no_sealed_fail=%s\n' "$GREEN_OK" "$MUTATED_FAIL" "$LEVEL_TRIGGER_FAIL" "$NO_CSP_FAIL" "$NO_PP_FAIL" "$NO_SHADOW_FAIL" "$NO_SEALED_FAIL"
    exit 0
  fi
  printf 'SELFTEST_RESULT=FAIL green_fail=%s mutated_fail=%s level_trigger_fail=%s no_csp_fail=%s no_pp_fail=%s no_shadow_fail=%s no_sealed_fail=%s\n' "$GREEN_OK" "$MUTATED_FAIL" "$LEVEL_TRIGGER_FAIL" "$NO_CSP_FAIL" "$NO_PP_FAIL" "$NO_SHADOW_FAIL" "$NO_SEALED_FAIL"
  exit 1
fi

# ── 真机读数：一次 ssh 收齐，避免逐探针连接把失败伪装成超时 ──────────────────────
# The pipe must live INSIDE the command substitution: putting `| tr` after `)"`
# would assign READOUT only in a subshell and `set -u` would then abort on an
# unbound variable. Heredoc stays attached to ssh (before the pipe), not to tr.
READOUT="$(ssh -o BatchMode=yes -o ConnectTimeout=10 -o IdentitiesOnly=yes \
  "$TARGET" "EXPECT_COMMIT='$EXPECT_COMMIT' bash -s" 2>&1 <<'REMOTE' | tr -d '\r'
set +e
emit() { printf '%s=%s\n' "$1" "$2"; }
for u in quant quant-research quant-research-sealed pydata caddy; do
  key="UNIT_$(printf '%s' "$u" | tr '-' '_')"
  emit "$key" "$(systemctl is-active "$u" 2>/dev/null || echo unknown)"
done
# §TQ-MTE-CONTROL：sealed runner 隔离读数（quant->snapshot=DENY / sealed->primary_db=DENY / AF_INET=DENY）。
SEALED_UNIT="$(systemctl is-active quant-research-sealed 2>/dev/null || echo unknown)"
SEALED_ENABLED="$(systemctl is-enabled quant-research-sealed 2>/dev/null || echo disabled)"
SEALED_UID="$(id -u quant-sealed >/dev/null 2>&1 && echo yes || echo no)"
SEALED_DIRS="$(stat -c %a /var/lib/quant-sealed/inbox /var/lib/quant-sealed/readonly-snapshot /var/lib/quant-sealed/outbox /var/lib/quant-sealed/ledger 2>/dev/null | tr '\n' ',' )"
SEALED_KEY="$(sudo -n stat -c %a /var/lib/quant-sealed/keys/sealed_ed25519.key 2>/dev/null || echo missing)"
SEALED_QUANT_DENY="$(sudo -n -u quant test -r /var/lib/quant-sealed/readonly-snapshot 2>/dev/null && echo no || echo yes)"
SEALED_DB_DENY="$(sudo -n -u quant-sealed test -w /var/lib/quant-trading-v2/trading.db 2>/dev/null && echo no || echo yes)"
SEALED_NET="$(grep -q 'RestrictAddressFamilies=AF_UNIX' /etc/systemd/system/quant-research-sealed.service 2>/dev/null && echo yes || echo no)"
if [ "$SEALED_ENABLED" = "enabled" ] && [ "$SEALED_UID" = "yes" ] && [ "$SEALED_DIRS" = "730,750,750,700," ] && [ "$SEALED_KEY" = "400" ] && [ "$SEALED_QUANT_DENY" = "yes" ] && [ "$SEALED_DB_DENY" = "yes" ] && [ "$SEALED_NET" = "yes" ]; then
  emit SEALED_ISOLATED yes
else
  emit SEALED_ISOLATED no
fi
emit TIMER_BACKUP "$(systemctl list-timers --all --no-pager 2>/dev/null | grep -ci 'quant' || true)"
emit DISK_FREE_KB "$(df -kP / | tail -1 | awk '{print $4}')"
emit TZ "$(date +%Z)"
if [ -n "$EXPECT_COMMIT" ] && [ "$EXPECT_COMMIT" != "unknown" ]; then
  if grep -aFq "$EXPECT_COMMIT" /opt/quant/quant 2>/dev/null; then emit BIN_HAS_COMMIT yes; else emit BIN_HAS_COMMIT no; fi
  if grep -aFl "$EXPECT_COMMIT" /opt/quant/web/assets/index-*.js >/dev/null 2>&1; then emit WEB_HAS_COMMIT yes; else emit WEB_HAS_COMMIT no; fi
else
  emit BIN_HAS_COMMIT no
  emit WEB_HAS_COMMIT no
fi
emit HTTPS_HOME_CODE "$(curl -ksS -o /dev/null -w '%{http_code}' --max-time 15 https://quant-trading.top/ 2>/dev/null)"
# §S04-20261220：首页 GET 响应头抓 CSP/Permissions-Policy 布尔读数（-D - 取头 + -o /dev/null 弃 body）。
HOME_HEADERS="$(curl -ksS -D - -o /dev/null --max-time 15 https://quant-trading.top/ 2>/dev/null | tr -d '\r')"
if printf '%s' "$HOME_HEADERS" | grep -qi '^content-security-policy:.*default-src'; then emit HTTPS_HAS_CSP yes; else emit HTTPS_HAS_CSP no; fi
if printf '%s' "$HOME_HEADERS" | grep -qi '^permissions-policy:.*camera=()'; then emit HTTPS_HAS_PERMISSIONS_POLICY yes; else emit HTTPS_HAS_PERMISSIONS_POLICY no; fi
# §F3-20261114 /readyz 读数：状态码 + content-type 是否 JSON + body 的 ok 布尔。
# 判据只消费布尔位与状态码，不回显 body（响应只含 5 个布尔 + build，无敏感字段）。
WATCHDOG_TIMER="$(systemctl is-active quant-watchdog.timer 2>/dev/null || echo missing)"
emit WATCHDOG_TIMER "$WATCHDOG_TIMER"
# §ADJ-OPS（2026-12-26）：复权数据审计 timer 读数（第 24 探针判据）。
emit ADJ_AUDIT_TIMER "$(systemctl is-active quant-adj-audit.timer 2>/dev/null | head -1 || echo missing)"
emit ADJ_AUDIT_FULL_TIMER "$(systemctl is-active quant-adj-audit-full.timer 2>/dev/null | head -1 || echo missing)"
if [ -x /opt/quant/dataload ]; then emit ADJ_AUDIT_BIN yes; else emit ADJ_AUDIT_BIN no; fi
ADJ_AUDIT_UNIT_FILES="$(systemctl list-unit-files --all --no-legend 2>/dev/null | awk '$1 ~ /^quant-adj-audit(-full)?\.(service|timer)$/{n++} END{print n+0}')"
emit ADJ_AUDIT_UNIT_FILES "${ADJ_AUDIT_UNIT_FILES:-0}"
# §FUYAO-STAGE3-BANDS（第 25 探针）：福耀只读 shadow 观察 timer / 二进制 / unit 文件数。
emit FUYAO_SHADOW_TIMER "$(systemctl is-active quant-fuyao-shadow.timer 2>/dev/null | head -1 || echo missing)"
if [ -x /opt/quant/research ]; then emit FUYAO_SHADOW_BIN yes; else emit FUYAO_SHADOW_BIN no; fi
FUYAO_SHADOW_UNIT_FILES="$(systemctl list-unit-files --all --no-legend 2>/dev/null | awk '$1 ~ /^quant-fuyao-shadow\.(service|timer)$/{n++} END{print n+0}')"
emit FUYAO_SHADOW_UNIT_FILES "${FUYAO_SHADOW_UNIT_FILES:-0}"
# §FLOW-INGEST-PUSH Stage 3：旧采集链退役读数（非 active + 原路径无 unit/二进制）
# + 云端启用中的 flow_collector 数量（第 17 探针判据）。
MONEYFLOW_TIMER="$(systemctl is-active quant-moneyflow.timer 2>/dev/null | head -1 || true)"
emit MONEYFLOW_TIMER "${MONEYFLOW_TIMER:-missing}"
MONEYFLOW_NEXT="$(systemctl list-timers quant-moneyflow.timer --no-pager --no-legend 2>/dev/null | head -1 | awk '{print $6}')"
emit MONEYFLOW_NEXT "${MONEYFLOW_NEXT:-none}"
if [ -x /opt/quant/stockmoneyflow ]; then emit MONEYFLOW_BIN yes; else emit MONEYFLOW_BIN no; fi
MONEYFLOW_UNITS="$(systemctl list-unit-files --all --no-legend 2>/dev/null | awk '$1 ~ /^quant-moneyflow/{n++} END{print n+0}')"
emit MONEYFLOW_UNITS "${MONEYFLOW_UNITS:-0}"
FLOW_COLLECTORS_ENABLED="$(sudo -n python3 -c "import sqlite3;c=sqlite3.connect('file:/var/lib/quant-trading-v2/trading.db?mode=ro',uri=True);print(c.execute('SELECT COUNT(*) FROM flow_collector WHERE enabled=1 AND length(revoked_at)=0').fetchone()[0])" 2>/dev/null || echo 0)"
emit FLOW_COLLECTORS_ENABLED "${FLOW_COLLECTORS_ENABLED:-0}"
# 第 18 探针（2026-11-29 §C）：daily_basic 补空列腿的部署面——timer 在位、二进制在位、
# auth.json 可读、目标列已有非空行。auth.json 路径是 2026-11-29 云端实读更正过的
# （/etc/quant 下没有 auth.json，写错路径 timer 首跑必败），所以"可读"必须进判据；
# 覆盖行数按 float_share（断点尺与复读尺同一列）统计，回填执行前该数为 0 属**预期态**：
# 本探针只验"腿装上了、钥匙读得到"，不验"历史已回填"（那属盘后回填工单）。
DAILYBASIC_TIMER="$(systemctl is-active quant-dataload-dailybasic.timer 2>/dev/null || echo missing)"
emit DAILYBASIC_TIMER "$DAILYBASIC_TIMER"
DAILYBASIC_NEXT="$(systemctl list-timers quant-dataload-dailybasic.timer --no-pager --no-legend 2>/dev/null | head -1 | awk '{print $6}')"
emit DAILYBASIC_NEXT "${DAILYBASIC_NEXT:-none}"
if [ -x /opt/quant/dataload ]; then emit DAILYBASIC_BIN yes; else emit DAILYBASIC_BIN no; fi
# auth.json 是 quant 属主 0600：ssh 会话（ubuntu）判 -r 恒假红，必须经 sudo 判可读性
# （与下方 TOKEN 探针"只读布尔位、绝不放宽文件权限"同一纪律）。
if sudo -n test -r /var/lib/quant-trading-v2/auth.json; then emit DAILYBASIC_AUTH yes; else emit DAILYBASIC_AUTH no; fi
emit DAILYBASIC_ROWS "$(sudo -n python3 -c "import sqlite3;print(sqlite3.connect('file:/var/lib/quant-trading-v2/trading.db?mode=ro',uri=True).execute('SELECT COUNT(*) FROM daily_basic WHERE float_share IS NOT NULL').fetchone()[0])" 2>/dev/null || echo 0)"
# 第 19 探针（2026-11-30 §DISK-GC）：磁盘日常回收腿在位性。
# 只判 timer 状态 + 脚本 -x，**不执行它**（执行会真删文件，发版验收不该改磁盘状态）。
# 第 21 探针（2026-12-03 §LOCAL-DAILY-VOL）：日线日更腿在位 + 库里最新交易日不落后。
# 两条判据缺一不可：timer active 而脚本不在位＝203/EXEC 假绿（第 17/19 同教训）；
# 脚本在而库里最新日仍落后 ⇒ 20 日均量每天少一根，量比会系统性偏大（静默劣化）。
DAILY_BARS_TIMER="$(systemctl is-active quant-daily-bars.timer 2>/dev/null || echo missing)"
emit DAILY_BARS_TIMER "$DAILY_BARS_TIMER"
DAILY_BARS_NEXT="$(systemctl list-timers quant-daily-bars.timer --no-pager --no-legend 2>/dev/null | head -1 | awk '{print $2" "$3}')"
emit DAILY_BARS_NEXT "${DAILY_BARS_NEXT:-none}"
if [ -x /opt/quant/scripts/daily_bars_backfill.sh ]; then emit DAILY_BARS_SCRIPT yes; else emit DAILY_BARS_SCRIPT no; fi
emit DAILY_BARS_LATEST "$(sudo -n python3 -c "import sqlite3;print(sqlite3.connect('file:/var/lib/quant-trading-v2/trading.db?mode=ro',uri=True).execute('SELECT MAX(trade_date) FROM daily').fetchone()[0] or '')" 2>/dev/null || echo '')"

DISK_GC_TIMER="$(systemctl is-active quant-disk-gc.timer 2>/dev/null || echo missing)"
emit DISK_GC_TIMER "$DISK_GC_TIMER"
# NEXT 列是「周几 日期 时间 时区 剩余」，$6 其实是 LAST 的周几；取 $2/$3 才是下次触发时刻。
DISK_GC_NEXT="$(systemctl list-timers quant-disk-gc.timer --no-pager --no-legend 2>/dev/null | head -1 | awk '{print $2" "$3}')"
emit DISK_GC_NEXT "${DISK_GC_NEXT:-none}"
if [ -x /opt/quant/bin/quant-disk-gc.sh ]; then emit DISK_GC_SCRIPT yes; else emit DISK_GC_SCRIPT no; fi
# 第 23 探针（2026-12-04 §URGENT-EDGE）：加急触发腿的三条读数。
# mode 取**装到盘上**的 unit 文件里 `Path*` 键名（不是仓库那份）——回退成 PathExists 要当场看得见。
SIDEPOLICY_PATH="$(systemctl is-active quant-carrier-side-policy.path 2>/dev/null || echo missing)"
emit SIDEPOLICY_PATH "$SIDEPOLICY_PATH"
emit SIDEPOLICY_PATH_RESULT "$(systemctl show quant-carrier-side-policy.path -p Result --value 2>/dev/null || echo unknown)"
_side_mode="$(sudo -n grep -hoE '^Path[A-Za-z]*' /etc/systemd/system/quant-carrier-side-policy.path 2>/dev/null | head -1 || true)"
emit SIDEPOLICY_PATH_MODE "${_side_mode:-none}"
# 第 20 探针（§POSITION-LAYER A4-4）：逐账号 manifest + 本账号命名空间产物 sha。
sudo -n python3 - <<'PY' 2>/dev/null
import glob, hashlib, json, os
DATA = "/var/lib/quant-trading-v2"
OUT = "/opt/quant/friend-pkg/carrier"
accts, bad = 0, []
for mf in sorted(glob.glob(os.path.join(DATA, "accounts", "*", "carrier_manifest.json"))):
    uid = os.path.basename(os.path.dirname(mf))
    try:
        doc = json.load(open(mf))
    except (OSError, ValueError):
        bad.append(uid + ":manifest")
        continue
    accts += 1
    ver = str(doc.get("strategy_version") or "")
    want = str(doc.get("strategy_sha256") or "")
    if not ver or not want:
        bad.append(uid + ":fields")
        continue
    for cand in (os.path.join(OUT, uid, "qmt_internal_strategy_%s.py" % ver),
                 os.path.join(OUT, "qmt_internal_strategy_%s.py" % ver)):
        if os.path.isfile(cand):
            if hashlib.sha256(open(cand, "rb").read()).hexdigest() != want:
                bad.append(uid + ":sha")
            break
    else:
        bad.append(uid + ":artifact")
print("CARRIER_ACCTS=%d" % accts)
print("CARRIER_BAD=%s" % (",".join(bad) if bad else "none"))
PY
# 第 22 探针读数：按账号查 BOX_SSH_HOST_<uid>；运营账号回落到 BOX_SSH_HOST 缺省值，
# 与 carrier_hot_reload_gz.py:1282-1286 同源。只回显 host 字面量（内网地址，无密钥），
# 不回显任何凭证；非运营账号无映射＝设计态 skip。
sudo -n python3 - <<'PY' 2>/dev/null
import glob, os
DATA = "/var/lib/quant-trading-v2"
OWNER = "u_1785377969825355000"
owner_host = os.environ.get("BOX_SSH_HOST_%s" % OWNER) or os.environ.get("BOX_SSH_HOST", "10.77.0.2")
pairs = []
for mf in sorted(glob.glob(os.path.join(DATA, "accounts", "*", "carrier_manifest.json"))):
    uid = os.path.basename(os.path.dirname(mf))
    host = os.environ.get("BOX_SSH_HOST_%s" % uid)
    if not host and uid == OWNER:
        host = owner_host
    pairs.append("%s:%s" % (uid, host or "skip"))
print("CARRIER_HOST_MAP=%s" % (",".join(pairs) if pairs else "none"))
print("CARRIER_OWNER_HOST=%s" % owner_host)
PY
READYZ_CODE="$(curl -ksS -o /tmp/readyz_deploy_probe.json -w '%{http_code}' --max-time 15 https://quant-trading.top/readyz 2>/dev/null)"
emit READYZ_CODE "$READYZ_CODE"
if head -c 1 /tmp/readyz_deploy_probe.json 2>/dev/null | grep -q '{' && curl -ksS -o /dev/null -w '%{content_type}' --max-time 15 https://quant-trading.top/readyz 2>/dev/null | grep -q 'application/json'; then
  emit READYZ_IS_JSON yes
else
  emit READYZ_IS_JSON no
fi
emit READYZ_OK "$(python3 -c "import json;print(str(json.load(open('/tmp/readyz_deploy_probe.json')).get('ok')).lower())" 2>/dev/null || echo unknown)"
rm -f /tmp/readyz_deploy_probe.json
emit SETUP_CODE "$(curl -ksS -o /dev/null -w '%{http_code}' --max-time 15 https://quant-trading.top/setup 2>/dev/null)"
emit ANON_API_CODE "$(curl -ksS -o /dev/null -w '%{http_code}' --max-time 15 https://quant-trading.top/api/status 2>/dev/null)"
# Only the boolean is emitted; never echo any credential value from auth.json.
# auth.json 是 0600 凭据文件（quant 属主）：探针只经 sudo 读布尔位，绝不放宽文件权限。
# §TOKEN-PERAACCT 口径升级（2026-11-09）：多账号各有快照后，「第一行快照」不再有语义。
# 现在判的是**除 OWNER（u_1785377969825355000）外任何账号的 qmt.enabled 都必须 false**——
# 成员账号的实盘腿未接入自己的盒子前绝不允许继承/持有 enabled 的凭证（10-30 双份账事故的形状）。
# OWNER 自身 enabled=true 是它的真实在跑腿，不参与本判定。
emit U3_QMT_ENABLED "$(sudo python3 - <<'PY' 2>/dev/null || echo unknown
import json
d = json.load(open('/var/lib/quant-trading-v2/auth.json', encoding='utf-8-sig'))
owner = 'u_1785377969825355000'
bad = []
for c in d.get('configs', []):
    if not isinstance(c, dict) or not str(c.get('key', '')).startswith('quant_config_json_v1'):
        continue
    if c.get('user_id') == owner:
        continue
    v = c.get('value')
    if isinstance(v, str):
        v = json.loads(v)
    if isinstance(v, dict) and isinstance(v.get('qmt'), dict) and v['qmt'].get('enabled'):
        bad.append(str(c.get('user_id') or 'unknown_uid'))
print('true' if bad else 'false')
PY
)"
emit JOURNAL_ERRORS "$(journalctl -u quant --since '-10 min' --no-pager 2>/dev/null | grep -c 'ERROR' || true)"
REMOTE
)"

if [ -z "$READOUT" ]; then
  printf 'FAIL|remote_readout|empty target=%s\n' "$TARGET"
  printf 'INFO|summary|pass=0 fail=1 failed=remote_readout\n'
  exit 1
fi
run_probes "$READOUT"
summary || exit 1
exit 0
