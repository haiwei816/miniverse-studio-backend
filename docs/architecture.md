# MiniVerse 系统架构全景与设计权衡（Why This Design）

**MiniVerse** 是一个面向多游戏接入的 **Go + C++20 模块化平台工程**，围绕 **Game Backend（通用游戏业务）**、**Real-Time Runtime（实时联机与房间引擎）** 与 **AI GameOps（受控 AI 运维安全闭环）** 三大子系统构建。

本文系统梳理整个代码仓库的**模块边界、核心数据流、每处关键选型“为什么这样用”以及取舍代价**，作为研发对齐与深度评审的一手索引。

---

## 一、三大子系统与代码地图

```mermaid
flowchart TB
  subgraph Clients["客户端 / 运营端"]
    PlayerWeb["Player Web (Vue 3) + Arena 20Hz Canvas"]
    GodotSDK["Godot 4.5.1 SDK (sky-island / card-game)"]
    GMWeb["GM Admin Web (Vue 3) / MCP Clients"]
  end

  subgraph Edge["接入与网关层"]
    Nginx["Nginx HTTP + /v1/realtime/ws Upgrade Proxy"]
    HTTPMux["Go HTTP Server (RequestID / TraceParent / Telemetry)"]
    WSGateway["WS Gateway (readPump / writePump + sendCh Backpressure)"]
  end

  subgraph Core["MiniVerse Core (backend/internal/*)"]
    GB["1. Game Backend\n(internal/gamebackend)\nauth · saves(CAS) · inventory_ledger\nboards · activities · dual-approval"]
    RT["2. Real-Time Runtime\n(internal/realtime + cmd/roomserver)\nmatchmaker · HMAC RoomTicket · 20Hz Actor\nDeltaRing last_seq · Graceful Drain"]
    AI["3. AI GameOps\n(internal/aiops + aigateway + mcp)\n17 MCP tools · 4-hook Safety Gateway\nCohort · Dry-Run · Canary · Undo"]
  end

  subgraph Infra["数据、消息与确定性计算底座"]
    MySQL[("MySQL 8.4\nAuthoritative Ledger + Outbox + realtime_matches")]
    Redis[("Redis 7.4\nZSET Leaderboards · Lua Fencing Lock\nL2 Cache · RT Heartbeat")]
    Kafka["Redpanda / Kafka\nAsync Batch Grant & Remediation + DLQ"]
    RuleCore["C++20 / gRPC RuleCore\n(card-v1 + arena-v1 Replay & Fuzz)"]
  end

  PlayerWeb & GodotSDK --> Nginx --> HTTPMux
  PlayerWeb -->|"WS /v1/realtime/ws"| Nginx --> WSGateway
  GMWeb --> HTTPMux
  HTTPMux --> GB & AI
  WSGateway --> RT
  RT -->|"Idempotent Settle (match_id)"| GB
  GB -.->|"gRPC card-v1 & arena-v1 Audit"| RuleCore
  AI -->|"Pending Proposals (gm_requests)"| GB
  AI -->|"Inspect & Drain (RealtimePort)"| RT
  GB --> MySQL & Redis & Kafka
  RT --> Redis
```

| 目录 / 入口 | 定位与职责 | 核心文件 |
| --- | --- | --- |
| `backend/cmd/api` | 主 API 进程，同进程装配 Game Backend + Embedded Real-Time Runtime + AI GameOps | [app.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/app/app.go) |
| `backend/cmd/roomserver` | 独立可水平扩展的有状态房服进程；接受 API `allocator` 调度并通过 `HTTPSettler` 回写结算 | [cmd/roomserver/main.go](file:///d:/MVP/miniverse-studio-backend/backend/cmd/roomserver/main.go) |
| `backend/cmd/migrate` | 带 MySQL Advisory Lock 与 SHA-256 校验和防篡改的独立迁移器（001–029） | [database.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/database/database.go) |
| `backend/cmd/mcp` | 标准 MCP Stdio 桥接器，对接本地 IDE / 桌面 AI 客户端 | [cmd/mcp](file:///d:/MVP/miniverse-studio-backend/backend/cmd/mcp/main.go) |
| `backend/internal/gamebackend` | 通用游戏后端：认证、云存档、活动、邮件、背包/欠债、榜单、Outbox、GM 审批 | [service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go) |
| `backend/internal/realtime` | 20Hz 状态同步 Room Actor、WS 网关、128 帧 `DeltaRing`、异步结算重试与远程分配 `Allocator` | [room.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) |
| `backend/internal/aiops` | 17 个 MCP 工具、Ops Agent、`cohort` / `dryrun` / `executor` / `undo` 处置闭环 | [service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go) |
| `backend/internal/aigateway` | 四钩子确定性 AI 安全网关（PII 脱敏、注入检测、Schema/OPA 策略、幻觉降级） | [policy.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go) |
| `backend/internal/{cache,lock,mq,resilience,telemetry}` | 基础设施子包：16 分片 LRU、Lua Hash-Tag Fencing 锁、Outbox/Kafka、熔断与自适应限流、Prometheus 遥测 | [lock.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/lock/lock.go) |
| `rulecore/` | 独立 C++20 gRPC 确定性规则核（`card-v1` + `arena-v1` 结算确定性复算与 20k Fuzz） | [arena_v1.cpp](file:///d:/MVP/miniverse-studio-backend/rulecore/arena_v1.cpp) |

---

## 二、关键架构选择：为什么这样用（Design Rationale）

### 1. 为什么采用“Go 模块化单体 + 窄端口接口”，而不是一上来拆微服务？
- **做法**：`gamebackend`、`realtime`、`aiops` 均位于同一 Go module 下，通过 `aiops.BackendPort`（[aiops/service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go#L18-L46)）、`realtime.BackendPort`（[port.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/port.go)）、`RealtimePort` 和 `CustomRequestHandler`（[gamebackend/service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go#L32-L36)）交互，零包级循环依赖。
- **为什么这样用**：
  - 资产敏感操作（邮件领取 + 背包入账 + 审计 + Outbox）可以直接复用**同一个 MySQL 本地 ACID 事务**，彻底省掉分布式事务（TCC/Seata）的协调开销与异常状态机；
  - 当实时连接数成为瓶颈时，`internal/realtime` 已通过 `allocator.PickInstance` + `REALTIME_ALLOCATION=local|remote|auto` 将新房间分配给独立 `cmd/roomserver`，并通过 `HTTPSettler` 回传 `/internal/realtime/settle` 与 `RequestInstanceDrain` 跨实例转发摘流。

### 2. 为什么核心资产坚持 MySQL 单事务 + 业务键，而非分布式事务？
- **做法**：云存档使用 `SELECT ... FOR UPDATE` 校验 `revision`（CAS 乐观锁，[saves.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/saves.go)）；发奖与消费通过 `grants(game_id,player_id,business_key)` 和 `inventory_requests` 唯一键防重；实时结算在 [realtime_settle.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/realtime_settle.go) 中强制忽略调用方奖励/板单字段与自报校验位，统一采用 `DefaultRealtimeRewardPolicy`，按 `match_id`（`INSERT IGNORE`）幂等落库并使用 `ON DUPLICATE KEY UPDATE reached_at=IF(VALUES(score)>score,VALUES(reached_at),reached_at), score=GREATEST(score,VALUES(score))` 消除高分覆盖竞赛。
- **为什么这样用**：网络重试、房服 `SettlementDispatcher` 至少一次重试、Kafka 至少一次投递都会产生重复请求。将幂等与单调边界收敛在权威数据库唯一键和单事务原子更新内，即便上层任意组件重放，也**零超发、零重复记分、零分数倒退**。

### 3. 为什么缓存使用“16 分片 LRU + Redis Pub/Sub + Singleflight”，排行榜用 ZSET 编码？
- **做法**：
  - `games` / `activities` 元数据读取高频但很少变更：采用 16 分片 FNV 哈希 LRU（避免大锁竞争与全量 `clear()` 抖动），写操作通过 Redis Pub/Sub 主动广播失效本地缓存；
  - 排行榜查询使用 Redis ZSET，并将 `score` 与 `reached_at` 纳秒时间戳做精确字典序编码（[leaderboard](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/boards.go)），用 `Singleflight` + 空值哨兵防击穿/穿透；
  - Redis 不可用时全部链路自动平滑退化为 MySQL 直查与本地限流桶。
- **为什么这样用**：ZSET 把原本每次 `nearby` 在事务内 `SELECT COUNT(*)` 的全表扫降到 O(log N)；而 Singleflight + Pub/Sub 则解决了多实例下本地 L1 缓存陈旧问题。

### 4. 为什么分布式锁除了 Watchdog 还要加 Fencing Token 与 SQL 边界？
- **做法**：[lock.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/lock/lock.go) 使用 `{key}` + `{key}:fence` Hash Tag 保证 Redis Cluster 同 slot，由 Lua 脚本原子执行 `SET key owner NX PX ttl` + `INCR {key}:fence` 颁发单调递增 `FencingToken()`，并真正消费在赛季结算事务 `settleBoardTx` 的 `UPDATE boards SET settle_fence=? WHERE ... AND settle_fence<?`（迁移 029）。
- **为什么这样用**：仅靠 Watchdog 无法解决长 GC STW 后陈旧持有者继续写入的问题；同时，考虑到 Redis 异步主从切换可能丢失最近 `INCR`（Kleppmann 边界），最终正确性仍由 MySQL `settle_fence` 单调守卫、`settled` 状态位及 `season:<id>:<season>` 唯一业务键兜底。

### 5. 为什么用 Transactional Outbox + Kafka，且异常日志必须走有界内存通道？
- **做法**：
  - 全服批量发奖与异常修复任务（`reward_batch` / `remediation_batch`）不直接调用 Kafka Producer，而是与审批提交在**同一数据库事务**写入 `outbox_events`，由 Relay 异步投递至 Redpanda（消费者查重 `mq_consumed_events`，失败进 DLQ）；
  - `ops_events` 异常日志在遭遇 `429` 突发洪峰时经过有界非阻塞内存通道（`opsWriter`）微批入库，队列满时直接丢弃并计入 `miniverse_ops_events_dropped_total`。
- **为什么这样用**：避免“数据库回滚但 Kafka 已发出幽灵消息”或“Kafka 抖动拖慢 GM 事务”，同时彻底切断“限流突发写异常日志反手打爆 MySQL 连接池”的级联雪崩路径。

### 6. 为什么 Real-Time Runtime 采用“Single-Goroutine Lock-Free Actor + 分离泵 + 真增量状态同步 + 异步结算”？
- **为什么不用 `sync.Mutex` 锁房间**：每个 `Room` 独占 1 个 Goroutine（[room.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go)），内部维护 `ArenaState` 与 `DeltaRing`，所有读写均发生在该协程内，彻底消除锁竞争与死锁；非 sandbox 仅允许 `hello` 首帧票据鉴权，单连接令牌桶（40 msg/s、burst 60）先于入队拦阻洪峰并在超 200 次丢包时断开 `input_flood`。
- **为什么采用服务器权威状态同步（非 lockstep）并做真增量压缩**：每 20 tick 输出完整关键帧，其余 tick 仅下发发生状态变化的玩家与 `orbs_added`/`orbs_removed` 增量列表（客户端按“先加后删”合并），并在 `PlayerState` 暴露 `last_input_seq`；每次广播仅执行一次 `json.Marshal` 再分发 `TrySendRaw`，250 房千人同测单 tick 服务端执行 P99 为 `765 μs`。
- **为什么要分离 `readPump` / `writePump` 与 `SettlementDispatcher`**：容量 64 的 `sendCh` 主动踢断慢消费者；赛后结算通过异步 `SettlementDispatcher` 投递并由 Redis `LMOVE` 持久化队列（`pending`/`processing`/`dead`）重试，不再阻塞房服 Actor。
- **为什么断线重连设计 `DeltaRing` + 降级机制**：每个房间保留最近 128 帧增量窗口。短断线重连携带 `last_seq` 可走 `delta_catchup` 补缺帧；超窗则自动回落 `snapshot_fallback` 下发全量快照。

### 7. 为什么引入独立 C++20 `RuleCore` 服务而非只用 Go 算一遍？
- **做法**：Go 在房间中执行实时步长与冷却权威裁剪（阻止客户端外挂输入并记录 `SuspiciousInputs`）；赛后通过 `verifyRealtimeSettlement` 将服务端记录的 `ActionLog` 送往 C++20 `RuleCore`（gRPC）跑 `arena-v1` / `card-v1` 独立确定性复算，强绑定校验 `Results` 分数、胜者与 64 位 FNV-1a 状态哈希，调用链路受 `CircuitBreaker`（5 次连续失败熔断 3 秒）保护。
- **为什么这样用**：
  - **准确边界**：`ActionLog` 存的是服务端裁剪后的步长，因此 C++20 回放防的是 **Go 与 C++ 实现分歧、结算报文被篡改、或房服节点失陷**，而不是直接防客户端外挂（后者由房服输入裁剪承担）；校验失败的对局仅落库审计（`rulecore_verified=0`）并**不发奖、不计分**；非 sandbox 下 RuleCore 不可达返回 `503` 交由 `SettlementDispatcher` 重试，避免误放行。

### 8. 为什么 AI GameOps 必须配“四钩子网关 + 前置门禁 + Dry-Run/Canary/Undo + 欠债账本”？
- **为什么不能靠 Prompt 管大模型**：Prompt 注入可绕过口头约束，因此必须在工具系统外加一层**确定性代码闸门**（[aigateway](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go)）：输入脱敏掩码 PII 与识别注入 → 调用前检查 JSON Schema、OPA 单笔限额（`10000`）、高危动作必选 `cohort_id` + `dry_run_summary` + `canary_size` 及循环熔断 → 输出裁剪保持合法 JSON → 幻觉工单号检测降级。
- **为什么全链路用“欠债表 (`inventory_debts`) + 灰度 + 快照 Undo”治线上误投放**：线上道具已被玩家消耗掉时，“简单跳过”会让黑产白嫖、“硬扣成负数”会炸游戏业务逻辑——改用**实际库存先归零、差额记入欠债表在后续获赠时自动抵扣**，并在写之前强制经过 `analyze_anomaly_cohort` → `dry_run_remediation` → `Canary` 首批试跑 → 异常时可基于操作前后快照触发 `remediation_undo` 一键回滚。

---

## 三、核心端到端数据流（Sequence Diagrams）

### 链路 A：Real-Time Runtime 匹配 → 20Hz 对局 → 断线 `last_seq` 追帧 → 跨语言结算

```mermaid
sequenceDiagram
  autonumber
  actor P1 as 玩家客户端 (WS)
  participant Nginx as Nginx (/v1/realtime/ws)
  participant MM as Matchmaker / WS Gateway
  participant Room as Room Actor (20Hz Arena-v1)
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
  Note over P1,Room: 弱网断线 180ms 后携带 last_seq 重连
  P1->>Room: hello {ticket, last_seq}
  Room-->>P1: welcome ("delta_catchup", missed_frames[])
  Room->>Room: MaxTicks 到达 -> GracefulClose 刷空 match_over -> SettlementDispatcher.Submit
  Room->>RC: Replay(version="arena-v1", seed, action_log)
  RC-->>Room: valid=true, score, state_hash=3442991113727572787
  Room->>DB: SettleRealtimeMatch (强绑定分数/哈希 + match_id 幂等 + GREATEST 写榜 + 策略奖励)
```

### 链路 B：AI GameOps 线上事故安全修复闭环

```mermaid
sequenceDiagram
  autonumber
  actor OP as 运营 (Operator)
  participant GW as 4-Hook AI Gateway
  participant Agent as Ops Agent + MCP (17 Tools)
  actor REV as 审批人 (Reviewer)
  participant MQ as Outbox + Redpanda Worker
  participant DB as MySQL Ledger & Debts

  OP->>GW: 发起群组异常排查与修复请求
  GW->>GW: Hook1 PII 掩码 + 注入检测
  Agent->>Agent: analyze_anomaly_cohort (分层 Tier 1/2/3 + CSV Checksum)
  Agent->>Agent: dry_run_remediation (模拟夹断/欠债/回滚影响人数)
  Agent->>GW: Hook2 Schema + OPA 检查 (校验 cohort_id + dry_run + canary>=1)
  Agent->>DB: 创建 gm_requests (kind="remediation_batch", state="pending")
  REV->>DB: POST /requests/{id}/approve (不可自审校验)
  DB->>MQ: 同事务写入 outbox_events -> Relay 投递 Kafka
  MQ->>DB: Canary 先行执行 -> 逐玩家快照留痕 (clawback / inventory_debts / save_rollback)
  Note over OP,DB: 若发现误判，可由 approval 触发 remediation_undo 逆向还原快照
```

---

## 四、已知限制（Known Limitations）

1. **Matchmaker 队列为单进程内存状态**：`Matchmaker.queues` 仅驻留单个 API 实例内存中，API 多副本部署会分裂匹配池（演进方向为迁入 Redis ZSET 队列）。
2. **房服宕机无房间热迁移**：`cmd/roomserver` 崩溃时进行中房间丢失按作废处理（已完成结算入队的记录通过 Redis `LMOVE` 恢复重试）。
3. **JSON over WebSocket 与 TCP 队头阻塞**：尚未迁移二进制 Protobuf/QUIC，弱网重传受 TCP 队头阻塞影响。
4. **未实现客户端预测与回滚**：服务端已在 `PlayerState` 输出 `last_input_seq`，Demo 客户端仅做插值展示，未开启预测重模拟。
