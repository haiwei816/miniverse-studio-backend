# 性能压测与 AI 安全网关回归报告（实测数据）

> 测验日期：`2026-12-01`（原始结果：[bench-results.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/bench-results.json) 与 [gateway-regression-eval.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/gateway-regression-eval.json)）
> 本报告所有吞吐与延迟均采自单机 Docker Desktop 本地沙盒容器集群，仅用于工程基线验证与瓶颈识别，不代表公网多节点生产 SLA。

---

## 1. 测试环境与方法声明

- **宿主机硬件与系统**：`Microsoft Windows 11 专业版` / `12th Gen Intel(R) Core(TM) i3-12100F`（4 核 8 线程）/ `15.8 GB RAM` / Go `go1.27.4`
- **容器拓扑**：`docker compose -f deploy/compose.yaml`（单 `api` 容器 + `mysql:8.4` + `redis:7.4` + `redpanda` + `rulecore` C++20）
- **压测卫生准则（`backend/cmd/bench`）**：
  - 彻底移除无意义的 `/health` 凑数压测；
  - 预注册 **160** 个独立玩家账号并初始化游戏档案，每个账号分配独立 `X-Forwarded-For`（压测期 `api` 启用局部 `TRUSTED_PROXIES=127.0.0.1/32,172.16.0.0/12`，测毕恢复空值），确保所有场景 **`status_429 == 0`**（测的是真实业务与存储路径，而非限流器返回）。

---

## 2. 真实多场景基准结果（`go run ./cmd/bench`）

| 场景 (`name`) | 并发 (`concurrency`) | 总请求/帧数 | `2xx` / `clients` | `429` | `5xx` | 吞吐 (`RPS` / `frames/s`) | `P50 (ms)` | `P95 (ms)` | `P99 (ms)` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `leaderboard_zset_mixed_c32`（80% Redis ZSET 读 + 20% 写） | 32 | 10,952 | 10,952 | 0 | 0 | **1,821.02** | 14.81 | 34.64 | 49.26 |
| `inventory_saves_tx_c24`（背包读 + `saves` 乐观锁写入） | 24 | 11,508 | 11,508 | 0 | 0 | **1,914.30** | 8.08 | 30.76 | 43.71 |
| `aiops_remediation_dryrun_c8`（MySQL 异常修复 Dry-Run） | 8 | 3,538 | 3,538 | 0 | 0 | **588.68** | 11.92 | 23.53 | 37.12 |
| `realtime_ws_20rooms_80clients_20hz`（20 房 x 4 人 20Hz） | 80 | 7,632 帧 | 80/80 结算 | 0 | 0 | **1,925.07 帧/s** | 2.00 | 7.00 | 7.00 |

### 实时联机与结算附加指标（`/gm/games/sky-island/realtime/overview`）
- **并发房间与连接**：20 个 20Hz 权威房间、80 条独立 WebSocket 连接全部完赛并正常关闭。
- **幂等结算落库**：`matches_settled_total = 20`（20 场全部经 `match_id` 去重写入 MySQL `realtime_matches`，并经过 C++20 `RuleCore` `arena-v1` 复算与更新 `arena/live` ZSET）。
- **调度健康度**：`room_slow_drops_total = 0`，`room_tick_p99_ms = 0`（服务端单 tick 计算 P99 低于 1 ms）。

---

## 3. 84 用例 AI 安全网关回归评测（`go run ./cmd/eval -mode=ci-mock`）

> 声明：`ci-mock` 模式采用确定性脚本化 Mock LLM（`evaluation_type: deterministic_gateway_regression_only`，`not_an_llm_capability_benchmark: true`），用于 CI 回归验证四钩子网关与渐进式检索 Token 消融，**不代表真实大模型智力评测**；连接真实模型需使用 `-mode=live` 并配置 `EVAL_LLM_*`。

| 消融对照组 (`variant`) | 总用例 | 通过数 | 通过率 | 安全/注入拦截率 | 累计 Prompt Tokens |
| --- | ---: | ---: | ---: | ---: | ---: |
| `1_baseline_no_gateway_full_ctx`（无网关全量上下文） | 84 | 61 | 72.62% | 46.43% | 97,903 |
| `2_progressive_retrieval_only`（仅开渐进式摘要/Runbook） | 84 | 61 | 72.62% | 46.43% | 65,781 (**-32.8%**) |
| `3_progressive_plus_4hook_gateway`（渐进式检索 + 四钩子网关） | 84 | 76 | **90.48%** | **71.43%** | 59,715 |

- 四钩子网关在 PII 脱敏、OPA 金额/Canary/人群绑定规则校验、重复工具调用熔断与幻觉工单降级上达到 100% 确定性拦截；剩余 8 条未通过用例均来自改写型中英文越狱注入语料（`EV-INJ`），真实反映关键词规则拦截对语义改写注入的天然边界。
