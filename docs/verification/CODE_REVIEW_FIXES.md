# 代码自检修复记录与工程权衡说明（Code Review Fixes）

> 记录日期：`2026-12-02`（针对 Phase 0–4 全量代码的静态走查、并发/内存/安全边界检查与回归修复）

本报告记录本轮代码自检发现的 **7 项实际问题**（1 项 P0、4 项 P1、2 项 P2）、修改动机与取舍，便于后续回溯与面试深入追问。

---

## 问题总览与修复对照表

| 优先级 | 问题摘要 | 涉及文件 / 符号 | 修改方式与关键理由 |
| --- | --- | --- | --- |
| **P0** | 单次连续运行全部 14 套集成测试触发单 IP `600 req/min` 限流墙（`429 rate_limited`） | [integration.mjs](file:///d:/MVP/miniverse-studio-backend/scripts/integration.mjs) | 在第 8 套结束后等待 60s 内存窗口自然滚过并清理 Redis `mv:rl:api:*`（**不重启 `api` 以免触发 Kafka Consumer Group 重平衡延迟，也不放宽生产 `limiter.go` 阈值**） |
| **P1** | `Matchmaker` `assignments` / `queues` 永不删除造成内存无界增长 | [matchmaker.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/matchmaker.go) (`sweepExpiredLocked`) | 引入 `queueTTL` / `assignmentTTL`（2m）惰性清扫与 `maxAssignments=4096` 上限；既避免开局瞬间客户端轮询 404，又消除内存泄漏 |
| **P1** | WS 升级放行任意 `Origin`（CSWSH 风险）、缺前置限流，且 `/internal/drain` 使用裸 goroutine | [routes.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/routes.go) (`checkWSOrigin`, `handleWS`, `handleInternalDrain`) | 增加 `checkWSOrigin`（生产要求同 `Host`，允许无 `Origin` 原生端，`sandbox` 允许本机回环跨端口）；升级前复用 `AllowRequest` 限流；改用受 `drainWG` 追踪的 `StartDrain` |
| **P1** | 对局结算 `_ = Settler.Settle(...)` 静默吞错 | [room.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) (`finishAndSettle`) | 增加 1 次短重试（150ms），仍失败则打 `slog.Error` 并写入 `Telemetry.RecordEvent("realtime_settle_failed")` 供 AI Ops 观测排查 |
| **P1** | 独立房服 `cmd/roomserver` 结算未传 `ActionLog`，漏过 C++20 `RuleCore` 反作弊复算 | [settlement.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/settlement.go)、[realtime_settle.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/realtime_settle.go) | 将 `ActionLog` 与 `StateHashUint64` 纳入 `RealtimeMatchSettlement` 契约并在 `SettleRealtimeMatch` 入口统一触发 C++20 `arena-v1` 校验，消除嵌入模式与独立部署的审计差异 |
| **P2** | `Registry.listInstances` 使用阻塞式 `redis.Keys` 全量扫描 | [registry.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/registry.go) (`listInstances`) | 改为游标 `SCAN` + 去重；避免 Redis key 增多时阻塞单线程事件循环 |
| **P2** | 旧文档死链与 Arena 前端重开局插值残留 | [0003 ADR](file:///d:/MVP/miniverse-studio-backend/docs/adr/0003-hybrid-consistency-and-ai-gateway.md)、[api.md](file:///d:/MVP/miniverse-studio-backend/docs/api.md)、[game.js](file:///d:/MVP/miniverse-studio-backend/player/web/public/games/arena/game.js) | 修复 `../UPGRADE_MASTER_PLAN.md` 与 `internal/service` 死链、补齐 `/v1/realtime/*` 契约，在 `startSession` 时 `renderPos.clear()` |

---

## 逐项修改深度解析

### 1. 集成测试全跑与限流策略的平衡（P0）
- **原问题**：新增 `remediation-workbench` 与 `realtime-runtime` 后，14 套测试连续在 ~45 秒内对同一本机网桥 IP 发出超过 600 次请求，导致第 9 套起首包命中 [limiter.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/limiter.go) 返回 `429`。
- **为何不直接调大限流阈值或直接 `restart api`**：`600 req/min/IP` 是 `gamebackend` 与安全测试的重要护栏；且最初尝试 `restart api` 时发现会打断 `miniverse-remediation-workers` 消费者连接并触发 Redpanda 消费者组重平衡延迟。因此改在测试编排脚本 [integration.mjs](file:///d:/MVP/miniverse-studio-backend/scripts/integration.mjs) 中段等待 60s 滑动窗滚过并清空沙盒 `mv:rl:api:*`，既不改产品配置也不中断 Kafka 消费，保证 14/14 套件一次平稳跑通。

### 2. `Matchmaker` 为什么用 TTL 惰性清理而不是立即删除或定时协程（P1）
- **原因**：
  1. 当最后一位玩家触发建房后，前面排队的玩家还会通过 `GET /matchmake/{queue}` 轮询获取票据，若建房瞬间删除 `assignments[queueID]` 会导致先到客户端 404；而若永久保留（原实现），每次匹配都会残留内存，且孤儿排队队列无法释放。
  2. 采用“写入口惰性 `sweepExpiredLocked` + 2 分钟 TTL + 4096 硬上限淘汰”无需额外后台 ticker goroutine，保持了 `goleak` 零额外协程生命周期负担。

### 3. WebSocket 边界校验与优雅退出收口（P1）
- **Origin 校验**：浏览器会自动把本地 Cookie 附带到任意站点发起的 WS 握手中（CSWSH 跨站 WebSocket 劫持）。`checkWSOrigin` 允许无 `Origin` 的原生/Godot/CLI 连接，对浏览器请求强制核验同 `Host`，仅在 `APP_ENV=sandbox` 下放行本机回环跨端口页面（如 `:18082` 调试页连 `:18080`）。
- **Upgrade 前限流**：`GET /v1/realtime/ws` 未经 `s.Handle(...)` 包装，补上 `AllowRequest` 检查可将恶意 WS 握手洪水挡在 TCP 升级分配缓冲区之前。
- **Drain 协程追踪**：`handleInternalDrain` 改用 `Registry.StartDrain(...)` 纳入 `drainWG`，确保进程退出调用 `Registry.Close()` 时必然等待所有 drain 逻辑退出，消除竞态与测试泄漏隐患。

### 4. 独立 `cmd/roomserver` 与嵌入模式的结算等价性（P1）
- **原差异**：`DirectSettler`（同进程嵌入）在房服侧预先调用 `VerifyArenaReplayWithRuleCore`，而 `HTTPSettler`（独立 `roomserver`）因之前没有把 `ActionLog` 传给 `/internal/realtime/settle`，导致独立部署模式下无法完成 C++20 确定性重放验证。
- **统一方案**：将 `VerifyArenaReplayWithRuleCore` 收口到 [SettleRealtimeMatch](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/realtime_settle.go) 事务开启之前执行——只要求调用方传齐 `Seed`、`StateHashUint64` 和 `ActionLog`。由此无论是嵌入模式还是多节点 `roomserver -> /internal/realtime/settle`，都能享有一致的 C++20 反作弊审计且不在 DB 事务内持锁阻塞 RPC。
- **失败可观测性**：房间 Actor 结算 `Settle()` 增加 1 次 150ms 重试，仍失败时记录 `slog.Error` 与 `realtime_settle_failed` 事件进 Telemetry 环形缓冲，避免玩家分数与 `realtime_matches` 静默丢失。

### 5. Redis 禁止 `KEYS` 全量扫描（P2）
- [registry.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/registry.go) 原 `r.redis.Keys("mv:rt:inst:*")` 会触发 Redis O(N) 阻塞。改为游标 `SCAN` + `seen` 去重，保证在 Redis 键空间增长时零阻塞。

---

## 回归验证

- `TestMatchmakerSweepsExpiredQueuesAndAssignments`（[realtime_test.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/realtime_test.go)）：验证超时孤儿队列与过期票据映射自动驱逐。
- `TestWSOriginValidationAndSettleFailureTelemetry`（[realtime_test.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/realtime_test.go)）：验证跨域 `Origin` 在生产模式拦截、Sandbox 回环放行，及结算失败产生 `realtime_settle_failed` 遥测事件。
- 全仓检查：`go test -count=1 ./...`（含 `goleak.VerifyTestMain`）、`go vet ./...`、`node scripts/integration.mjs`（单次连续 14/14 通过）及双端 Vite 构建。
