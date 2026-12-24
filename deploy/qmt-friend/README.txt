# 朋友 QMT 盒子安装说明

> 适用：Windows 10 / 11（64 位）个人电脑，已开通券商 QMT（迅投）实盘交易端。
> 说明：本文件是给朋友看的操作说明，随一键安装文件夹一起发给朋友，并作为包内 `README.txt` 发布。文中所有账号/IP/路径均为示例，**不要把自己的真实密码、网关钥匙、激活票据发给任何人**。

---

## 0. 全新用户全闭环：从 0 拿到安装包到首日验收（先看这一段）

### 0.1 六步闭环

| 步骤 | 你要做的事 | 谁配合 / 在哪做 |
|---|---|---|
| ① 开通账号与权限 | 联系运营/管理员，提供平台用户名需求；拿到平台账号+口令 | 运营在平台后台创建正式账号并授予权限（**没有自助注册**，见 0.2） |
| ② 准备这台 Windows 电脑的三样软件 | 装好 QMT 实盘交易端、Python 3.11/3.12（64 位，推荐）、WireGuard 客户端 | 你自己按第 1 节从官方/券商渠道下载安装 |
| ③ 拿到运营交付的安装文件夹 | 保存 `qmt-friend-setup-<版本>.exe` + `friend-box.json` + `friend-box.ticket` + `overlay.conf` | 运营**逐个手工交付**（首期 exe 尚未上 `/leg/` 下载通道，见 0.2） |
| ④ 双击 exe 安装 | UAC 确认 →（未签名首次 SmartScreen“仍要运行”）→ 预览 + 5 秒倒计时自动继续 → 等到 `LEG_INSTALL=PASS` / `BOX_SETUP_RESULT=PASS` | 本机完成；全程不用输入账号、口令、钥匙或票据 |
| ⑤ QMT GUI 挂策略并运行 | 登录 QMT → 挂载 `<QMT 安装目录>\python\新建策略文件.py` → 选资金账号 → 点“运行” | 只能你在 QMT 窗口里点（第 3 节） |
| ⑥ 首日闭环自检 | 本机 `/health`、浏览器登录平台 Web `https://quant-trading.top` 看实盘/数据读数；异常按第 5 节处理 | 运营在云端确认心跳/上报/载体回执/资金流（如有启用）（第 4 节） |

### 0.2 安装包、平台账号和权限从哪里来（没有自助注册）

- **安装包从哪拿**：首期只由**运营手工逐个交付**（exe + 三个 sidecar 文件，见 0.3）。**不要**去公开地址猜着下载 exe；`https://quant-trading.top/leg/` 目前是运营侧既有朋友包载荷更新通道——发布的是构建产出的 zip 解包后的 `payload` 文件与 `MANIFEST.json`，不是 exe 的首期发布口：
  - 既有更新脚本 `update_leg.ps1` 会从 `https://quant-trading.top/leg/MANIFEST.json` 拉清单，逐文件按 `/leg/<相对路径>` 下载并校验 SHA256；默认**只预览**（打 `WOULD_UPDATE...`，不改文件），加 `-Apply` 才替换载荷目录，替换后还要再跑一次 `install.ps1 -Apply` 重新镜像到运行目录并重注册任务。
  - 这些更新动作由运营按批次安排；朋友收到运营通知再执行即可，不要自行跑更新或修改载荷目录。
- **以后出新版 exe 怎么升级**：运营每次迭代会重新打出 `qmt-friend-setup-<新版本>.exe`，连同对应的 sidecar（如 `friend-box.json`/`friend-box.ticket`/`overlay.conf`，以运营实际打包为准）再发给你；按同一流程保存文件夹 → 双击新 exe → 等 `BOX_SETUP_RESULT=PASS` 重跑即可（朋友不需要自己解压/改脚本/下载更新工具）。exe 首期**不会自动更新自己**；规则/载体的既有自动更新与 `/leg/` 载荷通道由运营另行安排，不要自行执行。
- **平台账号从哪来**：平台**关闭了自助注册与临时号**（`POST /auth/register`、`POST /auth/temp` 均返回 403：“注册已关闭：账号由管理员在后台创建，请联系管理员” / “注册已关闭：临时账号功能已停用，请联系管理员创建正式账号”）。账号由运营/管理员在后台创建正式用户（管理接口 `POST /api/admin/users`，要求管理员有 `user_admin` 权限），并授予运营为你开通的权限，否则后续激活/实盘判断会失败并返回 `no_live_perm`：
  - `quant_trade`（量化交易）——**普通朋友账号默认只授这一档**（额度内可看自己账号的量化/实盘读数）；
  - `trading_admin`（交易管理员）——仅运营/管理员账号使用（载体更新、切行等管理动作需要）。
  - 两者是权限档位，不是“可互相替代”的推荐项；运营按本口径开户，如你的页面提示无权限请找运营补开 `quant_trade`。
- **账号自己的网关钥匙由运营预置**：运营通过后台（`GET/POST /api/admin/users/{id}/config/qmt`，要求 `user_admin` + `trading_admin` 两位权限）给该账号预置一把**只属于这个账号的**网关钥匙；若没预置，激活（随一键安装版本提供）会返回 `token_not_provisioned`（找运营补预置，不是你自己填）。激活/装填过程不会自动改平台的 `gateway_url`、资金流采集配置或 `box_key`，这些仍由运营在盘后窗口处理。
- **激活票据（`friend-box.ticket`）**：由运营通过后台为这个账号签发（`POST /api/admin/users/{id}/box-activation`，随一键安装版本提供），绑定你的资金账号和 overlay IP，默认 24 小时、最长 72 小时有效、**只能用一次**、可吊销，服务端只存哈希。拿到票据别外传；成功用掉或过期后即作废，需要时找运营重签。
- **怎么登录平台 Web**：浏览器打开 <https://quant-trading.top>（登录页的“服务器地址”**留空**即使用当前域名；若之前填过别的地址请清空），输入运营给你的**平台账号和口令**（`POST /api/auth/login`；若账号开启了两步验证，按页面提示再填 6 位动态码或恢复码）。平台账号口令与 QMT 的券商资金账号/交易密码**不是同一个**，平台口令只在浏览器里输入，**不会上盒子、不写进 `friend-box.json`、不经过安装程序**；忘了口令找运营重置（`POST /api/admin/users/{id}/password`）。

### 0.3 运营会发你的安装文件夹（sidecar 清单）

运营会发给你一个文件夹，里面通常有这些文件（**不要改文件名、不要改内容、不要转发给别人**）：

| 文件 | 是什么 | 能不能公开 |
|---|---|---|
| `qmt-friend-setup-<版本>.exe` | 一键安装程序（双击运行） | 可以，但建议只自己用 |
| `friend-box.json` | 你的非密配置（券商资金账号、平台用户名、overlay IP、本机路径等） | 含账号信息，别公开 |
| `friend-box.ticket` | 一次性激活票据（装填时自动用掉） | **等同临时钥匙，别外传** |
| `overlay.conf` | 运营给你的 WireGuard 隧道配置（内含私钥） | **机密文件，别外传** |

> 特别提醒：`friend-box.ticket` 只能用一次、有效期通常 24 小时（最长 72 小时）；`overlay.conf` 内含隧道私钥。两者都不要截图、不要发群里/网盘公开链接；`overlay.conf` 导入成功后安装程序会自动删除源文件。

### 0.4 这台电脑怎么和广州服务器交互（网络与鉴权）

- **overlay 私网（WireGuard 隧道）**：网段 `10.77.0.0/24`；广州决策机是 `10.77.0.1`，你的盒子分到一个固定地址 `10.77.0.x/32`（例如 `10.77.0.20`，以运营给你的 `friend-box.json` 里 `overlay_ip` 和 `overlay.conf` 为准）。WireGuard 客户端 + `overlay.conf` 负责把两边连成私网。
- **盒子网关监听在哪里**：朋友模式下网关只监听 `<你的 overlay_ip>:8789`（安装时 `friend.env` 注入 `QUANT_GATEWAY_BIND`/`ALLOWED_IPS`），**不监听 `127.0.0.1:8789`**。`/health` 免鉴权，但只允许本机回环地址或 `ALLOWED_IPS`（包含决策机 IP 与你自己的 overlay IP）访问；其它敏感端点（如 `/order`、`/cancel`、`/state`、`/flow/money`）还要求带**你这个账号自己的网关钥匙**（Bearer），并且来源 IP 在 `ALLOWED_IPS` 内。防火墙规则只放行 `10.77.0.0/24` 访问该端口。
- **广州 → 盒子（下行指令/取数，走 overlay 私网）**：广州决策引擎用账号配置里的 `gateway_url = http://<你的 overlay_ip>:8789` + 账号网关钥匙调用盒子网关（下单/撤单/查询状态等）；可选资金流中继也是广州经 overlay 调盒子的 `GET /flow/money`（广州直连东财取数会被拒，盒子可达时由盒子代取并原样回传，由运营决定是否启用）。
- **盒子 → 广州（上行，走公网 HTTPS `https://quant-trading.top`）**：域名经 Caddy 把 `/api/*` 反代到云端服务。上行接口各自校验专属令牌，不要混用：
  - 数据回报：`POST /api/qmt/report`（账号自己的网关钥匙；持仓/资金/委托/成交/心跳等）；
  - 载体版本与回执：`GET /api/qmt/carrier/manifest`、`POST /api/qmt/carrier/ack`（账号自己的网关钥匙）；
  - 资金流采集（仅当运营另行装配）：`GET /api/flow/collector/control`、`POST /api/flow/ingest`（独立的采集令牌，不是你的平台登录口令）；
  - 一次性激活：`POST /api/qmt/box-activate`（随一键安装版本提供，只凭一次性票据 + IP 频控，返回账号自己的网关钥匙与短期会话，**不返回平台口令**）。
- **平台 Web 与 API**：你浏览器登录 `https://quant-trading.top` 后走的是平台会话令牌（`POST /api/auth/login`）；它与盒子网关钥匙、资金流采集令牌是三套互不混用的凭据。

### 0.5 数据怎么下发、怎么回传（哪些自动、哪些要运营做）

**自动的计划任务（安装器注册，见第 3 节/脚本 `install_tasks.ps1`）**：

| 任务 | 时间 | 作用 |
|---|---|---|
| `QMTF-Client-Ensure` / `QMTF-Gateway-Ensure` / `QMTF-Close` | `QMTF-Client-Ensure` 每日 08:25 起每 3 分钟；`QMTF-Gateway-Ensure` 与 `QMTF-Close` 每 5 分钟（注册后全天，内部按交易日历与时段闸判断，15:30 前不关） | 检查并拉起 QMT 客户端与网关、收盘后按 `close_gate.py` 判据决定能否关客户端 |
| `QMTF-Client-Start` / `QMTF-Gateway-Start` | 按需触发（注册为一次性 `23:59` 占位触发，不等它自动跑；由安装/装填自证与看门狗用 `schtasks /Run` 拉起） | 纯拉起任务：前者直接启动 QMT 客户端 `XtItClient.exe`（交互式会话拉起通道），后者直接拉起网关进程（读 `friend.env` 注入绑定地址/来源白名单，无交易日闸门） |
| `QMTF-Carrier-Update` | 每日 15:40 | 调 `carrier_run.ps1` → `carrier_updater.py --once`：拉 `GET /api/qmt/carrier/manifest`，与本地版本/SHA 比对；需要时下载或本机重烘产物并校验 SHA256，通过后调既有的 `scripts/update_qmt_strategy.ps1 -Apply -ExpectedVersion` 更新（认 `STRATEGY_UPDATE_RESULT=OK`；执行器文件只报告不投递，由另一条腿 `update_local_executor.ps1` 负责），再 `POST /api/qmt/carrier/ack` 回执（规则/阈值真源在云端，**不要在盒子上手改参数 JSON**） |
| `QMTF-Carrier-Update-Intraday` | 每日 09:30 起每 10 分钟（持续 5 小时 30 分到 15:00） | 同上带 `-Intraday`，处理标记为盘中优先的载体更新 |
| `QMTF-Uplink` | 每日 08:50 起每 1 分钟（持续 6 小时 50 分到 15:40） | 调 `report_run.ps1` → `report_uplink.py --once`，把持仓/资金/委托/成交/心跳等上行到 `POST /api/qmt/report`；导出文件缺失时**不发空快照**，只有 2xx 才推进基线 |
| `QMTF-Uplink-Hot` | 每日 09:30 起每 10 分钟（持续 6 小时到 15:30） | 只上行 `holdings_watch,carrier_shadow,sell_obs_snapshot` 热数据（`--types`） |
| `QMTF-Export-Archive` | 每日 07:10 | 按既有脚本归档导出文件 |

**需要运营在云端/后台做的事（不是朋友装完自动完成）**：

1. **云端切账号实盘行**：账号的 `gateway_url`（指向你的 `http://<overlay_ip>:8789`）与启用状态，目前由运营在盘后窗口通过后台配置（`POST /api/config/qmt`，需要 `trading_admin` 或 `quant_trade`）处理；一键 exe 不自动切换它。
2. **载体更新也可由运营手动触发**：运营在 Web 点更新走 `POST /api/qmt/carrier/update`（需要 `trading_admin`；跨账号代点还需 `user_admin`），盒子仍在上述计划任务轮询时取到。
3. **资金流采集器（不随 `install.ps1` 自动装配）**：如运营要为你的盒子启用，需要运营先在平台后台“资金流采集点”登记并创建采集令牌（`POST /api/flow/collectors`，令牌只在创建/轮换时显示一次），再由运维/现场手工执行 `setup_flow_collector.ps1`（令牌只从 stdin 传入，写 `flow_collector.json` + 收紧 ACL 的令牌文件，默认预览、`-Apply` 才落盘）与 `install_flow_collector_tasks.ps1`（注册工作日 09:25 / 12:55 / 15:35 起每 3 分钟的三条任务，持续 2h10m / 2h10m / 55m；任务前缀与主任务一致以避免冲突）。采集器只从 `/api/flow/collector/control` 的候选池（`stock_universe`）取数，向 `https://quant-trading.top/api/flow/ingest` 上行；运营在后台能看到 `last_seen_at`/`control_revision`。朋友自己不要运行这两个脚本。
4. **历史行情同步（仅 FACAI 迁移实例）**：`sync_qmt_history.ps1` 与 `QMTFF-History-Sync` 任务（`TaskPrefix=QMTFF-` 的 FACAI 实例模式专属，每日 08:00）只属于运营侧 FACAI 双实例迁移（把 admin 数据目录的 SH/SZ/BJ 增量复制到 facai 数据目录），**普通朋友盒子安装不包含这一步**。
5. **手动/自动执行的边界**：QMT 内置策略 `qmt_internal_strategy.py` 与文件桥 `新建策略文件.py` 两条执行形态的切换由运营裁定；按第 3 节只挂运营通知的那一个策略，**不要同时运行两条策略**，也不要自行切换执行模式。

---

## 1. 开始前需要准备的软件（官网下载）

需要在这台 Windows 电脑上提前装好三样：**QMT 客户端**、**Python 3.11 或 3.12（64 位，推荐）**、**WireGuard（隧道客户端，并拿到运营的 `overlay.conf`）**。本安装包**不代装**这三样（首期也不内嵌 WireGuard 客户端）：请在运行安装程序前自己装好。安装程序会在 QMT 目录缺失、Python 缺失或版本过旧时明确报错并停下；WireGuard 客户端未装时安装脚本不会替你安装或注册隧道，可能本地装完但远端不可达，所以请先按本节装好并放好 `overlay.conf`。

### 1.1 QMT 客户端（迅投 QMT，券商提供）

QMT 由你的**开户券商**分发（不同券商版本略有差异），请从下面任一官方途径获取：

- 你的开户券商官网 → “软件下载 / 下载中心 / 交易软件” 里找 **QMT 实盘交易端**（例如东莞证券官网 <https://www.dgzq.com.cn/>，进入后找“QMT 实盘交易端”；其他券商同理）；
- 或者直接联系你的券商客户经理 / 营业部，要一份对应券商的 **QMT 客户端安装包**；
- 迅投（ThinkTrader）官网（产品介绍与官方入口，实际安装包仍以券商提供为准）：<https://www.thinktrader.net/> 。

安装与确认：

1. 双击券商给的 QMT 安装包，按默认选项装完（记住安装目录，常见如 `C:\东莞证券QMT实盘交易端`、`D:\...\QMT` 等；**如果装到了非默认目录，请告诉运营，写进 `friend-box.json` 的 `qmt_root`**，否则安装程序可能找不到）。
2. 打开安装目录，确认存在 `bin.x64\XtItClient.exe`（例如 `C:\东莞证券QMT实盘交易端\bin.x64\XtItClient.exe`）。
3. 首次打开 QMT 需要用你的**券商资金账号和交易密码**登录——这一步只在 QMT 窗口里输入，**不要填进安装程序，也不要发给运营**。
4. 登录后能正常看到行情/交易界面，就可以先关掉 QMT，继续往下装（安装程序只检查安装目录存在，不检查 QMT 是否在运行；装的时候先关掉可避免文件被占用）。

> 注意：QMT 终端要求运行在普通个人电脑上，不要放在云服务器/虚拟机里；具体以券商公告为准。

### 1.2 Python 3.11 或 3.12（64 位，推荐）

请按推荐装 **64 位 Python 3.11 或 3.12**。只装 Python 本体即可，**不需要 `pip install` 任何东西**（网关和工具只用标准库）。

> 安装程序实际会按 `C:\Python312\python.exe` → `C:\Python311\python.exe` → PATH 里的 `python` 顺序探测；版本检查只做粗检（接受 3.9 及 3.10–3.19，3.9 以下或非 3.x 会拒绝，且不做 64 位强校验），所以请务必按推荐装 64 位 3.11/3.12，不要依赖旧版本蒙混过关。

- 官方下载总页（64 位 Windows installer）：<https://www.python.org/downloads/windows/>
- 下面给两个可直接下载的官方安装包（示例版本；更高补丁版可在上面总页选）：
  - Python 3.12.10（64 位）：<https://www.python.org/ftp/python/3.12.10/python-3.12.10-amd64.exe>
  - Python 3.11.9（64 位）：<https://www.python.org/ftp/python/3.11.9/python-3.11.9-amd64.exe>

安装步骤：

1. 双击下载好的 `python-3.12.x-amd64.exe`（或 `python-3.11.x-amd64.exe`）。
2. 安装向导第一页**务必勾选** `Add python.exe to PATH`（把 Python 加到 PATH）。
3. 点 `Install Now`（或 `Customize` 后勾选 `Install for all users`），等装完。
4. 验证：按 `Win + R` 输入 `cmd` 回车，在黑色窗口输入：
   ```bat
   python --version
   ```
   应显示 `Python 3.12.x` 或 `Python 3.11.x`；如果提示找不到命令，重新装一遍并确认勾选了 `Add python.exe to PATH`。

### 1.3 WireGuard 客户端与隧道文件 `overlay.conf`

WireGuard 用来连运营的决策网络（overlay），**必须装**。

- WireGuard 官方下载页：<https://www.wireguard.com/install/>（选 “Windows” 的官方安装包；请以浏览器实际可达为准）
- 官方 Windows 安装包直链：<https://download.wireguard.com/windows-client/wireguard-installer.exe>
  （编写环境未能验证直链可达；如果打不开，请在浏览器从官方下载页获取；或让运营把安装包一起给你。）

安装步骤：

1. 双击 `wireguard-installer.exe`，一路默认装完（只需装客户端本身，不用在里面手动加隧道）。
2. 运营会把你的隧道配置文件 `overlay.conf` 放在安装文件夹里。
3. **先确认 WireGuard 客户端已装好，再使用零输入一键安装**：不需要你手动导入 `overlay.conf`，exe 会发现同目录的 `overlay.conf`，安装时自动校验、复制到 `C:\ProgramData\WireGuard\Tunnels\` 并注册，成功后会删掉文件夹里的源文件（隧道保留）。
4. 如果运营让你手动导入（例如旧版安装）：打开 WireGuard 窗口 → 左下角 `导入隧道`（或“从文件导入隧道”）→ 选 `overlay.conf`；或把 `overlay.conf` 复制到 `C:\ProgramData\WireGuard\Tunnels\` 目录。**不要**把 `overlay.conf` 发给别人，也不要上传网盘/聊天群。

---

## 2. 一键安装（零输入模式，不用敲任何字）

装好上面三样、拿到运营发来的文件夹后：

1. 把运营发你的文件保存到一个文件夹（建议短路径，如 `D:\qmt-setup\`），确认里面有：
   `qmt-friend-setup-<版本>.exe`、`friend-box.json`、`friend-box.ticket`、`overlay.conf`。
2. **双击** `qmt-friend-setup-<版本>.exe`。
3. 弹出 Windows 用户账户控制（UAC）时点 **“是”**（安装需要管理员权限来写目录、注册计划任务和防火墙规则）。
4. 如果 Windows SmartScreen 提示“Windows 已保护你的电脑”（未签名程序的常规提示），点 **“更多信息” → “仍要运行”**。
5. 程序显示安装预览（会做什么、写哪些目录、是否设置防火墙规则）；零输入模式下会显示 **5 秒倒计时自动继续**，倒计时期间按 `Ctrl + C` 可取消；之后不用输入任何账号、口令、钥匙或票据。
6. 等待安装完成（几分钟，期间不要关窗口）。成功后最后应显示类似：
   ```text
   LEG_INSTALL=PASS ...
   BOX_SETUP_RESULT=PASS ...
   ```
7. 看到 `PASS` 后，按下面第 3 节去 QMT 里把策略挂上、点运行；再按第 4 节自检。

> 如果中途失败（屏幕出现 `LEG_INSTALL=ABORT` 或 `BOX_SETUP_RESULT=ABORT`）：**不要重复乱点**，把屏幕最后的 `step/reason` 抄下来，并把以下日志文件发给运营：
> `C:\ProgramData\QuantFriend\logs\install-*.log`
> 已写入的文件会留作排查，不会出现“装了一半看起来在跑”的假成功。

---

## 3. QMT GUI 人工操作（安装程序替不了你，必须做）

以下步骤只能你在 QMT 窗口里点（仓库纪律不自动操作 QMT 界面）：

1. 打开 QMT 客户端（桌面快捷方式，或从安装目录运行 `bin.x64\XtItClient.exe`）。
2. 用**券商资金账号和交易密码**登录 QMT（这一步在 QMT 自己窗口里输入，不经过安装程序/不发给任何人）。
3. 登录后进入 QMT 的**策略交易 / 模型交易 / 策略管理**页面（不同券商版本菜单名略有差异，找“新建策略 / 添加策略 / 策略模型”一类入口）。
4. 新建/挂载一个 **Python 策略**，选择策略文件：
   ```text
   <QMT 安装目录>\python\新建策略文件.py
   ```
   （安装程序 STEP5 会把桥接策略固定写到这个文件名；常见路径如 `C:\东莞证券QMT实盘交易端\python\新建策略文件.py`。`friend-box.json` 里的 `strategy_file` 是网关读取策略版本/日志用的配置项，不改变 STEP5 的落点；如果运营在交付说明里另行通知了别的策略文件名，以运营通知为准。）
5. 给策略起个名字（例如 `quant_friend`），选择你的资金账号，保存。
6. 确认策略已加载后，点 **“运行 / 启动”**，看到策略状态变成运行中即可。
   - 出厂默认只需要运行 `新建策略文件.py` 这一个策略；**不要同时再运行 `qmt_internal_strategy.py`**（那是备用沙箱策略，是否启用听运营通知，两条同时开可能重复下单）。
7. 交易时段请保持 QMT 客户端开着；之后计划任务每日 08:25 起每 3 分钟检查/拉起客户端（脚本内按交易日历与时段判断；网关每 5 分钟检查），15:30 后自动判断能否关闭，**不要手工强行关机/杀进程**，除非运营让你这么做。

---

## 4. 装完怎么确认成功（首日闭环自检）

### 4.1 安装结果与网络可达

1. 屏幕最后有 `BOX_SETUP_RESULT=PASS`（或旧版 `LEG_INSTALL=PASS`）；安装日志在 `C:\ProgramData\QuantFriend\logs\install-*.log`。
2. 浏览器打开本机健康检查（只读，需本机 overlay 地址）：
   ```text
   http://<你的 overlay IP>:8789/health
   ```
   例如 `http://10.77.0.20:8789/health`（实际 IP 以运营给你的 `friend-box.json` 里 `overlay_ip` 为准）。注意：朋友模式下网关绑定的是 overlay 地址，**不监听 `127.0.0.1:8789`**，所以浏览器用 `127.0.0.1` 打不开属于正常；`/health` 允许本机回环或 `ALLOWED_IPS`（含决策机与你的 overlay IP）访问，免鉴权。能看到返回内容（通常含 `contract_ok` / `broker_connected` / `live_ready` 之类的状态）即正常。
3. 如果运营或页面提示“远端腿不可达”（`friend_leg_state=2`）：先确认这台电脑开机、WireGuard 已装好且隧道已连接、QMT 已登录且策略在运行（通知运营），不要自己改配置或关防火墙。
4. 防火墙：安装程序可能添加了一条**仅允许 overlay 网段**访问 `8789` 端口的规则（名字形如 `Quant-Gateway-8789`，远端范围仅 `10.77.0.0/24`）；不要把它改成“任何 IP”，也不要关掉 Windows 防火墙。

### 4.2 平台 Web 登录与数据闭环

1. 浏览器打开 <https://quant-trading.top>（登录页“服务器地址”留空即使用当前域名），用运营交付的**平台账号+口令**登录（两步验证按提示填码）。平台账号口令与券商密码无关，且不会保存在这台盒子里的任何配置/日志中。
2. 登录后打开量化/实盘相关页面（该页多数接口要账号具备运营授予的 `quant_trade` 权限——普通朋友账号默认就是这一档；个别管理动作仍仅 `trading_admin` 可用，属正常）。后端 `GET /api/qmt/state` 返回 `leg_status`、`carrier`、`box_heartbeat` 与上行回报新鲜度/网关连通状态，这些读数正常即说明上下行闭环已通（心跳/持仓/委托等全量数据由 T8 每分钟任务上报，`holdings_watch`/`carrier_shadow`/`sell_obs_snapshot` 热数据由 T10 每 10 分钟任务上报）；也可请运营协助核对。
3. 运营在云端盘后窗口完成账号 `gateway_url` 指向你的 overlay 网关并启用后，才会有真实下单/持仓轮转；在那之前装完只看连通与上行，不代表云端已经切到你的机器。
4. 运营侧由运营核对：`POST /api/qmt/report` 有到达（`box_heartbeat`/`leg_status` 新鲜）、载体 `GET /api/qmt/carrier/manifest` → `POST /api/qmt/carrier/ack` 回执完成；若运营为你装配了资金流采集器，后台“资金流采集点”里能看到 `last_seen_at` 与 `control_revision` 推进（未装配则无此项，属正常）。
5. 如果页面或运营通知你票据错误、`no_live_perm`、`token_not_provisioned`、`invalid_or_expired_ticket` 等，按第 5 节联系运营处理，不要自己改配置或删文件（`token_not_provisioned`、`invalid_or_expired_ticket` 是激活流程的错误码）。

---

## 5. 常见问题

- **安装包去哪下载？账号怎么开？** 安装包（exe 与 sidecar）首期只由运营**逐个手工交付**，不要从第三方下载站或不认识的链接获取；`https://quant-trading.top/leg/` 是既有朋友包载荷（构建 zip 解出的 `payload` + `MANIFEST.json`）更新通道，不是 exe 首期公开下载口，exe 也不会自动升级自己（新版由运营重新发文件夹，按第 2 节重跑即可）。平台**没有自助注册**，请联系运营/管理员在后台创建正式账号并开 `quant_trade` 权限（普通朋友默认只授这一档；`trading_admin` 是运营/管理员档位），再由运营预置该账号自己的网关钥匙、签发一次性激活票据并交付平台口令。
- **提示缺 QMT / 缺 Python / Python 版本过旧**：按第 1 节装好对应软件；QMT 装在非默认路径时告诉运营更新 `friend-box.json` 的 `qmt_root`；Python 装完记得验证 `python --version`。
- **没装 WireGuard / 没找到 `overlay.conf` / 页面提示“远端腿不可达”**：本安装程序不代装 WireGuard 客户端，也要求隧道文件到位；按 1.3 装好 WireGuard 并把运营给的 `overlay.conf` 放到 exe 同目录（零输入模式）后再安装，或先按 1.3 手动导入；仍不正常就保留日志找运营核对隧道注册状态。
- **提示票据过期 / 已使用 / 无效 / 不匹配（含 `invalid_or_expired_ticket`）**：`friend-box.ticket` 是一次性的，可能过期或已用过；找运营重新签发一张（同一张不能重复用）。
- **提示 `no_live_perm`**：平台账号还没开权限，找运营补开量化交易（`quant_trade`）权限后再跑（普通朋友默认只授这一档；`trading_admin` 是运营/管理员档位）。
- **提示 `token_not_provisioned`**：运营还没给这个账号预置该账号自己的网关钥匙，找运营在后台补预置（不是你自己填，也不是开户自动完成）。
- **装完登录 Web 但页面还看不到实盘/资金流**：先确认运营已在盘后窗口把该账号的 `gateway_url` 指向你的 overlay 网关并启用；资金流采集器需要运营另行登记与装配，不是一键安装默认项。不要自己改配置。
- **SmartScreen 拦了**：点“更多信息 → 仍要运行”；如果仍被阻止，别从陌生第三方下载站下，联系运营。
- **同目录 `overlay.conf` 同名但内容不一样**：安装会拒绝覆盖已有隧道文件（保护现有连接），请联系运营确认后再装。
- **装完想换机器/卸载**：先双击 `export_ledger.bat` 导出账本，再双击 `uninstall_entry.bat`（会先预览、确认后才动；默认保留 `data.db` 与日志，别自己删账本）；或者直接联系运营。

---

## 6. 三句话安全守则

1. 券商 QMT 的资金账号/交易密码只在 QMT 窗口里输入，**不告诉安装程序、不发运营**。
2. `friend-box.ticket` 一次性使用；`overlay.conf` 含私钥——两个都不外传、不截图、不传网盘，装完源文件自动删除。
3. 出问题先保留屏幕输出和 `C:\ProgramData\QuantFriend\logs\install-*.log` 发给运营，不要自己改配置、删文件或关防火墙。
