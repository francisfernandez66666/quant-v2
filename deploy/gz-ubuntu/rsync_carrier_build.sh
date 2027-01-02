#!/usr/bin/env bash
# rsync_carrier_build.sh — 烘焙最小子集仓库→gz /opt/quant/carrier_build（方案 A 的同源同步腿）。
# 改到清单内文件后重跑本脚本；清单外文件一律不进（盒子/云端烘焙面越小越可控）。
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
FILES=(
  scripts/build_local_executor.py
  scripts/sync_strategy_switches.py
  scripts/sync_live_rules.py
  scripts/gen_carrier_risk_list.py
  scripts/carrier_hot_reload_gz.py
  # §509 §CARRIER-MANIFEST-CAS（2027-01-02）：手工发布腿的统一清单合并 CLI（publish_carrier.sh
  # 在 gz 本地调用它；缺清单 = 手工发布直接 ABORT，绝不回退到旧的双写口）。
  scripts/carrier_manifest_merged.py
  # §NSHAPE-LIVE-D1（2026-12-26）：盘中 D1 四态刷新脚本（service ExecStartPre 依赖，漏清单会整链红）。
  scripts/refresh_carrier_d1_gz.py
  # §HUANGTAI §3.6（2026-12-07）：盒子 key 分配判据（扇出/烘焙/SSH 共用同一份）。
  scripts/carrier_box_key.py
  # §POSITION-LAYER A2（2026-12-02）：多账号 fan-out 包装器（systemd ExecStart 指向它）。
  scripts/carrier_bake_fanout_gz.py
  scripts/gen_industry_buckets_gz.py
  scripts/pregen_carrier_factors_gz.py
  scripts/pregen_sector_map_gz.py
  # Admin 盒端数据覆盖观测：仅读已上报数据，运维邮件告警，不操作 QMT GUI。
  scripts/box_daily_k_watchdog_gz.py
  # Admin 盒端盘后数据覆盖看门狗（timer 每 10 分钟复查；下载操作由用户在 QMT 行情界面发起）。
  deploy/gz-ubuntu/quant-box-data-watchdog.service
  deploy/gz-ubuntu/quant-box-data-watchdog.timer
  # §SECTOR-GRAIN（2026-12-08）：东财二级行业成分同步（四象限/攻守池的数据前提）。
  scripts/sync_sector_members_gz.py
  qmt_gateway/local_executor.py
  qmt_gateway/qmt_internal_strategy.py
  qmt_gateway/handler.py
  qmt_gateway/store.py
  qmt_gateway/rules_form.py
  qmt_gateway/rules_guards.py
  qmt_gateway/rules_ladder.py
  qmt_gateway/rules_factor.py
  qmt_gateway/rules_t.py
  qmt_gateway/rules_sizing.py
  # §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：n_shape 执行腿。这是「新增模块忘了进清单」的
  # 标准形态——少了它，gz 上的 build_local_executor 找不到 rules_nshape.py，构建要么 ABORT
  # 要么产物里没有 n_shape 腿，而云端 readout 依旧显示「已支持」。§326 ⑥ 有同批锁。
  qmt_gateway/rules_nshape.py
  # [IDLE-EXIT / VWAP-FILL / SIGNAL-HEAT] 2026-12-31 pure decision helper module.
  qmt_gateway/rules_exec_guard.py
  # §GATEWAY-FILE-SYNC（2026-11-20）：网关侧脚本也要下发——热更链把它发到 Caddy 的
  # /leg/gateway/ 静态面，盒子投递成功后按 sha 自检同步（否则改 flow_proxy 仍要手工 push）。
  qmt_gateway/flow_proxy.py
  # qmt_gateway/local_executor_params.json 已移出清单（§PARAMS-RUNTIME-20261112）：
  # 它是 gz 运行态文件（hot reload 写监视池/pool、pregen 回填行业桶），rsync 每次用
  # 仓库旧副本覆盖会冲掉运行态（11-12 实录：600 池与 508 行业桶被一次 rsync 清空）。
  # 云侧运行态真源 = gz BUILD_DIR 上这份。仓库副本**仍要下发**，但只落成 `.base.json`
  # （见下面 §PARAMS-STATIC-BASE）：静态旋钮以仓库为准、运行态键以 gz 为准，两边各管一半。
  qmt_gateway/live_rules_snapshot.json
  qmt_gateway/strategy_switches_snapshot.json
  # §SIDE-POLICY：加急 path/service 与 13:00–15:30 重试 timer 同批下发。
  deploy/gz-ubuntu/quant-carrier-side-policy.path
  deploy/gz-ubuntu/quant-carrier-side-policy.service
  deploy/gz-ubuntu/quant-carrier-side-policy-retry.timer
)
# §PARAMS-STATIC-BASE（2026-11-19）：仓库这份参数文件是**全部静态旋钮**的唯一真源，
# 但要落成 `.base.json`——直接覆盖 `local_executor_params.json` 会冲掉 gz 上的运行态
# （监视池/行业桶/预计算/锚点簿，11-12 实录）。改到本文件或任一静态旋钮后重跑本脚本。
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
mkdir -p "$STAGE/qmt_gateway"
cp qmt_gateway/local_executor_params.json "$STAGE/qmt_gateway/local_executor_params.base.json"
tar -czf /tmp/carrier_build.tgz "${FILES[@]}" -C "$STAGE" qmt_gateway/local_executor_params.base.json
scp -q /tmp/carrier_build.tgz gz:/tmp/carrier_build.tgz
ssh gz "sudo -n mkdir -p /opt/quant/carrier_build && sudo -n tar -xzf /tmp/carrier_build.tgz -C /opt/quant/carrier_build && sudo -n chmod -R 755 /opt/quant/carrier_build && sudo -n install -m 644 /opt/quant/carrier_build/deploy/gz-ubuntu/quant-carrier-side-policy.path /opt/quant/carrier_build/deploy/gz-ubuntu/quant-carrier-side-policy.service /opt/quant/carrier_build/deploy/gz-ubuntu/quant-carrier-side-policy-retry.timer /opt/quant/carrier_build/deploy/gz-ubuntu/quant-box-data-watchdog.service /opt/quant/carrier_build/deploy/gz-ubuntu/quant-box-data-watchdog.timer /etc/systemd/system/ && sudo -n systemctl daemon-reload && sudo -n systemctl enable --now quant-carrier-side-policy.path quant-carrier-side-policy.service quant-carrier-side-policy-retry.timer quant-box-data-watchdog.timer && sudo -n systemctl start --no-block quant-carrier-side-policy.service && echo RSYNC_OK"
