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
| `backend/cmd/roomserver` | 独立可水平扩展的有状态房服进程；通过 `HTTPSettler` 回写结算至 API | [cmd/roomserver/main.go](file:///d:/MVP/miniverse-studio-backend/backend/cmd/roomserver/main.go) |
| `backend/cmd/migrate` | 带 MySQL Advisory Lock 与 SHA-256 校验和防篡改的独立迁移器（001–028） | [database.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/database/database.go) |
| `backend/cmd/mcp` | 标准 MCP Stdio 桥接器，对接本地 IDE / 桌面 AI 客户端 | [cmd/mcp](file:///d:/MVP/miniverse-studio-backend/backend/cmd/mcp/main.go) |
| `backend/internal/gamebackend` | 通用游戏后端：认证、云存档、活动、邮件、背包/欠债、榜单、Outbox、GM 审批 | [service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go) |
| `backend/internal/realtime` | 20Hz Room Actor、WS 网关、128 帧 `DeltaRing`、匹配队列与摘流 `Registry` | [room.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) |
| `backend/internal/aiops` | 17 个 MCP 工具、Ops Agent、`cohort` / `dryrun` / `executor` / `undo` 处置闭环 | [service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go) |
| `backend/internal/aigateway` | 四钩子确定性 AI 安全网关（PII 脱敏、注入检测、Schema/OPA 策略、幻觉降级） | [policy.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go) |
| `backend/internal/{cache,lock,mq,resilience,telemetry}` | 基础设施子包：16 分片 LRU、Lua Fencing 锁、Outbox/Kafka、熔断与自适应限流、Prometheus 遥测 | [lock.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/lock/lock.go) |
| `rulecore/` | 独立 C++20 gRPC 确定性规则核（`card-v1` + `arena-v1` 反作弊复算与 20k Fuzz） | [arena_v1.cpp](file:///d:/MVP/miniverse-studio-backend/rulecore/arena_v1.cpp) |

---

## 二、关键架构选择：为什么这样用（Design Rationale）

### 1. 为什么采用“Go 模块化单体 + 窄端口接口”，而不是一上来拆微服务？
- **做法**：`gamebackend`、`realtime`、`aiops` 均位于同一 Go module 下，通过 `BackendPort`（[aiops/service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go#L18-L46)）、`RealtimePort` 和 `CustomRequestHandler`（[gamebackend/service.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go#L32-L36)）交互，零包级循环依赖。
- **为什么这样用**：
  - 资产敏感操作（邮件领取 + 背包入账 + 审计 + Outbox）可以直接复用**同一个 MySQL 本地 ACID 事务**，彻底省掉分布式事务（TCC/Seata）的协调开销与异常状态机；
  - 当实时连接数成为瓶颈时，`internal/realtime` 已天然通过 `Settler` 接口（`DirectSettler` vs `HTTPSettler`）与 `RoomTicket` HMAC 无状态鉴权解耦，无需改核心房间逻辑即可直接启动独立的 `cmd/roomserver` 进程横向扩容。

### 2. 为什么核心资产坚持 MySQL 单事务 + 业务键，而非分布式事务？
- **做法**：云存档使用 `SELECT ... FOR UPDATE` 校验 `revision`（CAS 乐观锁，[saves.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/saves.go)）；发奖与消费通过 `grants(game_id,player_id,business_key)` 和 `inventory_requests` 唯一键防重；实时结算通过 `realtime_matches.match_id` 主键（`INSERT IGNORE` + `RowsAffected` 判重，[realtime_settle.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/realtime_settle.go#L64-L82)）与 `"rt:" + match_id` 奖品键幂等落库。
- **为什么这样用**：网络重试、房服 `Settle` 重试、Kafka 至少一次投递都会产生重复请求。将幂等语义收敛在权威数据库唯一键和单事务锁内，即便上层任意组件重放，也**零超发、零重复记分**。

### 3. 为什么缓存使用“16 分片 LRU + Redis Pub/Sub + Singleflight”，排行榜用 ZSET 编码？
- **做法**：
  - `games` / `activities` 元数据读取高频但很少变更：采用 16 分片 FNV 哈希 LRU（避免大锁竞争与全量 `clear()` 抖动），写操作通过 Redis Pub/Sub 主动广播失效本地缓存；
  - 排行榜查询使用 Redis ZSET，并将 `score` 与 `reached_at` 纳秒时间戳做精确字典序编码（[leaderboard](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/boards.go)），用 `Singleflight` + 空值哨兵防击穿/穿透；
  - Redis 不可用时全部链路自动平滑退化为 MySQL 直查与本地限流桶。
- **为什么这样用**：ZSET 把原本每次 `nearby` 在事务内 `SELECT COUNT(*)` 的全表扫降到 O(log N)；而 Singleflight + Pub/Sub 则解决了多实例下本地 L1 缓存陈旧问题。

### 4. 为什么分布式锁除了 Watchdog 还要加 Fencing Token？
- **做法**：[lock.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/lock/lock.go) 使用 Lua 脚本原子执行 `SET key owner NX PX ttl` + `INCR key:fence`，在 `Lease` 上暴露单调递增 `FencingToken()`，并配合 Watchdog 以 `ttl/3` 续期及 Owner 校验安全解锁。
- **为什么这样用**：仅靠 Watchdog 无法解决进程因长期 GC STW 或网络分区挂起后锁已过期、新持有者已接管资源的问题。单调递增的 Fencing Token 与下游 MySQL `settled` 状态位协同，让陈旧持有者在恢复后绝对无法覆盖新持有者的写入。

### 5. 为什么用 Transactional Outbox + Kafka，且异常日志必须走有界内存通道？
- **做法**：
  - 全服批量发奖与异常修复任务（`reward_batch` / `remediation_batch`）不直接调用 Kafka Producer，而是与审批提交在**同一数据库事务**写入 `outbox_events`，由 Relay 异步投递至 Redpanda（消费者查重 `mq_consumed_events`，失败进 DLQ）；
  - `ops_events` 异常日志在遭遇 `429` 突发洪峰时经过有界非阻塞内存通道（`opsWriter`）微批入库，队列满时直接丢弃并计入 `miniverse_ops_events_dropped_total`。
- **为什么这样用**：避免“数据库回滚但 Kafka 已发出幽灵消息”或“Kafka 抖动拖慢 GM 事务”，同时彻底切断“限流突发写异常日志反手打爆 MySQL 连接池”的级联雪崩路径。

### 6. 为什么 Real-Time Runtime 采用“Single-Goroutine Lock-Free Actor + 分离泵 + DeltaRing”？
- **为什么不用 `sync.Mutex` 锁房间**：每个 `Room` 独占 1 个 Goroutine（[room.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go#L149-L191)），内部维护 `ArenaState` 与 `DeltaRing`，所有读写均发生在该协程内，彻底消除多线程读写状态锁竞争与死锁风险；外部输入/连接/退出只通过有界 Channel 投递。
- **为什么用 Epoch 锚点控制 20Hz Tick**：用 `nextTick = nextTick.Add(50ms)` 而不是 `time.Sleep(50ms)`，避免 GC 或广播序列化耗时造成节拍持续向后漂移。
- **为什么要分离 `readPump` / `writePump` 并加 `sendCh(64)` 丢弃慢消费者**：如果在房间循环里同步写 TCP Socket，只要一名玩家弱网阻塞内核发送窗口，整个房间其他玩家会一起卡死；引入容量 64 的 `sendCh` 与非阻塞 `TrySend`，一旦慢端写满队列就果断关闭摘除该连接（同房其余玩家 0 感知），并区分 `Close()`（强断开）与 `GracefulClose()`（在唯一写协程 `writePump` 内刷空待发的 `match_over` 帧再发 Close 帧，杜绝并发写 Race）。
- **为什么断线重连设计 `DeltaRing` + 降级机制**：每个房间保留最近 128 帧增量窗口。短断线重连携带 `last_seq` 可走 `delta_catchup` 仅补缺帧省流量；一旦断线超过 6.4 秒滑出窗口，则自动回落 `snapshot_fallback` 下发全量快照确保绝对正确。

### 7. 为什么引入独立 C++20 `RuleCore` 服务而非全用 Go 算一遍？
- **做法**：Go 在房间中执行实时步长裁剪保证联机手感与防显著穿墙；赛后把整数压缩的 `action_log` 送往 C++20 `RuleCore` 服务（gRPC）跑 `arena-v1` / `card-v1` 独立确定性复算并比对 64 位 FNV-1a 状态哈希，调用链路受 `CircuitBreaker`（5 次连续失败熔断 3 秒）保护。
- **为什么这样用**：
  - 展现跨语言高性能定点数/整数物理审计边界：禁用浮点运算，两边共享完全一致的 `XorShift32` PRNG 和坐标步长约束；
  - 通过独立进程与熔断器隔离高开销或重规则校验模块——即便 `RuleCore` 宕机，普通登录、存档、发奖、房间运行全都不中断（只降级标记 `rulecore_verified=NULL`）。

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
  MM-->>P1: matched + HMAC RoomTicket + /v1/realtime/ws
  P1->>Nginx: GET /v1/realtime/ws?ticket=... (Origin 校验 + IP 限流)
  Nginx->>Room: Attach(conn, last_seq=0)
  Room-->>P1: welcome (recovery_mode="fresh", seq=0)
  loop Every 50ms (20Hz Authoritative)
    P1->>Room: input {dx, dy, dash}
    Room->>Room: validateAndClampInput + StepTick + DeltaRing.Push
    Room-->>P1: tick_delta (via bounded sendCh + writePump)
  end
  Note over P1,Room: 弱网断线 180ms 后携带 last_seq 重连
  P1->>Room: hello {ticket, last_seq}
  Room-->>P1: welcome ("delta_catchup", missed_frames[])
  Room->>Room: MaxTicks 到达 -> GracefulClose 刷空 match_over
  Room->>RC: Replay(version="arena-v1", seed, action_log)
  RC-->>Room: valid=true, state_hash=3442991113727572787
  Room->>DB: SettleRealtimeMatch (match_id 幂等写入 + 更新 arena/live ZSET + 奖励)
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
