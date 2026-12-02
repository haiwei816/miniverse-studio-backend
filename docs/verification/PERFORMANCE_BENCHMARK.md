# MiniVerse 稳态性能压测报告（Steady-State Benchmark）

- **测试环境**：Windows 11 (`amd64`, 8 vCPU) 本地 Docker Compose 容器栈（MySQL 8.4 + Redis 7.4 + Go 1.27.4 API 容器）
- **网络拓扑说明**：`client_server_same_host = true` — **loopback RTT, not representative of WAN**（压测客户端与服务端位于同一宿主机，`X-Forwarded-For` 经临时开启的 `TRUSTED_PROXIES=0.0.0.0/0` 隔离每个 worker IP 限流桶；压测完成后容器已恢复默认空 `TRUSTED_PROXIES`）。
- **测量规范**：所有 HTTP 场景均先执行 **10s 预热（warmup，不计入指标）**，随后连续稳态压测 **60s**；所有数值均直接来自 [bench-results.json](file:///d:/MVP/miniverse-studio-backend/docs/verification/bench-results.json)（生成时间 `2026-12-02T11:56:24+08:00`）。

## 1. HTTP 核心链路稳态压测（10s Warmup + 60s Steady-State）

| 场景名称 | 并发 | 总请求数 | 2xx | 409 | 429 | 5xx | 吞吐 (RPS) | P50 (ms) | P95 (ms) | P99 (ms) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `leaderboard_zset_mixed_c32` | 32 | 105,091 | 105,091 | 0 | 0 | 0 | 1,751.52 | 15.50 | 35.93 | 52.85 |
| `inventory_saves_tx_c24` | 24 | 133,672 | 133,672 | 0 | 0 | 0 | 2,227.87 | 7.58 | 24.02 | 33.54 |
| `saves_hotkey_conflict_c16` | 16 | 53,615 | 30,033 | 23,572 | 0 | 10 | 893.58 | 10.80 | 49.46 | 129.01 |
| `aiops_remediation_dryrun_c8` | 8 | 41,551 | 41,551 | 0 | 0 | 0 | 692.52 | 11.05 | 15.54 | 22.25 |

- **热点并发乐观锁冲突分析（`saves_hotkey_conflict_c16`）**：16 个并发 worker 争抢同 8 个玩家的 `hotkey-slot` 存档版本，HTTP `409 revision_conflict` 冲突率为 **43.97%**（23,572 / 53,615）；客户端读取最新 `revision` 重试（最多 10 次）后，**30,095 次逻辑写操作中 30,033 次最终成功（重试成功率 99.79%）**，另有 10 次高竞争事务遇到服务端 5xx 错误。

## 2. 20Hz 实时竞技房间爬坡压测（20 → 100 → 250 Rooms，120 Ticks/局）

| 房间 / 客户端数 | 完赛率 | `tick_frames` | `pong_frames` | `tick_frames_per_sec` | `room_tick_p50_us` | `room_tick_p99_us` | `room_tick_max_us` | `slow_drops` | 峰值 Goroutines | 峰值 `process_sys_bytes` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 20 房 / 80 人 | 100% (80/80) | 9,580 | 1,840 | 1,585.92 | 34 μs | 156 μs | 772 μs | 0 | 239 | 53,303,560 (~50.8 MiB) |
| 100 房 / 400 人 | 100% (400/400) | 47,590 | 9,200 | 7,571.41 | 23 μs | 329 μs | 13,660 μs | 0 | 972 | 61,954,312 (~59.1 MiB) |
| 250 房 / 1,000 人 | 100% (1,000/1,000) | 117,324 | 22,921 | 15,931.16 | 20 μs | 765 μs | 32,186 μs | 0 | 2,320 | 110,225,688 (~105.1 MiB) |

- **客户端 Ping RTT（同机回环）**：20 房 P50/P99 为 `1 ms / 7 ms`；100 房 P50/P99 为 `1 ms / 10 ms`；250 房 P50/P99 升至 `11 ms / 188 ms`。公网实际延迟需在此基础上叠加跨境/广域网 RTT 与丢包重传开销。
- **退场恢复**：250 房压测全部退场 300ms 后，活跃 Goroutine 从峰值 2,320 正常回落至 64，无慢消费者掉线（`slow_drops = 0`）与输入丢弃（`input_drops = 0`）。

## 复现命令

```powershell
$env:TRUSTED_PROXIES = "0.0.0.0/0"
docker compose -f deploy/compose.yaml up -d --force-recreate api
Remove-Item Env:TRUSTED_PROXIES
cd backend
go run ./cmd/bench -url http://127.0.0.1:18080 -duration 60s -warmup 10s -rt-rooms 20,100,250 -out ../docs/verification/bench-results.json
cd ..
docker compose -f deploy/compose.yaml up -d --force-recreate api
```
