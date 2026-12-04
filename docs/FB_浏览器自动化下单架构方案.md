# FB Sports (`fb.vip`) 浏览器自动化下单生产级架构方案

> **目标站点**：`https://www.fb.vip/pc/index.html#/`  
> **适用系统**：`arbopp` (`github.com/gph-tech/fgmm-strategy-bitfinex`)  
> **核心定位**：在 FB 无官方下单 API 的约束下，以 **确定性、低延迟、零串单、零裸奔、高账号存活率** 为第一目标，构建可与 Polymarket / Predict / SxBet 实盘联动对冲的浏览器执行引擎（`fb-executor`）。

---

## 1. 现状诊断与第一性原理

### 1.1 `arbopp` 现有 FB 能力边界

代码库已完成 FB 的**行情与对齐**，唯独**实盘执行**尚未打通：

| 模块 | 现有实现位置 | 当前状态 |
| :--- | :--- | :--- |
| 会话与行情客户端 | `infrastructure/http/crypto/prediction/fb/client.go` | 已支持 `GetSession`、`/v1/match/getList`、`/v1/match/getMatchDetail`、`/v1/order/batchBetMatchMarketOfJumpLine` |
| 场次与盘口加载 | `application/strategy/scripts/strategy_entry/fb_groups.go` | 已加载足球常规时间 1X2（`market_type=1005, period=1001`），携带 `match_id`、`market_id`、`selection_type(1/2/3)` |
| 内存盘口与限额 | `application/strategy/scripts/strategy_entry/fb_feed.go` | `pollFB` 每 3s 轮询赔率与 `smin/smax`，换算为 `price=1/odds`、`maxQty=maxStake*odds` 写入 `book.Store` |
| 策略试算 | `strategy/yesno/grab.go` (`OnFBQuotes`)、`strategy/onextwo/grab.go` | 已参与套利计算，但当前强制走 `mockOnly` |
| 实盘下单拦截 | `strategy_entry/watch_execution.go:38-40` | 明确拦截：`FB execution requires a simulated combination` |
| 成交回填 | `application/strategy/scripts/orderfillsync/sync.go` | 仅支持 Poly / Predict / SxBet，尚未接入 FB 回查 |

### 1.2 为什么“普通脚本点浏览器”在实盘套利中必死？

1. **并发盲打必致单腿裸奔**：Polymarket / Predict / SxBet 是 20–150ms 返回的撮合交易所；FB 是传统庄家盘口，下单存在 **0.5–2s（早盘）甚至 3–8s（滚球）的审单确认期**，随时可能变赔、封盘（`SaleStatus != 1`）或拒单。若沿用 `yesno.Fire` 的双腿并发模型，FB 拒单将导致另一边裸露巨额单边风险。
2. **纯 DOM 判定回执极不可靠**：前端弹窗文案、Toast 闪烁、虚拟滚动列表、多语言/改版都会导致“以为没成其实成了（重复下单）”或“以为成了其实拒了（错失撤单/误对冲）”。
3. **共享注单栏（BetSlip）并发污染**：同一账号若同时进来两笔信号，极易把两场赛事塞进同一个注单栏，误触发**2 串 1 串关（Parlay/Series）**，造成灾难性资金损失。
4. **原生 Headless 触发风控限额**：普通 Selenium/Playwright 会泄露 `navigator.webdriver`、CDP `Runtime.enable` 特征及机房 IP，导致账号被秒限额（`smax` 被砍成几美元）或直接风控冻结。

### 1.3 四大核心架构铁律

1. **执行编排铁律：`FB-First` 串行先手对冲** —— 凡含 FB 的套利组合，**永远先打 FB，拿到明确 `CONFIRMED` 回执与真实成交赔率/注额后，再瞬发 Polymarket / Predict / SxBet 对冲腿**。
2. **真相源铁律：UI 驱动交互 + CDP 协议层做唯一真相源（Network-as-Source-of-Truth）** —— 浏览器只负责以合法人类环境发起点击与签名请求，下单是否成功、单号、最终赔率、拒单原因**全部以 CDP 拦截到的真实 HTTP 响应体为准**，绝不靠猜 DOM 文本。
3. **隔离铁律：独立 `fb-executor` 服务 + 单账号独占锁 + 热池预定位** —— Chrome 进程彻底与 Go 策略进程解耦；每个 FB 账号独占 1 个持久化 Browser Profile、1 个固定住宅/ISP 代理 IP、1 把串行注单栏互斥锁。
4. **资金安全铁律：未知状态即熔断（Fail-Closed）** —— 任何超时/断连导致的 `UNKNOWN` 状态，**禁止重试下单，禁止盲目对冲**，立即锁定该 `map_key` 并自动走回查链路 + 飞书 P0 截图告警。

---

## 2. 总体系统架构

### 2.1 分层拓扑图

```mermaid
flowchart TB
    subgraph ARBOPP["arbopp 策略主进程 (Go)"]
        FBFeed["fb_feed.go\n(HTTP 赔率/限额轮询)"]
        Strategy["yesno / onextwo 策略引擎\n(FB-First 串行编排器)"]
        BrokerFB["broker/fb.go\n(Stake↔Shares 换算 + 幂等键)"]
        FillSync["order_fill_sync\n(终态回查 & 盈亏核算)"]
        Relay["noderelay / broker\n(Poly / Predict / SxBet 极速对冲)"]
    end

    subgraph EXEC["fb-executor 独立执行服务 (TypeScript + Patchright/CDP)"]
        Gateway["gRPC / HTTP2 Control API\n(mTLS + HMAC + 幂等去重表)"]
        Router["Account Router\n(余额/限额/健康度/冷却选号)"]
        Lock["Per-Account Exclusive Lock\n(单账号注单栏强互斥)"]
        FSM["7-Stage Deterministic Bet FSM\n(清栏→定位→二次验赔→填额→提交→抓回执)"]
        CDP["CDP Network Interceptor\n(截获真实 quote/bet/order 响应)"]
        Watchdog["Session Watchdog & Captcha Guard\n(保活/余额巡检/风控熔断)"]
        NoVNC["受控人工接管通道 (noVNC)\n(仅登录/滑块验证码时接入)"]
    end

    subgraph POOL["账号隔离浏览器池 (Headful Chromium + Xvfb)"]
        W1["Worker #1 (Account A)\n独立 Profile + 固定住宅代理 A"]
        W2["Worker #2 (Account B)\n独立 Profile + 固定住宅代理 B"]
    end

    FBVIP["https://www.fb.vip/pc/index.html#/\n(FB 前端 SPA + 后端投注接口)"]
    OPS["Lark 告警 + 本地轮转审计存储 (截图/HAR/脱敏报文)"]

    FBFeed --> Strategy
    Strategy -->|"1. 先手下 FB 腿"| BrokerFB
    BrokerFB <-->|"Unix Socket / 内网 mTLS"| Gateway
    Gateway --> Router --> Lock --> FSM
    FSM <--> CDP
    FSM --> W1 & W2
    W1 & W2 <-->|"真实浏览器环境 + 住宅代理"| FBVIP
    Watchdog --> W1 & W2
    Watchdog -.->|"触发验证码/掉线"| NoVNC
    Watchdog -.-> OPS
    Strategy -->|"2. 确认 FB 成交后瞬发对冲"| Relay
    FillSync -.->|"3. 异步查单补录"| Gateway
```

### 2.2 为什么 `fb-executor` 必须独立部署而非嵌在 Go 进程里？

| 维度 | 嵌入 Go 进程 (`chromedp`) | 独立 `fb-executor` 服务（推荐） |
| :--- | :--- | :--- |
| 稳定性隔离 | Chrome OOM / 僵尸进程容易拖垮整个策略进程 | 进程级/容器级隔离，Chrome 重启不影响 Poly/Predict WS |
| 反检测能力 | Go 侧 CDP 工具大多未修补 `Runtime.enable` 等检测向量 | **TypeScript + Patchright / Rebrowser-Playwright** 原生修补主流检测点，社区迭代最快 |
| 网络/地理解耦 | 必须和策略跑在同一台 AWS 机房（机房 IP 极易被 FB 风控） | `fb-executor` 可部署在**合规住宅/近源节点**，或每 Worker 走独立住宅 ISP 出口，通过内网/专线与 `arbopp` 通信 |
| 运维接管 | 无图形调试手段 | 天然挂载 `Xvfb + noVNC`，验证码/二次验证时人工 10 秒接管，无需重启策略 |

---

## 3. 核心套利时序：FB-First 串行对冲引擎

针对 `arbopp` 现有的 `yesno` 和 `onextwo` 策略，凡组合内包含 `PlatformFB`，执行流程改造如下：

```mermaid
sequenceDiagram
    autonumber
    participant S as strategy_entry (Go)
    participant E as fb-executor (Worker)
    participant FB as fb.vip 服务端
    participant H as 对冲腿 (Poly / Predict / SxBet)

    Note over S: 盘口触发：1/fbOdds + hedgePx + fee <= 1 - minProfit
    S->>S: 1. 占用 map_key 互斥锁 + 检查全局/单场风控 + 查 FB Worker 健康度
    S->>S: 2. 计算整数 stake = floor(targetQty / fbOdds)，反算预期 qty
    S->>E: 3. PlaceBet(client_order_id, match_id, market_id, selection, stake, min_odds, deadline=4500ms)

    E->>E: 4. 获取单账号锁 + 强制清空 BetSlip（防串关）
    E->>FB: 5. 预定位/点击盘口，CDP 拦截实时报价响应 (odds_live, smin, smax, ss)
    alt 盘口关闭 或 odds_live < min_odds 或 stake 超限
        E-->>S: 快速返回 REJECTED_PRECHECK (耗时 ~300-600ms)
        Note over S: 零成本放弃，不发对冲腿，释放锁
    else 校验通过
        E->>FB: 6. 输入 stake，关闭「接受更低赔率」，点击投注
        FB-->>E: 7. CDP 捕获真实下单 API 响应 (orderId, status, acceptedOdds, acceptedStake)
        alt 状态 = CONFIRMED (已接单)
            E-->>S: 返回 FILLED(orderId, acceptedOdds, acceptedStake, timing)
            S->>S: 8. 重算精确对冲份数 hedgeQty = acceptedStake * acceptedOdds
            S->>S: 9. 读当前内存最新对冲腿盘口，校验未突破止损滑点上限
            S->>H: 10. 瞬发 FAK / IOC 对冲单 (含跨节点 noderelay HEDGE)
            H-->>S: 返回对冲成交结果 → 异步落库 arb_binary_opportunity + orders
        else 状态 = REJECTED (拒单/变赔/封盘)
            E-->>S: 返回 NO_FILL(reason_code)
            Note over S: 安全退出，零敞口
        else 状态 = PENDING_CONFIRM (滚球确认中) 或 TIMEOUT (UNKNOWN)
            E->>FB: 11. 立即轮询订单列表接口 (最多至 hard_deadline)
            alt 查明 CONFIRMED
                E-->>S: 返回 FILLED → 进入步骤 8 对冲
            else 查明 REJECTED
                E-->>S: 返回 NO_FILL → 安全退出
            else 仍 UNKNOWN
                E-->>S: 返回 UNKNOWN + 截图路径
                S->>S: 12. 立即冻结该 map_key + 写 PENDING 订单 + 发飞书 P0 告警 (禁止重试!)
            end
        end
    end
```

### 3.1 对冲腿二次验价与滑点保护（关键风控）

在 FB 下单耗时（通常 0.8–2.5s）期间，Polymarket / Predict / SxBet 价格可能波动。因此步骤 9 必须分三档决策：

| 实时总成本 `C = 1/acceptedOdds + liveHedgeAsk + fee` | 处理动作 |
| :--- | :--- |
| **盈利区间**：`C <= 1 - min_profit` | 按 `liveHedgeAsk` 正常发 FAK 对冲，锁住套利利润 |
| **微亏止损对冲区间**：`1 - min_profit < C <= 1 + fb_hedge_max_slippage`（如 `1.015`） | **仍然立刻对冲！** 用极小确定性成本（≤1.5%）消除 100% 单边赌博敞口 |
| **流动性枯竭 / 穿仓区间**：对冲腿无盘口或 `C > 1 + fb_hedge_max_slippage` | 挂限时激进限价 / 分拆扫盘兜底，同时触发 **飞书 P0 单边敞口告警**，交由 `order_fill_sync` 与人工监控处理 |

> **1X2 三路策略（`onextwo`）特别规则**：当组合为 `FB (1腿) + Poly/Predict/SxBet (2腿)` 时，同样先打 FB，FB 确认后再**并发**打出其余 2 条 API 腿。若组合包含 2 条 FB 腿，**默认禁止实盘**（两笔慢确认串联风险不可控）。

---

## 4. `fb-executor` 浏览器执行引擎核心设计

### 4.1 确定性 7 步下单状态机（Deterministic Bet FSM）

每笔 `PlaceBet` 请求在拿到账号独占锁后，严格按状态机流转，**任一步失败即原地中止并归位页面**：

```text
[IDLE]
  │
  ▼ (1) IDEMPOTENCY_CHECK
  │     查本地 SQLite/内存幂等表：若 client_order_id 已存在，直接返回历史结果（严禁重复下注！）
  ▼ (2) CLEAN_ROOM_CHECK
  │     • 检查页面存活、登录态、账户余额 >= stake
  │     • 检查 BetSlip 注单栏：若有残留项，必须点击“全部清空”并校验数量 == 0（杜绝误下串关！）
  ▼ (3) FAST_NAVIGATE_AND_LOCATE
  │     • 优先命中「热页面缓存」：若当前 Tab 已在目标 match_id 详情页，耗时 ≈ 0ms
  │     • 否则通过 SPA Hash 路由直达赛事详情页（或左侧快速搜索 match_id），绝不从首页逐联赛翻页
  │     • 精准锁定盘口区块：按 (market_type=1005 独赢/1X2, period=1001 全场, selection_type=1/2/3) 定位按钮
  ▼ (4) CLICK_AND_LIVE_QUOTE_VERIFY  ★ 核心精度保障
  │     • 注册 CDP 响应监听器，点击目标赔率按钮，把选项加入 BetSlip
  │     • 捕获页面自动发出的校验请求响应（如 batchBetMatchMarketOfJumpLine 或对应 bet-check 接口）
  │     • 三重硬核验：
  │         (a) 响应中的 matchId / marketId / optionType 与请求 100% 一致（防点错场次/点错主客平！）
  │         (b) saleStatus == 1（未封盘）
  │         (c) liveOdds >= min_odds 且 smin <= stake <= smax
  │     • 任一不符 → 清空注单栏 → 返回 REJECTED_PRECHECK
  ▼ (5) STAKE_INPUT_AND_ODDS_RULE
  │     • 确认处于「单注（Single）」标签页，非串关页
  │     • 确认赔率接受策略设置为「仅接受更高赔率」或「不接受赔率变动」（绝不开启“接受任意赔率变动”！）
  │     • 以真实键盘事件输入格式化后的 stake（click → selectAll → Backspace → 拟人间隔 type），回读输入框 value 校验完全一致
  ▼ (6) SUBMIT_AND_CDP_CAPTURE  ★ 唯一真相源
  │     • 启动 CDP 监听目标下注接口（如 /v1/order/bet/singlePass 等，启动探测期自动标定并固化配置）
  │     • 点击「确认投注」按钮
  │     • 阻塞等待真实 HTTP Response（不依赖 UI 弹窗文案！）
  │     • 若页面弹出二次确认/赔率变动框：仅当新赔率 >= min_odds 时点击确认，否则取消
  ▼ (7) CONFIRM_AND_AUDIT
        • 解析 HTTP Response：提取 orderId、status、acceptedOdds、acceptedStake、rejectReason
        • 若返回“确认中/待审单”（滚球常见）：通过页面内同源会话轮询「未结算注单列表」直至终态或 deadline
        • 清理 BetSlip，记录耗时指标，异步保存脱敏回执与（仅异常时）截图 → 回到 [IDLE]
```

### 4.2 两种执行通道：DOM 拟真模式（默认） vs Page-Context 极速模式（进阶）

浏览器执行架构设计为**可插拔双模式**，共用同一套登录态、代理、指纹与风控守护：

| 对比项 | 模式 A：DOM 拟真交互 + CDP 抓包（**一期默认，强烈推荐**） | 模式 B：Page-Context 桥接调用（**二期灰度评估**） |
| :--- | :--- | :--- |
| 实现方式 | 真实鼠标轨迹/点击盘口/输入金额/点确认 + CDP 拦截真实响应 | 保持真实浏览器常驻页面，通过页面内部已挂载的 Store/HTTP 实例发起下单请求 |
| 单笔延迟 | 早盘 **800ms – 1.8s**（热页面可压到 **500–900ms**） | **250ms – 600ms** |
| 风控安全性 | **最高**：完整触发前端点击事件、焦点事件、鼠标轨迹与行为埋点 | **中等**：天然带齐 TLS/Cookie/动态加密头，但缺失鼠标/键盘交互埋点，需实测是否触发风控 |
| 前端改版抗性 | 依赖少量定位器（通过选择器配置热更新 + 语义定位降低脆弱度） | 依赖内部函数签名或接口加密结构 |
| 演进建议 | **全量首发模式**，先用小额实盘跑通稳定闭环与风控基准线 | 仅在抓全前端埋点确认无行为轨迹校验后，对低风险账号小流量灰度 |

### 4.3 极致提速优化：热页面预定位（Pre-Warming）与精准定位器

1. **热页面预定位（消除 1–3s 跳转耗时）**：
   - `strategy_entry` 监控到某场含 FB 的赛事进入**临近套利区**（例如 `cost <= 1.015`）或为重点关注场次时，异步向 `fb-executor` 推送 `PrewarmMatch(match_id)`。
   - 空闲 Worker 提前把页面切到该赛事详情页（`#/match/detail/{matchId}`），待真正套利信号到达时直接进入第 (4) 步，**省掉整段导航与渲染耗时**。
2. **定位器防脆设计（Anti-Brittle Selector Strategy）**：
   - **禁止使用脆弱的绝对 XPath 或编译后随机 hash class**（如 `.btn_3a9f2`）。
   - 采用**三级降级定位 + 协议层强制校验**：
     1. 优先拦截页面加载的 `getMatchDetail` JSON，拿到该场 `1005/1001` 盘口的精确选项顺序（主/平/客）与当前展示赔率；
     2. 通过稳定语义定位（模块标题 `1X2 / 独赢 / 全场独赢` + 选项文本/主客队名 + 对应赔率值）定位 DOM 节点；
     3. **最关键的安全网**：点完之后通过第 (4) 步的 CDP 拦截包校验服务端返回的 `marketId + optionType` 是否 100% 等于目标！就算 UI 改版导致点偏，**也会在点击下注前 100% 拦截阻断，绝不会下错单！**
3. **无用资源拦截提速**：
   - 通过 CDP 屏蔽视频直播流、动画球场（Animated Pitch / Match Tracker）、大尺寸广告图、统计第三方脚本，仅放行核心 JS/CSS/API，可将页面内存降低 50%+，渲染提速 2–3 倍。*(注意：不要屏蔽风控/验证码域名资源，避免触发异常标记)*

---

## 5. 反检测、账号存活与会话保活体系

体育盘口浏览器自动化，**能跑通不难，难的是账号活得久、不被限额、不频繁掉线**。

### 5.1 浏览器指纹与网络环境铁律

| 维度 | 生产标准配置 | 严禁行为 |
| :--- | :--- | :--- |
| 浏览器内核 | 真实 Chrome / Chromium + **Patchright / Rebrowser-Playwright**（去除 CDP `Runtime.enable` 特征与 `webdriver` 标识） | 使用未打补丁的默认 Playwright/Selenium |
| 运行模式 | **Headful 模式 + 虚拟显示 (`Xvfb`)**，保留完整 WebGL/Canvas/字体/音频上下文 | 使用旧版 `--headless` 或缺字体的精简 Alpine 容器 |
| 代理网络 | **1 账号 = 1 条固定静态住宅/ISP 代理**（地域与账号注册/常用地一致，优先香港/新加坡/台湾/东南亚低延迟线路） | AWS/GCP 机房 IP 直连、多账号共用同一出口 IP、频繁切换国家 IP |
| Profile 持久化 | 每个账号独立 `userDataDir` 持久化目录（保存 Cookie、LocalStorage、IndexedDB、缓存） | 每次重启清空白缓存重新登录 |
| 拟人行为节律 | 真实贝塞尔鼠标移动 + 随机微小偏移点击 + 逐字符抖动输入 + 下单间隙偶尔自然滚动/浏览 | 瞬移坐标 (0,0) 点击、毫秒级恒定间隔轮询 |

### 5.2 登录态保活与验证码人工接管（Human-in-the-Loop）

```mermaid
stateDiagram-v2
    [*] --> BOOTING: 启动 Worker 加载持久化 Profile
    BOOTING --> READY: 登录态有效 & 余额可读
    BOOTING --> NEED_AUTH: 未登录 / 触发验证码
    READY --> BUSY: 获取单账号锁执行 PlaceBet
    BUSY --> READY: 交易完成并清空 BetSlip
    BUSY --> DEGRADED: 连续 3 次超时 / 页面崩溃
    READY --> NEED_AUTH: 巡检检测到 401 / 踢下线 / 滑块弹窗
    NEED_AUTH --> READY: 人工通过受保护 noVNC 完成登录/过码
    DEGRADED --> BOOTING: 自动重建 Browser Context (保留 Profile)
```

- **会话看门狗（Session Watchdog）**：
  - 空闲时每 45–90s（带随机抖动）执行轻度页面保活、刷新余额、检测是否出现登录弹窗/踢下线提示/滑块风控框。
  - 一旦检测到 `NEED_AUTH`：
    1. 立即把该 Worker 从可交易池摘除（`/v1/fb/health` 返回不可交易）；
    2. 截屏并发送 **飞书告警**（附账号别名、原因、加密的临时 noVNC 链接）；
    3. 运维人员打开浏览器内嵌的 noVNC 画面，手动登录或滑动验证码，Watchdog 自动侦测到登录态恢复，**零重启切回 `READY`**。

### 5.3 防限额（Anti-Limiting）工程策略

FB 等庄家风控最核心的信号不仅是“是不是机器人”，更是**投注行为特征**：
1. **下注金额整数化**：严禁下 `$137.48` 这种一眼套利的零碎金额，统一按配置步长取整（如 5 / 10 的整数倍，并保留可控下浮）。
2. **禁止高频反复点选试探**：行情与限额仍由现有 `fb_feed.go` 轮询获取，**绝不用浏览器高频刷盘口**，浏览器只在真正命中套利时才出手点击。
3. **多账号轮询分流 + 冷却期**：同一赛事或同一联赛在多个账号间轮转，单账号单日/单小时交易频次与总流水设软上限。
4. **避免只打冷门小联赛的明显错价**：优先利用 `docs/sql/config_fb_market_sync.sql` 中已核对的主流高流动性联赛（英超、西甲、意甲、德甲、法甲、欧冠等），账号寿命可提升数倍。

---

## 6. 精确数学口径与防错设计

结合 `application/strategy/scripts/strategy_entry/fb_feed.go:255-274` 现有换算逻辑，统一全链路精度：

### 6.1 份数（Shares）与本金（Stake）双向换算

设策略目标净兑付份数为 $Q$（中奖时拿到 $Q$ 单位计价币），FB 欧赔为 $O$（`OddsType=1`，Decimal Odds），对应隐含价格 $P_{\text{FB}} = \frac{1}{O}$：

1. **下单前（策略 → FB Executor）**：
   - 理论本金：$S_{\text{raw}} = \frac{Q}{O} = Q \times P_{\text{FB}}$
   - 按 FB 整数/步长规则向下取整（防止超限或超预算）：
     $$S_{\text{order}} = \left\lfloor \frac{\min(S_{\text{raw}}, \text{smax}, \text{maxStakePerBet})}{\text{step}} \right\rfloor \times \text{step}$$
   - 强校验：$S_{\text{order}} \ge \text{smin}$ 且 $S_{\text{order}} \le \text{accountBalance}$
   - 设定最低可接受赔率（防变赔吃掉利润）：
     $$O_{\min} = \frac{1}{1 - P_{\text{hedge}} - \text{fee} - \text{minProfitBuffer}}$$
2. **成交后（FB Executor → 策略对冲腿）**：
   - 以 CDP 捕获的真实成交本金 $S_{\text{acc}}$ 与真实成交赔率 $O_{\text{acc}}$ 为准：
     $$\text{SendResult.Fill} = Q_{\text{acc}} = S_{\text{acc}} \times O_{\text{acc}}$$
   - 对冲腿（Polymarket / Predict / SxBet）严格按 $Q_{\text{acc}}$ 补齐净份额（若对冲腿是 Predict 扣份额手续费，复用现有 `es.OrderShares(buyYes, Q_acc)` 自动放大）。

### 6.2 币种一致性

- **强烈建议**：FB 账号直接开设 **USDT 计价账户**（与 Polymarket USDC / Predict USDT 近似 1:1，无汇兑敞口）。
- 若必须使用非 USD/USDT 币种（如 CNY）：
  - 在 `platform.extra_config` 增加 `fx_rate_source` 与 `fx_haircut_bps`（汇率安全垫，如 30 bps）；
  - 下单时 `stakeLocal = stakeUSD * fxRate`，回填 `Fill` 时折回 USD，并在 `orders` 扩展字段中同时记录原币种注额与汇率快照。

---

## 7. 服务接口契约（`arbopp` ↔ `fb-executor`）

通信建议：同机走 **Unix Domain Socket**，跨机走 **内网 VPC / WireGuard + mTLS + HMAC-SHA256 请求签名**。

### 7.1 `POST /v1/fb/place-bet`

```json
// Request
{
  "client_order_id": "se1k9z8x7abc",
  "arb_opp_no": "ARB202612040001",
  "map_key": "soccer|epl|2026-12-05|arsenal|chelsea",
  "match_id": 1234567,
  "market_id": 98765432,
  "market_type": 1005,
  "period": 1001,
  "selection_type": 1,
  "expected_odds": 2.35,
  "min_acceptable_odds": 2.31,
  "stake": 100,
  "currency": "USDT",
  "odds_accept_policy": "HIGHER_ONLY",
  "deadline_ms": 4500,
  "account_hint": ""
}
```

```json
// Response
{
  "client_order_id": "se1k9z8x7abc",
  "account_id": "fb_acc_01",
  "status": "CONFIRMED",
  "platform_order_id": "FB2026120499887766",
  "accepted_odds": 2.36,
  "accepted_stake": 100.0,
  "potential_payout": 236.0,
  "reject_code": "",
  "reject_reason": "",
  "timing": {
    "recv_ms": 1764810000100,
    "nav_done_ms": 1764810000220,
    "quote_verified_ms": 1764810000510,
    "submit_click_ms": 1764810000680,
    "exchange_ack_ms": 1764810001240,
    "known_ms": 1764810001245
  },
  "forensics_id": "20261204/se1k9z8x7abc"
}
```

**强枚举 `status` 语义（与 `arbopp` 状态机严格映射）**：

| `fb-executor` 状态 | 含义 | `arbopp` 策略动作 | `orders.status` |
| :--- | :--- | :--- | :--- |
| `CONFIRMED` | 服务端已确认接单 | **立即打对冲腿**，`Fill = accepted_stake * accepted_odds` | `FILLED` |
| `REJECTED_PRECHECK` | 点选后实时赔率/限额/封盘校验未通过，未提交 | 安全放弃，零敞口 | 不写实盘单或记 `NO_FILL` |
| `REJECTED_EXCHANGE` | 提交后被庄家明确拒单 | 安全放弃，零敞口 | `NO_FILL` |
| `PENDING_CONFIRM` | 滚球审核中，超过快路径窗口但已知单号 | 交由短轮询继续跟踪至终态，未确认前**不重下** | `PENDING` |
| `UNKNOWN` | 网络断开/超时/页面崩溃，无法确认是否成交 | **冻结 `map_key` + 飞书 P0 告警 + 禁止重试**，由回查任务确认 | `PENDING` / `ERROR` |

### 7.2 其他接口

- `GET /v1/fb/order/{client_order_id}`：供 `order_fill_sync` 回查 `PENDING_CONFIRM / UNKNOWN` 以及赛后结算状态（`SETTLED_WIN / SETTLED_LOSE / VOID / HALF_WIN`）。
- `POST /v1/fb/prewarm`：预定位热门 `match_id`，降低实盘延迟。
- `GET /v1/fb/health`：返回每个 Worker 状态（`READY / BUSY / NEED_AUTH / DEGRADED`）、账户余额、近 10 分钟成功率与 P95 耗时。

---

## 8. 与 `arbopp` 代码库的精准落地改造清单

无需推倒重来，沿着现有 DDD 分层做最小侵入式扩展：

| 序号 | 文件路径 | 改造内容 |
| :--- | :--- | :--- |
| 1 | `domain/http/entity/fb.go` | 新增 `FBPlaceBetReq`、`FBPlaceBetResp`、`FBOrderStatusResp`、`FBExecutorHealth` 等结构体 |
| 2 | `domain/http/repository/fb.go` | 新增 `FBExecutorRepo` 接口（与现有 `FBRepo` 行情接口分离，互不干扰） |
| 3 | `infrastructure/http/crypto/prediction/fb/executor_client.go` *(新建)* | 实现 `FBExecutorRepo`：连接 `fb-executor`，带超时、HMAC 鉴权、脱敏日志 |
| 4 | `boot/http_fb.go` & `boot/boot.go` | 从 `platform.extra_config` 读取 `executor_base_url` / `executor_secret` 注入 `FBExecutorRepo` |
| 5 | `application/strategy/scripts/strategy_entry/broker/fb.go` *(新建)* | 实现 `SendFB(...)`：解析 `oc.Config` 的 `match_id/market_id/selection_type`，完成 `qty→stake` 换算、调用 `PlaceBet`、填充 `watchgroup.SendResult` 与 `LegTiming` |
| 6 | `application/strategy/scripts/strategy_entry/watch_execution.go` | 移除第 38–40 行的 FB 拦截；根据 `fb_live_enabled` 与 `FBExecutorHealth` 决定是否放行真实下单 |
| 7 | `application/strategy/scripts/strategy_entry/strategy/yesno/grab.go` & `onextwo/grab.go` | **核心编排改造**：检测到组合包含 `PlatformFB` 且开启 FB 实盘时，走 `FireFBFirst(...)` 串行对冲路径（先 FB → 校验 `CONFIRMED` → 重算 `hedgeQty` → 打 Poly/Predict/SxBet，兼容跨节点 `noderelay`） |
| 8 | `application/strategy/scripts/orderfillsync/sync.go` | 注入 `FBExecutorRepo`，支持 FB 订单回查终态与回写 `arb_binary_opportunity.arb_profit_amount` |
| 9 | `docs/sql/migration_fb_executor_thresholds.sql` *(新建)* | 在 `config_strategy_threshold` 增加：`fb_live_enabled`(默认 0)、`fb_max_stake_per_bet`、`fb_max_daily_stake`、`fb_min_odds_buffer`、`fb_hedge_max_slippage`、`fb_place_timeout_ms`、`fb_stake_step` |

---

## 9. 可观测性、容灾与磁盘防爆设计

### 9.1 故障应急矩阵

| 故障场景 | 自动响应机制 |
| :--- | :--- |
| FB 赔率变差 / 封盘 | 第 (4) 步直接拦截，耗时 <600ms 返回 `REJECTED_PRECHECK`，零敞口 |
| FB 连续拒单 ≥ 3 次或限额骤降 | 自动将该账号标记 `COOLDOWN(15m)`，切换备用账号并发飞书提醒 |
| 出现滑块/图形验证码 | 自动摘除 Worker + 截图推送飞书 + 开放临时 noVNC 人工 10 秒过码 |
| FB 成交但对冲腿全部失败 | 立即触发 **飞书 P0 单边敞口告警**（附赛事、方向、金额），锁定 `map_key`，必要时在另一平台尝试次优对冲 |
| `fb-executor` 进程挂掉 / 断连 | `strategy_entry` 心跳检测 10s 内自动将 FB 降级为只监控/模拟，**不影响 Poly/Predict/SxBet 正常套利** |
| 浏览器内存泄漏 | 空闲超过 6 小时或单个 Chromium RSS > 1.2GB 时，自动在无单空闲窗口优雅重建 Page/Context |

### 9.2 审计取证与磁盘防爆（吸取生产教训）

浏览器截图与 HAR 极易吃满磁盘，必须强制内置硬限制：
1. **正常成交单**：只保存结构化 JSON 摘要（< 2KB/单），**不存全尺寸 PNG 截图**。
2. **异常单（`REJECTED_EXCHANGE / UNKNOWN / ERROR`）**：保存压缩 JPEG（质量 60，单张 < 80KB）+ 脱敏 CDP 响应体。
3. **强制磁盘配额与 TTL**：`fb-executor` 内置清理协程，取证目录上限 **500MB** 且超过 **3 天** 自动滚动删除；容器/服务日志限制最大 **200MB**。

---

## 10. 部署拓扑与资源规划

> **强烈建议不要把 Chrome 跑在当前 2C4G 且已放 MySQL 主库的 POLY 机器上！**（单 Chrome 实例常驻需 600MB–1.2GB 内存且吃 CPU）。

| 节点 | 推荐配置 | 部署内容 | 网络要求 |
| :--- | :--- | :--- | :--- |
| **FB 执行专用机** | **4 vCPU / 8 GB RAM / 50 GB SSD**（Ubuntu 24.04） | `fb-executor` + 2–4 个独立 Chromium Worker + `Xvfb` + 受限内网 `noVNC` | 每个 Worker 绑定 1 条独立静态住宅/ISP 代理（推荐香港/新加坡，距 `fb.vip` 源站延迟最低） |
| **互联链路** | WireGuard / AWS VPC 内网 | `arbopp` (`POLY` / `PRED` / `ALL`) ↔ `fb-executor` | mTLS + 防火墙白名单，仅允许策略节点访问 `fb-executor` 端口 |

---

## 11. 四阶段安全上线路线图（严禁一步到位）

### Phase 1：协议标定与 DOM 探测（1–2 天，0 资金风险）
- 用 Patchright 打开 `https://www.fb.vip/pc/index.html#/`，人工登录保存 Persistent Profile。
- 抓包标定关键接口 URL、字段与错误码：
  - 赛事详情页路由格式（如 `#/match/detail/{matchId}`）
  - 点击盘口触发的实时校验接口（确认 `matchId / marketId / optionType / odds / smin / smax / ss` 字段）
  - 正式下注提交接口与响应结构（确认 `orderId / status / acceptedOdds / acceptedStake`）
  - 未结算注单查询接口（供 `PENDING_CONFIRM` 与 `order_fill_sync` 回查）

### Phase 2：Shadow Dry-Run（只点到“确认投注”前一步，2–3 天）
- 跑通完整步骤 (1)→(5)：选场、清栏、点盘口、CDP 校验实时赔率/限额、填入金额，**唯独不点最终提交按钮**。
- 压测指标验收：
  - 定位准确率 **100%**（CDP 返回的 `marketId + optionType` 零错位）
  - 清栏成功率 **100%**（零串关残留）
  - 端到端到填额完成延迟 **P95 < 1.2s**
  - 连续运行 48 小时无掉线、无内存泄漏

### Phase 3：极小额实盘联调（`$5–$10 / 笔`，3–5 天）
- 打开 `fb_live_enabled=1`，设 `fb_max_stake_per_bet=10`，只放行早盘主流足球联赛（英超/欧冠等，避开滚球）。
- 重点验证：
  - FB 成交 → Poly/Predict/SxBet 串行对冲完整闭环
  - 赔率变动拒单、封盘拒单、`UNKNOWN` 熔断、人工 noVNC 过验证码演练
  - `order_fill_sync` 对账盈亏与实盘钱包余额 100% 吻合

### Phase 4：多账号热池放量（生产态）
- 扩充至 3–5 个独立账号（独立 Profile + 独立住宅代理 IP），接入 `PrewarmMatch` 热预定位。
- 持续观测账号存活周期、限额变化率（`smax` 衰减监控）、对冲滑点损耗，再按数据决定是否灰度模式 B（Page-Context 加速）。
