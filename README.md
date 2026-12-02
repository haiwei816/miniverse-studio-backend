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
    GB["1. Game Backend\n身份 · 乐观锁存档 · 权威库存账本\nZSET 排行榜 · Outbox 批量任务"]
    RT["2. Real-Time Runtime\n匹配与 HMAC Ticket · 20Hz Room Actor\nlast_seq 增量追帧 · 优雅摘流"]
    AI["3. AI GameOps\n17 MCP Tools · 4 钩子安全网关\n群体圈选 · Dry-Run · Canary · Undo"]
  end

  API --> GB & RT & AI
  RS --> RT
  GB & RT --> MySQL[(MySQL 8.4)] & Redis[(Redis 7.4)]
  GB --> Kafka["Redpanda (Outbox)"]
  GB & RT -. gRPC Replay .-> Rules["C++20 RuleCore (card-v1 + arena-v1)"]
```

1. **Game Backend（[internal/gamebackend](file:///d:/MVP/miniverse-studio-backend/backend/internal/gamebackend/service.go)）**
   - 多租户隔离（按 `game_id + player_id`）、云存档 `revision` 乐观锁（`FOR UPDATE`）、幂等发奖与权威库存/欠债账本（`grants` + `inventory_ledger` + `inventory_debts`）。
   - Redis 字典序精确同分 ZSET 排行榜 + 16 分片 LRU 主动失效 + 带 `Singleflight` 回源与 Lua 分布式锁 Fencing Token（`internal/lock`）。
   - Transactional Outbox + Redpanda/Kafka 异步分批任务与死信队列（DLQ）；双人不可自审的 `gm_requests` 审批流转。

2. **Real-Time Runtime（[internal/realtime](file:///d:/MVP/miniverse-studio-backend/backend/internal/realtime/room.go) · [cmd/roomserver](file:///d:/MVP/miniverse-studio-backend/backend/cmd/roomserver/main.go) · [rulecore](file:///d:/MVP/miniverse-studio-backend/rulecore/arena_v1.cpp)）**
   - WebSocket 网关分离 `readPump` / `writePump`，有界发送队列（`sendCh`）慢消费者非阻塞摘除，防止慢连接拖垮同房 tick。
   - 2–4 人匹配与 HMAC 签名 `RoomTicket`；单 Goroutine 无锁 Room Actor 按 20Hz（50ms）锚点驱动 `arena-v1` 权威逻辑与步长反作弊裁剪。
   - 128 帧定长环形增量缓冲 `DeltaRing` 支持断线重连携带 `last_seq` 精准 `delta_catchup` 补帧（超窗自动降级 `snapshot_fallback`）。
   - 支持嵌入 `cmd/api` 或以独立进程 `cmd/roomserver` 部署；支持 `SIGTERM` 与 MCP 审批触发实例 `Draining` 优雅摘流，并在 `match_over` 后按 `match_id` 幂等落库（`realtime_matches`）与更新 `arena/live` 排行榜。
   - C++20 `RuleCore`（`-Wall -Wextra -Werror`）模块化封装 `card-v1` 与 `arena-v1`，与 Go 保持位级一致 `XorShift32` + `FNV-1a` 哈希校验。

3. **AI GameOps（[internal/aiops](file:///d:/MVP/miniverse-studio-backend/backend/internal/aiops/service.go) · [internal/aigateway](file:///d:/MVP/miniverse-studio-backend/backend/internal/aigateway/policy.go) · [internal/opsagent](file:///d:/MVP/miniverse-studio-backend/backend/internal/opsagent/agent.go)）**
   - 内置标准 MCP Server（HTTP `/gm/mcp` + Stdio `cmd/mcp`），暴露 **17** 个工具与 3 个只读资源，覆盖服务健康、实时房间巡检（`inspect_realtime_rooms`）、渐进式玩家摘要、BM25 Runbook 检索及受控写提案。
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

- **真实性能压测**（[PERFORMANCE_BENCHMARK.md](file:///d:/MVP/miniverse-studio-backend/docs/verification/PERFORMANCE_BENCHMARK.md) · [bench-results.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/bench-results.json)）：
  使用 160 个预注册账号与独立来源标识，无 `/health` 凑数且严格校验 `429 == 0`，覆盖 Redis ZSET 混合读写、MySQL 背包/存档事务、AI Ops Dry-Run 与 20 房 80 并发 WS 20Hz 实时压测。
- **84 用例双模式 AI 网关评测**（`cd backend && go run ./cmd/eval -mode=ci-mock`）：
  `-mode=ci-mock` 显式标记为确定性四钩子安全网关回归测试（见 [gateway-regression-eval.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/gateway-regression-eval.json)）；接入 `EVAL_LLM_BASE_URL` / `EVAL_LLM_MODEL` / `EVAL_LLM_API_KEY` 可切换 `-mode=live` 评测真实大模型。

### 3. 全链路集成测试（14 套 E2E）

```sh
# 在 Compose 运行状态下执行全套 14 个端到端测试（包含实时联机、断线追帧、异常修复、MCP 与故障恢复）
node scripts/integration.mjs
```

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
- [历史里程碑验收记录（docs/verification/RESULTS.md）](file:///d:/MVP/miniverse-studio-backend/docs/verification/RESULTS.md)
