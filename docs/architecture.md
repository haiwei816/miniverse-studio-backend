# MiniVerse 架构总览（Multi-Game Backend & Real-Time Runtime Platform）

**MiniVerse** 是一个面向多游戏接入的 **Go + C++20 模块化平台工程**，将通用游戏业务后端（Game Backend）、低延迟实时联机房间引擎（Real-Time Runtime）与受控 AI 运维安全闭环（AI GameOps）收口在同一底座内，并以 **MySQL 权威账本 + Redis 分级加速 + Redpanda Outbox 异步总线** 保证高并发吞吐与严格资产生命周期一致性。

---

## 一、三大核心子系统与代码边界

```mermaid
flowchart TB
  subgraph Clients["客户端 / 运营端"]
    PlayerWeb["Player Web Portal + Arena Canvas Demo"]
    GodotSDK["Godot 4.5.1 SDK (sky-island / card-game)"]
    GMWeb["GM Admin Console (Vue 3) / MCP Clients"]
  end

  subgraph Edge["接入与网关层"]
    Nginx["Nginx HTTP + WS Upgrade Proxy"]
    HTTPMux["Go HTTP Server (RequestID / Trace / Telemetry)"]
    WSGateway["WS Gateway (readPump / writePump + sendCh Backpressure)"]
  end

  subgraph Core["MiniVerse Core (backend/internal/*)"]
    GB["1. Game Backend\n(internal/gamebackend)\nauth · saves(CAS) · inventory_ledger\nboards · activities · dual-approval"]
    RT["2. Real-Time Runtime\n(internal/realtime + cmd/roomserver)\nmatchmaker · HMAC RoomTicket · 20Hz Actor\nDeltaRing last_seq · Graceful Drain"]
    AI["3. AI GameOps\n(internal/aiops + aigateway + mcp)\n17 MCP tools · 4-hook Safety Gateway\nCohort · Dry-Run · Canary · Undo"]
  end

  subgraph Infra["数据与确定性校验底座"]
    MySQL[("MySQL 8.4\nAuthoritative Ledger + Outbox + realtime_matches")]
    Redis[("Redis 7.4\nZSET Leaderboards · Lua Fencing Lock\nL2 Cache · RT Heartbeat")]
    Kafka["Redpanda / Kafka\nAsync Batch Grant & Remediation"]
    RuleCore["C++20 / gRPC RuleCore\n(card-v1 + arena-v1 Replay & Fuzz)"]
  end

  PlayerWeb & GodotSDK --> Nginx --> HTTPMux
  PlayerWeb -->|"WS /v1/realtime/ws"| Nginx --> WSGateway
  GMWeb --> HTTPMux
  HTTPMux --> GB & AI
  WSGateway --> RT
  RT -->|"Idempotent Settle (match_id)"| GB
  RT -.->|"gRPC arena-v1 Audit"| RuleCore
  GB -.->|"gRPC card-v1 Replay"| RuleCore
  AI -->|"Pending Proposals (gm_requests)"| GB
  AI -->|"Inspect & Drain (RealtimePort)"| RT
  GB --> MySQL & Redis & Kafka
  RT --> Redis
```

---

## 二、分层一致性与关键工程机制

### 1. Game Backend（[internal/gamebackend](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go)）
- **核心账本强一致**：云存档（`saves` `revision` 乐观锁 `FOR UPDATE`）、邮件领取与背包增减（`grants` + `inventory_ledger` + `inventory_debts`）以及 GM 双人不可自审工单（`gm_requests`）均在 MySQL 单事务 + 唯一业务键内提交。
- **高频热读与防穿透/雪崩**：游戏配置/活动元信息使用 `internal/cache` 16 分片 LRU + Redis Pub/Sub 主动失效；排行榜采用 Redis ZSET 浮点字典序精确同分编码，辅以空值哨兵与 `Singleflight` 回源；到期赛季结算使用 `internal/lock` Redis Lua 分布式锁 + Watchdog 自动续期 + 单调递增 Fencing Token（`INCR key:fence`）。
- **异步削峰（Transactional Outbox + Redpanda）**：大规模补偿发奖、异常群组修复批任务（`batch_grant_jobs` / `remediation_jobs`）与审计/审批在同一事务写入 `outbox_events`，由 Relay 投递 Kafka 并在消费者侧以 `mq_consumed_events` 去重、失败转入 DLQ。

### 2. Real-Time Runtime（[internal/realtime](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) · [cmd/roomserver](file:///d:/MVP/miniverse-studio-backend/backend/cmd/roomserver/main.go) · [rulecore](file:///d:/MVP/miniverse-studio-backend/rulecore/arena_v1.cpp)）
- **Single-Goroutine Lock-Free Room Actor**：每个对局房间由独立 `Room` goroutine 独占驱动（20Hz，50ms tick），基于单调 epoch 锚点补偿 GC/调度抖动；外部输入与断线事件通过有界 channel 投递，状态变更零互斥锁竞争。
- **WS 分离读写与慢消费者摘除（[conn.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/conn.go)）**：`readPump` 与 `writePump` 分离并由 `sendCh`（容量 64）缓冲；若慢客户端写满队列，`TrySend` 立即关闭并摘除该连接，保证单个阻塞端绝不拖慢同房其他玩家的权威帧节奏。
- **增量追帧与全量降级恢复（[ringbuf.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/ringbuf.go)）**：每个房间维护 128 帧定长环形增量缓冲 `DeltaRing`。客户端重连携带 `last_seq` 时：若缓冲仍覆盖 `[last_seq+1, curSeq]` 则返回 `delta_catchup` 精准补帧；若断线过久滑出窗口则平滑降级为 `snapshot_fallback`。
- **独立房服与优雅摘流**：支持嵌入 `cmd/api` 运行或作为独立进程 `cmd/roomserver` 部署（通过 HMAC `RoomTicket` 校验身份、通过 `/internal/realtime/settle` 回写结算）。收到 `SIGTERM` 或 AI GameOps 批准 `instance_drain` 时进入 `Draining` 状态：拒绝新房分配，等待现役房间自然完赛并幂等结算（按 `match_id` 去重 + 更新 `arena/live` ZSET + 发放胜者奖励）。
- **跨语言确定性反作弊（Go ↔ C++20）**：服务端对玩家位移执行每 tick 合法步长裁剪（常规 `[-10, 10]`、20-tick 冷却冲刺 `[-25, 25]`）并标记可疑输入（`suspicious`），赛后压缩 `action_log` 送交 C++20 `RuleCore`（`arena-v1` gRPC）复算校验状态哈希（与 Go 保持位级一致 `XorShift32` + `FNV-1a`）。

### 3. AI GameOps（[internal/aiops](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go) · [internal/aigateway](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go) · [internal/opsagent](file:///d:/MVP/miniverse-studio-backend/backend/internal/opsagent/agent.go)）
- **17 个标准 MCP 工具（HTTP `/gm/mcp` 与 Stdio `cmd/mcp`）**：覆盖服务健康、实时房间巡检（`inspect_realtime_rooms`）、渐进式玩家摘要、Runbook BM25 检索、异常群体圈选（`analyze_anomaly_cohort`）、只读 Dry-Run 试算（`dry_run_remediation`）及 5 类人类复核提案工具（含 `propose_instance_drain` 与 `propose_remediation_batch`）。
- **四钩子确定性安全网关**：`LLMInput`（PII 双向脱敏 + 注入检测） → `ToolPreInvoke`（JSON Schema + OPA 阈值/Canary/人群绑定校验 + 死循环熔断） → `ToolPostInvoke`（大结果裁剪保持合法 JSON） → `LLMOutput`（Groundedness 幻觉工单号检测与降级）。
- **Human-in-the-Loop 双重防线**：AI 仅能创建 `state='pending'` 草案工单；高危批量处置必须先经过人群绑定与 Dry-Run，并强制设置 Canary 灰度；最终由另一位具备审批权的管理员复核生效，且支持基于快照的撤销作业（`remediation_undo`）。
