(() => {
  const WORLD = 1000;
  const SCALE = 600 / WORLD;
  const GAME_ID = 'sky-island';
  const COLORS = ['#38bdf8', '#fb7185', '#4ade80', '#facc15'];

  const el = {
    status: document.getElementById('status'),
    canvas: document.getElementById('arenaCanvas'),
    room: document.getElementById('hudRoom'),
    seq: document.getElementById('hudSeq'),
    recovery: document.getElementById('hudRecovery'),
    rtt: document.getElementById('hudRtt'),
    scores: document.getElementById('scoreboard'),
    log: document.getElementById('logBox'),
    btnSolo: document.getElementById('btnSolo'),
    btnMatch: document.getElementById('btnMatch'),
    btnDisconnect: document.getElementById('btnDisconnect'),
    btnSpeedHack: document.getElementById('btnSpeedHack'),
  };
  const ctx = el.canvas.getContext('2d');

  let ws = null;
  let ticketInfo = null;
  let lastSeq = 0;
  let state = { initialized: false, players: [], orbs: [] };
  let renderPos = new Map();
  let keys = new Set();
  let inputSeq = 0;
  let inputTimer = null;
  let pingTimer = null;

  function log(msg) {
    const line = document.createElement('div');
    line.textContent = `[${new Date().toLocaleTimeString()}] ${msg}`;
    el.log.prepend(line);
  }

  function setStatus(text, kind = '') {
    el.status.textContent = text;
    el.status.dataset.state = kind;
  }

  async function apiJSON(path, method = 'GET', body) {
    const headers = { 'Content-Type': 'application/json' };
    if (method !== 'GET') headers['X-MiniVerse-CSRF'] = '1';
    const res = await fetch(path, {
      method,
      headers,
      credentials: 'same-origin',
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const err = new Error(data.error || `HTTP ${res.status}`);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  function applyDelta(players, orbs) {
    state.initialized = true;
    state.players = players || [];
    state.orbs = orbs || [];
    renderScoreboard();
  }

  function applyFrameDelta(frame) {
    if (frame.keyframe || !state.initialized) {
      applyDelta(frame.players || [], frame.orbs || []);
      return;
    }
    if (Array.isArray(frame.players) && frame.players.length > 0) {
      const byID = new Map(state.players.map((p) => [p.player_id, p]));
      for (const p of frame.players) {
        byID.set(p.player_id, p);
      }
      state.players = Array.from(byID.values());
    }
    // Always apply orbs_added before orbs_removed so same-tick spawn+pickup leaves no ghost orb.
    if (Array.isArray(frame.orbs_added) && frame.orbs_added.length > 0) {
      const existing = new Set(state.orbs.map((o) => o.id));
      for (const o of frame.orbs_added) {
        if (!existing.has(o.id)) {
          state.orbs.push(o);
          existing.add(o.id);
        }
      }
    }
    if (Array.isArray(frame.orbs_removed) && frame.orbs_removed.length > 0) {
      const removed = new Set(frame.orbs_removed);
      state.orbs = state.orbs.filter((o) => !removed.has(o.id));
    }
    renderScoreboard();
  }

  function renderScoreboard() {
    el.scores.replaceChildren();
    state.players.forEach((p, idx) => {
      if (!renderPos.has(p.player_id)) {
        renderPos.set(p.player_id, { x: p.x, y: p.y });
      }
      const li = document.createElement('li');
      const me = p.player_id === ticketInfo?.myPlayerId ? ' (你)' : '';
      const dot = p.connected ? '●' : '○';
      li.style.color = COLORS[idx % COLORS.length];
      li.textContent = `${dot} ${p.player_id.slice(0, 10)}${me}: ${p.score} 分`;
      el.scores.appendChild(li);
    });
  }

  function connectWS(useSeq = false) {
    if (!ticketInfo) return;
    if (ws) ws.close();
    const proto = location.protocol === 'https:' ? 'wss://' : 'ws://';
    const url = ticketInfo.ws_url || `${proto}${location.host}${ticketInfo.ws_path}`;
    const resumeSeq = useSeq && state.initialized ? lastSeq : 0;

    setStatus(resumeSeq > 0 ? `正在基于 seq=${resumeSeq} 重连…` : '正在连接 WebSocket…');
    const sock = new WebSocket(url);
    ws = sock;
    sock.onopen = () => {
      if (ws !== sock) return;
      sock.send(JSON.stringify({ type: 'hello', ticket: ticketInfo.ticket, last_seq: resumeSeq }));
      setStatus('已连接 20Hz 房间', 'ok');
      el.btnDisconnect.disabled = false;
      el.btnSpeedHack.disabled = false;
      startLoops();
    };
    sock.onmessage = (ev) => {
      if (ws !== sock) return;
      let frame;
      try {
        frame = JSON.parse(ev.data);
      } catch {
        log('收到无法解析的帧，已忽略');
        return;
      }
      if (frame.type === 'pong' && frame.client_ts) {
        el.rtt.textContent = String(Math.max(0, Date.now() - frame.client_ts));
        return;
      }
      if (frame.type === 'welcome') {
        ticketInfo.myPlayerId = frame.player_id;
        lastSeq = frame.seq || 0;
        el.seq.textContent = String(lastSeq);
        const missed = Array.isArray(frame.missed_frames) ? frame.missed_frames.length : 0;
        const hasKeyframe = missed > 0 && frame.missed_frames.some((mf) => mf.keyframe);
        if (frame.recovery_mode === 'delta_catchup' && !state.initialized && !hasKeyframe) {
          log('冷启动缺少本地基线且未命中关键帧，回退全量快照恢复');
          connectWS(false);
          return;
        }
        el.recovery.textContent = missed > 0 ? `${frame.recovery_mode} (+${missed})` : frame.recovery_mode;
        log(`welcome: mode=${frame.recovery_mode}, seq=${lastSeq}, missed=${missed}`);
        if (Array.isArray(frame.missed_frames) && missed > 0) {
          for (const mf of frame.missed_frames) {
            applyFrameDelta(mf);
          }
        } else {
          applyDelta(frame.players, frame.orbs);
        }
      } else if (frame.type === 'tick_delta') {
        lastSeq = frame.seq;
        el.seq.textContent = String(lastSeq);
        applyFrameDelta(frame);
      } else if (frame.type === 'match_over') {
        lastSeq = frame.seq;
        el.seq.textContent = String(lastSeq);
        applyDelta(frame.players, state.orbs);
        setStatus(`对局结算完成 · 胜者 ${String(frame.winner_id || '').slice(0, 10)}`, 'ok');
        log(`match_over: winner=${frame.winner_id}, hash=${frame.state_hash}, ticks=${frame.tick_count}`);
        stopLoops();
        el.btnDisconnect.disabled = true;
        el.btnSpeedHack.disabled = true;
      } else if (frame.type === 'error') {
        setStatus(`错误: ${frame.error}`, 'error');
        log(`server error: ${frame.error}`);
      }
    };
    sock.onclose = () => {
      if (ws !== sock) return;
      stopLoops();
    };
  }

  function startLoops() {
    stopLoops();
    inputTimer = setInterval(() => {
      if (!ws || ws.readyState !== WebSocket.OPEN) return;
      let dx = 0;
      let dy = 0;
      if (keys.has('KeyA') || keys.has('ArrowLeft')) dx -= 10;
      if (keys.has('KeyD') || keys.has('ArrowRight')) dx += 10;
      if (keys.has('KeyW') || keys.has('ArrowUp')) dy -= 10;
      if (keys.has('KeyS') || keys.has('ArrowDown')) dy += 10;
      const dash = keys.has('Space');
      if (dash) {
        dx *= 2;
        dy *= 2;
      }
      if (dx !== 0 || dy !== 0 || dash) {
        ws.send(JSON.stringify({ type: 'input', seq: ++inputSeq, dx, dy, dash }));
      }
    }, 50);
    pingTimer = setInterval(() => {
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: 'ping', client_ts: Date.now() }));
      }
    }, 1000);
  }

  function stopLoops() {
    if (inputTimer) { clearInterval(inputTimer); inputTimer = null; }
    if (pingTimer) { clearInterval(pingTimer); pingTimer = null; }
  }

  async function startSession(mode) {
    try {
      setStatus(mode === 'match' ? '正在排队匹配 (需要 2 人)…' : '正在创建实时房间…');
      const path = mode === 'match'
        ? `/v1/games/${GAME_ID}/realtime/matchmake`
        : `/v1/games/${GAME_ID}/realtime/rooms`;
      const body = mode === 'match' ? { min_players: 2, max_ticks: 600 } : { max_ticks: 600 };
      let res = await apiJSON(path, 'POST', body);
      while (res.status === 'queued') {
        log(`排队中 ${res.queued_count}/${res.required_count} (queue=${res.queue_id})`);
        await new Promise((r) => setTimeout(r, 400));
        res = await apiJSON(`/v1/games/${GAME_ID}/realtime/matchmake/${res.queue_id}`);
      }
      ticketInfo = res;
      lastSeq = 0;
      state = { initialized: false, players: [], orbs: [] };
      renderPos.clear();
      el.room.textContent = `${res.room_id} / ${res.match_id}`;
      log(`分配房间 ${res.room_id} (${res.players.length} 人, max_ticks=${res.max_ticks})`);
      connectWS(false);
    } catch (err) {
      if (err.status === 401) {
        setStatus('请先回到 MiniVerse 主站登录后再进入实时竞技场', 'error');
      } else {
        setStatus(err.message, 'error');
      }
      log(`启动失败: ${err.message}`);
    }
  }

  function drawFrame() {
    ctx.fillStyle = '#0f172a';
    ctx.fillRect(0, 0, 600, 600);

    ctx.strokeStyle = '#1e293b';
    ctx.lineWidth = 1;
    for (let i = 100; i < 600; i += 100) {
      ctx.beginPath(); ctx.moveTo(i, 0); ctx.lineTo(i, 600); ctx.stroke();
      ctx.beginPath(); ctx.moveTo(0, i); ctx.lineTo(600, i); ctx.stroke();
    }

    for (const orb of state.orbs) {
      ctx.fillStyle = orb.value >= 20 ? '#f59e0b' : '#22d3ee';
      ctx.beginPath();
      ctx.arc(orb.x * SCALE, orb.y * SCALE, 8, 0, Math.PI * 2);
      ctx.fill();
    }

    state.players.forEach((p, idx) => {
      const cur = renderPos.get(p.player_id) || { x: p.x, y: p.y };
      cur.x += (p.x - cur.x) * 0.35;
      cur.y += (p.y - cur.y) * 0.35;
      renderPos.set(p.player_id, cur);

      ctx.fillStyle = COLORS[idx % COLORS.length];
      ctx.beginPath();
      ctx.arc(cur.x * SCALE, cur.y * SCALE, 12, 0, Math.PI * 2);
      ctx.fill();
      ctx.fillStyle = '#f8fafc';
      ctx.font = '11px monospace';
      ctx.fillText(String(p.score), cur.x * SCALE - 8, cur.y * SCALE - 16);
    });
    requestAnimationFrame(drawFrame);
  }

  window.addEventListener('keydown', (e) => {
    if (['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Space'].includes(e.code)) e.preventDefault();
    keys.add(e.code);
  });
  window.addEventListener('keyup', (e) => keys.delete(e.code));

  el.btnSolo.addEventListener('click', () => startSession('solo'));
  el.btnMatch.addEventListener('click', () => startSession('match'));
  el.btnDisconnect.addEventListener('click', async () => {
    if (!ws || !ticketInfo) return;
    el.btnDisconnect.disabled = true;
    log(`模拟网络断线 1.5s，当前 last_seq=${lastSeq}`);
    setStatus(`断线中 (last_seq=${lastSeq})…`);
    ws.close();
    await new Promise((r) => setTimeout(r, 1500));
    connectWS(true);
  });
  el.btnSpeedHack.addEventListener('click', () => {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify({ type: 'input', seq: ++inputSeq, dx: 999, dy: 999, dash: false }));
      log('已发送异常超步长 dx=999, dy=999，服务端将强制裁剪至 10 并记录可疑标志');
    }
  });

  requestAnimationFrame(drawFrame);
})();
