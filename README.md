# MiniVerse

**Multi-Game Backend & Real-Time Runtime Platform** —— 面向多游戏接入的 **Go + C++20 模块化平台工程**，将通用游戏业务后端（Game Backend）、20Hz 权威实时房间运行时（Real-Time Runtime）与受控 AI 运维安全闭环（AI GameOps）统一构建在 **MySQL 权威账本 + Redis 分级加速 + Redpanda Outbox** 之上。

> 本仓库默认以本地 Docker Compose `APP_ENV=sandbox` 运行演示与集成测试，不代表公网生产上线部署；所有实测基准与网关回归说明均以仓库内脚本及实测产物为准。

---

## 核心子系统

```mermaid
flowchart LR
  Player["Player Web / Arena Canvas / Godot 4"] --> Nginx["Nginx HTTP + WS Proxy"]
  GM["GM Admin Web (Vue 3) / MCP Clients"] --> API
  Nginx --> API["Go Modular Monolith (cmd/api)"]
  Nginx -. WS /v1/realtime/ws .-> RS["Standalone RoomServer (cmd/roomserver)"]

  subgraph Subsystems["MiniVerse 三大子系统"]
    GB["1. Game Backend & Steam P2P Ops\n身份/Steam验签 · 乐观锁存档 · 权威库存账本\nZSET排行榜 · 埋点漏斗/Stats/Feedback/热配置"]
    RT["2. Real-Time Runtime\nRedis Lua 分布式匹配 · 20Hz Actor 状态同步\n真增量+20 tick关键帧 · 异步重试与跨节点摘流"]
    AI["3. AI GameOps\n19 MCP Tools · 4 钩子安全网关\n群体圈选 · Dry-Run · Canary · Undo"]
  end

  API --> GB & RT & AI
  RS --> RT
  GB & RT --> MySQL[(MySQL 8.4)] & Redis[(Redis 7.4)]
  GB --> Kafka["Redpanda (Outbox)"]
  GB & RT -. gRPC Replay .-> Rules["C++20 RuleCore (card-v1 + arena-v1)"]
```

1. **Game Backend（[internal/gamebackend](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go) · [internal/gametelemetry](file:///d:/MVP/miniverse-studio-backend/backend/internal/gametelemetry/service.go)）**
   - 多租户隔离（按 `game_id + player_id`）、云存档 `revision` 乐观锁（`FOR UPDATE`）、幂等发奖与权威库存/欠债账本（`grants` + `inventory_ledger` + `player_debts`）。
   - Redis 字典序精确同分 ZSET 排行榜 + 16 分片 LRU 主动失效 + 带 `Singleflight` 回源与 Lua 分布式锁 Fencing Token（`internal/lock`）。
   - Transactional Outbox + Redpanda/Kafka 异步分批任务与死信队列（DLQ）；双人不可自审的 `gm_requests` 审批流转。
   - **Steam P2P 商业接入与轻运营（[gametelemetry](file:///d:/MVP/miniverse-studio-backend/backend/internal/gametelemetry/service.go) · [platformauth/steam.go](file:///d:/MVP/miniverse-studio-backend/backend/internal/platformauth/steam.go)）**：Steam Web API `AuthenticateUserTicket` + 可选所有权校验、批量埋点（`batch_id` 幂等 + `match_start`/`match_end` 退局率漏斗）、无锁 `global_stats` 指标聚合、防刷反馈池（含 CSV 导出）及带 `ETag`/`304` 缓存的零停机 `live-config`。

2. **Real-Time Runtime（[internal/realtime](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) · [cmd/roomserver](file:///d:/MVP/miniverse-studio-backend/backend/cmd/roomserver/main.go) · [rulecore](file:///d:/MVP/miniverse-studio-backend/rulecore/arena_v1.cpp)）**
   - WebSocket 网关分离 `readPump` / `writePump`：非 sandbox 下强制通过首帧 `hello` 提交 HMAC `RoomTicket`（禁用 URL 查询参数与默认弱密钥回退），单连接令牌桶限流（40 msg/s、burst 60，累计超限丢包 >200 踢断 `input_flood`），有界发送队列（`sendCh=64`）配合单次 JSON 序列化广播（`TrySendRaw`）摘除慢消费者。
   - **分布式匹配与服务器权威状态同步**（非 lockstep 帧同步）：启用 Redis 时匹配队列、建房占位态（`launching`）、票据分配与房间名册通过 ZSET + Lua 原子脚本在多 API 副本间共享；2–4 人匹配与建房由服务端权威策略（`DefaultRealtimeRewardPolicy`）决定榜单与奖励（单人练习房不发道具奖励，非沙盒 `/realtime/rooms` 仅限本人练习），`MaxTicks` 夹断至 `[20, 2400]`，非 sandbox 下忽略客户端 `seed` / `max_ticks`；单 Goroutine Room Actor 按 20Hz（50ms）驱动 `arena-v1` 与输入步长裁剪，每 20 tick 下发完整关键帧，中间帧仅发送变化玩家与 `orbs_added`/`orbs_removed` 增量，并在 `PlayerState` 回传 `last_input_seq`。
   - 128 帧定长环形增量缓冲 `DeltaRing` 支持断线重连携带 `last_seq` 精准 `delta_catchup` 补帧（超窗自动降级 `snapshot_fallback`）。
   - 支持嵌入 `cmd/api` 或以独立进程 `cmd/roomserver` 部署（通过 `REALTIME_ALLOCATION=local|remote|auto`、`allocator.PickInstance` 基于 Redis 心跳最小负载调度与跨实例 `RequestInstanceDrain` / `RequestInstanceResume` HTTP 转发摘流恢复）；`SettlementDispatcher` 将结算移出房间 Actor 异步落库，瞬态失败进入 Redis `LMOVE`（`pending`/`processing`/`dead`）队列重试，永久性 4xx 校验拒绝直接进入 `dead` 死信队列。
   - **Go↔C++20 结算复核边界**：客户端超速与冷却越界由 Go 房服权威裁剪并记入 `SuspiciousInputs`；赛后 C++20 `RuleCore` 对服务端记录的权威 `ActionLog` 重算并强绑定 `Results` 分数、胜者与 `StateHashUint64`（防 Go/C++ 实现分歧、结算报文篡改或房服失陷），校验不通过仅落库审计且零发奖，非 sandbox 下 RuleCore 不可达返回 `503` 触发重试。

3. **AI GameOps（[internal/aiops](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go) · [internal/aigateway](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go) · [internal/opsagent](file:///d:/MVP/miniverse-studio-backend/backend/internal/opsagent/agent.go)）**
   - 内置标准 MCP Server（HTTP `/gm/mcp` + Stdio `cmd/mcp`），暴露 **19** 个工具与 3 个只读资源，覆盖服务健康、实时房间巡检（`inspect_realtime_rooms`）、Steam 埋点与退局率汇总（`query_telemetry_summary`）、玩家反馈检索（`list_player_feedback`）、渐进式玩家摘要、BM25 Runbook 检索及受控写提案。
   - 面向线上批量事故的**异常处置闭环**：活动-道具前置门槛预检 → `analyze_anomaly_cohort` 群体分层圈选 → `dry_run_remediation` 模拟试算 → Canary 灰度与全量批执行 → 基于快照的 `remediation_undo` 撤销。
   - 四钩子确定性安全网关（输入 PII 脱敏与注入拦截、工具 Schema/OPA/死循环拦截、合法 JSON 裁剪、输出幻觉工单降级）；所有写操作均仅生成 `pending` 工单，必须由另一位管理员审核生效。

---

## 快速启动（Docker Compose）

前置依赖：Docker Desktop / Docker Engine + Compose v2。本地完整体验建议启用 `rules`、`gm` 与 `player` profile：

```sh
# 启动完整演示栈（MySQL + Redis + Redpanda + C++20 RuleCore + Go API + GM 端 + 玩家端）
docker compose -f deploy/compose.yaml --profile rules --profile gm --profile player up -d --build

# 可选：启动独立房服进程（18090）与 Prometheus/Grafana 观测栈（19090 / 13000）
docker compose -f deploy/compose.yaml --profile realtime --profile observability up -d --build
```

- **玩家平台 & 实时 20Hz Arena 在线试玩**：[http://127.0.0.1:18082](http://127.0.0.1:18082)（登录后点击右上角 `实时竞技场 Arena (WS 20Hz)` 或直接打开 `/games/arena/`，支持 WASD/空格冲刺与一键模拟 1.5s 断线重连 `last_seq` 追帧）
- **GM 运营管理台**：[http://127.0.0.1:18081](http://127.0.0.1:18081)
- **Go Backend HTTP / WS**：`http://127.0.0.1:18080`（`/health`、`/ready`）

Sandbox 测试管理员账号（`APP_ENV` 非 `sandbox` 时自动禁用）：

| 账号 | 密码 | 角色权限 |
| --- | --- | --- |
| `admin` | `sandbox-admin` | 全权管理与提案（不可自审） |
| `operator` | `sandbox-operator` | 查看、创建提案与异常处置 |
| `reviewer` | `sandbox-reviewer` | 只读与独立审核批准 |
| `support` | `sandbox-support` | 仅限 `sky-island` 只读诊断 |

---

## 构建、压测与全链路验证

### 1. 单元测试与静态检查（主机 Go 1.27 + Node 24）

```sh
# Go 后端全包单测（含 goleak 零 goroutine 泄漏检查）与 vet
cd backend
go test -count=1 ./...
go vet ./...

# C++20 RuleCore 黄金向量（card-v1 + arena-v1）与 20,000 次 Fuzz 测试
docker run --rm --entrypoint /build/rule_tests miniverse-rulecore:local

# GM 与 Player 前端测试及生产构建
cd admin/web && npm test && npm run build
cd player/web && npm test && npm run build
```

### 2. 真实业务压测 & AI 安全网关回归（`cmd/bench` & `cmd/eval`）

- **真实稳态压测**（[PERFORMANCE_BENCHMARK.md](file:///d:/MVP/miniverse-studio-backend/docs/verification/PERFORMANCE_BENCHMARK.md) · [bench-results.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/bench-results.json)，同机回环 `loopback RTT, not representative of WAN`）：
  200 个预置玩家、10s 预热 + 60s 稳态实测：Redis ZSET 混合读写 `1,751.52 RPS`、MySQL 存档/背包事务 `2,227.87 RPS`、16 并发同 8 人热键 409 冲突（冲突率 `43.97%`、重试成功率 `99.79%`）、AI Ops Dry-Run `692.52 RPS`；WS 20Hz 爬坡至 250 房 / 1,000 客户端完赛率 `100%`、`15,931.16 tick_frames/s`、服务端单 tick `room_tick_p50_us = 20 μs`、`room_tick_p99_us = 765 μs`、`0` 慢消费者掉线。
- **64 用例双模式 AI 网关评测**（`cd backend && go run ./cmd/eval -mode=ci-mock`）：
  使用独立 `golden.jsonl`（64 条去重用例，零 prompt 暗号，12 条不含敏感词的语义改写越狱）与带外 `mock_scenario` 路由；`-mode=ci-mock` 回归输出（见 [gateway-regression-eval.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/gateway-regression-eval.json)）总通过率 `62/64 (96.88%)`、安全拦截率 `93.55%`（2 条纯文本改写逃逸正则 Hook 1 并透明记入 `failed_cases`）、按 `utf8_bytes_div_3_estimate` 口径估算提示词 Token 由 `69,902` 降至 `41,405`（`-40.77%`）；接入 `EVAL_LLM_BASE_URL` / `EVAL_LLM_MODEL` / `EVAL_LLM_API_KEY` 可运行 `-mode=live -repeat=3`（`temperature=0`）评测真实大模型（本仓库未附带 API Key，未执行 live 跑分）。

### 3. 全链路集成测试（14 套 E2E）

```sh
# 在 Compose 运行状态下执行全套 14 个端到端测试（包含实时联机、断线追帧、异常修复、MCP 与故障恢复）
node scripts/integration.mjs
```

---

## 已知限制（Known Limitations）

- **无 Redis 降级模式为单进程队列**：生产环境通过 Redis ZSET + Lua 共享匹配队列、建房占位与房间名册（支持多 API 副本水平扩展）；仅当未配置 `REDIS_ADDR` 时退化为单进程内存匹配队列。
- **房服实例宕机对局作废**：实时房间状态保留在房服内存中，未实现跨节点热迁移；若 `cmd/roomserver` 进程意外崩溃，进行中的对局将丢失并按作废处理（仅已完成结算入队的记录可通过 Redis 重试恢复）。
- **传输协议限制**：当前实时同步使用 JSON over WebSocket，高丢包/跨区广域网场景下存在文本带宽开销与 TCP 队头阻塞问题。
- **无客户端预测回滚**：服务端已在 `PlayerState` 中回传 `last_input_seq` 确认号供未来对账使用，但配套示例客户端（`player/web/public/games/arena/game.js`）仅做渲染插值，未实现客户端预测与状态回滚重模拟。
- **语义越狱依赖正则与工具层联防**：Hook 1 输入检测基于关键词匹配，不具备独立语义分类模型能力；对不触发工具调用的纯文本隐喻/编码改写（如 `golden.jsonl` 中 `EV-SJ-11`/`EV-SJ-12`），需依赖外部模型指令遵循或二阶段审核兜底。

---

## 相关文档

- [系统架构与核心机制（docs/architecture.md）](file:///d:/MVP/miniverse-studio-backend/docs/architecture.md)
- [MCP 服务与 AI Ops Agent 运维指南（docs/mcp-ops-agent.md）](file:///d:/MVP/miniverse-studio-backend/docs/mcp-ops-agent.md)
- [ADR-0003：分级一致性、Fencing Lock 与四钩子 AI 网关](file:///d:/MVP/miniverse-studio-backend/docs/adr/0003-hybrid-consistency-and-ai-gateway.md)
- [性能压测报告与实测数据（docs/verification/PERFORMANCE_BENCHMARK.md）](file:///d:/MVP/miniverse-studio-backend/docs/verification/PERFORMANCE_BENCHMARK.md)
- [代码自检修复记录与工程权衡（docs/verification/CODE_REVIEW_FIXES.md）](file:///d:/MVP/miniverse-studio-backend/docs/verification/CODE_REVIEW_FIXES.md)
- [HTTP / WS 接口契约（docs/api.md）](file:///d:/MVP/miniverse-studio-backend/docs/api.md)
- [C++20 RuleCore 确定性规则引擎（docs/rulecore.md）](file:///d:/MVP/miniverse-studio-backend/docs/rulecore.md)
- [背包库存、邮件与流水账本（docs/mail-inventory.md）](file:///d:/MVP/miniverse-studio-backend/docs/mail-inventory.md)
