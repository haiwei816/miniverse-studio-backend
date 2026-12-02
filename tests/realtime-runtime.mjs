import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { api, base, login } from './client.mjs';
import { gm } from './gm-client.mjs';

const playerBase = process.env.PLAYER_URL || 'http://127.0.0.1:18082';
const apiWSBase = base.replace(/^http/, 'ws');
const playerWSBase = playerBase.replace(/^http/, 'ws');

function connectWS(url) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(url);
    const frames = [];
    const waiters = [];
    ws.addEventListener('open', () => resolve({
      ws,
      nextFrame(timeoutMs = 5000) {
        if (frames.length) return Promise.resolve(frames.shift());
        return new Promise((res, rej) => {
          const timer = setTimeout(() => rej(new Error('ws_frame_timeout')), timeoutMs);
          waiters.push({ res, rej, timer });
        });
      },
      async readUntil(pred, timeoutMs = 8000) {
        const deadline = Date.now() + timeoutMs;
        while (Date.now() < deadline) {
          const f = await this.nextFrame(Math.max(200, deadline - Date.now()));
          if (pred(f)) return f;
        }
        throw new Error('ws_predicate_timeout');
      },
    }));
    ws.addEventListener('message', (ev) => {
      const f = JSON.parse(String(ev.data));
      if (waiters.length) {
        const { res, timer } = waiters.shift();
        clearTimeout(timer);
        res(f);
      } else {
        frames.push(f);
      }
    });
    ws.addEventListener('error', (err) => reject(err));
  });
}

async function callMCP(token, id, method, params) {
  const res = await fetch(base + '/gm/mcp', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
    body: JSON.stringify({ jsonrpc: '2.0', id, method, params }),
  });
  assert.equal(res.status, 200);
  const rpc = await res.json();
  assert.equal(rpc.error, undefined, JSON.stringify(rpc));
  return rpc.result;
}

async function internalPost(path, body, expectStatus = 200) {
  const res = await fetch(base + path, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-Internal-Secret': process.env.REALTIME_INTERNAL_SECRET || 'sandbox-realtime-internal-sec',
    },
    body: JSON.stringify(body),
  });
  assert.equal(res.status, expectStatus, `POST ${path} status ${res.status}`);
  return res.json();
}

const operator = await gm('operator');
const reviewer = await gm('reviewer');

try {
  // 1. Ensure Nginx serves /games/arena/ demo cleanly.
  const demoRes = await fetch(playerBase + '/games/arena/index.html');
  assert.equal(demoRes.status, 200);
  const demoHTML = await demoRes.text();
  assert.ok(demoHTML.includes('arenaCanvas'), 'Arena HTML canvas missing');

  // 2. Matchmake 4 players into one authoritative 20Hz arena room.
  const players = [];
  for (let i = 0; i < 4; i++) players.push(await login());

  const mmResps = [];
  let queueID = '';
  for (let i = 0; i < 4; i++) {
    const r = await api('/v1/games/sky-island/realtime/matchmake', 'POST', {
      mode: 'arena-v1',
      min_players: 4,
      max_ticks: 45,
      seed: 202612,
    }, players[i].access_token);
    if (i < 3) {
      assert.equal(r.status, 'queued');
      queueID = r.queue_id;
    } else {
      assert.equal(r.status, 'matched');
    }
    mmResps.push(r);
  }
  for (let i = 0; i < 3; i++) {
    mmResps[i] = await api(`/v1/games/sky-island/realtime/matchmake/${queueID}`, 'GET', undefined, players[i].access_token);
    assert.equal(mmResps[i].status, 'matched');
  }
  const matchID = mmResps[3].match_id;
  const roomID = mmResps[3].room_id;

  // 3. Connect 4 WS peers (player[1] goes through Player Nginx /v1/realtime/ws upgrade proxy) using hello frame.
  const applyDeltaState = (st, f) => {
    if (f.keyframe || !st.initialized) {
      st.initialized = true;
      if (Array.isArray(f.players)) st.players = structuredClone(f.players);
      if (Array.isArray(f.orbs)) st.orbs = structuredClone(f.orbs);
      return;
    }
    if (Array.isArray(f.players)) {
      const byID = new Map(st.players.map((p) => [p.player_id, p]));
      for (const p of f.players) byID.set(p.player_id, structuredClone(p));
      st.players = Array.from(byID.values());
    }
    if (Array.isArray(f.orbs_added)) {
      const ids = new Set(st.orbs.map((o) => o.id));
      for (const o of f.orbs_added) {
        if (!ids.has(o.id)) { st.orbs.push(structuredClone(o)); ids.add(o.id); }
      }
    }
    if (Array.isArray(f.orbs_removed)) {
      const rem = new Set(f.orbs_removed);
      st.orbs = st.orbs.filter((o) => !rem.has(o.id));
    }
  };

  const conns = [];
  let p1State = { initialized: false, players: [], orbs: [] };
  for (let i = 0; i < 4; i++) {
    const wsRoot = i === 1 ? playerWSBase : apiWSBase;
    const c = await connectWS(mmResps[i].ws_url || `${wsRoot}/v1/realtime/ws`);
    c.ws.send(JSON.stringify({ type: 'hello', ticket: mmResps[i].ticket, last_seq: 0 }));
    const welcome = await c.nextFrame();
    assert.equal(welcome.type, 'welcome');
    assert.equal(welcome.recovery_mode, 'fresh');
    if (i === 1) applyDeltaState(p1State, { ...welcome, keyframe: true });
    conns.push(c);
  }

  // Send speed-hack input on player[0] and legal movement on player[2].
  conns[0].ws.send(JSON.stringify({ type: 'input', seq: 1, dx: 500, dy: -500, dash: false }));
  conns[2].ws.send(JSON.stringify({ type: 'input', seq: 1, dx: 5, dy: 5, dash: false }));

  // Read a few deltas on player[1], fold incremental diffs, assert speed-hack clamping, then simulate disconnect & seq reconnect.
  let lastSeq = 0;
  for (let k = 0; k < 4; k++) {
    const d = await conns[1].readUntil((f) => f.type === 'tick_delta');
    lastSeq = d.seq;
    applyDeltaState(p1State, d);
    const p0 = p1State.players.find((p) => p.player_id === players[0].player_id);
    assert.ok(p0.x <= 190 && p0.y >= 110, `expected clamped speed hack pos, got (${p0.x},${p0.y})`);
  }
  conns[1].ws.close();
  await new Promise((r) => setTimeout(r, 180));

  const reConn = await connectWS(mmResps[1].ws_url || `${playerWSBase}/v1/realtime/ws`);
  reConn.ws.send(JSON.stringify({ type: 'hello', ticket: mmResps[1].ticket, last_seq: lastSeq }));
  const reWelcome = await reConn.nextFrame();
  assert.equal(reWelcome.type, 'welcome');
  assert.equal(reWelcome.recovery_mode, 'delta_catchup');
  assert.ok(Array.isArray(reWelcome.missed_frames) && reWelcome.missed_frames.length >= 1);
  assert.equal(reWelcome.missed_frames[0].seq, lastSeq + 1);
  for (const mf of reWelcome.missed_frames) applyDeltaState(p1State, mf);
  conns[1] = reConn;

  // 4. Fold remaining deltas on player[1] until match_over and verify folded state equals final snapshot.
  let p1Over = null;
  const deadlineOver = Date.now() + 10000;
  while (Date.now() < deadlineOver) {
    const f = await conns[1].nextFrame(Math.max(200, deadlineOver - Date.now()));
    if (f.type === 'tick_delta') {
      applyDeltaState(p1State, f);
    } else if (f.type === 'match_over') {
      p1Over = f;
      break;
    }
  }
  assert.ok(p1Over, 'expected match_over on reconnected player[1]');
  for (const want of p1Over.players || []) {
    const got = p1State.players.find((p) => p.player_id === want.player_id);
    assert.ok(got, `missing folded player ${want.player_id}`);
    assert.equal(got.x, want.x);
    assert.equal(got.y, want.y);
    assert.equal(got.score, want.score);
  }

  const over = await conns[0].readUntil((f) => f.type === 'match_over', 10000);
  assert.equal(over.match_id, matchID);
  assert.equal(over.tick_count, 45);
  for (const c of conns) c.ws.close();

  // Wait briefly for DB settlement transaction commit.
  await new Promise((r) => setTimeout(r, 250));
  const sqlOut = execFileSync('docker', [
    'compose', '-f', 'deploy/compose.yaml', 'exec', '-T', 'mysql', 'sh', '-c',
    `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot miniverse -N -e "SELECT tick_count,suspicious,rulecore_verified FROM realtime_matches WHERE match_id='${matchID}'"`,
  ], { encoding: 'utf8' }).trim().split(/\s+/);
  assert.equal(Number(sqlOut[0]), 45);
  assert.equal(Number(sqlOut[1]), 1, 'expected suspicious=1 from speed hack input');
  assert.equal(Number(sqlOut[2]), 1, 'expected RuleCore C++20 arena-v1 verification=1');

  // Verify idempotent duplicate settlement returns duplicate: true.
  const dup = await internalPost('/internal/realtime/settle', {
    match_id: matchID,
    game_id: 'sky-island',
    room_id: roomID,
    instance_id: 'rt-api-1',
    seed: 202612,
    tick_count: 45,
    winner_id: over.winner_id,
    state_hash: over.state_hash,
    results: [],
  });
  assert.equal(dup.duplicate, true);

  // Tampered settlement results against valid action_log must be rejected with zero grants.
  const tamperedMatchID = 'mt_tamper_' + Date.now();
  const actionLog = [1];
  for (let t = 0; t < 20; t++) actionLog.push(0);
  const tamperedRes = await internalPost('/internal/realtime/settle', {
    match_id: tamperedMatchID,
    game_id: 'sky-island',
    room_id: roomID,
    instance_id: 'rt-api-1',
    seed: 202612,
    tick_count: 20,
    winner_id: players[0].player_id,
    state_hash: '0000000000000000',
    state_hash_uint64: 1,
    action_log: actionLog,
    results: [{ player_id: players[0].player_id, score: 99999, rank: 1 }],
  });
  assert.equal(tamperedRes.duplicate, false);
  const tamperCheck = execFileSync('docker', [
    'compose', '-f', 'deploy/compose.yaml', 'exec', '-T', 'mysql', 'sh', '-c',
    `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot miniverse -N -e "SELECT rulecore_verified, (SELECT COUNT(*) FROM grants WHERE business_key='rt:${tamperedMatchID}') FROM realtime_matches WHERE match_id='${tamperedMatchID}'"`,
  ], { encoding: 'utf8' }).trim().split(/\s+/);
  assert.equal(Number(tamperCheck[0]), 0, 'tampered settlement must record rulecore_verified=0');
  assert.equal(Number(tamperCheck[1]), 0, 'tampered settlement must grant 0 rewards');

  // Verify arena live leaderboard updated.
  const lb = await api('/v1/games/sky-island/boards/arena/live', 'GET', undefined, players[0].access_token);
  assert.ok(Array.isArray(lb.top) && lb.top.length >= 1, 'arena leaderboard should contain settled players');

  // 5. Verify MCP inspect_realtime_rooms + propose_instance_drain + dual-approval drain & resume.
  const mcpInspect = await callMCP(operator, 1, 'tools/call', {
    name: 'inspect_realtime_rooms',
    arguments: { game_id: 'sky-island' },
  });
  assert.equal(mcpInspect.structuredContent?.state, 'Running');

  const mcpDrain = await callMCP(operator, 2, 'tools/call', {
    name: 'propose_instance_drain',
    arguments: { game_id: 'sky-island', instance_id: 'rt-api-1', reason: 'e2e drain check' },
  });
  assert.equal(mcpDrain.structuredContent?.kind, 'instance_drain');
  assert.equal(mcpDrain.structuredContent?.state, 'pending');

  await api(`/gm/games/sky-island/requests/${mcpDrain.structuredContent.request_id}/approve`, 'POST', {
    reason: 'approved drain check',
  }, reviewer);

  const afterDrain = await api('/gm/games/sky-island/realtime/overview', 'GET', undefined, operator);
  assert.ok(['Draining', 'Shutdown'].includes(afterDrain.state), `expected Draining/Shutdown, got ${afterDrain.state}`);

  await api('/v1/games/sky-island/realtime/rooms', 'POST', { max_ticks: 20 }, players[0].access_token, 503);
  await api('/gm/games/sky-island/realtime/resume', 'POST', {}, operator);

  if (process.env.ROOMSERVER_URL) {
    // Optional distributed allocation check when REALTIME_ALLOCATION=remote & roomserver profile is running.
    const rsRoom = await api('/v1/games/sky-island/realtime/rooms', 'POST', {
      max_ticks: 25,
      seed: 98765,
    }, players[0].access_token);
    assert.ok(rsRoom.ws_url && rsRoom.ws_url.includes('18090'), `expected ws_url pointing to roomserver, got ${rsRoom.ws_url}`);
    assert.equal(rsRoom.instance_id, 'roomserver-1');

    const rsConn = await connectWS(rsRoom.ws_url);
    rsConn.ws.send(JSON.stringify({ type: 'hello', ticket: rsRoom.ticket, last_seq: 0 }));
    const rsWelcome = await rsConn.nextFrame();
    assert.equal(rsWelcome.type, 'welcome');
    const midOverview = await api('/gm/games/sky-island/realtime/overview', 'GET', undefined, operator);
    assert.ok((midOverview.rooms || []).some((rm) => rm.room_id === rsRoom.room_id), `expected remote room ${rsRoom.room_id} in GM overview`);
    const rsOver = await rsConn.readUntil((f) => f.type === 'match_over', 10000);
    assert.equal(rsOver.match_id, rsRoom.match_id);
    rsConn.ws.close();

    await new Promise((r) => setTimeout(r, 300));
    const rsSql = execFileSync('docker', [
      'compose', '-f', 'deploy/compose.yaml', 'exec', '-T', 'mysql', 'sh', '-c',
      `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot miniverse -N -e "SELECT instance_id,rulecore_verified FROM realtime_matches WHERE match_id='${rsRoom.match_id}'"`,
    ], { encoding: 'utf8' }).trim().split(/\s+/);
    assert.equal(rsSql[0], 'roomserver-1');
    assert.equal(Number(rsSql[1]), 1, 'expected remote roomserver HTTPSettler + RuleCore verification=1');

    const drainRS = await callMCP(operator, 3, 'tools/call', {
      name: 'propose_instance_drain',
      arguments: { game_id: 'sky-island', instance_id: 'roomserver-1', reason: 'remote roomserver drain check' },
    });
    assert.equal(drainRS.structuredContent?.state, 'pending');
    await api(`/gm/games/sky-island/requests/${drainRS.structuredContent.request_id}/approve`, 'POST', {
      reason: 'approved remote roomserver drain',
    }, reviewer);
    const rsOverview = await api('/gm/games/sky-island/realtime/overview', 'GET', undefined, operator);
    const rsInst = (rsOverview.instances || []).find((x) => x.instance_id === 'roomserver-1');
    assert.ok(rsInst && ['Draining', 'Shutdown'].includes(rsInst.state), `expected roomserver-1 Draining/Shutdown, got ${JSON.stringify(rsInst)}`);
    await api('/gm/games/sky-island/realtime/resume', 'POST', { instance_id: 'roomserver-1' }, operator);
    const afterRSResume = await api('/gm/games/sky-island/realtime/overview', 'GET', undefined, operator);
    const rsResumedInst = (afterRSResume.instances || []).find((x) => x.instance_id === 'roomserver-1');
    assert.ok(rsResumedInst && rsResumedInst.state === 'Running', `expected roomserver-1 resumed to Running, got ${JSON.stringify(rsResumedInst)}`);
    console.log('Remote Roomserver Allocation, HTTPSettler, Overview Aggregation & Cross-Instance Drain/Resume: PASS');
  }

  console.log('Real-Time Runtime: 4p matchmake, WS proxy, seq delta_catchup, C++20 arena-v1 verification, idempotent settlement & MCP drain: PASS');
} finally {
  await api('/gm/games/sky-island/realtime/resume', 'POST', {}, operator);
}
