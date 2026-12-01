ALTER TABLE gm_requests MODIFY COLUMN kind VARCHAR(32) NOT NULL;

SET @ddl = IF((SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='items' AND column_name='required_activity_id')=0,
  'ALTER TABLE items ADD COLUMN required_activity_id VARCHAR(64) NOT NULL DEFAULT ''''',
  'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS player_debts (
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  item VARCHAR(64) NOT NULL,
  amount BIGINT NOT NULL DEFAULT 0,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (game_id, player_id, item),
  INDEX player_debts_game_item (game_id, item)
);

CREATE TABLE IF NOT EXISTS remediation_cohorts (
  id VARCHAR(64) PRIMARY KEY,
  game_id VARCHAR(64) NOT NULL,
  created_by VARCHAR(64) NOT NULL,
  source VARCHAR(24) NOT NULL,
  item_id VARCHAR(64) NOT NULL DEFAULT '',
  window_start BIGINT NOT NULL DEFAULT 0,
  window_end BIGINT NOT NULL DEFAULT 0,
  total_players INT NOT NULL DEFAULT 0,
  tier1_count INT NOT NULL DEFAULT 0,
  tier2_count INT NOT NULL DEFAULT 0,
  tier3_count INT NOT NULL DEFAULT 0,
  summary JSON NOT NULL,
  members JSON NOT NULL,
  created_at BIGINT NOT NULL,
  INDEX rem_cohorts_game_created (game_id, created_at)
);

CREATE TABLE IF NOT EXISTS remediation_jobs (
  id VARCHAR(64) PRIMARY KEY,
  game_id VARCHAR(64) NOT NULL,
  request_id VARCHAR(64) NOT NULL,
  cohort_id VARCHAR(64) NOT NULL DEFAULT '',
  parent_job_id VARCHAR(64) NOT NULL DEFAULT '',
  mode VARCHAR(16) NOT NULL DEFAULT 'remediation',
  risk_level VARCHAR(16) NOT NULL DEFAULT 'normal',
  canary_size INT NOT NULL DEFAULT 0,
  canary_passed BOOLEAN NOT NULL DEFAULT FALSE,
  state VARCHAR(24) NOT NULL DEFAULT 'queued',
  total_players INT NOT NULL DEFAULT 0,
  succeeded_players INT NOT NULL DEFAULT 0,
  skipped_players INT NOT NULL DEFAULT 0,
  failed_players INT NOT NULL DEFAULT 0,
  dry_run_summary JSON NULL,
  actions_dsl JSON NOT NULL,
  last_error VARCHAR(512) NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL,
  INDEX rem_jobs_game_created (game_id, created_at),
  INDEX rem_jobs_request (game_id, request_id)
);

CREATE TABLE IF NOT EXISTS remediation_item_logs (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  job_id VARCHAR(64) NOT NULL,
  game_id VARCHAR(64) NOT NULL,
  player_id VARCHAR(64) NOT NULL,
  idempotency_key VARCHAR(128) NOT NULL,
  phase VARCHAR(16) NOT NULL DEFAULT 'full',
  status VARCHAR(24) NOT NULL,
  before_snapshot JSON NOT NULL,
  after_snapshot JSON NOT NULL,
  detail VARCHAR(512) NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  UNIQUE KEY rem_item_idem (job_id, idempotency_key),
  INDEX rem_item_job_status (job_id, status, id),
  INDEX rem_item_player (game_id, player_id, id)
);
