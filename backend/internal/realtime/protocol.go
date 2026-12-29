package realtime

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type RoomTicket struct {
	RoomID     string `json:"room_id"`
	MatchID    string `json:"match_id"`
	GameID     string `json:"game_id"`
	PlayerID   string `json:"player_id"`
	InstanceID string `json:"instance_id"`
	Mode       string `json:"mode,omitempty"`
	Role       string `json:"role,omitempty"`
	ExpiresAt  int64  `json:"expires_at"`
}

func SignTicket(secret []byte, t RoomTicket) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("empty_ticket_secret")
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

func VerifyTicket(secret []byte, token string, now time.Time) (RoomTicket, error) {
	var out RoomTicket
	if len(secret) == 0 {
		return out, errors.New("empty_ticket_secret")
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 {
		return out, errors.New("invalid_room_ticket")
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(gotSig, expectedSig) {
		return out, errors.New("invalid_room_ticket_signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return out, errors.New("invalid_room_ticket_payload")
	}
	if out.RoomID == "" || out.PlayerID == "" || out.GameID == "" || now.Unix() > out.ExpiresAt {
		return out, errors.New("room_ticket_expired")
	}
	return out, nil
}

// ClientFrame represents an inbound WebSocket message from a player.
type ClientFrame struct {
	Type    string          `json:"type"`
	Token   string          `json:"token,omitempty"`
	Ticket  string          `json:"ticket,omitempty"`
	LastSeq uint64          `json:"last_seq,omitempty"`
	DX      int32           `json:"dx,omitempty"`
	DY      int32           `json:"dy,omitempty"`
	Dash    bool            `json:"dash,omitempty"`
	Seq     uint64          `json:"seq,omitempty"`
	ClientT int64           `json:"client_ts,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ServerFrame represents an outbound authoritative message from the Room Actor.
type ServerFrame struct {
	Type         string          `json:"type"`
	RoomID       string          `json:"room_id,omitempty"`
	MatchID      string          `json:"match_id,omitempty"`
	PlayerID     string          `json:"player_id,omitempty"`
	Role         string          `json:"role,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	Kind         string          `json:"kind,omitempty"`
	From         string          `json:"from,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Seq          uint64          `json:"seq,omitempty"`
	Keyframe     bool            `json:"keyframe,omitempty"`
	RecoveryMode string          `json:"recovery_mode,omitempty"`
	MissedFrames []TickDeltaView `json:"missed_frames,omitempty"`
	Players      []PlayerState   `json:"players,omitempty"`
	Orbs         []OrbState      `json:"orbs,omitempty"`
	OrbsAdded    []OrbState      `json:"orbs_added,omitempty"`
	OrbsRemoved  []uint32        `json:"orbs_removed,omitempty"`
	WinnerID     string          `json:"winner_id,omitempty"`
	StateHash    string          `json:"state_hash,omitempty"`
	TickCount    int             `json:"tick_count,omitempty"`
	ServerTS     int64           `json:"server_ts,omitempty"`
	ClientTS     int64           `json:"client_ts,omitempty"`
	Error        string          `json:"error,omitempty"`
}
