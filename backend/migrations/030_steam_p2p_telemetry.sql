CREATE TABLE IF NOT EXISTS telemetry_events (
  id VARCHAR(64) PRIMARY KEY,
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  session_id VARCHAR(64) NOT NULL DEFAULT '',
  client_version VARCHAR(32) NOT NULL DEFAULT '',
  event_name VARCHAR(64) NOT NULL,
  props_json JSON NOT NULL,
  client_ts BIGINT NOT NULL DEFAULT 0,
  created_at BIGINT NOT NULL,
  INDEX telemetry_events_game_created (game_id, created_at),
  INDEX telemetry_events_game_name_created (game_id, event_name, created_at),
  INDEX telemetry_events_game_player_created (game_id, player_id, created_at),
  INDEX telemetry_events_game_ver_created (game_id, client_version, created_at),
  INDEX telemetry_events_created (created_at)
);

CREATE TABLE IF NOT EXISTS telemetry_batches (
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  batch_id VARCHAR(64) NOT NULL,
  created_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, player_id, batch_id),
  INDEX telemetry_batches_created (created_at)
);

CREATE TABLE IF NOT EXISTS game_stat_defs (
  game_id VARCHAR(64) NOT NULL,
  stat_key VARCHAR(64) NOT NULL,
  agg_mode VARCHAR(16) NOT NULL DEFAULT 'inc',
  min_value DOUBLE NOT NULL DEFAULT 0,
  max_value DOUBLE NOT NULL DEFAULT 1000000000,
  max_delta DOUBLE NOT NULL DEFAULT 1000000,
  min_interval_sec INT NOT NULL DEFAULT 0,
  description VARCHAR(255) NOT NULL DEFAULT '',
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, stat_key)
);

CREATE TABLE IF NOT EXISTS player_stats (
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  stat_key VARCHAR(64) NOT NULL,
  val DOUBLE NOT NULL DEFAULT 0,
  report_count BIGINT NOT NULL DEFAULT 0,
  last_reported_at BIGINT NOT NULL DEFAULT 0,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, player_id, stat_key),
  INDEX player_stats_rank (game_id, stat_key, val)
);

CREATE TABLE IF NOT EXISTS global_stats (
  game_id VARCHAR(64) NOT NULL,
  stat_key VARCHAR(64) NOT NULL,
  total_val DOUBLE NOT NULL DEFAULT 0,
  max_val DOUBLE NOT NULL DEFAULT 0,
  min_val DOUBLE NOT NULL DEFAULT 0,
  sample_count BIGINT NOT NULL DEFAULT 0,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, stat_key)
);

CREATE TABLE IF NOT EXISTS player_feedback (
  id VARCHAR(64) PRIMARY KEY,
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  category VARCHAR(24) NOT NULL,
  client_version VARCHAR(32) NOT NULL DEFAULT '',
  scene VARCHAR(64) NOT NULL DEFAULT '',
  message TEXT NOT NULL,
  meta_json JSON NOT NULL,
  status VARCHAR(24) NOT NULL DEFAULT 'open',
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL,
  INDEX feedback_game_status (game_id, status, created_at),
  INDEX feedback_game_player (game_id, player_id, created_at)
);

CREATE TABLE IF NOT EXISTS live_configs (
  game_id VARCHAR(64) NOT NULL,
  env VARCHAR(32) NOT NULL DEFAULT 'default',
  version BIGINT NOT NULL DEFAULT 1,
  etag VARCHAR(64) NOT NULL,
  payload_json JSON NOT NULL,
  updated_by VARCHAR(64) NOT NULL DEFAULT '',
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, env)
);

INSERT IGNORE INTO game_stat_defs(game_id, stat_key, agg_mode, min_value, max_value, max_delta, min_interval_sec, description, updated_at) VALUES
  ('sky-island', 'matches_started', 'inc', 0, 1000000, 10, 0, 'Total P2P matches started', 0),
  ('sky-island', 'matches_completed', 'inc', 0, 1000000, 10, 0, 'Total P2P matches completed', 0),
  ('sky-island', 'playtime_sec', 'inc', 0, 100000000, 86400, 0, 'Accumulated playtime in seconds', 0),
  ('sky-island', 'best_wave', 'max', 0, 100000, 100000, 0, 'Highest wave reached', 0);

INSERT IGNORE INTO live_configs(game_id, env, version, etag, payload_json, updated_by, updated_at) VALUES
  ('sky-island', 'default', 1, 'v1-sky-island-default', '{"drop_rate_multiplier":1.0,"maintenance_notice":"","p2p_max_players":4}', 'system', 0);
