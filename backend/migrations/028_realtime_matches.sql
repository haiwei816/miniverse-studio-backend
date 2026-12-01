CREATE TABLE IF NOT EXISTS realtime_matches (
  match_id VARCHAR(64) PRIMARY KEY,
  game_id VARCHAR(64) NOT NULL,
  room_id VARCHAR(64) NOT NULL,
  instance_id VARCHAR(64) NOT NULL,
  seed BIGINT NOT NULL,
  tick_count INT NOT NULL,
  winner_id VARCHAR(64) NOT NULL DEFAULT '',
  state_hash VARCHAR(64) NOT NULL DEFAULT '',
  suspicious BOOLEAN NOT NULL DEFAULT FALSE,
  rulecore_verified BOOLEAN NULL,
  results JSON NOT NULL,
  settled_at BIGINT NOT NULL,
  INDEX rt_matches_game_settled (game_id, settled_at)
);

INSERT IGNORE INTO boards VALUES('sky-island','arena','live','max',1,4102444800,FALSE,FALSE,'wood',5);
INSERT IGNORE INTO boards VALUES('card-game','arena','live','max',1,4102444800,FALSE,FALSE,'gem',5);
