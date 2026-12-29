package aiops

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"miniverse/backend/internal/aigateway"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/httpserver"
	"miniverse/backend/internal/mcp"
	"miniverse/backend/internal/opsagent"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type mcpServiceAdapter struct {
	srv *mcp.Server
}

func (a mcpServiceAdapter) ListTools(ctx context.Context) ([]mcp.ToolSpec, error) {
	return a.srv.ListTools(ctx), nil
}

func (a mcpServiceAdapter) CallTool(ctx context.Context, name string, args json.RawMessage) (string, any, bool, error) {
	text, structured, isErr, rpcErr := a.srv.CallTool(ctx, name, args)
	if rpcErr != nil {
		return "", nil, true, errors.New(rpcErr.Message)
	}
	return text, structured, isErr, nil
}

func (s *Service) OpsAgentConfig() (string, string, string, string) {
	s.opsMu.RLock()
	defer s.opsMu.RUnlock()
	u := strings.TrimSpace(s.opsURL)
	proto, err := opsagent.NormalizeProtocol(s.opsProtocol, u)
	if err != nil {
		proto = opsagent.ProtocolOpenAI
	}
	return proto, u, strings.TrimSpace(s.opsAPIKey), strings.TrimSpace(s.opsModel)
}

func (s *Service) setOpsAgentConfig(protocol, url, apiKey, model string) {
	key := strings.TrimSpace(apiKey)
	src := ""
	if key != "" {
		src = "memory"
	}
	s.setOpsAgentConfigWithSource(protocol, url, key, model, false, src)
}

func (s *Service) setOpsAgentConfigWithSource(protocol, url, apiKey, model string, persisted bool, source string) {
	s.opsMu.Lock()
	defer s.opsMu.Unlock()
	s.opsProtocol = strings.TrimSpace(protocol)
	s.opsURL = strings.TrimSpace(url)
	s.opsAPIKey = strings.TrimSpace(apiKey)
	s.opsModel = strings.TrimSpace(model)
	if s.opsAPIKey == "" {
		s.opsKeyPersisted = false
		s.opsKeySource = ""
	} else {
		s.opsKeyPersisted = persisted
		s.opsKeySource = source
	}
}

func encryptOpsSecret(key []byte, plain string) (string, error) {
	if len(key) != 32 || plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return "v1:" + base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptOpsSecret(key []byte, encoded string) (string, error) {
	if len(key) != 32 || !strings.HasPrefix(encoded, "v1:") {
		return "", errors.New("cannot decrypt secret")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, "v1:"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	nonce, ciphertext := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (s *Service) loadPersistedOpsAgentConfig() {
	db := s.Backend.DBHandle()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var proto, u, model, cipherText string
	var keyEncrypted bool
	err := db.QueryRowContext(ctx, "SELECT protocol,url,model,COALESCE(api_key_ciphertext,''),key_encrypted FROM ops_agent_config WHERE id=1").Scan(&proto, &u, &model, &cipherText, &keyEncrypted)
	if err != nil {
		return
	}
	var key string
	persisted := false
	source := ""
	if keyEncrypted && cipherText != "" && len(s.OpsAgentSecretKey) == 32 {
		decrypted, derr := decryptOpsSecret(s.OpsAgentSecretKey, cipherText)
		if derr != nil {
			slog.Warn("ops_agent_secret_decrypt_failed")
		} else {
			key = decrypted
			persisted = true
			source = "database"
		}
	}
	if strings.TrimSpace(u) != "" || strings.TrimSpace(model) != "" || key != "" {
		if key == "" {
			_, _, envKey, _ := s.OpsAgentConfig()
			key = envKey
			if key != "" {
				source = "environment"
			}
		}
		s.setOpsAgentConfigWithSource(proto, u, key, model, persisted, source)
	}
}

func (s *Service) savePersistedOpsAgentConfigTx(ctx context.Context, tx *sql.Tx, adminID, proto, u, apiKey, model string) (bool, error) {
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey != "" && len(s.OpsAgentSecretKey) != 32 && tx != nil && !s.Backend.IsSandbox() {
		return false, gamebackend.Bad(503, "ops_agent_secret_key_not_configured")
	}
	cipherText := ""
	keyEncrypted := false
	if len(s.OpsAgentSecretKey) == 32 && trimmedKey != "" {
		enc, err := encryptOpsSecret(s.OpsAgentSecretKey, trimmedKey)
		if err != nil {
			return false, err
		}
		cipherText = enc
		keyEncrypted = true
	}
	if tx == nil {
		return keyEncrypted, nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO ops_agent_config(id,protocol,url,model,api_key,api_key_ciphertext,key_encrypted,updated_by,updated_at)
		 VALUES(1,?,?,?,'',?,?,?,?)
		 ON DUPLICATE KEY UPDATE protocol=VALUES(protocol),url=VALUES(url),model=VALUES(model),api_key='',api_key_ciphertext=VALUES(api_key_ciphertext),key_encrypted=VALUES(key_encrypted),updated_by=VALUES(updated_by),updated_at=VALUES(updated_at)`,
		strings.TrimSpace(proto), strings.TrimSpace(u), strings.TrimSpace(model), cipherText, keyEncrypted, adminID, time.Now().Unix(),
	)
	return keyEncrypted, err
}

func maskSecret(secret string) string {
	n := len(secret)
	if n == 0 {
		return ""
	}
	if n <= 8 {
		return "****"
	}
	return secret[:3] + "****" + secret[n-4:]
}

func (s *Service) opsAgentConfigResponse(gm gamebackend.GM) map[string]any {
	proto, u, key, model := s.OpsAgentConfig()
	s.opsMu.RLock()
	keyPersisted := s.opsKeyPersisted
	keySource := s.opsKeySource
	s.opsMu.RUnlock()
	return map[string]any{
		"protocol":       proto,
		"url":            u,
		"model":          model,
		"has_api_key":    key != "",
		"key_persisted":  keyPersisted,
		"key_source":     keySource,
		"api_key_masked": maskSecret(key),
		"configured":     u != "" && model != "",
		"sandbox":        s.Backend.IsSandbox(),
		"can_edit":       gm.Role == "admin",
	}
}

func (s *Service) persistOpsAgentConfigWithAudit(r *http.Request, gm gamebackend.GM, proto, normalizedURL, apiKey, model string) (bool, error) {
	if s.Backend.DBHandle() == nil {
		return false, nil
	}
	var keyPersisted bool
	err := s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		var err error
		keyPersisted, err = s.savePersistedOpsAgentConfigTx(r.Context(), tx, gm.ID, proto, normalizedURL, apiKey, model)
		if err != nil {
			return err
		}
		auditGM := gamebackend.GM{ID: gm.ID, Role: gm.Role, Game: "*"}
		return s.Backend.Audit(r, tx, auditGM, "ops_agent_config_updated", "更新智能排障模型配置", map[string]any{
			"protocol": proto, "url": normalizedURL, "model": model,
			"has_api_key": strings.TrimSpace(apiKey) != "", "key_persisted": keyPersisted,
		})
	})
	return keyPersisted, err
}

func (s *Service) persistOpsAgentRun(ctx context.Context, r *http.Request, a gamebackend.GM, question string, res opsagent.RunResult) (string, int64, error) {
	runID := "run-" + gamebackend.RandomHex()[:20]
	now := time.Now().Unix()
	e := s.Backend.Transaction(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx,
			"INSERT INTO ops_agent_runs(id,game_id,admin_id,question,mode,model,status,summary,root_cause,recommendation,proposal_request_id,steps_count,prompt_tokens,completion_tokens,duration_ms,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			runID, a.Game, a.ID, question, res.Mode, res.Model, res.Status, res.Summary, res.RootCause, res.Recommendation, res.ProposalRequestID, len(res.Steps), res.PromptTokens, res.CompletionTokens, res.DurationMS, now,
		); e != nil {
			return e
		}
		for _, st := range res.Steps {
			if _, e := tx.ExecContext(ctx,
				"INSERT INTO ops_agent_steps(run_id,step_index,tool_name,arguments_json,result_summary,is_error,duration_ms,created_at) VALUES(?,?,?,?,?,?,?,?)",
				runID, st.StepIndex, st.ToolName, st.ArgumentsJSON, st.ResultSummary, st.IsError, st.DurationMS, now,
			); e != nil {
				return e
			}
		}
		reason, _ := sanitizeAIReason("[AI-OPS]", question)
		if reason == "" {
			reason = "[AI-OPS] diagnose"
		}
		return s.Backend.Audit(r, tx, a, "ops_agent_diagnose", reason, map[string]any{
			"run_id": runID, "mode": res.Mode, "steps_count": len(res.Steps), "proposal_request_id": res.ProposalRequestID,
		})
	})
	return runID, now, e
}

func formatOpsAgentRunResponse(runID, gameID, adminID, question string, now int64, res opsagent.RunResult) map[string]any {
	return map[string]any{
		"run_id": runID, "game_id": gameID, "admin_id": adminID, "question": question,
		"mode": res.Mode, "model": res.Model, "real_ai": res.Mode == "llm", "status": res.Status,
		"summary": res.Summary, "root_cause": res.RootCause, "recommendation": res.Recommendation,
		"evidence_ids": res.EvidenceIDs, "proposal_request_id": res.ProposalRequestID,
		"steps_count": len(res.Steps), "steps": res.Steps,
		"prompt_tokens": res.PromptTokens, "completion_tokens": res.CompletionTokens,
		"duration_ms": res.DurationMS, "created_at": now,
	}
}

func (s *Service) opsAgentRoutes(m *http.ServeMux) {
	s.Backend.Handle(m, "GET /gm/system/ops-agent/config", func(r *http.Request) (any, error) {
		gm, err := s.Backend.GMSession(r)
		if err != nil {
			return nil, err
		}
		return s.opsAgentConfigResponse(gm), nil
	})
	s.Backend.Handle(m, "PUT /gm/system/ops-agent/config", s.handlePutOpsAgentConfig)
	s.Backend.HandleWithTimeout(m, "POST /gm/system/ops-agent/test", 20*time.Second, s.handleTestOpsAgent)
	s.Backend.HandleWithTimeout(m, "POST /gm/system/ops-agent/models", 20*time.Second, s.handleModelsOpsAgent)

	base := "/gm/games/{game}/ops-agent"
	s.Backend.HandleWithTimeout(m, "POST "+base+"/diagnose", 45*time.Second, s.handleDiagnoseOpsAgent)
	m.HandleFunc("POST "+base+"/diagnose/stream", s.handleDiagnoseStreamOpsAgent)
	s.Backend.Handle(m, "GET "+base+"/runs", s.handleListOpsAgentRuns)
	s.Backend.Handle(m, "GET "+base+"/runs/{run}", s.handleGetOpsAgentRun)
}

func (s *Service) handlePutOpsAgentConfig(r *http.Request) (any, error) {
	gm, err := s.Backend.GMSession(r)
	if err != nil {
		return nil, err
	}
	if gm.Role != "admin" {
		return nil, gamebackend.Bad(403, "forbidden")
	}
	var b struct {
		Protocol    string `json:"protocol"`
		URL         string `json:"url"`
		APIKey      string `json:"api_key"`
		Model       string `json:"model"`
		ClearAPIKey bool   `json:"clear_api_key"`
	}
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		return nil, err
	}
	_, _, curKey, _ := s.OpsAgentConfig()
	nextURL, nextModel, nextKey := strings.TrimSpace(b.URL), strings.TrimSpace(b.Model), strings.TrimSpace(b.APIKey)
	if b.ClearAPIKey {
		nextKey = ""
	} else if nextKey == "" {
		nextKey = curKey
	}
	if nextURL == "" {
		if _, err := s.persistOpsAgentConfigWithAudit(r, gm, "", "", "", ""); err != nil {
			return nil, err
		}
		s.setOpsAgentConfigWithSource("", "", "", "", false, "")
		return s.opsAgentConfigResponse(gm), nil
	}
	normalized, proto, verr := opsagent.ValidateModelConfig(opsagent.ModelConfig{
		Protocol: b.Protocol, URL: nextURL, APIKey: nextKey, Model: nextModel, Sandbox: s.Backend.IsSandbox(),
	})
	if verr != nil {
		var ae *opsagent.Error
		if errors.As(verr, &ae) {
			return nil, gamebackend.Bad(ae.Status, ae.Code)
		}
		return nil, gamebackend.Bad(400, "invalid_ops_agent_url")
	}
	keyPersisted, err := s.persistOpsAgentConfigWithAudit(r, gm, proto, normalized, nextKey, nextModel)
	if err != nil {
		return nil, err
	}
	src := "memory"
	if keyPersisted {
		src = "database"
	} else if nextKey == "" {
		src = ""
	}
	s.setOpsAgentConfigWithSource(proto, normalized, nextKey, nextModel, keyPersisted, src)
	return s.opsAgentConfigResponse(gm), nil
}

func (s *Service) handleTestOpsAgent(r *http.Request) (any, error) {
	gm, err := s.Backend.GMSession(r)
	if err != nil {
		return nil, err
	}
	if gm.Role != "admin" {
		return nil, gamebackend.Bad(403, "forbidden")
	}
	var b struct {
		Protocol string `json:"protocol"`
		URL      string `json:"url"`
		APIKey   string `json:"api_key"`
		Model    string `json:"model"`
	}
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		return nil, err
	}
	curProto, curURL, curKey, curModel := s.OpsAgentConfig()
	testProto, testURL := strings.TrimSpace(b.Protocol), strings.TrimSpace(b.URL)
	if testURL == "" {
		testURL = curURL
		if testProto == "" {
			testProto = curProto
		}
	}
	testKey := strings.TrimSpace(b.APIKey)
	if testKey == "" {
		testKey = curKey
	}
	testModel := strings.TrimSpace(b.Model)
	if testModel == "" {
		testModel = curModel
	}
	reply, latencyMS, terr := opsagent.TestConnection(r.Context(), opsagent.ModelConfig{
		Protocol: testProto, URL: testURL, APIKey: testKey, Model: testModel, Sandbox: s.Backend.IsSandbox(),
	})
	if terr != nil {
		code, detail := terr.Error(), ""
		var ae *opsagent.Error
		if errors.As(terr, &ae) {
			code, detail = ae.Code, ae.Detail
		}
		return map[string]any{"ok": false, "latency_ms": latencyMS, "error": code, "detail": detail}, nil
	}
	return map[string]any{"ok": true, "latency_ms": latencyMS, "reply_preview": reply}, nil
}

func (s *Service) handleModelsOpsAgent(r *http.Request) (any, error) {
	gm, err := s.Backend.GMSession(r)
	if err != nil {
		return nil, err
	}
	if gm.Role != "admin" {
		return nil, gamebackend.Bad(403, "forbidden")
	}
	var b struct {
		Protocol string `json:"protocol"`
		URL      string `json:"url"`
		APIKey   string `json:"api_key"`
		Model    string `json:"model"`
		Save     bool   `json:"save"`
	}
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		return nil, err
	}
	curProto, curURL, curKey, curModel := s.OpsAgentConfig()
	targetProto, targetURL := strings.TrimSpace(b.Protocol), strings.TrimSpace(b.URL)
	if targetURL == "" {
		targetURL = curURL
		if targetProto == "" {
			targetProto = curProto
		}
	}
	targetKey := strings.TrimSpace(b.APIKey)
	if targetKey == "" {
		targetKey = curKey
	}
	models, latencyMS, ferr := opsagent.FetchModels(r.Context(), opsagent.ModelConfig{
		Protocol: targetProto, URL: targetURL, APIKey: targetKey, Sandbox: s.Backend.IsSandbox(),
	})
	if ferr != nil {
		code, detail := ferr.Error(), ""
		var ae *opsagent.Error
		if errors.As(ferr, &ae) {
			code, detail = ae.Code, ae.Detail
		}
		return map[string]any{"ok": false, "models": []string{}, "count": 0, "latency_ms": latencyMS, "error": code, "detail": detail}, nil
	}
	saved := false
	if b.Save && targetURL != "" {
		chosen := strings.TrimSpace(b.Model)
		if chosen == "" {
			chosen = curModel
		}
		if chosen == "" && len(models) > 0 {
			chosen = models[0]
		}
		if chosen == "" {
			return nil, gamebackend.Bad(400, "ops_agent_model_required")
		}
		normalized, proto, verr := opsagent.ValidateModelConfig(opsagent.ModelConfig{
			Protocol: targetProto, URL: targetURL, APIKey: targetKey, Model: chosen, Sandbox: s.Backend.IsSandbox(),
		})
		if verr != nil {
			var ae *opsagent.Error
			if errors.As(verr, &ae) {
				return nil, gamebackend.Bad(ae.Status, ae.Code)
			}
			return nil, gamebackend.Bad(400, "invalid_ops_agent_url")
		}
		keyPersisted, err := s.persistOpsAgentConfigWithAudit(r, gm, proto, normalized, targetKey, chosen)
		if err != nil {
			return nil, err
		}
		src := "memory"
		if keyPersisted {
			src = "database"
		} else if targetKey == "" {
			src = ""
		}
		s.setOpsAgentConfigWithSource(proto, normalized, targetKey, chosen, keyPersisted, src)
		saved = true
	}
	return map[string]any{"ok": true, "models": models, "count": len(models), "latency_ms": latencyMS, "saved": saved, "config": s.opsAgentConfigResponse(gm)}, nil
}

type opsAgentDiagnoseReq struct {
	Question       string `json:"question"`
	PlayerID       string `json:"player_id"`
	RequestID      string `json:"request_id"`
	ActivityID     string `json:"activity_id"`
	AllowPropose   bool   `json:"allow_propose"`
	ProposalItem   string `json:"proposal_item"`
	ProposalAmount int64  `json:"proposal_amount"`
}

func (s *Service) handleDiagnoseOpsAgent(r *http.Request) (any, error) {
	a, e := s.Backend.AuthorizeGM(r, "read")
	if e != nil {
		return nil, e
	}
	if s.opsActive != nil {
		select {
		case s.opsActive <- struct{}{}:
			defer func() { <-s.opsActive }()
		default:
			return nil, gamebackend.Bad(503, "ops_agent_busy")
		}
	}
	var b opsAgentDiagnoseReq
	if e = gamebackend.DecodeJSON(r, &b); e != nil {
		return nil, e
	}
	b.Question = strings.TrimSpace(b.Question)
	if utf8.RuneCountInString(b.Question) < 2 || utf8.RuneCountInString(b.Question) > 1000 {
		return nil, gamebackend.Bad(400, "invalid_question")
	}
	res, err := s.runOpsAgent(r.Context(), a, "opsagent", b, nil)
	if err != nil {
		return nil, err
	}
	runID, now, e := s.persistOpsAgentRun(r.Context(), r, a, b.Question, res)
	if e != nil {
		return nil, e
	}
	return formatOpsAgentRunResponse(runID, a.Game, a.ID, b.Question, now, res), nil
}

func (s *Service) handleDiagnoseStreamOpsAgent(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	r = r.WithContext(ctx)

	a, err := s.Backend.AuthorizeGM(r, "read")
	if err != nil {
		status, code := 401, "gm_unauthorized"
		var p gamebackend.Problem
		if errors.As(err, &p) {
			status, code = p.Status, p.Code
		}
		writeJSONError(w, status, code)
		return
	}
	if s.opsActive != nil {
		select {
		case s.opsActive <- struct{}{}:
			defer func() { <-s.opsActive }()
		default:
			writeJSONError(w, 503, "ops_agent_busy")
			return
		}
	}
	var b opsAgentDiagnoseReq
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	b.Question = strings.TrimSpace(b.Question)
	if utf8.RuneCountInString(b.Question) < 2 || utf8.RuneCountInString(b.Question) > 1000 {
		writeJSONError(w, 400, "invalid_question")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	writeSSE := func(evName string, payload any) {
		raw, _ := json.Marshal(payload)
		_, _ = w.Write([]byte("event: " + evName + "\ndata: " + string(raw) + "\n\n"))
		_ = rc.Flush()
	}
	res, runErr := s.runOpsAgent(r.Context(), a, "opsagent_sse", b, func(ev opsagent.StreamEvent) {
		writeSSE(ev.Type, ev)
	})
	if runErr != nil {
		writeSSE("error", map[string]string{"error": runErr.Error()})
		return
	}
	runID, now, err := s.persistOpsAgentRun(r.Context(), r, a, b.Question, res)
	if err != nil {
		writeSSE("error", map[string]string{"error": err.Error()})
		return
	}
	writeSSE("final", formatOpsAgentRunResponse(runID, a.Game, a.ID, b.Question, now, res))
}

func (s *Service) runOpsAgent(ctx context.Context, a gamebackend.GM, source string, b opsAgentDiagnoseReq, sink func(opsagent.StreamEvent)) (opsagent.RunResult, error) {
	mcpSrv := s.newMCPServer()
	agentCtx := withMCPGM(ctx, a)
	agentProto, agentURL, agentKey, agentModel := s.OpsAgentConfig()
	gw := aigateway.NewSession(httpserver.TraceID(ctx), source, a.Game, a.ID, s.Backend, b.RequestID, b.PlayerID, b.ActivityID, b.Question)
	res, err := opsagent.Run(agentCtx, opsagent.ModelConfig{
		Protocol: agentProto, URL: agentURL, APIKey: agentKey, Model: agentModel, Sandbox: s.Backend.IsSandbox(),
	}, mcpServiceAdapter{srv: mcpSrv}, opsagent.RunRequest{
		GameID: a.Game, AdminID: a.ID, Question: b.Question,
		PlayerID: strings.TrimSpace(b.PlayerID), RequestID: strings.TrimSpace(b.RequestID), ActivityID: strings.TrimSpace(b.ActivityID),
		AllowPropose: b.AllowPropose, ProposalItem: strings.TrimSpace(b.ProposalItem), ProposalAmount: b.ProposalAmount,
		Gateway: gw, EventSink: sink,
	})
	if err != nil {
		var ae *opsagent.Error
		if errors.As(err, &ae) {
			return opsagent.RunResult{}, gamebackend.Bad(ae.Status, ae.Code)
		}
		return opsagent.RunResult{}, err
	}
	return res, nil
}

func writeJSONError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func (s *Service) handleListOpsAgentRuns(r *http.Request) (any, error) {
	a, e := s.Backend.AuthorizeGM(r, "read")
	if e != nil {
		return nil, e
	}
	rows, e := s.Backend.DBHandle().QueryContext(r.Context(),
		"SELECT id,admin_id,question,mode,model,status,summary,root_cause,recommendation,proposal_request_id,steps_count,prompt_tokens,completion_tokens,duration_ms,created_at FROM ops_agent_runs WHERE game_id=? ORDER BY created_at DESC,id DESC LIMIT 50",
		a.Game,
	)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, admin, question, mode, model, status, summary, rootCause, rec, proposalID string
		var stepsCount, promptTok, compTok int
		var dur, ts int64
		if e = rows.Scan(&id, &admin, &question, &mode, &model, &status, &summary, &rootCause, &rec, &proposalID, &stepsCount, &promptTok, &compTok, &dur, &ts); e != nil {
			return nil, e
		}
		out = append(out, map[string]any{
			"run_id": id, "admin_id": admin, "question": question, "mode": mode, "model": model, "real_ai": mode == "llm",
			"status": status, "summary": summary, "root_cause": rootCause, "recommendation": rec,
			"proposal_request_id": proposalID, "steps_count": stepsCount, "prompt_tokens": promptTok,
			"completion_tokens": compTok, "duration_ms": dur, "created_at": ts,
		})
	}
	return out, rows.Err()
}

func (s *Service) handleGetOpsAgentRun(r *http.Request) (any, error) {
	a, e := s.Backend.AuthorizeGM(r, "read")
	if e != nil {
		return nil, e
	}
	runID := r.PathValue("run")
	var id, admin, question, mode, model, status, summary, rootCause, rec, proposalID string
	var stepsCount, promptTok, compTok int
	var dur, ts int64
	e = s.Backend.DBHandle().QueryRowContext(r.Context(),
		"SELECT id,admin_id,question,mode,model,status,summary,root_cause,recommendation,proposal_request_id,steps_count,prompt_tokens,completion_tokens,duration_ms,created_at FROM ops_agent_runs WHERE game_id=? AND id=?",
		a.Game, runID,
	).Scan(&id, &admin, &question, &mode, &model, &status, &summary, &rootCause, &rec, &proposalID, &stepsCount, &promptTok, &compTok, &dur, &ts)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, gamebackend.Bad(404, "run_not_found")
	}
	if e != nil {
		return nil, e
	}
	rows, e := s.Backend.DBHandle().QueryContext(r.Context(),
		"SELECT step_index,tool_name,arguments_json,result_summary,is_error,duration_ms FROM ops_agent_steps WHERE run_id=? ORDER BY step_index ASC,id ASC",
		runID,
	)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	steps := []opsagent.StepTrace{}
	for rows.Next() {
		var st opsagent.StepTrace
		if e = rows.Scan(&st.StepIndex, &st.ToolName, &st.ArgumentsJSON, &st.ResultSummary, &st.IsError, &st.DurationMS); e != nil {
			return nil, e
		}
		steps = append(steps, st)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	return map[string]any{
		"run_id": id, "game_id": a.Game, "admin_id": admin, "question": question, "mode": mode, "model": model, "real_ai": mode == "llm",
		"status": status, "summary": summary, "root_cause": rootCause, "recommendation": rec,
		"proposal_request_id": proposalID, "steps_count": stepsCount, "steps": steps,
		"prompt_tokens": promptTok, "completion_tokens": compTok, "duration_ms": dur, "created_at": ts,
	}, nil
}
