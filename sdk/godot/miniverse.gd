class_name MiniVerseClient
extends Node

signal network_changed(online: bool)
var base_url := OS.get_environment("MINIVERSE_API_URL") if OS.has_environment("MINIVERSE_API_URL") else "http://127.0.0.1:18080"
var game_id := "sky-island"
var access_token := ""
var player_id := ""
var expires_at := 0
var companion_epoch := 0
var online := true
var cache_path := "user://miniverse_cache.json"
var client_version := "0.1.0"
var telemetry_max_queue := 200
var telemetry_batch_size := 20
var telemetry_flush_interval := 30.0

var _telemetry_queue: Array[Dictionary] = []
var _telemetry_flushing := false
var _telemetry_timer: Timer = null
var _telemetry_session_id := ""
var _telemetry_seq := 0
var _live_config_etag := ""

func _ready() -> void:
	if _telemetry_session_id.is_empty():
		_telemetry_session_id = _new_client_id("sess")
	if _telemetry_timer == null and telemetry_flush_interval > 0.0:
		_telemetry_timer = Timer.new()
		_telemetry_timer.wait_time = telemetry_flush_interval
		_telemetry_timer.autostart = true
		_telemetry_timer.one_shot = false
		_telemetry_timer.timeout.connect(_on_telemetry_timer)
		add_child(_telemetry_timer)

func _notification(what: int) -> void:
	if what == NOTIFICATION_WM_CLOSE_REQUEST or what == NOTIFICATION_EXIT_TREE:
		if not _telemetry_queue.is_empty() and not _telemetry_flushing and not access_token.is_empty():
			flush_telemetry()

func _on_telemetry_timer() -> void:
	if not _telemetry_queue.is_empty() and not _telemetry_flushing:
		flush_telemetry()

func _new_client_id(prefix: String) -> String:
	_telemetry_seq += 1
	return prefix + "_" + str(Time.get_unix_time_from_system()) + "_" + str(Time.get_ticks_usec()) + "_" + str(_telemetry_seq)

func request(path: String, method := HTTPClient.METHOD_GET, body: Dictionary = {}, retry := true) -> Dictionary:
	return await request_with_headers(path, method, body, retry, PackedStringArray())

func request_with_headers(path: String, method := HTTPClient.METHOD_GET, body: Dictionary = {}, retry := true, extra_headers: PackedStringArray = PackedStringArray()) -> Dictionary:
	var attempts := 3 if retry and method == HTTPClient.METHOD_GET else 1
	for attempt in range(attempts):
		var http := HTTPRequest.new()
		add_child(http)
		http.timeout = 5.0
		var headers := PackedStringArray(["Content-Type: application/json"])
		var request_token := access_token
		if not access_token.is_empty():
			headers.append("Authorization: Bearer " + access_token)
		for h in extra_headers:
			headers.append(h)
		var err := http.request(base_url + path, headers, method, JSON.stringify(body) if method != HTTPClient.METHOD_GET else "")
		if err != OK:
			http.queue_free()
			return {"ok": false, "error": "request_start_failed"}
		var result: Array = await http.request_completed
		http.queue_free()
		online = result[0] == HTTPRequest.RESULT_SUCCESS
		network_changed.emit(online)
		if online:
			var status := int(result[1])
			var resp_headers := _parse_response_headers(result[2])
			var raw_body: String = result[3].get_string_from_utf8()
			var parsed = JSON.parse_string(raw_body) if not raw_body.is_empty() else {}
			if status == 401 and access_token == request_token:
				access_token = ""
				expires_at = 0
			var ok := (status >= 200 and status < 300) or status == 304
			return {"ok": ok, "status": status, "data": parsed, "headers": resp_headers}
		if attempt + 1 < attempts:
			await get_tree().create_timer(0.2 * (attempt + 1)).timeout
	return {"ok": false, "error": "offline"}

func _parse_response_headers(raw_headers: PackedStringArray) -> Dictionary:
	var out := {}
	for line in raw_headers:
		var idx := line.find(":")
		if idx <= 0:
			continue
		var k := line.substr(0, idx).strip_edges().to_lower()
		var v := line.substr(idx + 1).strip_edges()
		out[k] = v
	return out

func login(secret := "") -> Dictionary:
	var result := await request("/v1/auth/guest", HTTPClient.METHOD_POST, {"secret": secret}, false)
	if result.ok:
		use_session(result.data.player_id, result.data.access_token, int(result.data.expires_at))
	return result

# Real channel adapters can install a verified session without using guest login.
# Recovery credentials belong in platform secure storage, never in this cache.
func use_session(player: String, token: String, expiry := 0) -> void:
	player_id = player
	access_token = token
	expires_at = expiry
	companion_epoch = 0

# Platform credentials are for the trusted player application. Independent games
# should receive a one-use launch code and use exchange_launch instead.
func platform_login(username: String, password: String) -> Dictionary:
	var result := await request("/v1/platform/auth/login", HTTPClient.METHOD_POST, {"username": username, "password": password}, false)
	if result.ok:
		use_session(result.data.player_id, result.data.access_token, int(result.data.expires_at))
	return result

func exchange_launch(game: String, code: String, verifier: String) -> Dictionary:
	var result := await request("/v1/platform/launch/exchange", HTTPClient.METHOD_POST, {"game_id": game, "launch_code": code, "code_verifier": verifier}, false)
	if result.ok:
		game_id = game
		use_session(result.data.player_id, result.data.access_token, int(result.data.expires_at))
		companion_epoch = int(result.data.epoch)
	return result

func companion_context(context: Dictionary) -> Dictionary:
	var payload := context.duplicate(true)
	if not payload.has("epoch"):
		payload["epoch"] = companion_epoch
	return await request("/v1/games/" + game_id.uri_encode() + "/companion/context", HTTPClient.METHOD_PUT, payload, false)

func session_scope() -> String:
	return base_url.trim_suffix("/") + "/" + player_id + "/" + game_id

func scoped_cache_path() -> String:
	return cache_path + "." + session_scope().sha256_text()

func profile() -> Dictionary:
	return await request("/v1/games/" + game_id.uri_encode() + "/profile")

func logout() -> Dictionary:
	var token := access_token
	var path := "/v1/games/" + game_id.uri_encode() + "/session/logout" if token.begins_with("g_") else "/v1/platform/auth/logout"
	var result := await request(path, HTTPClient.METHOD_POST, {}, false)
	if access_token == token or access_token.is_empty():
		access_token = ""
		player_id = ""
		expires_at = 0
		companion_epoch = 0
	return result

func cache_save(data: Dictionary) -> Error:
	var path := scoped_cache_path()
	var file := FileAccess.open(path + ".tmp", FileAccess.WRITE)
	if file == null:
		push_error("MiniVerse cache could not be opened")
		return FileAccess.get_open_error()
	file.store_string(JSON.stringify(data))
	file.close()
	var error := DirAccess.rename_absolute(path + ".tmp", path)
	if error != OK:
		push_error("MiniVerse cache could not be replaced")
	return error

func cache_load() -> Dictionary:
	var path := scoped_cache_path()
	if not FileAccess.file_exists(path):
		return {}
	var data = JSON.parse_string(FileAccess.get_file_as_string(path))
	return data if data is Dictionary else {}

func same_pending(cache: Dictionary, key: String, pending: Dictionary) -> bool:
	var current: Dictionary = cache.get(key, {}).get("pending", {})
	# JSON parses numbers as floats, so compare version fields explicitly.
	return current.get("checksum", "") == pending.checksum and int(current.get("revision", -1)) == int(pending.revision) and int(current.get("schema_version", -1)) == int(pending.schema_version)

func cloud_save(slot: String, revision: int, data: Dictionary, schema_version := 1) -> Dictionary:
	if player_id.is_empty() or access_token.is_empty():
		return {"ok": false, "error": "login_required"}
	var scope := session_scope()
	var text := JSON.stringify(data)
	var pending := {"revision": revision, "schema_version": schema_version, "data": text, "checksum": text.sha256_text()}
	var cache := cache_load()
	var key := game_id + "/" + slot
	cache[key] = {"pending": pending, "conflict": false}
	if cache_save(cache) != OK:
		return {"ok": false, "error": "cache_write_failed"}
	var result := await request("/v1/games/" + game_id.uri_encode() + "/saves/" + slot.uri_encode(), HTTPClient.METHOD_PUT, pending, false)
	if scope != session_scope():
		return {"ok": false, "error": "session_changed"}
	# Another save may have staged newer local progress while HTTP was in flight.
	cache = cache_load()
	if not same_pending(cache, key, pending):
		return result
	if result.ok:
		cache[key] = {"cloud": result.data, "conflict": false}
	elif result.get("status", 0) == 409:
		var remote := await cloud_load(slot)
		if scope != session_scope():
			return {"ok": false, "error": "session_changed"}
		cache = cache_load()
		if not same_pending(cache, key, pending):
			return result
		cache[key] = {"pending": pending, "cloud": remote.get("data", {}), "conflict": true}
	if cache_save(cache) != OK:
		return {"ok": false, "error": "cache_write_failed", "remote": result}
	return result

func cloud_load(slot: String) -> Dictionary:
	return await request("/v1/games/" + game_id.uri_encode() + "/saves/" + slot.uri_encode())

func game_request(path: String, method := HTTPClient.METHOD_GET, body: Dictionary = {}) -> Dictionary:
	return await request("/v1/games/" + game_id.uri_encode() + path, method, body)

func event(event_id: String, event_type: String, amount := 1) -> Dictionary:
	return await game_request("/events", HTTPClient.METHOD_POST, {"event_id": event_id, "event_type": event_type, "amount": amount})

func mail_list(filter := "all", limit := 200) -> Dictionary:
	return await game_request("/mail?filter=" + filter.uri_encode() + "&limit=" + str(limit))

# Cursor-based mailbox traversal. Continue with data.next_cursor until empty.
func mail_page(filter := "all", limit := 200, cursor := "") -> Dictionary:
	return await game_request("/mail/page?filter=" + filter.uri_encode() + "&limit=" + str(limit) + "&cursor=" + cursor.uri_encode())

func read_mail(id: String) -> Dictionary:
	return await game_request("/mail/" + id.uri_encode() + "/read", HTTPClient.METHOD_POST)

func delete_mail(id: String) -> Dictionary:
	return await game_request("/mail/" + id.uri_encode(), HTTPClient.METHOD_DELETE)

func claim_mail(id: String) -> Dictionary:
	return await game_request("/mail/" + id.uri_encode() + "/claim", HTTPClient.METHOD_POST)

func claim_all_mail() -> Dictionary:
	return await game_request("/mail/claim-all", HTTPClient.METHOD_POST)

func inventory() -> Dictionary:
	return await game_request("/inventory")

func item_catalog(after := "", limit := 100) -> Dictionary:
	return await game_request("/items?after=" + after.uri_encode() + "&limit=" + str(limit))

func consume_item(request_id: String, item: String, amount: int) -> Dictionary:
	return await game_request("/inventory/consume", HTTPClient.METHOD_POST, {"request_id": request_id, "item": item, "amount": amount})

func inventory_ledger(before := "", limit := 50) -> Dictionary:
	var path := "/inventory/ledger?limit=" + str(limit)
	if not before.is_empty():
		path += "&before=" + before.uri_encode()
	return await game_request(path)

func sync_pending() -> Dictionary:
	if player_id.is_empty() or access_token.is_empty():
		return {"ok": false, "error": "login_required"}
	var scope := session_scope()
	var cache := cache_load()
	var results := {}
	for key in cache.keys():
		if scope != session_scope():
			return {"ok": false, "error": "session_changed"}
		if not str(key).begins_with(game_id + "/") or not cache[key] is Dictionary:
			continue
		if cache[key].has("pending"):
			var pending: Dictionary = cache[key].pending
			var slot := str(key).substr(game_id.length() + 1)
			var data = JSON.parse_string(pending.data)
			if data is Dictionary:
				results[slot] = await cloud_save(slot, int(pending.revision), data, int(pending.schema_version))
	return results

func start_match(board := "", season := "", rule_version := "card-v1") -> Dictionary:
	return await game_request("/matches/start", HTTPClient.METHOD_POST, {
		"board": board,
		"season": season,
		"rule_version": rule_version,
	})

func validate_replay(version: String, seed: int, actions: Array, request_id := "", claimed_score = null, board := "", season := "", match_id := "") -> Dictionary:
	var body := {
		"version": version,
		"seed": seed,
		"actions": actions,
		"request_id": request_id,
		"board": board,
		"season": season,
		"match_id": match_id,
	}
	if claimed_score != null:
		body["claimed_score"] = int(claimed_score)
	return await game_request("/replays/validate", HTTPClient.METHOD_POST, body)

func login_steam(auth_ticket: String) -> Dictionary:
	if auth_ticket.strip_edges().is_empty():
		return {"ok": false, "error": "invalid_steam_ticket"}
	var result := await request("/v1/platform/steam/login", HTTPClient.METHOD_POST, {
		"game_id": game_id,
		"ticket": auth_ticket,
	}, false)
	if result.get("ok", false) and result.get("data", {}) is Dictionary:
		var data: Dictionary = result.data
		use_session(str(data.get("player_id", "")), str(data.get("access_token", "")), int(data.get("expires_at", 0)))
	return result

# Non-blocking telemetry queue: never blocks gameplay or Steam P2P traffic.
func track_event(event_name: String, props: Dictionary = {}, event_id := "") -> void:
	var clean_name := event_name.strip_edges()
	if clean_name.is_empty():
		return
	if _telemetry_session_id.is_empty():
		_telemetry_session_id = _new_client_id("sess")
	var item := {
		"event_id": event_id if not event_id.is_empty() else _new_client_id("ev"),
		"session_id": _telemetry_session_id,
		"client_version": client_version,
		"event_name": clean_name,
		"props": props.duplicate(true),
		"client_ts": int(Time.get_unix_time_from_system()),
	}
	_telemetry_queue.append(item)
	while _telemetry_queue.size() > max(1, telemetry_max_queue):
		_telemetry_queue.pop_front()
	if _telemetry_queue.size() >= max(1, telemetry_batch_size) and not _telemetry_flushing:
		call_deferred("flush_telemetry")

func flush_telemetry() -> Dictionary:
	if _telemetry_flushing:
		return {"ok": true, "skipped": "flushing"}
	if _telemetry_queue.is_empty():
		return {"ok": true, "accepted": 0}
	if access_token.is_empty():
		return {"ok": false, "error": "login_required"}
	_telemetry_flushing = true
	var count := mini(_telemetry_queue.size(), mini(max(1, telemetry_batch_size), 50))
	var batch: Array[Dictionary] = []
	for i in range(count):
		batch.append(_telemetry_queue[i])
	_telemetry_queue = _telemetry_queue.slice(count)
	var payload := {
		"batch_id": _new_client_id("batch"),
		"events": batch,
	}
	var result := await request("/v1/games/" + game_id.uri_encode() + "/telemetry/events:batch", HTTPClient.METHOD_POST, payload, false)
	_telemetry_flushing = false
	if not result.get("ok", false):
		var status := int(result.get("status", 0))
		# Silently requeue on offline, 429 rate-limit, or 5xx transient failures; drop permanent 4xx bad batches.
		if status == 0 or status == 429 or status >= 500:
			var combined: Array[Dictionary] = batch + _telemetry_queue
			var cap := max(1, telemetry_max_queue)
			if combined.size() > cap:
				combined = combined.slice(combined.size() - cap)
			_telemetry_queue = combined
	return result

func report_stat(stat_key: String, value: float) -> Dictionary:
	var clean_key := stat_key.strip_edges()
	if clean_key.is_empty():
		return {"ok": false, "error": "invalid_stat_key"}
	return await game_request("/stats/" + clean_key.uri_encode() + "/report", HTTPClient.METHOD_POST, {"value": value})

func submit_feedback(category: String, message: String, meta: Dictionary = {}, scene := "") -> Dictionary:
	var payload := {
		"category": category,
		"client_version": client_version,
		"scene": scene,
		"message": message,
		"meta": meta.duplicate(true),
	}
	return await game_request("/feedback", HTTPClient.METHOD_POST, payload)

func scoped_live_config_cache_path() -> String:
	return cache_path + ".livecfg." + (base_url.trim_suffix("/") + "/" + game_id).sha256_text()

func live_config_cache_save(data: Dictionary) -> Error:
	var path := scoped_live_config_cache_path()
	var file := FileAccess.open(path + ".tmp", FileAccess.WRITE)
	if file == null:
		return FileAccess.get_open_error()
	file.store_string(JSON.stringify(data))
	file.close()
	return DirAccess.rename_absolute(path + ".tmp", path)

func live_config_cache_load() -> Dictionary:
	var path := scoped_live_config_cache_path()
	if not FileAccess.file_exists(path):
		return {}
	var parsed = JSON.parse_string(FileAccess.get_file_as_string(path))
	return parsed if parsed is Dictionary else {}

func fetch_live_config(defaults: Dictionary = {}) -> Dictionary:
	var cached := live_config_cache_load()
	var cached_cfg: Dictionary = cached.get("config", {}) if cached.get("config", {}) is Dictionary else {}
	var cached_etag := str(cached.get("etag", _live_config_etag))
	if access_token.is_empty():
		return {"ok": false, "source": "cache" if not cached_cfg.is_empty() else "defaults", "config": cached_cfg if not cached_cfg.is_empty() else defaults.duplicate(true)}

	var extra := PackedStringArray()
	if not cached_etag.is_empty():
		extra.append("If-None-Match: \"" + cached_etag.trim_prefix("\"").trim_suffix("\"") + "\"")

	var result := await request_with_headers("/v1/games/" + game_id.uri_encode() + "/live-config", HTTPClient.METHOD_GET, {}, true, extra)
	var status := int(result.get("status", 0))
	if status == 304:
		return {"ok": true, "source": "cache", "status": 304, "etag": cached_etag, "config": cached_cfg if not cached_cfg.is_empty() else defaults.duplicate(true)}
	if result.get("ok", false) and result.get("data", {}) is Dictionary:
		var data: Dictionary = result.data
		var cfg: Dictionary = data.get("config", {}) if data.get("config", {}) is Dictionary else {}
		var etag := str(data.get("etag", result.get("headers", {}).get("etag", ""))).trim_prefix("\"").trim_suffix("\"")
		_live_config_etag = etag
		live_config_cache_save({"etag": etag, "version": int(data.get("version", 0)), "config": cfg})
		return {"ok": true, "source": "remote", "status": status, "etag": etag, "version": int(data.get("version", 0)), "config": cfg}
	return {"ok": false, "source": "cache" if not cached_cfg.is_empty() else "defaults", "config": cached_cfg if not cached_cfg.is_empty() else defaults.duplicate(true)}
