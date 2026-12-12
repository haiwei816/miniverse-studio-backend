# Godot 4 SDK

纯客户端游戏先运行 `local_bridge_demo.tscn`，无需后端即可保存本地进度；启用云端时用 `MiniVerseLocalSaveBridge` 检查并首次导入原 JSON 存档。已有云存档不会被静默覆盖。完整示例和边界见 [接入指南](../../docs/client-only-integration.md)。

用 Godot 4.5.1 打开本目录 project.godot，运行 Demo。后端默认 http://127.0.0.1:18080。可设置 client.base_url 与 client.game_id。登录成功后 token 仅保存在内存；expires_at 提供给调用者，401 清理 token 并由游戏提示重新登录。游客恢复凭据由游戏交给平台安全存储，不能与普通离线进度缓存混存。

每次请求创建独立 HTTPRequest，超时五秒；只对 GET 网络失败做最多三次尝试，写操作由稳定业务 ID 明确重试。cache_save 先写临时文件再替换，断网不清除本地进度。网络变化通过 network_changed 通知。

自动验收：先启动 Compose，再运行：

```sh
godot --headless --path sdk/godot --editor --import --quit
godot --headless --path sdk/godot --script test_sdk.gd
```

缓存是游戏的离线副本，云同步冲突应由 UI 展示并由用户选择，不能静默覆盖。正式移动端与 Steam 的凭据持久化需结合平台安全存储实现；本示例不将令牌写入本地 JSON。

缓存现在按服务器、玩家和游戏隔离；旧版无归属缓存不会自动迁移或删除。使用真实认证结果时调用 `use_session(player_id, access_token, expires_at)`。`cache_save` 返回文件操作错误码，云保存前缓存写入失败会返回 `cache_write_failed`。

不依赖后端的回归测试：`godot --headless --path sdk/godot --script test_local_bridge.gd`。

邮件和背包示例：运行 `mail_inventory_demo.tscn`，支持已读、删除、一键领取、道具目录、幂等消耗和流水。联网测试：`godot --headless --path sdk/godot --script test_mail_inventory.gd`。可用 `MINIVERSE_API_URL` 环境变量或 client.base_url 指向独立测试后端，详见 [邮件库存说明](../../docs/mail-inventory.md)。

Steam P2P 数据运营接口（[miniverse.gd](miniverse.gd)）：
- `login_steam(auth_ticket)`：调用 `/v1/platform/steam/login` 并自动安装会话。
- `track_event(event_name, props)` / `flush_telemetry()`：内置定长异步队列（默认上限 200 条、每 20 条或 30 秒自动批量上报 `/v1/games/{game_id}/telemetry/events:batch`），断网或后端不可达时静默降级不阻塞主玩法。建议在每局开局与结算/主动退局时上报 `match_start` 与 `match_end`（附 `match_id` 与 `reason`）用于计算退局率。
- `report_stat(stat_key, value)`：上报受服务端边界校验的统计指标（`/v1/games/{game_id}/stats/{stat_key}/report`）。
- `submit_feedback(category, message, meta, scene)`：玩家内嵌反馈上报（`/v1/games/{game_id}/feedback`）。
- `fetch_live_config(defaults)`：带 `If-None-Match` / `ETag` 缓存与本地离线兜底的热配置拉取（`/v1/games/{game_id}/live-config`）。
- 离线回归测试：`godot --headless --path sdk/godot --script test_telemetry.gd`。
