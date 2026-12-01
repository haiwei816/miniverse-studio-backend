import assert from 'node:assert/strict';
import { api, base, login } from './client.mjs';

const gmLogin = (username) => api('/gm/login', 'POST', { username, password: `sandbox-${username}` });

const admin = await gmLogin('admin');
const operator = await gmLogin('operator');
const reviewer = await gmLogin('reviewer');

const t1 = await login();
const t2 = await login();
const t3 = await login();
for (const p of [t1, t2, t3]) {
  await api('/v1/games/sky-island/profile', 'GET', undefined, p.access_token);
}

const now = Math.floor(Date.now() / 1000);
const futureActId = 'gated-act-' + Date.now();
const boardId = 'rem-board-' + Date.now();
let gateApplied = false;

async function sha256Hex(text) {
  const buf = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text));
  return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');
}

try {
  // 1. Setup: give t1, t2, t3 save revisions (rev 1 clean -> rev 2 polluted) and 10 wood each
  for (const p of [t1, t2, t3]) {
    const cleanData = '{"lvl":10}';
    const pollutedData = '{"lvl":370}';
    await api('/v1/games/sky-island/saves/remediation-test', 'PUT', {
      revision: 0,
      schema_version: 1,
      data: cleanData,
      checksum: await sha256Hex(cleanData),
    }, p.access_token);
    await api('/v1/games/sky-island/saves/remediation-test', 'PUT', {
      revision: 1,
      schema_version: 1,
      data: pollutedData,
      checksum: await sha256Hex(pollutedData),
    }, p.access_token);
  }

  const grantReqId = 'rem-seed-' + Date.now();
  await api('/gm/games/sky-island/requests', 'POST', {
    id: grantReqId,
    kind: 'reward',
    reason: 'seed anomaly wood drop',
    payload: { players: [t1.player_id, t2.player_id, t3.player_id], item: 'wood', amount: 10 },
  }, operator.access_token);
  await api(`/gm/games/sky-island/requests/${grantReqId}/approve`, 'POST', {
    reason: 'approve seed drop',
  }, reviewer.access_token);

  // t1 leaves mail unclaimed (Tier 1)
  // t2 claims mail (10 wood) and consumes 8 wood -> 2 left (Tier 2)
  await api('/v1/games/sky-island/mail/claim-all', 'POST', {}, t2.access_token);
  await api('/v1/games/sky-island/inventory/consume', 'POST', {
    request_id: 't2-consume-' + Date.now(),
    item: 'wood',
    amount: 8,
  }, t2.access_token);

  // t3 claims mail (10 wood), consumes 5 wood, and posts leaderboard score (Tier 3)
  await api('/v1/games/sky-island/mail/claim-all', 'POST', {}, t3.access_token);
  await api('/v1/games/sky-island/inventory/consume', 'POST', {
    request_id: 't3-consume-' + Date.now(),
    item: 'wood',
    amount: 5,
  }, t3.access_token);
  await api('/v1/games/sky-island/boards', 'PUT', {
    id: boardId, season: 's1', mode: 'max', starts_at: 1, ends_at: 4102444800, item: 'wood', reward_amount: 5,
  }, t3.access_token);
  await api(`/v1/games/sky-island/boards/${boardId}/s1/scores`, 'POST', {
    request_id: 't3-score-' + Date.now(),
    score: 370,
  }, t3.access_token);

  // 2. Item-Activity Gate & Planner Preflight
  const actReqId = 'act-gate-' + Date.now();
  await api('/gm/games/sky-island/requests', 'POST', {
    id: actReqId,
    kind: 'activity',
    reason: 'create future gated activity',
    payload: {
      id: futureActId,
      version: 1,
      kind: 'cumulative',
      event_type: 'visit',
      target: 1,
      starts_at: now + 3600,
      ends_at: now + 7200,
      client_allowed: true,
      item: 'wood',
      reward_amount: 1,
    },
  }, operator.access_token);
  await api(`/gm/games/sky-island/requests/${actReqId}/approve`, 'POST', {
    reason: 'approve future activity',
  }, reviewer.access_token);

  await api('/gm/games/sky-island/items/wood/gate', 'PUT', {
    required_activity_id: futureActId,
    reason: 'lock wood until future activity opens',
  }, operator.access_token);
  gateApplied = true;

  const blockedConsumeRes = await fetch(base + '/v1/games/sky-island/inventory/consume', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Authorization: 'Bearer ' + t2.access_token,
    },
    body: JSON.stringify({ request_id: 'blocked-' + Date.now(), item: 'wood', amount: 1 }),
  });
  assert.equal(blockedConsumeRes.status, 409);
  const blockedBody = await blockedConsumeRes.json();
  assert.equal(blockedBody.error, 'activity_not_open');

  // Verify ops_events logged item_activity_gate
  await new Promise((r) => setTimeout(r, 150));
  const opsEvs = await api('/gm/games/sky-island/ops-events?error_code=activity_not_open&limit=5', 'GET', undefined, admin.access_token);
  assert.ok(opsEvs.some((ev) => ev.category === 'item_activity_gate' && ev.error_code === 'activity_not_open'), 'activity_not_open should persist in ops_events');

  // Planner preflight catches premature distribution
  const preflightRes = await api('/gm/games/sky-island/planner/preflight', 'POST', {
    config: {
      id: 'premature-drop-' + Date.now(),
      version: 1,
      kind: 'cumulative',
      event_type: 'visit',
      target: 1,
      starts_at: now - 60,
      ends_at: now + 7200,
      client_allowed: true,
      item: 'wood',
      reward_amount: 5,
    },
  }, operator.access_token);
  assert.equal(preflightRes.ok, false);
  assert.equal(preflightRes.conflicts[0].code, 'item_released_before_required_activity');

  // Clear gate
  await api('/gm/games/sky-island/items/wood/gate', 'PUT', {
    required_activity_id: '',
    reason: 'clear gate after verification',
  }, operator.access_token);
  gateApplied = false;
  console.log('1. Item-Activity Gate (409 activity_not_open + ops_events + planner preflight): PASS');

  // 3. MCP analyze_anomaly_cohort (ledger scan + CSV import)
  const scanResp = await api('/gm/mcp', 'POST', {
    jsonrpc: '2.0',
    id: 201,
    method: 'tools/call',
    params: {
      name: 'analyze_anomaly_cohort',
      arguments: { game_id: 'sky-island', item_id: 'wood', window_start: now - 600, window_end: now + 60 },
    },
  }, operator.access_token);
  assert.equal(scanResp.result.isError, false);
  const scanCohort = scanResp.result.structuredContent;
  assert.ok(scanCohort.cohort_id && scanCohort.total_players >= 3);
  assert.ok(scanCohort.tier1_count >= 1 && scanCohort.tier2_count >= 1 && scanCohort.tier3_count >= 1, `unexpected tier counts: ${JSON.stringify(scanCohort)}`);

  const csvResp = await api('/gm/mcp', 'POST', {
    jsonrpc: '2.0',
    id: 202,
    method: 'tools/call',
    params: {
      name: 'analyze_anomaly_cohort',
      arguments: {
        game_id: 'sky-island',
        item_id: 'wood',
        csv_text: `player_id\n${t1.player_id}\n${t2.player_id}\n`,
        window_start: now - 600,
        window_end: now + 60,
      },
    },
  }, operator.access_token);
  assert.equal(csvResp.result.isError, false);
  const csvCohort = csvResp.result.structuredContent;
  assert.equal(csvCohort.source, 'csv_import');
  assert.equal(csvCohort.total_players, 2);
  assert.ok(csvCohort.csv_checksum.length > 0);
  console.log('2. MCP analyze_anomaly_cohort (Tier1/2/3 + CSV checksum): PASS');

  // 4. MCP dry_run_remediation & propose_remediation_batch with Canary
  const actions = [
    { type: 'mail_revoke', item: 'wood', grant_key_prefix: 'gm:' + grantReqId },
    { type: 'inventory_clawback', item: 'wood', amount: 10, conflict_policy: 'allow_debt' },
    { type: 'save_rollback', slot: 'remediation-test', rollback_steps: 1 },
  ];
  const dryResp = await api('/gm/mcp', 'POST', {
    jsonrpc: '2.0',
    id: 203,
    method: 'tools/call',
    params: {
      name: 'dry_run_remediation',
      arguments: { game_id: 'sky-island', cohort_id: csvCohort.cohort_id, actions },
    },
  }, operator.access_token);
  assert.equal(dryResp.result.isError, false);
  const dryRun = dryResp.result.structuredContent;
  assert.equal(dryRun.summary.total_players, 2);
  assert.equal(dryRun.summary.mails_to_revoke, 1);
  assert.equal(dryRun.summary.total_new_debt_amount, 18); // t1: 0 bal -> 10 debt; t2: 2 bal -> 8 debt => 18
  assert.equal(dryRun.summary.saves_to_rollback, 2);
  assert.equal(dryRun.summary.risk_level, 'high');

  const propResp = await api('/gm/mcp', 'POST', {
    jsonrpc: '2.0',
    id: 204,
    method: 'tools/call',
    params: {
      name: 'propose_remediation_batch',
      arguments: {
        game_id: 'sky-island',
        cohort_id: csvCohort.cohort_id,
        actions,
        canary_size: 1,
        dry_run_summary: dryRun.summary,
        reason: 'rollback premature wood drop for t1 and t2',
      },
    },
  }, operator.access_token);
  assert.equal(propResp.result.isError, false);
  const prop = propResp.result.structuredContent;
  assert.equal(prop.state, 'pending');
  assert.equal(prop.requires_human_approval, true);

  // Self-approval blocked
  const selfAppRes = await fetch(base + `/gm/games/sky-island/requests/${prop.request_id}/approve`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + operator.access_token },
    body: JSON.stringify({ reason: 'self approve attempt' }),
  });
  assert.equal(selfAppRes.status, 403);

  // Reviewer approves -> Canary pauses at 1 player
  await api(`/gm/games/sky-island/requests/${prop.request_id}/approve`, 'POST', {
    reason: 'approved canary remediation',
  }, reviewer.access_token);

  let remJob = null;
  for (let i = 0; i < 40; i++) {
    const res = await api('/gm/games/sky-island/remediation/jobs', 'GET', undefined, admin.access_token);
    const j = (res.jobs || []).find((x) => x.request_id === prop.request_id);
    if (j && j.state === 'canary_paused') {
      remJob = j;
      break;
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  assert.ok(remJob, 'remediation job did not reach canary_paused');
  assert.equal(Number(remJob.succeeded_players), 1);

  // Reviewer continues canary -> full completion
  await api(`/gm/games/sky-island/remediation/jobs/${remJob.id}/continue`, 'POST', {
    reason: 'canary verified, continue full rollout',
  }, reviewer.access_token);

  let completedJob = null;
  for (let i = 0; i < 40; i++) {
    const res = await api(`/gm/games/sky-island/remediation/jobs/${remJob.id}`, 'GET', undefined, admin.access_token);
    if (res.job && res.job.state === 'completed') {
      completedJob = res;
      break;
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  assert.ok(completedJob, 'remediation job did not complete after canary continue');
  assert.equal(Number(completedJob.job.succeeded_players), 2);
  assert.equal(completedJob.items.length, 2);

  // Verify mail revoked, save rolled back, inventory zeroed, and debt auto-offset
  const t1Mails = await api('/v1/games/sky-island/mail', 'GET', undefined, t1.access_token);
  assert.equal(t1Mails.length, 0, 't1 unclaimed mail should be revoked');

  const t2InvAfter = await api('/v1/games/sky-island/inventory', 'GET', undefined, t2.access_token);
  assert.equal(Number(t2InvAfter.wood || 0), 0);
  const t2DebtsAfter = await api('/v1/games/sky-island/inventory/debts', 'GET', undefined, t2.access_token);
  assert.equal(Number(t2DebtsAfter.wood), 8);
  const t2SaveAfter = await api('/v1/games/sky-island/saves/remediation-test', 'GET', undefined, t2.access_token);
  assert.equal(t2SaveAfter.revision, 3);
  assert.equal(t2SaveAfter.data, '{"lvl":10}');

  // Grant 5 wood to t2 and claim -> auto-offsets debt from 8 down to 3, inventory remains 0
  const offsetGrantId = 'offset-seed-' + Date.now();
  await api('/gm/games/sky-island/requests', 'POST', {
    id: offsetGrantId,
    kind: 'reward',
    reason: 'test debt auto offset',
    payload: { players: [t2.player_id], item: 'wood', amount: 5 },
  }, operator.access_token);
  await api(`/gm/games/sky-island/requests/${offsetGrantId}/approve`, 'POST', {
    reason: 'approve offset test grant',
  }, reviewer.access_token);
  await api('/v1/games/sky-island/mail/claim-all', 'POST', {}, t2.access_token);
  const t2InvOffset = await api('/v1/games/sky-island/inventory', 'GET', undefined, t2.access_token);
  const t2DebtsOffset = await api('/v1/games/sky-island/inventory/debts', 'GET', undefined, t2.access_token);
  assert.equal(Number(t2InvOffset.wood || 0), 0);
  assert.equal(Number(t2DebtsOffset.wood), 3);
  console.log('3. Dry-Run, Canary, Clawback/Debt Auto-Offset & Save Rollback: PASS');

  // 5. One-Click Undo via snapshot
  const undoReq = await api(`/gm/games/sky-island/remediation/jobs/${remJob.id}/undo-request`, 'POST', {
    reason: 'verify reversible undo from before/after snapshots',
  }, operator.access_token);
  assert.equal(undoReq.state, 'pending');
  await api(`/gm/games/sky-island/requests/${undoReq.request_id}/approve`, 'POST', {
    reason: 'approve undo',
  }, reviewer.access_token);

  let undoDone = null;
  for (let i = 0; i < 40; i++) {
    const res = await api('/gm/games/sky-island/remediation/jobs', 'GET', undefined, admin.access_token);
    const u = (res.jobs || []).find((x) => x.request_id === undoReq.request_id);
    if (u && u.state === 'completed') {
      undoDone = u;
      break;
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  assert.ok(undoDone, 'undo job did not complete');
  assert.equal(undoDone.mode, 'undo');
  assert.equal(Number(undoDone.succeeded_players), 2);

  const t1MailsRestored = await api('/v1/games/sky-island/mail', 'GET', undefined, t1.access_token);
  assert.equal(t1MailsRestored.length, 1, 't1 mail should be restored after undo');
  const t2SaveUndone = await api('/v1/games/sky-island/saves/remediation-test', 'GET', undefined, t2.access_token);
  assert.equal(t2SaveUndone.revision, 4);
  assert.equal(t2SaveUndone.data, '{"lvl":370}');
  const t2InvUndone = await api('/v1/games/sky-island/inventory', 'GET', undefined, t2.access_token);
  const t2DebtsUndone = await api('/v1/games/sky-island/inventory/debts', 'GET', undefined, t2.access_token);
  assert.equal(Number(t2InvUndone.wood), 2);
  assert.equal(t2DebtsUndone.wood, undefined);
  console.log('4. Reversible Snapshot Undo (mail, inventory/debt, save): PASS');
} finally {
  if (gateApplied) {
    try {
      await api('/gm/games/sky-island/items/wood/gate', 'PUT', {
        required_activity_id: '',
        reason: 'cleanup item gate in finally',
      }, operator.access_token);
    } catch {}
  }
  try {
    const stopId = 'stop-gated-' + Date.now();
    await api('/gm/games/sky-island/requests', 'POST', {
      id: stopId,
      kind: 'activity_stop',
      reason: 'cleanup test activity',
      payload: { activity_id: futureActId },
    }, operator.access_token);
    await api(`/gm/games/sky-island/requests/${stopId}/approve`, 'POST', {
      reason: 'approve cleanup stop',
    }, reviewer.access_token);
  } catch {}
}
