# MiniVerse 系统架构全景与设计权衡（Why This Design）

**MiniVerse** 是一个面向多游戏接入的 **Go + C++20 模块化平台工程**，围绕 **Game Backend & Steam P2P Ops（通用游戏业务与轻运营）**、**Real-Time Runtime（双模式实时房间引擎）** 与 **AI GameOps（受控 AI 运维安全闭环）** 三大子系统构建。

本文基于当前代码实现，梳理仓库的**模块边界、核心数据流、关键技术选型理由、取舍代价与已知限制**，作为研发对齐、架构评审与系统学习的一手索引。

---

## 一、三大子系统与代码地图

```mermaid
flowchart TB
  subgraph Clients["客户端 / 运营端"]
    PlayerWeb["Player Web (Vue 3) + Arena 20Hz Canvas"]
    GodotSDK["Godot 4 SDK / Steam P2P Client"]
    GMWeb["GM Admin Web (Vue 3) / MCP Clients"]
  end

  subgraph Edge["接入与网关层"]
    Nginx["Nginx HTTP + /v1/realtime/ws Upgrade Proxy"]
    HTTPMux["Go HTTP Server (RequestID / TraceParent / Telemetry)"]
    WSGateway["WS Gateway (readPump / writePump + sendCh=64 背压)"]
  end

  subgraph Core["MiniVerse Core (backend/internal/*)"]
    GB["1. Game Backend & Steam P2P Ops\n(gamebackend + gametelemetry + platformauth)\nSteam验签 · CAS云存档 · 权威库存/欠债账本\nZSET榜单 · 埋点漏斗/Stats/Feedback/热配置 · 双人审批"]
    RT["2. Real-Time Runtime\n(internal/realtime + cmd/roomserver)\nRedis Lua 分布式匹配 · HMAC RoomTicket\nRoom Actor (arena-v1 20Hz / relay-v1 Host中继)\n128帧 DeltaRing 追帧 · 异步结算重试 · 跨节点摘流"]
    AI["3. AI GameOps\n(aiops + aigateway + opsagent + mcp)\n19 MCP Tools + 3 Resources · 4钩子安全网关\nCohort 圈选 · Dry-Run · Canary · 快照 Undo"]
  end

  subgraph Infra["数据、消息与确定性计算底座"]
    MySQL[("MySQL 8.4\nAuthoritative Ledger + Outbox + realtime_matches\n+ Steam Telemetry/Stats/Feedback/LiveConfig")]
    Redis[("Redis 7.4\nZSET榜单 · Lua Fencing锁 · 分布式匹配队列\nL2缓存 · 房服心跳 · 结算 LMOVE 重试队列")]
    Kafka["Redpanda / Kafka\nAsync Batch Grant & Remediation + DLQ"]
    RuleCore["C++20 / gRPC RuleCore\n(card-v1 + arena-v1 确定性重放 & 20k Fuzz)"]
  end

  PlayerWeb & GodotSDK --> Nginx --> HTTPMux
  PlayerWeb & GodotSDK -->|"WS /v1/realtime/ws"| Nginx --> WSGateway
  GMWeb --> HTTPMux
  HTTPMux --> GB & AI
  WSGateway --> RT
  RT -->|"Idempotent Settle (match_id)"| GB
  GB -.->|"gRPC card-v1 & arena-v1 Audit"| RuleCore
  AI -->|"Pending Proposals (gm_requests)"| GB
  AI -->|"Inspect & Drain (RealtimePort)"| RT
  AI -->|"Telemetry & Feedback (TelemetryPort)"| GB
  GB --> MySQL & Redis & Kafka
  RT --> Redis
```

### 目录与入口地图

| 目录 / 入口 | 定位与职责 | 核心文件 |
| --- | --- | --- |
| `backend/cmd/api` | 主 API 进程，同进程装配 Game Backend + GameTelemetry + Embedded Real-Time Runtime + AI GameOps | [app.go](../backend/internal/app/app.go) |
| `backend/cmd/roomserver` | 独立可水平扩展的有状态房服进程；接受 API `allocator` 调度并通过 `HTTPSettler` 回写结算与跨节点摘流 | [cmd/roomserver/main.go](../backend/cmd/roomserver/main.go) |
| `backend/cmd/migrate` | 带 MySQL Advisory Lock 与 SHA-256 校验和防篡改的独立迁移器（`001`–`030`） | [database.go](../backend/internal/database/database.go) |
| `backend/cmd/mcp` | 标准 MCP Stdio 桥接器，对接本地 IDE / 桌面 AI 客户端 | [cmd/mcp/main.go](../backend/cmd/mcp/main.go) |
| `backend/cmd/bench` | 真实业务稳态与 WS 20Hz 爬坡压测工具 | [cmd/bench](../backend/cmd/bench) |
| `backend/cmd/eval` | 64 用例双模式（`ci-mock` / `live`）AI 安全网关与 Ops Agent 评测工具 | [cmd/eval](../backend/cmd/eval) |
| `backend/internal/gamebackend` | 通用游戏后端：认证、云存档 CAS、活动、邮件、背包/欠债账本、榜单、Outbox、双人 GM 审批、实时对局结算 | [service.go](../backend/internal/gamebackend/service.go) |
| `backend/internal/gametelemetry` | Steam P2P 轻运营子模块：批量行为埋点与退局率漏斗、无锁全局 Stats、防刷反馈池（含 CSV 导出）、`ETag`/`304` 热配置 | [service.go](../backend/internal/gametelemetry/service.go) |
| `backend/internal/platformauth` | 外部平台身份验签（Steam Web API `AuthenticateUserTicket` 与可选所有权校验） | [steam.go](../backend/internal/platformauth/steam.go) |
| `backend/internal/realtime` | 实时房间运行时：Redis Lua 分布式匹配、WS 网关、单协程 Room Actor、`Simulation` 双模式（`arena-v1` / `relay-v1`）、128 帧 `DeltaRing`、异步结算重试与远程分配 `Allocator` | [room.go](../backend/internal/realtime/room.go) · [simulation.go](../backend/internal/realtime/simulation.go) |
| `backend/internal/aiops` | 19 个 MCP 工具与 3 个只读资源、Ops Agent、`cohort` / `dryrun` / `executor` / `undo` 事故修复闭环 | [service.go](../backend/internal/aiops/service.go) · [mcp_tools.go](../backend/internal/aiops/mcp_tools.go) |
| `backend/internal/aigateway` | 四钩子确定性 AI 安全网关（PII 脱敏、注入检测、Schema/OPA 策略、LoopGuard、JSON 裁剪与幻觉降级） | [policy.go](../backend/internal/aigateway/policy.go) |
| `backend/internal/{cache,lock,mq,resilience,telemetry}` | 基础设施子包：16 分片 LRU、Lua Hash-Tag Fencing 锁、Outbox/Kafka、熔断与自适应限流、Prometheus 遥测 | [lock.go](../backend/internal/lock/lock.go) |
| `rulecore/` | 独立 C++20 gRPC 确定性规则核（`card-v1` + `arena-v1` 赛后复算与 20k Fuzz） | [arena_v1.cpp](../rulecore/arena_v1.cpp) · [card_v1.cpp](../rulecore/card_v1.cpp) |

---

## 二、关键架构选择：为什么这样用（Design Rationale）

### 1. 为什么采用“Go 模块化单体 + 窄端口接口”，而不是一上来拆微服务？
- **做法**：`gamebackend`、`gametelemetry`、`realtime`、`aiops` 同属一个 Go module，通过窄端口接口（`aiops.BackendPort`、`aiops.RealtimePort`、`aiops.TelemetryPort`、`gametelemetry.BackendPort`、`realtime.BackendPort`）解耦，在 `internal/app/app.go` 统一装配，零包级循环依赖。
- **为什么这样用**：
  - 资产敏感操作（邮件领取 + 背包入账 + 审计 + Outbox）直接复用**同一个 MySQL 本地 ACID 事务**，彻底省掉分布式事务（TCC/Seata）的协调开销与复杂异常状态机；
  - 当实时长连接成为横向扩展瓶颈时，`internal/realtime` 已支持通过 `REALTIME_ALLOCATION=local|remote|auto` 和 `allocator.PickInstance` 将新房间调度到独立 `cmd/roomserver`，通过 `HTTPSettler` 回传 `/internal/realtime/settle` 并通过 `RequestInstanceDrain` / `RequestInstanceResume` 跨实例转发摘流与恢复。

### 2. 为什么核心资产坚持 MySQL 单事务 + 业务唯一键，而非分布式事务？
- **做法**：
  - 云存档使用 `SELECT ... FOR UPDATE` 校验 `revision`（CAS 乐观锁，[saves.go](../backend/internal/gamebackend/saves.go)）；
  - 发奖与消费通过 `grants(game_id, player_id, business_key)` 和 `inventory_requests` 唯一键防重；
  - 实时结算（[realtime_settle.go](../backend/internal/gamebackend/realtime_settle.go)）强制忽略调用方传入的奖励/榜单/自报校验位字段，统一走服务端权威策略 `DefaultRealtimeRewardPolicy`：按 `match_id`（`INSERT IGNORE`）幂等落库，榜单更新使用 `GREATEST` 原子保高分，多人局（`len(Results) >= 2`）才向胜者发放道具奖励（业务键 `rt:<match_id>`）。
- **为什么这样用**：网络重试、房服 `SettlementDispatcher` 至少一次重试、Kafka 至少一次投递都会产生重复请求。将幂等与单调边界收敛在权威数据库唯一键和单事务原子更新内，即便上层任意组件重放，也能保证**零超发、零重复记分、零分数倒退**。

### 3. 为什么缓存用“16 分片 LRU + Redis Pub/Sub + Singleflight”，排行榜用 ZSET 编码？
- **做法**：
  - `games` / `activities` 等高频只读元数据使用 16 分片 FNV 哈希 LRU（降低全局锁竞争，避免全量 `clear()` 抖动），写操作通过 Redis Pub/Sub 主动广播失效各实例本地缓存；
  - 排行榜查询使用 Redis ZSET，将 `score` 与 `reached_at` 纳秒时间戳做精确字典序编码（[boards.go](../backend/internal/gamebackend/boards.go)），配合 `Singleflight` + 空值哨兵防击穿/穿透；
  - Redis 不可用时自动降级为 MySQL 直查与本地限流桶。
- **为什么这样用**：ZSET 将原本 `nearby` 查询在事务内的 `SELECT COUNT(*)` 全表扫描降为 `O(log N)`；Singleflight 与 Pub/Sub 则兼顾多实例本地 L1 缓存一致性与回源保护。

### 4. 为什么分布式锁除了 Watchdog 还要加 Fencing Token 与 SQL 单调边界？
- **做法**：[lock.go](../backend/internal/lock/lock.go) 使用 `{key}` + `{key}:fence` Hash Tag 保证 Redis Cluster 同 slot，由 Lua 脚本原子执行 `SET key owner NX PX ttl` + `INCR {key}:fence` 颁发单调递增 `FencingToken()`，并真正消费在赛季结算事务 `settleBoardTx` 的 `UPDATE boards SET settle_fence=? WHERE ... AND settle_fence<?`（迁移 `029`）。
- **为什么这样用**：仅靠 Watchdog 无法阻止长 GC STW 后陈旧持有者继续写入；同时考虑到 Redis 异步主从切换可能丢失最近 `INCR`（Kleppmann 边界），最终正确性仍由 MySQL `settle_fence` 单调守卫、`settled` 状态位及 `season:<id>:<season>` 唯一业务键兜底。

### 5. 为什么用 Transactional Outbox + Kafka，且异常日志必须走有界内存通道？
- **做法**：
  - 全服批量发奖与异常修复任务（`reward_batch` / `remediation_batch`）与审批提交在**同一数据库事务**写入 `outbox_events`，由 Relay 异步投递至 Redpanda（消费者查重 `mq_consumed_events`，失败入 DLQ）；
  - `ops_events` 异常日志在 `429` 洪峰下经由有界非阻塞内存通道（`opsWriter`）微批入库，队列满时直接丢弃并计入 `miniverse_ops_events_dropped_total`。
- **为什么这样用**：消除“数据库回滚但 Kafka 已发出幽灵消息”和“MQ 抖动拖慢 GM 事务”，同时切断“限流突发写异常日志反手打爆 MySQL 连接池”的级联雪崩路径。

### 6. 为什么 Steam P2P 商业接入与轻运营拆成独立 `gametelemetry` 子模块？
- **做法**：[gametelemetry/service.go](../backend/internal/gametelemetry/service.go)（对应迁移 `030_steam_p2p_telemetry.sql`）与 [platformauth/steam.go](../backend/internal/platformauth/steam.go) 专门承载面向 Steam P2P / 独立游戏的轻运营链路：
  - Steam Web API `AuthenticateUserTicket` 验签与可选所有权校验；
  - 批量埋点上报（单批最多 50 条、`batch_id` 幂等、客户端时间戳边界校验、自动聚合 `match_start` / `match_end` 退局率漏斗）；
  - 无锁全局 `stats` 指标上报与范围/步长/最小间隔防刷校验；
  - 防刷玩家反馈池（10 分钟最多 3 条）及 GM 状态流转与 CSV 导出；
  - 带 `ETag` / `If-None-Match` (`304 Not Modified`) 的零停机 `live-config` 热配置下发。
- **为什么这样用**：独立游戏或 Steam P2P 项目往往不需要自建重型战斗服，但刚需账号验签、退局率监控、热更新配置与玩家反馈收集；通过窄接口复用 `gamebackend` 的鉴权与数据库能力，同时把高频埋点/配置与核心资产表解耦。

### 7. 为什么 Real-Time Runtime 采用“Redis Lua 分布式匹配 + 单协程 Room Actor + `Simulation` 双模式 + 异步结算”？
- **分布式匹配与共享名册（[matchmaker_store.go](../backend/internal/realtime/matchmaker_store.go)）**：
  - 启用 Redis 时，通过 ZSET + Lua 脚本（`match_enqueue_v1` / `match_rollback_v1`）在多 API 副本间共享匹配队列、建房占位态（`launching`）、票据分配与房间名册（`mv:rt:roster:<room_id>`），建房失败可原子回滚队列；仅未配置 `REDIS_ADDR` 时退化为单进程内存队列。
- **WS 网关背压与防洪（[conn.go](../backend/internal/realtime/conn.go)）**：
  - `readPump` 与 `writePump` 分离，非 sandbox 下强制通过首帧 `hello` 提交 HMAC `RoomTicket`；
  - 单连接令牌桶限流（`40 msg/s`、burst `60`，累计丢包超 `200` 踢断 `input_flood`）；
  - 有界发送队列 `sendCh`（容量 `64`）配合单次 JSON 序列化广播（`TrySendRaw`），队列满即主动踢断慢消费者，防止单个卡顿 TCP 连接拖垮整房 tick。
- **单协程无锁 Room Actor 与 `Simulation` 双模式（[room.go](../backend/internal/realtime/room.go) · [simulation.go](../backend/internal/realtime/simulation.go)）**：
  - 每个房间独占 1 个 Goroutine，内部状态与 128 帧定长环形增量缓冲 `DeltaRing`（[ringbuf.go](../backend/internal/realtime/ringbuf.go)）天然线程封闭、零锁竞争；
  - 房间通过 `Simulation` 接口支持两种游戏模式：
    1. **`arena-v1`（[arena.go](../backend/internal/realtime/arena.go)）**：20Hz（50ms）服务器权威状态同步，每 20 tick 下发完整关键帧，中间帧仅发变化玩家与 `orbs_added`/`orbs_removed` 真增量，回传 `last_input_seq`；短断线携带 `last_seq` 走 `delta_catchup` 补帧，超 128 帧窗口降级 `snapshot_fallback`。
    2. **`relay-v1`（[relay_sim.go](../backend/internal/realtime/relay_sim.go)）**：游戏无关的 Host 权威中继模式。Peer 发送不透明 `intent` 单播给 Host，Host 广播 `state`/`snapshot`/`event` 并同样经由 `DeltaRing` 支持断线追帧；Host 断线时房间暂停并等待 `HostGraceTimeout`（默认 15s），超时未恢复则作废不结算；结算时通过 `ValidateRelayResults` 对照权威名册做严格结构与名次校验。
- **异步结算与持久化重试（[dispatcher.go](../backend/internal/realtime/dispatcher.go)）**：
  - `SettlementDispatcher` 将慢 IO 移出房间 Actor，瞬态失败进入 Redis `LMOVE`（`pending`/`processing`/`dead`）队列重试，永久性 4xx 校验拒绝直接进入 `dead` 死信队列。

### 8. 为什么引入独立 C++20 `RuleCore` 服务而非只用 Go 算一遍？
- **做法**：在 `arena-v1` 模式中，Go 房服实时执行步长与冷却权威裁剪（拦截外挂输入并记录 `SuspiciousInputs`）；赛后 `verifyRealtimeSettlement` 将服务端记录的权威 `ActionLog` 送往独立 C++20 `RuleCore`（gRPC）重放 `arena-v1` / `card-v1`，强绑定校验 `Results` 分数、胜者与 64 位 FNV-1a 状态哈希，调用链路受 `CircuitBreaker` 保护。
- **准确安全边界**：
  - `ActionLog` 记录的是服务端裁剪后的步长，因此 C++20 复算防的是 **Go/C++ 实现分歧、结算报文被篡改或房服节点失陷**，而不是直接防客户端外挂（外挂输入由房服裁剪负责）；
  - 校验失败的对局仅落库审计（`rulecore_verified=0`）并**零发奖、零计分**；非 sandbox 下 RuleCore 不可达返回 `503` 交由 `SettlementDispatcher` 重试，绝不静默放行。

### 9. 为什么 AI GameOps 必须配“四钩子网关 + 前置门禁 + Dry-Run/Canary/Undo + 欠债账本”？
- **确定性代码闸门（[aigateway/policy.go](../backend/internal/aigateway/policy.go)）**：Prompt 注入可绕过口头约束，因此工具系统外包裹 4 个确定性钩子：
  1. 输入 PII 脱敏与注入检测；
  2. 工具调用前 JSON Schema 校验 + OPA 业务策略（单笔奖励上限 `10000`、写操作必带 `reason`、批量修复必带 `cohort_id`/`csv_checksum` 锚定与 `dry_run_summary`，影响超过 `500` 人或含 `save_rollback` 时强制 `canary_size >= 1`）+ `LoopGuard` 死循环熔断；
  3. 输出合法 JSON 裁剪；
  4. 输出幻觉工单号检测与降级。
- **欠债表（`player_debts`）与快照回滚**：线上道具已被玩家消耗时，“跳过”会放纵黑产白嫖、“硬扣成负数”会破坏业务不变量——系统先将实际库存归零、差额记入 `player_debts` 待后续获赠自动抵扣；所有写提案仅生成 `pending` 审批单（`gm_requests`）需另一位管理员复核，批执行支持 Canary 灰度及基于前后快照的 `remediation_undo` 一键回滚。

---

## 三、核心端到端数据流（Sequence Diagrams）

### 链路 A：Real-Time Runtime 分布式匹配 → 20Hz 对局 → 断线 `last_seq` 追帧 → 跨语言结算

```mermaid
sequenceDiagram
  autonumber
  actor P1 as 玩家客户端 (WS)
  participant Nginx as Nginx (/v1/realtime/ws)
  participant MM as Matchmaker (Redis ZSET + Lua)
  participant Room as Room Actor (20Hz arena-v1)
  participant RC as C++20 RuleCore (gRPC)
  participant DB as MySQL + Redis ZSET

  P1->>MM: POST /v1/games/sky-island/realtime/matchmake
  MM-->>P1: matched + HMAC RoomTicket + ws_path / ws_url
  P1->>Nginx: WS Upgrade /v1/realtime/ws (Origin 校验 + IP 限流)
  P1->>Room: hello {ticket, last_seq=0}
  Room-->>P1: welcome (recovery_mode="fresh", seq=0)
  loop Every 50ms (20Hz Authoritative State Sync)
    P1->>Room: input {seq, dx, dy, dash} (tokenBucket 40/s)
    Room->>Room: validateAndClampInput + StepTick + DeltaRing.Push
    Room-->>P1: tick_delta (Keyframe every 20 ticks / diff, TrySendRaw)
  end
  Note over P1,Room: 弱网断线后携带 last_seq 重连
  P1->>Room: hello {ticket, last_seq}
  Room-->>P1: welcome ("delta_catchup", missed_frames[])
  Room->>Room: MaxTicks 到达 -> GracefulClose 刷空 match_over -> SettlementDispatcher.Submit
  Room->>RC: Replay(version="arena-v1", seed, action_log)
  RC-->>Room: valid=true, score, state_hash_uint64
  Room->>DB: SettleRealtimeMatch (强绑定分数/哈希 + match_id 幂等 + GREATEST 写榜 + 策略奖励)
```

### 链路 B：AI GameOps 线上事故安全修复闭环

```mermaid
sequenceDiagram
  autonumber
  actor OP as 运营 (Operator)
  participant GW as 4-Hook AI Gateway
  participant Agent as Ops Agent + MCP (19 Tools)
  actor REV as 审批人 (Reviewer)
  participant MQ as Outbox + Redpanda Worker
  participant DB as MySQL Ledger & Debts

  OP->>GW: 发起群组异常排查与修复请求
  GW->>GW: Hook1 PII 掩码 + 注入检测
  Agent->>Agent: analyze_anomaly_cohort (分层 Tier 1/2/3 + CSV Checksum)
  Agent->>Agent: dry_run_remediation (模拟夹断/欠债/回滚影响人数)
  Agent->>GW: Hook2 Schema + OPA 检查 (校验 cohort_id + dry_run + 高危 canary>=1)
  Agent->>DB: 创建 gm_requests (kind="remediation_batch", state="pending")
  REV->>DB: POST /requests/{id}/approve (不可自审校验)
  DB->>MQ: 同事务写入 outbox_events -> Relay 投递 Kafka
  MQ->>DB: Canary 先行执行 -> 逐玩家快照留痕 (clawback / player_debts / save_rollback)
  Note over OP,DB: 若发现误判，可由审批触发 remediation_undo 逆向还原快照
```

---

## 四、已知限制（Known Limitations）

1. **无 Redis 降级为单进程内存队列**：配置 `REDIS_ADDR` 时，匹配队列、建房占位态（`launching`）、票据分配与房间名册通过 Redis ZSET + Lua 跨 API 副本共享；仅在未配置 Redis 时退化为单进程内存队列。
2. **房服实例宕机对局作废**：实时房间状态驻留在房服进程内存中，未实现跨节点热迁移；若 `cmd/roomserver` 意外崩溃，进行中的对局将作废丢失（仅已完成结算入队的记录可通过 Redis `LMOVE` 队列恢复重试）。
3. **JSON over WebSocket 与 TCP 队头阻塞**：当前实时同步使用 JSON over WebSocket，尚未迁移二进制 Protobuf/QUIC，在高丢包或跨区广域网场景下存在文本带宽开销与 TCP 队头阻塞。
4. **未实现客户端预测与回滚**：服务端已在 `PlayerState` 回传 `last_input_seq` 确认号，但配套示例客户端（`player/web/public/games/arena/game.js`）仅做渲染插值，未开启客户端预测与状态回滚重模拟。
5. **语义越狱依赖正则与工具层联防**：Hook 1 输入检测基于规则/关键词匹配，不具备独立语义分类模型能力；对不触发工具调用的纯文本隐喻或编码改写，需依赖外部模型指令遵循或二阶段审核兜底。
