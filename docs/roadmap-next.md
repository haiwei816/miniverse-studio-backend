# MiniVerse 下一阶段迭代路线图（求职作品集 + 商业游戏双目标）

更新日期：2026-12-04。  
本文档记录「求职作品集」与「自研商业游戏」双目标下的下一阶段迭代优先级，与既有的正确性/上线验收清单 [mvp-follow-up.md](mvp-follow-up.md) 衔接使用：基础正确性与生产隔离遵循 `mvp-follow-up.md`，高价值架构演进与商业闭环按本文档推进。

---

## 核心原则

聚焦 **「面试官认可的架构硬核点 ∩ 个人商业游戏上线刚需」** 交集，集中个人精力单点穿透，不盲目对标 Nakama 做大而全的通用功能。

---

## 高优先级双收益清单

### P0：分布式 Matchmaker（内存态迁入 Redis）

- **涉及模块**：`backend/internal/realtime/matchmaker.go`、`backend/internal/realtime/matchmaker_store.go`、`backend/internal/realtime/routes.go`
- **改造要点**：
  - [x] 用 Redis ZSET + Lua 脚本替代单进程内存队列（`Matchmaker.queues` / `assignments` / 房间名册），消除多 API 副本部署下的匹配队列分裂问题（已落地 `matchmaker_store.go`，保留 `Redis == nil` 时内存降级；建房期间通过 `launching` 占位态返回 `status: "matching"`，并对残余玩家轮换 `queue_id` + 写入 `mv:rt:mq:passign:`）。
  - [x] 利用原子 Lua（`ZPOPMIN` + 失败回滚脚本）保证并发匹配下的防超配、防重复拉人与瞬态失败回滚（已通过双副本 `miniRESP2` 并发测试与真实 Docker `redis:7.4-alpine` Lua 实测 `TestRedisMatchmakerRealRedisLua`）。
  - [ ] 在真实多 API 实例 + Redis Compose 环境中补充多副本并发匹配端到端压测。
- **双收益**：
  - **求职**：补齐最后一块无状态水平扩展短板，覆盖高并发抢占与分布式一致性经典考点。
  - **商业**：保障线上服务不停服滚动发布与多实例扩容时的玩家正常匹配。

### P1：实时协议升级（Protobuf 二进制帧）+ 客户端预测对账

- **涉及模块**：`proto/rule.proto`（或新增 realtime proto）、`backend/internal/realtime/protocol.go`、`backend/internal/realtime/room.go`、`player/web/public/games/arena/game.js`、`backend/cmd/bench`
- **改造要点**：
  - [ ] 在实时 WebSocket 通道支持（或协商切换）Protobuf 二进制帧协议，减少文本传输开销。
  - [ ] 利用服务端已在 `PlayerState` 回传的 `last_input_seq`，在示例客户端落地最小客户端预测与状态对账（Reconciliation）。
  - [ ] 通过 `cmd/bench` 产出 JSON vs Protobuf 的带宽占用、序列化耗时与 P99 延迟量化对比数据。
- **双收益**：
  - **求职**：精准命中游戏服务器高频面试题（二进制协议序列化优化 + 状态同步预测与对账），附带可信基准对比。
  - **商业**：显著降低公网服务器带宽成本，并改善广域网弱网操作手感。

### P2：AI GameOps 真实大模型 Live 评测闭环

- **涉及模块**：`backend/cmd/eval`、`docs/verification/gateway-regression-eval.json`
- **改造要点**：
  - [ ] 接入真实主流大模型运行 `go run ./cmd/eval -mode=live -repeat=3`（`temperature=0`）。
  - [ ] 汇总并归档真实环境下的越狱拦截率、正常请求误杀率、Prompt Token 降本效果及失败案例复盘报告。
- **双收益**：
  - **求职**：形成“AI Agent 落地 + 确定性安全护栏 + 真实模型量化评测”完整证据链，超越纯 mock 演示。
  - **商业**：为一人独立运营商业游戏提供低风险的线上查账、圈选与批量补偿外挂。

### P3：单目标平台商业上线最小闭环

- **涉及模块**：`backend/internal/platformauth/adapter.go`、`backend/internal/gamebackend`、`sdk/godot`、`deploy/observability`
- **改造要点**：
  - [ ] 锁定首款商业游戏的唯一目标平台（当前优先 **Steam P2P 独立游戏路线**，具体落地方案见下方「Steam P2P 商业接入与数据运营方案」），仅打通该 1 个渠道的真实客户端票据登录验签。
  - [ ] 如涉及内购/DLC/发奖回调，实现平台凭证验证与幂等、防重放、乱序处理，直接落入 `grants` + `inventory_ledger` 权威账本。
  - [ ] 完成一套小规格公网环境部署（HTTPS/WSS + `deploy/observability` 核心告警演练）。
- **双收益**：
  - **求职**：具备真实渠道鉴权与线上事件/回调对账的闭环经验。
  - **商业**：打通游戏发行、看数据调优与公网稳定运营的最后一公里。

---

## 明确暂不做的边界（防个人精力分散）

1. **不做多引擎 SDK**：只深耕现有的 `sdk/godot` 与 Web 示例端，不分散精力去写 Unity / Unreal SDK。
2. **不提前做泛化社交套件**：好友、公会、聊天室、实时语音等重度运营功能，在首款商业游戏真正产生刚需前一律不写。
3. **不内嵌脚本虚拟机**：不在 Go 服务中强行引入 Lua / TypeScript 插件引擎，保持现有 Go + C++20 gRPC 的清晰性能与维护边界。
4. **不做房服崩溃跨节点热迁移**：维持当前“房服崩溃则进行中对局作废、已入队结算靠 Redis 重试恢复”的务实设计，保留文档中的工程权衡说明即可。

---

## Steam P2P 商业接入与数据运营方案（借鉴 Talo）

针对 **「Steam 发行 + P2P 联机 + 接入 MiniVerse 看数据与轻运营」** 的商业场景，借鉴 Talo（`TaloDev/backend`）面向独立游戏的产品建模，同时复用 MiniVerse 现有的 Go + MySQL + Redis + MCP 架构，不引入额外重型中间件。

### 1. 整体定位与流量分工

- **实时联机层（Steam 原生 P2P）**：帧/状态同步与大厅联机走 Steam Networking Sockets / Steam Lobby，零房服带宽成本。
- **数据与轻运营后端（MiniVerse）**：退居二线承载 **Steam 身份验签、行为埋点（Event）、统计聚合（Stats）、玩家反馈（Feedback）、零停机热配置（Live Config）、跨局存档/榜单与 AI 数据诊断**。
- **存储选型收敛**：初期直接复用现有 **MySQL 8.4 + Redis 7.4**（高并发写高峰可按需经 Redpanda 削峰落库），**不引入 ClickHouse** 等额外分析库，降低个人运维与机器成本。

### 2. Steam 真实票据验签

- **涉及文件**：`backend/internal/platformauth/adapter.go`、新增 `backend/internal/platformauth/steam.go`、`backend/internal/gamebackend/platform.go`、`backend/internal/gamebackend/platform_auth_limiter.go`
- **设计要点**：
  - 将 `platform.go` 中 `adapter(channel)` 的返回值由具体结构体 `platformauth.Sandbox` 重构为接口 `platformauth.PlatformAuth`，按环境与渠道注入真实实现或 sandbox 实现。
  - 新增 `platformauth.Steam`：在非 sandbox 环境下调用 Steam Web API `ISteamUserAuth/AuthenticateUserTicket/v1` 验证客户端提交的 `AuthSessionTicket`，解析出 `steamid` 作为渠道主体 `Subject`。
  - 可选开启 `ISteamUser/CheckAppOwnership/v2`（或结合票据返回的所有权状态）校验玩家是否拥有对应 `steam_app_id`，防止未购买账号或脚本刷接口污染统计数据。
  - 通过环境变量注入 `STEAM_WEB_API_KEY` 与 `game_id -> steam_app_id` 白名单映射；复用现有 `platform_nonces` 事务防重放与 `platform_auth_limiter.go` 限流；sandbox 环境保持隔离，生产缺失配置时显式报错且禁止回退到 mock。

### 3. 数据表与保留策略（新增迁移 `backend/migrations/030_steam_p2p_telemetry.sql`）

- **`telemetry_events`（行为埋点事件表）**：
  - 字段：`id`, `game_id`, `player_id`, `session_id`, `client_version`, `event_name`, `props_json`, `client_ts`, `created_at`（可选 `batch_id` + 唯一键辅助批次幂等）。
  - 索引：`(game_id, event_name, created_at)`、`(game_id, player_id, created_at)`、`(created_at)`。
  - 保留清理：接入 `backend/internal/database/cleanup.go`，沿用 `cleanupBatch = 1000` 分批按 `created_at` 清理过期原始事件（如默认保留 30 天）。
- **`game_stat_defs` / `player_stats` / `global_stats`（玩家与全局指标表）**：
  - `game_stat_defs` 定义指标键、聚合模式（`inc` / `max` / `min` / `set`）、单次上报合理上下界（`min_delta` / `max_delta` 或值域）与最小上报间隔（sanity bounds）。
  - `player_stats` 记录单玩家维度的累计/极值指标（如总游玩时长、通关次数、最高波次）；`global_stats` 记录全服维度聚合（如角色选用数、Boss 击杀数）。
- **`player_feedback`（玩家内嵌反馈表）**：
  - 字段：`id`, `game_id`, `player_id`, `category`（`bug` / `balance` / `suggestion` / `other`）, `client_version`, `scene`, `message`, `meta_json`, `status`（`open` / `triaged` / `resolved`）, `created_at`。
- **`live_configs`（零停机热配置表）**：
  - 字段：`game_id`, `env`, `version`, `etag`, `payload_json`, `updated_by`, `updated_at`，配合 Redis 缓存承载高频只读拉取。

### 4. HTTP API 契约（沿用 `/v1` 与 `/gm` 路由风格）

- **玩家 / SDK 侧（复用现有会话鉴权与限流）**：
  - `POST /v1/games/{game_id}/telemetry/events:batch`：单批上限 50 条、单条 `props_json` 上限 4KB，支持 `batch_id` 幂等去重。
  - `POST /v1/games/{game_id}/stats/{stat_key}/report`：校验 `game_stat_defs` 边界与频率后，原子更新 `player_stats` 与 `global_stats`（采用 `/report` 独立段以符合 Go `ServeMux` 路由规则）。
  - `POST /v1/games/{game_id}/feedback`：独立频率限制（如单玩家 10 分钟内最多 3 条），防垃圾刷屏。
  - `GET /v1/games/{game_id}/live-config`：支持 `ETag` / `If-None-Match`，未变更直接返回 `304 Not Modified`。
- **GM 运营台侧（复用现有 RBAC 与 `game_id` 作用域）**：
  - `GET /gm/games/{game_id}/telemetry/overview`：按时间窗与 `client_version` 聚合 DAU、关键事件计数与关卡漏斗对比。
  - `GET /gm/games/{game_id}/stats`：查看全服指标汇总与玩家分布。
  - `GET /gm/games/{game_id}/feedback`（支持分类/版本/状态筛选、分页与 CSV 导出）与 `PATCH /gm/games/{game_id}/feedback/{id}`（状态流转）。
  - `GET / PUT /gm/games/{game_id}/live-config`：保存时递增 `version`、重算 `etag`、主动失效 Redis 缓存并写入 GM 审计日志。

### 5. AI GameOps 联动

- **涉及文件**：`backend/internal/aiops/mcp_tools.go`
- **新增 2 个只读 MCP Tool**：
  - `query_telemetry_summary`：按 `game_id`、时间窗与 `client_version` 对比事件波动与关卡通过/退局漏斗。
  - `list_player_feedback`：按版本、分类与状态聚合高频玩家反馈摘要。
- **使用效果**：版本更新后可直接向 AI Ops Agent 提问排查异常（例如对比新旧版本的关卡阵亡率或退局率变化），沿用现有安全网关，零写风险。

### 6. Godot 4 SDK 改造（`sdk/godot/miniverse.gd`）

- **新增方法**：`login_steam(auth_ticket)`、`track_event(name, props)`、`report_stat(key, value)`、`submit_feedback(category, message, meta)`、`fetch_live_config()`。
- **可靠性铁律（绝不干扰主玩法）**：
  - 内存定长队列（如上限 200 条）+ 定时（每 30 秒）/ 满批（20 条）/ 切场景或退局时异步批量 `flush`。
  - 断网、超时或后端维护时**静默降级**，永不阻塞主线程或打断 Steam P2P 联机；队列满时丢弃最旧的非关键埋点。
  - `live-config` 拉取成功后写入本地隔离缓存文件，断网启动自动使用最近一次有效配置或内置默认值兜底。

### 7. GM 前端最小面板（`admin/web`）

- **数据概览页**：时间窗与客户端版本切换、DAU/关键事件趋势及关卡漏斗对比。
- **玩家反馈池**：按 `category` / `status` / `client_version` 筛选、一键导出 CSV 与标记处理状态。
- **Live Config 编辑器**：带 JSON 语法校验、当前版本与 `etag` 展示、发布前确认与变更记录查看。

### 8. Steam P2P 安全与隐私边界

- **防篡改边界**：P2P 房主和客户端默认不可信。`telemetry_events` 仅用于大盘趋势与平衡分析；`stats` 与排行榜在服务端强制做极值、频率和基本合理性过滤；若涉及高价值发奖，仍需服务端权威逻辑或对局凭证校验。
- **隐私合规**：仅采集与游戏行为相关的事件、版本号、反馈文本和 Steam 映射 ID，不采集玩家硬件信息或本地敏感数据，并在 Steam 商店页隐私政策中如实说明使用自建分析后端。

### 9. 分步施工顺序与验收清单（S1 → S4）

- [x] **S1**：新增迁移 `030_steam_p2p_telemetry.sql`（`ExpectedSchemaVersion = 30`，含 `(game_id, created_at)` 索引）+ `database/cleanup.go` 清理钩子 + `platformauth.Steam` 真实验签（含 Key 脱敏与 `502 platform_provider_unavailable` 映射）与 `adapter()` 接口重构（已完成真实 Docker `mysql:8.4` `001`–`030` 全套迁移验证；真实 Steam 开发者凭据真机验签待外部账号环境执行）。
- [x] **S2**：拆分为独立包 `backend/internal/gametelemetry`（统一走 `HandleRaw` 中间件、`INSERT IGNORE` + 无锁 `global_stats` upsert、`GROUP BY match_id` 退局率漏斗），实现 `/v1` 与 `/gm` 埋点/Stats/Feedback/Live Config 接口（已通过单测与真实 `mysql:8.4` `TestSteamTelemetryRealMySQL` 实库验证）。
- [x] **S3**：改造 `sdk/godot/miniverse.gd` 异步队列上报（断网/`429`/`5xx` 静默重入队）、热配置本地兜底，并新增 `sdk/godot/test_telemetry.gd` 与接入 `.github/workflows/ci.yml`（本机 PATH 未安装 `godot`，Godot headless 实跑待在 CI 或装有 Godot 4 的环境执行）。
- [x] **S4**：实现 `admin/web/src/views/telemetry.js` 3 个轻量面板（含热配置草稿防覆盖保护，`npm test` + `vite build` 通过）+ `aiops/mcp_tools.go` 2 个只读 MCP Tool（`query_telemetry_summary`、`list_player_feedback`）接入与回归测试。

---

## 分阶段推进节奏

1. **近期偏求职冲刺期**：优先完成 **P0（分布式 Matchmaker）** 与 **P2（AI 网关 Live 评测）**，改动集中且简历回报最高；有余力时继续推进 **P1（Protobuf + 预测对账基准）**。
2. **中期偏商业落地期（Steam P2P 游戏接入）**：停止纯平台向泛化开发，使用 `sdk/godot` 做出首款 Steam 商业游戏的最小可玩原型，再按 **S1 → S2 → S3 → S4** 顺序由真实玩法与测试反馈反推落地数据闭环。
