import { defineComponent, ref, computed, watch, onBeforeUnmount } from "vue";
import { request, getToken } from "../api.js";
import { errorText, count, relative, stamp } from "../format.js";
import { Icon } from "../components/icons.js";
import { notify, Segmented, Empty, ErrorBox, SkeletonRows } from "../components/ui.js";

const TABS = [
  { value: "overview", label: "埋点与退局率" },
  { value: "feedback", label: "玩家反馈池" },
  { value: "liveconfig", label: "热配置" },
];

const WINDOWS = [
  { value: "24h", label: "近 24 小时" },
  { value: "7d", label: "近 7 天" },
  { value: "30d", label: "近 30 天" },
];

export const TelemetryView = defineComponent({
  name: "TelemetryView",
  components: { Icon, Segmented, Empty, ErrorBox, SkeletonRows },
  props: { game: String, gameName: String, role: String, tick: Number },
  setup(props) {
    const tab = ref("overview");
    const windowRange = ref("7d");
    const versionFilter = ref("");
    const loading = ref(false);
    const failure = ref("");

    const overview = ref(null);
    const statsData = ref({ defs: [], globals: [] });

    const fbCategory = ref("");
    const fbStatus = ref("");
    const feedbacks = ref([]);
    const fbBusyId = ref("");

    const liveConfig = ref(null);
    const liveEditor = ref("{}");
    const liveDirty = ref(false);
    const liveReason = ref("");
    const liveSaving = ref(false);
    let lastGame = "";
    let liveConfigGame = "";

    let generation = 0;
    let activeAbort = null;

    const canWrite = computed(() => props.role === "admin" || props.role === "operator");
    const funnel = computed(() => (overview.value && overview.value.match_funnel) || {});
    const abandonPercent = computed(() => {
      const rate = Number(funnel.value.abandon_rate || 0);
      return (rate * 100).toFixed(1) + "%";
    });

    function windowSince() {
      const now = Math.floor(Date.now() / 1000);
      if (windowRange.value === "24h") return now - 86400;
      if (windowRange.value === "30d") return now - 30 * 86400;
      return now - 7 * 86400;
    }

    async function load() {
      const targetGame = props.game;
      const run = ++generation;
      if (activeAbort) activeAbort.abort();
      if (!targetGame) {
        loading.value = false;
        return;
      }
      if (targetGame !== lastGame) {
        overview.value = null;
        statsData.value = { defs: [], globals: [] };
        feedbacks.value = [];
        lastGame = targetGame;
      }
      activeAbort = new AbortController();
      loading.value = true;
      failure.value = "";
      const g = encodeURIComponent(targetGame);
      const since = windowSince();
      const ver = versionFilter.value.trim();
      try {
        const currentTab = tab.value;
        if (currentTab === "overview") {
          const ovQ = new URLSearchParams({ since: String(since) });
          if (ver) ovQ.set("client_version", ver);
          const [ovRes, stRes] = await Promise.all([
            request(`/gm/games/${g}/telemetry/overview?${ovQ}`, { signal: activeAbort.signal }),
            request(`/gm/games/${g}/stats`, { signal: activeAbort.signal }),
          ]);
          if (run !== generation || targetGame !== props.game) return;
          overview.value = ovRes;
          statsData.value = stRes || { defs: [], globals: [] };
        } else if (currentTab === "feedback") {
          const fbQ = new URLSearchParams({ limit: "100" });
          if (fbCategory.value) fbQ.set("category", fbCategory.value);
          if (fbStatus.value) fbQ.set("status", fbStatus.value);
          if (ver) fbQ.set("client_version", ver);
          const fbRes = await request(`/gm/games/${g}/feedback?${fbQ}`, { signal: activeAbort.signal });
          if (run !== generation || targetGame !== props.game) return;
          feedbacks.value = (fbRes && fbRes.items) || [];
        } else if (currentTab === "liveconfig") {
          const lcRes = await request(`/gm/games/${g}/live-config`, { signal: activeAbort.signal });
          if (run !== generation || targetGame !== props.game) return;
          const gameChanged = targetGame !== liveConfigGame;
          liveConfigGame = targetGame;
          if (gameChanged) liveDirty.value = false;
          liveConfig.value = lcRes || null;
          if (gameChanged || !liveDirty.value) {
            liveEditor.value = JSON.stringify((lcRes && lcRes.config) || {}, null, 2);
            liveDirty.value = false;
          }
        }
      } catch (e) {
        if (e && e.name === "AbortError") return;
        if (run !== generation || targetGame !== props.game) return;
        failure.value = errorText(e.code);
        if (e.code !== "gm_unauthorized") notify(failure.value, "error");
      } finally {
        if (run === generation) loading.value = false;
      }
    }

    async function setFeedbackStatus(row, status) {
      if (!canWrite.value || fbBusyId.value) return;
      fbBusyId.value = row.id;
      try {
        await request(`/gm/games/${encodeURIComponent(props.game)}/feedback/${encodeURIComponent(row.id)}`, {
          method: "PATCH",
          body: { status, reason: `GM 面板标记反馈为 ${status}` },
        });
        row.status = status;
        notify("反馈状态已更新", "success");
      } catch (e) {
        notify(errorText(e.code), "error");
      } finally {
        fbBusyId.value = "";
      }
    }

    async function exportFeedbackCSV() {
      if (!props.game) return;
      const g = encodeURIComponent(props.game);
      const q = new URLSearchParams({ format: "csv", limit: "200" });
      if (fbCategory.value) q.set("category", fbCategory.value);
      if (fbStatus.value) q.set("status", fbStatus.value);
      if (versionFilter.value.trim()) q.set("client_version", versionFilter.value.trim());

      const tok = getToken();
      const headers = tok ? { Authorization: "Bearer " + tok } : {};
      try {
        const res = await fetch(`/gm/games/${g}/feedback?${q}`, { credentials: "same-origin", headers });
        if (!res.ok) {
          notify("导出 CSV 失败", "error");
          return;
        }
        const blob = await res.blob();
        const url = URL.createObjectURL(blob);
        const a = document.createElement("a");
        a.href = url;
        a.download = `${props.game}-feedback.csv`;
        document.body.appendChild(a);
        a.click();
        a.remove();
        URL.revokeObjectURL(url);
      } catch {
        notify("导出 CSV 失败", "error");
      }
    }

    async function saveLiveConfig() {
      if (!canWrite.value || liveSaving.value) return;
      let parsed;
      try {
        parsed = JSON.parse(liveEditor.value);
      } catch {
        notify("JSON 格式错误，请检查后再发布", "error");
        return;
      }
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        notify("热配置必须是 JSON 对象（{...}）", "error");
        return;
      }
      const reason = liveReason.value.trim();
      if (reason.length < 3) {
        notify("请填写发布原因（至少 3 个字符）", "error");
        return;
      }
      liveSaving.value = true;
      try {
        const updated = await request(`/gm/games/${encodeURIComponent(props.game)}/live-config`, {
          method: "PUT",
          body: { config: parsed, reason },
        });
        liveConfig.value = updated;
        liveEditor.value = JSON.stringify(updated.config || {}, null, 2);
        liveDirty.value = false;
        liveReason.value = "";
        notify(`热配置已发布至 v${updated.version}`, "success");
      } catch (e) {
        notify(errorText(e.code), "error");
      } finally {
        liveSaving.value = false;
      }
    }

    function resetLiveEditor() {
      liveEditor.value = JSON.stringify((liveConfig.value && liveConfig.value.config) || {}, null, 2);
      liveDirty.value = false;
    }

    let filterTimer = null;
    watch(() => [props.game, props.tick, tab.value, windowRange.value], load, { immediate: true });
    watch(versionFilter, () => {
      if (filterTimer) clearTimeout(filterTimer);
      filterTimer = setTimeout(load, 250);
    });
    onBeforeUnmount(() => {
      if (filterTimer) clearTimeout(filterTimer);
      if (activeAbort) activeAbort.abort();
    });

    return {
      TABS, WINDOWS, tab, windowRange, versionFilter, loading, failure,
      overview, statsData, funnel, abandonPercent,
      fbCategory, fbStatus, feedbacks, fbBusyId,
      liveConfig, liveEditor, liveDirty, liveReason, liveSaving, canWrite,
      load, setFeedbackStatus, exportFeedbackCSV, saveLiveConfig, resetLiveEditor,
      count, relative, stamp,
    };
  },
  template: `
  <div class="stack">
    <div class="toolbar">
      <segmented v-model="tab" :options="TABS" label="数据运营子面板" />
      <div class="toolbar" style="gap:8px">
        <segmented v-if="tab === 'overview'" v-model="windowRange" :options="WINDOWS" label="时间窗" />
        <input class="input" style="width:140px" v-model="versionFilter" placeholder="客户端版本 (如 0.4.0)" @keyup.enter="load" />
        <button class="btn btn-ghost btn-sm" @click="load"><icon name="refresh" :size="14"/>刷新</button>
      </div>
    </div>

    <error-box v-if="failure" :text="failure" @retry="load" />
    <skeleton-rows v-else-if="(tab === 'overview' && loading && !overview) || (tab === 'liveconfig' && loading && !liveConfig)" :rows="4" />

    <template v-else-if="tab === 'overview'">
      <section class="grid-stats" aria-label="埋点与退局率指标">
        <article class="card stat">
          <div class="stat-label">活跃玩家 (DAU/区间)</div>
          <div class="stat-value">{{ count(overview?.unique_players) }}</div>
          <div class="stat-foot">总埋点 {{ count(overview?.total_events) }} 条</div>
        </article>
        <article class="card stat">
          <div class="stat-label">开局 / 完赛</div>
          <div class="stat-value">{{ count(funnel.started_matches) }} / {{ count(funnel.completed_matches) }}</div>
          <div class="stat-foot">按 match_start ↔ match_end 关联</div>
        </article>
        <article class="card stat" :data-tone="Number(funnel.abandon_rate || 0) > 0.25 ? 'accent' : ''">
          <div class="stat-label">对局退局率</div>
          <div class="stat-value">{{ abandonPercent }}</div>
          <div class="stat-foot">主动退出 {{ count(funnel.manual_quit_matches) }} · 断线 {{ count(funnel.disconnect_matches) }}</div>
        </article>
        <article class="card stat">
          <div class="stat-label">强退 / 闪退漏报</div>
          <div class="stat-value">{{ count(funnel.unmatched_crash_or_force_quit) }}</div>
          <div class="stat-foot">仅收到 match_start 未收到 match_end</div>
        </article>
      </section>

      <article class="card">
        <div class="card-head">
          <h3 class="card-title">事件计数分布</h3>
          <span class="small muted">按客户端版本筛选：{{ versionFilter || '全部版本' }}</span>
        </div>
        <div class="card-body">
          <empty v-if="!overview?.event_counts?.length" text="暂无埋点事件数据" />
          <div v-else class="table-wrap">
            <table class="table">
              <thead><tr><th>事件名</th><th>上报次数</th><th>独立玩家</th></tr></thead>
              <tbody>
                <tr v-for="ev in overview.event_counts" :key="ev.event_name">
                  <td class="mono">{{ ev.event_name }}</td>
                  <td>{{ count(ev.count) }}</td>
                  <td>{{ count(ev.unique_players) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </article>

      <article class="card">
        <div class="card-head">
          <h3 class="card-title">全服统计指标 (Game Stats)</h3>
        </div>
        <div class="card-body">
          <empty v-if="!statsData.defs?.length && !statsData.globals?.length" text="尚未定义或上报统计指标" />
          <div v-else class="table-wrap">
            <table class="table">
              <thead><tr><th>指标键</th><th>累计值</th><th>最大值</th><th>最小值</th><th>样本数</th></tr></thead>
              <tbody>
                <tr v-for="gs in statsData.globals" :key="gs.stat_key">
                  <td class="mono">{{ gs.stat_key }}</td>
                  <td>{{ count(gs.total_val) }}</td>
                  <td>{{ count(gs.max_val) }}</td>
                  <td>{{ count(gs.min_val) }}</td>
                  <td>{{ count(gs.sample_count) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </article>
    </template>

    <template v-else-if="tab === 'feedback'">
      <article class="card">
        <div class="card-head">
          <h3 class="card-title">玩家反馈池</h3>
          <div class="toolbar" style="gap:8px">
            <select class="input" style="width:120px" v-model="fbCategory" @change="load">
              <option value="">全部分类</option>
              <option value="bug">Bug</option>
              <option value="balance">平衡性</option>
              <option value="suggestion">建议</option>
              <option value="other">其他</option>
            </select>
            <select class="input" style="width:120px" v-model="fbStatus" @change="load">
              <option value="">全部状态</option>
              <option value="open">待处理</option>
              <option value="triaged">已分诊</option>
              <option value="resolved">已解决</option>
            </select>
            <button class="btn btn-ghost btn-sm" @click="exportFeedbackCSV">导出 CSV</button>
          </div>
        </div>
        <div class="card-body">
          <empty v-if="!feedbacks.length" text="暂无符合条件的玩家反馈" />
          <div v-else class="table-wrap">
            <table class="table">
              <thead><tr><th>分类</th><th>版本 / 场景</th><th>内容</th><th>玩家</th><th>状态</th><th>时间</th><th v-if="canWrite">处理</th></tr></thead>
              <tbody>
                <tr v-for="fb in feedbacks" :key="fb.id">
                  <td><span class="badge">{{ fb.category }}</span></td>
                  <td class="small">{{ fb.client_version || '—' }} · {{ fb.scene || '—' }}</td>
                  <td>{{ fb.message }}</td>
                  <td class="mono small">{{ fb.player_id }}</td>
                  <td><span class="badge" :data-tone="fb.status === 'resolved' ? 'ok' : fb.status === 'triaged' ? 'info' : 'warn'">{{ fb.status }}</span></td>
                  <td class="small muted">{{ relative(fb.created_at) }}</td>
                  <td v-if="canWrite" class="toolbar" style="gap:4px">
                    <button v-if="fb.status !== 'triaged'" class="btn btn-quiet btn-sm" :disabled="fbBusyId === fb.id" @click="setFeedbackStatus(fb, 'triaged')">分诊</button>
                    <button v-if="fb.status !== 'resolved'" class="btn btn-quiet btn-sm" :disabled="fbBusyId === fb.id" @click="setFeedbackStatus(fb, 'resolved')">解决</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </article>
    </template>

    <template v-else>
      <article class="card">
        <div class="card-head">
          <div>
            <h3 class="card-title">零停机热配置 (Live Config)</h3>
            <div class="small muted">版本 v{{ liveConfig?.version || 0 }} · ETag <span class="mono">{{ liveConfig?.etag || '—' }}</span> · 更新人 {{ liveConfig?.updated_by || '—' }} ({{ stamp(liveConfig?.updated_at) }})</div>
          </div>
          <div v-if="liveDirty" class="toolbar" style="gap:8px">
            <span class="badge" data-tone="warn">草稿未发布</span>
            <button type="button" class="btn btn-ghost btn-sm" @click="resetLiveEditor">还原线上配置</button>
          </div>
        </div>
        <div class="card-body stack">
          <label class="field">
            <span class="field-label">配置 JSON（必须为 JSON 对象，上限 64KB）</span>
            <textarea class="input mono" rows="12" v-model="liveEditor" :readonly="!canWrite" @input="liveDirty = true"></textarea>
          </label>
          <div v-if="canWrite" class="toolbar">
            <input class="input" style="flex:1" v-model="liveReason" placeholder="填写变更原因（至少 3 个字符，写入审计日志）" />
            <button class="btn btn-primary" :disabled="liveSaving" @click="saveLiveConfig">{{ liveSaving ? '发布中…' : '发布热配置' }}</button>
          </div>
        </div>
      </article>
    </template>
  </div>`,
});
