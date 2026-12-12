extends SceneTree

class FakeTelemetryClient extends MiniVerseClient:
	var offline := false
	var fail_status := 0
	var live_etag := "v1-test"
	var live_cfg := {"drop_rate": 1.25}
	var sent_batches: Array = []
	var calls: Array = []

	func request(path: String, method := HTTPClient.METHOD_GET, body: Dictionary = {}, retry := true) -> Dictionary:
		return await request_with_headers(path, method, body, retry, PackedStringArray())

	func request_with_headers(path: String, method := HTTPClient.METHOD_GET, body: Dictionary = {}, _retry := true, extra_headers: PackedStringArray = PackedStringArray()) -> Dictionary:
		await get_tree().process_frame
		calls.append({"path": path, "method": method, "body": body.duplicate(true), "headers": extra_headers})
		if offline:
			return {"ok": false, "error": "offline", "status": 0}
		if fail_status > 0:
			return {"ok": false, "status": fail_status, "data": {"error": "mock_error"}}
		if path == "/v1/platform/steam/login":
			return {"ok": true, "status": 200, "data": {"player_id": "p-steam-1", "access_token": "tok-steam-1", "expires_at": 9999999999}}
		if path.ends_with("/telemetry/events:batch"):
			sent_batches.append(body.duplicate(true))
			return {"ok": true, "status": 200, "data": {"accepted": body.events.size(), "duplicate": false}}
		if path.ends_with("/live-config"):
			for h in extra_headers:
				if h.to_lower().begins_with("if-none-match:") and h.find(live_etag) != -1:
					return {"ok": true, "status": 304, "data": {}, "headers": {"etag": "\"" + live_etag + "\""}}
			return {"ok": true, "status": 200, "data": {"version": 1, "etag": live_etag, "config": live_cfg.duplicate(true)}, "headers": {"etag": "\"" + live_etag + "\""}}
		return {"ok": true, "status": 200, "data": {"ok": true}}

func _initialize() -> void:
	call_deferred("run")

func run() -> void:
	var client := FakeTelemetryClient.new()
	client.telemetry_max_queue = 5
	client.telemetry_batch_size = 3
	client.telemetry_flush_interval = 0.0
	client.client_version = "0.4.0"
	var nonce := str(Time.get_ticks_usec())
	client.cache_path = "user://telemetry_test_" + nonce
	root.add_child(client)

	# 1. Steam login installs session
	var login_res := await client.login_steam("steam-ticket-xyz")
	assert(login_res.ok and client.player_id == "p-steam-1" and client.access_token == "tok-steam-1")

	# 2. Live config defaults fallback when offline without cache
	client.offline = true
	var cfg_default := await client.fetch_live_config({"drop_rate": 1.0})
	assert(not cfg_default.ok and cfg_default.source == "defaults" and cfg_default.config.drop_rate == 1.0)

	# 3. Live config 200 caches locally, then 304 uses cache, then offline falls back to cache
	client.offline = false
	var cfg_remote := await client.fetch_live_config({"drop_rate": 1.0})
	assert(cfg_remote.ok and cfg_remote.source == "remote" and cfg_remote.config.drop_rate == 1.25)
	var cfg_304 := await client.fetch_live_config({"drop_rate": 1.0})
	assert(cfg_304.ok and cfg_304.source == "cache" and cfg_304.status == 304 and cfg_304.config.drop_rate == 1.25)
	client.offline = true
	var cfg_offline_cached := await client.fetch_live_config({"drop_rate": 1.0})
	assert(not cfg_offline_cached.ok and cfg_offline_cached.source == "cache" and cfg_offline_cached.config.drop_rate == 1.25)

	# 4. Telemetry queue caps at max_queue=5 and requeues on offline without dropping
	client._telemetry_queue.clear()
	client._telemetry_flushing = false
	for i in range(7):
		client.track_event("step_" + str(i), {"idx": i})
	assert(client._telemetry_queue.size() == 5, "queue exceeded telemetry_max_queue")
	assert(client._telemetry_queue[0].event_name == "step_2")

	var flush_offline := await client.flush_telemetry()
	assert(not flush_offline.ok and client._telemetry_queue.size() == 5, "offline flush should preserve queued events")

	# 5. Online flush delivers batch of 3 leaving 2
	client.offline = false
	var flush_ok := await client.flush_telemetry()
	assert(flush_ok.ok and client.sent_batches.size() == 1 and client.sent_batches[0].events.size() == 3)
	assert(client._telemetry_queue.size() == 2)

	# 6. 429 rate limit preserves queue, while 400 permanent error drops bad batch
	client.fail_status = 429
	var flush_429 := await client.flush_telemetry()
	assert(not flush_429.ok and client._telemetry_queue.size() == 2, "429 should requeue events")

	client.fail_status = 400
	var flush_400 := await client.flush_telemetry()
	assert(not flush_400.ok and client._telemetry_queue.is_empty())

	# 7. Stat report and feedback calls
	client.fail_status = 0
	var stat_res := await client.report_stat("matches_started", 1.0)
	assert(stat_res.ok)
	var fb_res := await client.submit_feedback("bug", "Boss stuck in wall", {"wave": 3}, "boss_arena")
	assert(fb_res.ok)

	print("Godot telemetry SDK tests: PASS")
	quit(0)
