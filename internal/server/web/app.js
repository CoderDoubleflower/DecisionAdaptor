"use strict";

(() => {
  // Capture the one-time page bootstrap token in memory, then remove all
  // identity parameters before making any API request. The server, not this
  // page or the query user_id, decides whether the token belongs to an admin.
  const bootstrap = (() => {
    const query = new URLSearchParams(window.location.search);
    const tokens = query.getAll("token");
    const valid = tokens.length === 1 && /^[\x21-\x7e]{1,8192}$/.test(tokens[0]);
    return { token: valid ? tokens[0] : "", invalid: tokens.length > 0 && !valid, theme: query.get("theme") };
  })();
  const theme = bootstrap.theme;
  if (theme === "light" || theme === "dark") {
    document.documentElement.dataset.theme = theme;
  } else {
    document.documentElement.dataset.theme = window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
  }
  if (window.location.search || window.location.hash) {
    const safeTheme = theme === "light" || theme === "dark" ? "?theme=" + theme : "";
    window.history.replaceState(null, "", window.location.pathname + safeTheme);
  }

  const $ = (id) => document.getElementById(id);
  const PAGE_SIZE = 20;
  const REFRESH_MS = 10000;
  const DIAGNOSTIC_LIMIT = 16;
  const DIAGNOSTIC_CATEGORIES = new Set([
    "harassment", "harassment/threatening", "hate", "hate/threatening", "illicit", "illicit/violent",
    "self-harm", "self-harm/intent", "self-harm/instructions", "sexual", "sexual/minors", "violence", "violence/graphic",
  ]);
  const FIELD_TYPES = new Set(["absent", "null", "string", "boolean", "object", "array", "number"]);
  // Remove the v0.3 credential for this path without reading or reusing it.
  // Sub2API tokens are never persisted in sessionStorage or localStorage.
  try {
    sessionStorage.removeItem("decisionadaptor.admin:" + window.location.pathname);
  } catch (_) {
    // Storage may be disabled in an embedded page; memory-only auth still works.
  }
  const SVG_NS = "http://www.w3.org/2000/svg";
  const integerFormat = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 0 });
  const compactFormat = new Intl.NumberFormat("zh-CN", { notation: "compact", maximumFractionDigits: 1 });
  const dateFormat = new Intl.DateTimeFormat("zh-CN", { month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });
  const fullDateFormat = new Intl.DateTimeFormat("zh-CN", { year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });
  const hourFormat = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });

  const state = {
    token: bootstrap.token,
    authenticated: false,
    epoch: 0,
    snapshot: null,
    paused: false,
    timer: null,
    refreshPromise: null,
    lastFetchedAt: null,
    networkFailed: false,
    page: 1,
    filterKey: "",
    filterResult: "",
    keyRows: new Map(),
    keyOptionsSignature: "",
    mutationPending: false,
    mutationKeyId: "",
    dialogContext: null,
    dialogOpener: null,
    detailOpener: null,
    recordsPending: false,
    noticeTimer: null,
  };
  bootstrap.token = "";

  const errorMessages = {
    invalid_sub2api_token: "Sub2API 登录已失效或令牌无效。请重新登录 Sub2API 后，从管理员自定义页面重新打开审核管理。",
    sub2api_context_mismatch: "当前请求的登录上下文与 Sub2API 会话不一致。请从 Sub2API 重新打开；若仍出现此提示，请管理员检查客户端 IP 与 User-Agent 的代理转发配置。",
    sub2api_admin_required: "仅 Sub2API 管理员可以访问此页面。请使用管理员账号登录后重新打开。",
    sub2api_auth_unavailable: "暂时无法向 Sub2API 验证身份，请稍后重试。",
    forbidden: "此操作被拒绝，请检查当前管理员权限。",
    invalid_request: "提交内容不符合要求，请检查名称和密钥。",
    invalid_management_request: "提交内容不符合要求，请检查名称和密钥。",
    invalid_json: "请求格式无效，请刷新页面后重试。",
    json_required: "管理接口要求 JSON 请求，请刷新页面后重试。",
    invalid_key: "密钥格式无效。请使用不含空白的有效密钥。",
    invalid_upstream_key: "密钥格式无效，或与适配器密钥重复。",
    invalid_key_name: "名称无效。请填写有效名称，不要包含密钥内容。",
    invalid_name: "名称无效。请填写有效名称，不要包含密钥内容。",
    duplicate_key: "这把密钥已经存在，无需重复添加。",
    key_exists: "这把密钥已经存在，无需重复添加。",
    key_limit_reached: "密钥数量已达上限，请先删除不再使用的密钥。",
    key_limit: "密钥数量已达上限，请先删除不再使用的密钥。",
    key_not_found: "这把密钥已不存在，列表将重新读取。",
    not_found: "目标不存在，或管理路径配置不正确。",
    persistence_failed: "保存失败，变更尚未确认。请检查数据目录与持久化状态。",
    persistence_error: "保存失败，变更尚未确认。请检查数据目录与持久化状态。",
    state_save_failed: "状态保存失败，请检查数据目录权限与磁盘空间。",
    request_too_large: "提交内容过大，请缩短名称或检查密钥。",
    rate_limit_exceeded: "请求过于频繁，请稍后重试。",
    too_many_requests: "请求过于频繁，请稍后重试。",
    method_not_allowed: "管理接口不支持该操作，请检查版本是否匹配。",
    invalid_origin: "请求来源被拒绝，请检查 Caddy 与管理入口地址。",
    origin_not_allowed: "请求来源被拒绝，请检查 Caddy 与管理入口地址。",
    internal_error: "服务暂时无法完成操作，请稍后重试。",
    upstream_auth_failed: "上游认证失败。",
    upstream_forbidden: "上游拒绝访问。",
    upstream_rate_limited: "上游限流。",
    upstream_keys_unavailable: "当前没有可用的上游密钥。",
    upstream_timeout: "上游请求超时。",
    upstream_error: "上游请求失败。",
    upstream_invalid_response: "上游返回的内容不符合协议。",
  };

  function text(node, value) {
    const next = String(value ?? "");
    if (node.textContent !== next) node.textContent = next;
  }

  function element(tag, className, value) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (value !== undefined) node.textContent = String(value);
    return node;
  }

  function safeString(value, limit = 256) {
    return typeof value === "string" ? value.slice(0, limit) : "";
  }

  function numeric(value) {
    const result = Number(value);
    return Number.isFinite(result) && result >= 0 ? result : 0;
  }

  function integer(value) {
    return Math.floor(numeric(value));
  }

  function count(value) {
    return integerFormat.format(integer(value));
  }

  function compact(value) {
    return compactFormat.format(integer(value));
  }

  function duration(value) {
    const ms = numeric(value);
    if (ms < 1000) return Math.round(ms) + " ms";
    if (ms < 60000) return (ms / 1000).toFixed(ms < 10000 ? 2 : 1) + " s";
    return (ms / 60000).toFixed(1) + " min";
  }

  function asDate(value) {
    if (!value) return null;
    const result = new Date(value);
    return Number.isFinite(result.getTime()) && result.getFullYear() > 1970 ? result : null;
  }

  function date(value, full = false) {
    const parsed = asDate(value);
    return parsed ? (full ? fullDateFormat : dateFormat).format(parsed) : "—";
  }

  function code(value) {
    return typeof value === "string" && /^[a-z][a-z0-9_]{0,79}$/.test(value) ? value : "";
  }

  function errorText(error, mutation = false) {
    if (error.status === 401) return error.code === "sub2api_context_mismatch" ? errorMessages.sub2api_context_mismatch : errorMessages.invalid_sub2api_token;
    if (error.status === 403) return errorMessages.sub2api_admin_required;
    if (error.code === "timeout") return mutation ? "操作超时，结果尚未确认。请刷新列表确认后再操作。" : "读取数据超时，请检查服务连接后重试。";
    if (error.code === "network_error") return mutation ? "连接中断，操作结果尚未确认。请刷新列表确认后再操作。" : "无法连接管理接口，请检查网络和服务状态。";
    if (error.code === "invalid_response") return "管理接口返回了无法识别的数据，请检查 Caddy 路径和服务版本。";
    const translated = errorMessages[error.code];
    if (translated) return translated;
    const suffix = error.code ? "（" + error.code + "）" : error.status ? "（HTTP " + error.status + "）" : "";
    return "操作未完成，请稍后重试。" + suffix;
  }

  function showMessage(id, message) {
    text($(id), message);
    $(id).hidden = !message;
  }

  function announce(message) {
    text($("announcer"), message);
  }

  function notice(message) {
    clearTimeout(state.noticeTimer);
    showMessage("notice-banner", message);
    announce(message);
    state.noticeTimer = window.setTimeout(() => showMessage("notice-banner", ""), 10000);
  }

  function canReopenFromParent() {
    try {
      return window.parent !== window && window.parent.location.origin === window.location.origin;
    } catch (_) {
      return false;
    }
  }

  async function api(path, options = {}) {
    const controller = new AbortController();
    const timeout = window.setTimeout(() => controller.abort(), 15000);
    const headers = { Accept: "application/json", Authorization: "Bearer " + state.token };
    if (options.body !== undefined) headers["Content-Type"] = "application/json";
    try {
      const response = await fetch(path, {
        method: options.method || "GET",
        headers,
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
        signal: controller.signal,
        credentials: "omit",
        cache: "no-store",
        redirect: "error",
        referrerPolicy: "no-referrer",
      });
      if (response.status === 204 && response.ok) return null;
      let body;
      try {
        body = await response.json();
      } catch (_) {
        throw { status: response.status, code: response.status === 401 ? "invalid_sub2api_token" : "invalid_response" };
      }
      if (!response.ok) {
        // Never surface an arbitrary response message; display known safe codes.
        throw { status: response.status, code: code(body?.error?.code) };
      }
      return body;
    } catch (error) {
      if (typeof error?.status === "number") throw error;
      throw { status: 0, code: controller.signal.aborted ? "timeout" : "network_error" };
    } finally {
      clearTimeout(timeout);
    }
  }

  function validateSnapshot(value) {
    if (!value || typeof value !== "object" || !Array.isArray(value.keys) || !Array.isArray(value.recent) || !Array.isArray(value.buckets) || !value.totals || typeof value.totals !== "object") {
      throw { status: 200, code: "invalid_response" };
    }
    if (value.keys.some((key) => !key || typeof key.id !== "string") || value.recent.some((call) => !call || typeof call !== "object") || value.buckets.some((bucket) => !bucket || typeof bucket !== "object")) {
      throw { status: 200, code: "invalid_response" };
    }
    return value;
  }

  function showAuthView({ title, description, error = "", pending = false, retry = false, focus = false }) {
    $("login-view").hidden = false;
    $("dashboard-view").hidden = true;
    $("skip-link").setAttribute("href", "#login-view");
    $("login-view").setAttribute("aria-busy", String(pending));
    text($("login-title"), title);
    text($("auth-description"), description);
    showMessage("login-error", error);
    $("auth-retry-button").hidden = !(retry && state.token);
    $("auth-retry-button").disabled = pending;
    $("auth-return-button").hidden = !canReopenFromParent();
    $("auth-return-button").disabled = pending;
    if (focus) {
      const target = !$("auth-retry-button").hidden ? $("auth-retry-button") : !$("auth-return-button").hidden ? $("auth-return-button") : $("login-title");
      target.focus({ preventScroll: true });
    }
  }

  async function authenticate() {
    if (!state.token) {
      showAuthView({ title: "请从 Sub2API 进入", description: "请从 Sub2API 管理员后台的自定义页面打开审核管理。直接刷新本页不会保留登录令牌。" });
      return;
    }
    const epoch = ++state.epoch;
    showAuthView({ title: "正在验证管理员身份", description: "正在通过 Sub2API 验证当前登录，无需额外的管理密码。", pending: true });
    try {
      const snapshot = validateSnapshot(await api("api/state"));
      if (epoch !== state.epoch) return;
      state.authenticated = true;
      state.networkFailed = false;
      state.snapshot = snapshot;
      state.lastFetchedAt = new Date();
      $("login-view").hidden = true;
      $("login-view").setAttribute("aria-busy", "false");
      $("dashboard-view").hidden = false;
      $("skip-link").setAttribute("href", "#main-content");
      renderSnapshot();
      $("main-content").focus({ preventScroll: true });
      scheduleRefresh();
    } catch (error) {
      if (epoch !== state.epoch) return;
      if (handleAuthFailure(error)) return;
      endSession({ clearToken: false, title: "暂时无法进入管理", description: "尚未取得管理数据。可以重试验证，或从 Sub2API 重新打开。", error: errorText(error), retry: true });
    }
  }

  function endSession({ clearToken = true, title = "管理会话已结束", description = "本页已清除登录信息。你仍可从 Sub2API 管理员自定义页面重新进入；此操作不会退出 Sub2API。", error = "", retry = false } = {}) {
    ++state.epoch;
    state.authenticated = false;
    if (clearToken) state.token = "";
    clearTimeout(state.timer);
    clearTimeout(state.noticeTimer);
    state.snapshot = null;
    state.refreshPromise = null;
    state.mutationPending = false;
    state.keyRows.clear();
    state.keyOptionsSignature = "";
    state.page = 1;
    state.filterKey = "";
    state.filterResult = "";
    $("key-list").replaceChildren();
    $("records-body").replaceChildren();
    const allKeys = element("option", "", "全部密钥");
    allKeys.value = "";
    $("key-filter").replaceChildren(allKeys);
    $("call-details").replaceChildren();
    $("diagnostic-list").replaceChildren();
    $("diagnostics").hidden = true;
    $("detail-refusal").hidden = true;
    text($("detail-result"), "");
    $("trend-chart").replaceChildren();
    for (const id of ["metric-requests", "metric-request-detail", "metric-success", "metric-duration", "metric-tokens", "metric-token-detail", "version-label", "model-label"]) text($(id), "—");
    $("result-filter").value = "";
    $("key-form").reset();
    if ($("key-dialog").open) $("key-dialog").close();
    if ($("detail-dialog").open) $("detail-dialog").close();
    ["network-banner", "persistence-banner", "notice-banner"].forEach((id) => showMessage(id, ""));
    showAuthView({ title, description, error, retry, focus: true });
  }

  function handleAuthFailure(error) {
    if (error.status === 401 || error.status === 403) {
      const title = error.status === 403 ? "需要管理员权限" : error.code === "sub2api_context_mismatch" ? "登录上下文不一致" : "请重新登录 Sub2API";
      endSession({ title, description: "请在 Sub2API 中确认登录状态，再从管理员自定义页面重新打开。", error: errorText(error) });
      return true;
    }
    if (error.code === "sub2api_auth_unavailable") {
      endSession({ clearToken: false, title: "身份验证暂时不可用", description: "可以稍后重试，或从 Sub2API 重新打开。", error: errorText(error), retry: true });
      return true;
    }
    return false;
  }

  function updateRefreshControls() {
    $("refresh-button").disabled = !!state.refreshPromise;
    text($("refresh-button").querySelector("span"), state.refreshPromise ? "读取中…" : "刷新");
    text($("auto-refresh-button"), state.paused ? "继续刷新" : "暂停刷新");
    $("auto-refresh-button").setAttribute("aria-pressed", String(state.paused));
    text($("refresh-hint"), document.hidden ? "页面隐藏，已暂停" : state.paused ? "自动刷新已暂停" : "每 10 秒刷新");
    const timestamp = state.lastFetchedAt ? hourFormat.format(state.lastFetchedAt) : "—";
    text($("update-label"), (state.networkFailed ? "连接中断 · 最后更新 " : "更新于 ") + timestamp);
    $("connection-dot").className = "status-dot" + (state.networkFailed ? " offline" : state.paused || document.hidden ? " paused" : "");
  }

  function scheduleRefresh() {
    clearTimeout(state.timer);
    updateRefreshControls();
    if (state.authenticated && !state.paused && !document.hidden) {
      state.timer = window.setTimeout(() => refreshState(), REFRESH_MS);
    }
  }

  async function refreshState(manual = false) {
    if (!state.authenticated) return;
    if (state.refreshPromise) return state.refreshPromise;
    clearTimeout(state.timer);
    const epoch = state.epoch;
    const work = (async () => {
      try {
        const snapshot = validateSnapshot(await api("api/state"));
        if (epoch !== state.epoch) return;
        state.snapshot = snapshot;
        state.lastFetchedAt = new Date();
        state.networkFailed = false;
        showMessage("network-banner", "");
        renderSnapshot();
        if (manual) announce("调用数据已更新。");
      } catch (error) {
        if (epoch !== state.epoch) return;
        if (handleAuthFailure(error)) return;
        state.networkFailed = true;
        showMessage("network-banner", errorText(error) + " 当前保留上次成功读取的数据。" + (state.paused ? "" : "将继续自动尝试。"));
      } finally {
        if (epoch === state.epoch) {
          state.refreshPromise = null;
          scheduleRefresh();
        }
      }
    })();
    state.refreshPromise = work;
    updateRefreshControls();
    return work;
  }

  function metric(id, value, exact) {
    text($(id), value);
    if (exact !== undefined) $(id).title = String(exact);
  }

  function renderSnapshot() {
    const snapshot = state.snapshot;
    if (!snapshot) return;
    const stats = snapshot.totals;
    const requests = integer(stats.requests);
    const successes = integer(stats.successes);
    const failures = integer(stats.failures);
    const input = integer(stats.input_tokens);
    const output = integer(stats.output_tokens);
    text($("version-label"), safeString(snapshot.version, 60));
    text($("model-label"), safeString(snapshot.model, 80) || "—");
    metric("metric-requests", compact(requests), count(requests));
    text($("metric-request-detail"), "成功 " + count(successes) + " · 失败 " + count(failures));
    metric("metric-success", requests ? (successes / requests * 100).toFixed(1) + "%" : "—");
    metric("metric-duration", requests ? duration(numeric(stats.total_duration_ms) / requests) : "—");
    metric("metric-tokens", compact(input + output), count(input + output));
    text($("metric-token-detail"), "输入 " + compact(input) + " · 输出 " + compact(output));
    const persistence = snapshot.persistence || {};
    if (persistence.enabled && persistence.healthy === false) {
      const reason = code(persistence.error_code);
      showMessage("persistence-banner", "状态持久化异常。最新统计可能尚未保存，重启可能丢失未保存的数据；请检查数据目录权限与磁盘空间。" + (reason ? "（" + reason + "）" : ""));
    } else if (!persistence.enabled) {
      showMessage("persistence-banner", "当前未启用持久化，重启后在线管理的密钥变更和调用统计可能丢失。请配置数据目录后再用于长期运行。");
    } else {
      showMessage("persistence-banner", "");
    }
    const stored = !persistence.enabled ? "仅内存保存" : persistence.healthy === false ? "保存状态异常" : "状态已持久化";
    text($("storage-label"), stored + (persistence.last_saved_at ? " · 最近保存 " + date(persistence.last_saved_at) : "") + " · 时间按浏览器本地时区显示");
    text($("retention-label"), "最多保留 " + count(snapshot.retention_days || 7) + " 天 / 最近 " + count(snapshot.recent_limit || 500) + " 条，仅记录调用元数据。");
    renderKeys();
    renderKeyFilter();
    renderRecords();
    renderTrend();
    updateRefreshControls();
  }

  function makeKeyRow(key) {
    const row = element("article", "key-row");
    const nameCell = element("div", "key-name-cell");
    const nameLine = element("div", "key-name-line");
    const name = element("span", "key-name");
    const current = element("span", "badge badge-current", "当前使用");
    const id = element("p", "key-id mono");
    nameLine.append(name, current);
    nameCell.append(nameLine, id);
    const stateCell = element("div", "key-state-cell");
    const badge = element("span", "badge");
    const stateNote = element("p", "key-state-note");
    stateCell.append(badge, stateNote);
    const statsCell = element("div", "key-stat-cell");
    const statMain = element("p", "key-stat-main");
    const statNote = element("p", "key-stat-note");
    statsCell.append(statMain, statNote);
    const lastUsed = element("p", "key-last-used");
    const actions = element("div", "key-actions");
    const buttons = {};
    for (const [action, label, className] of [["edit", "编辑", ""], ["toggle", "停用", ""], ["delete", "删除", " danger-text"]]) {
      const button = element("button", "text-button" + className, label);
      button.type = "button";
      button.dataset.action = action;
      button.dataset.keyId = safeString(key.id);
      buttons[action] = button;
      actions.append(button);
    }
    row.append(nameCell, stateCell, statsCell, lastUsed, actions);
    return { row, name, current, id, badge, stateNote, statMain, statNote, lastUsed, buttons };
  }

  function keyState(key) {
    if (!key.enabled || key.status === "disabled" || key.status === "removed") return { label: "已停用", className: "badge-muted", note: "不会接收新请求" };
    if (key.status === "auth_failed") return { label: "认证失败", className: "badge-danger", note: "上游返回 401，可重新启用" };
    if (key.status === "cooling_down") {
      const until = asDate(key.cooldown_until);
      return { label: "冷却中", className: "badge-warning", note: until ? hourFormat.format(until) + " 后可重新选择" : "等待恢复可用" };
    }
    if (key.status === "ready") return { label: "可用", className: "badge-ready", note: "" };
    return { label: "状态未知", className: "badge-muted", note: "请刷新确认" };
  }

  function renderKeys() {
    if (!state.snapshot) return;
    const keys = state.snapshot.keys;
    const activeIds = new Set();
    text($("key-count"), count(keys.length));
    $("keys-empty").hidden = keys.length > 0;
    $("add-key-button").disabled = state.mutationPending;
    $("empty-add-key-button").disabled = state.mutationPending;
    keys.forEach((key, index) => {
      const id = safeString(key.id);
      activeIds.add(id);
      let row = state.keyRows.get(id);
      if (!row) {
        row = makeKeyRow(key);
        state.keyRows.set(id, row);
      }
      const existing = $("key-list").children[index];
      if (existing !== row.row) $("key-list").insertBefore(row.row, existing || null);
      const name = safeString(key.name, 160) || id;
      text(row.name, name);
      text(row.id, id);
      row.current.hidden = !(key.current || (id && id === state.snapshot.active_key_id));
      text(row.current, key.enabled && key.status === "ready" ? "当前使用" : "最近选择");
      const status = keyState(key);
      text(row.badge, status.label);
      row.badge.className = "badge " + status.className;
      text(row.stateNote, status.note);
      row.stateNote.hidden = !status.note;
      const stats = key.stats || {};
      text(row.statMain, count(stats.requests) + " 次请求");
      text(row.statNote, "失败 " + count(stats.failures) + " · " + compact(integer(stats.input_tokens) + integer(stats.output_tokens)) + " Token");
      text(row.lastUsed, stats.last_used_at ? date(stats.last_used_at) : "暂无调用");
      text(row.buttons.toggle, state.mutationPending && state.mutationKeyId === id ? "处理中…" : key.status === "auth_failed" ? "重新启用" : key.enabled ? "停用" : "启用");
      for (const button of Object.values(row.buttons)) {
        button.disabled = state.mutationPending;
        button.setAttribute("aria-label", button.textContent + "密钥“" + name + "”");
      }
    });
    for (const [id, row] of state.keyRows) {
      if (!activeIds.has(id)) {
        const heldFocus = row.row.contains(document.activeElement);
        row.row.remove();
        state.keyRows.delete(id);
        if (heldFocus) $("keys-title").focus({ preventScroll: true });
      }
    }
  }

  function keyNames() {
    return new Map((state.snapshot?.keys || []).map((key) => [safeString(key.id), safeString(key.name, 160) || safeString(key.id)]));
  }

  function renderKeyFilter() {
    const names = keyNames();
    for (const call of state.snapshot.recent) {
      const id = safeString(call.key_id);
      if (id && !names.has(id)) names.set(id, "已移除 · " + id);
    }
    if (state.filterKey && !names.has(state.filterKey)) names.set(state.filterKey, "已移除 · " + state.filterKey);
    const entries = Array.from(names.entries());
    const signature = JSON.stringify(entries);
    if (signature === state.keyOptionsSignature) return;
    state.keyOptionsSignature = signature;
    const fragment = document.createDocumentFragment();
    const all = element("option", "", "全部密钥");
    all.value = "";
    fragment.append(all);
    for (const [id, name] of entries) {
      const option = element("option", "", name);
      option.value = id;
      fragment.append(option);
    }
    $("key-filter").replaceChildren(fragment);
    $("key-filter").value = state.filterKey;
  }

  function isSuccess(call) {
    return numeric(call.status_code) >= 200 && numeric(call.status_code) < 300;
  }

  function isRefusal(call) {
    // Older adapters returned HTTP 502 for refusals. Other 400/502 errors
    // must still appear as ordinary failures.
    return call.error_code === "upstream_refusal";
  }

  function renderResultBadge(badge, call) {
    const [label, tone] = isRefusal(call) ? ["拒答", "warning"] : isSuccess(call) ? ["成功", "ready"] : ["失败", "danger"];
    badge.className = "badge badge-" + tone;
    text(badge, label + " · " + integer(call.status_code));
  }

  function tokenUsage(call) {
    if (call.usage_status === "reported") return { known: true, label: "已报告" };
    if (call.usage_status === "missing") return { known: false, label: "未报告" };
    if (call.usage_status === "invalid") return { known: false, label: "格式无效" };
    // Prior versions stored zero both for missing usage and for actual zeros.
    const hasLegacyUsage = [call.input_tokens, call.output_tokens, call.cached_tokens, call.cache_write_tokens]
      .some((value) => integer(value) > 0);
    return { known: hasLegacyUsage, label: hasLegacyUsage ? "历史记录" : "未知" };
  }

  function renderRecords(force = false) {
    if (!state.snapshot) return;
    // Leave a keyboard user's currently focused detail button in place.
    if (!force && $("records-body").contains(document.activeElement)) {
      state.recordsPending = true;
      return;
    }
    state.recordsPending = false;
    const names = keyNames();
    const calls = state.snapshot.recent.filter((call) => {
      if (state.filterKey && call.key_id !== state.filterKey) return false;
      if (state.filterResult === "success" && !isSuccess(call)) return false;
      if (state.filterResult === "failure" && isSuccess(call)) return false;
      if (state.filterResult === "refusal" && !isRefusal(call)) return false;
      if (state.filterResult === "other-error" && (isSuccess(call) || isRefusal(call))) return false;
      return true;
    });
    const pages = Math.max(1, Math.ceil(calls.length / PAGE_SIZE));
    state.page = Math.min(Math.max(1, state.page), pages);
    const visible = calls.slice((state.page - 1) * PAGE_SIZE, state.page * PAGE_SIZE);
    const fragment = document.createDocumentFragment();
    for (const call of visible) {
      const row = element("tr");
      const when = element("td");
      when.dataset.label = "时间 / 请求 ID";
      const at = element("div", "", date(call.at));
      at.title = date(call.at, true);
      const requestId = safeString(call.request_id);
      const request = element("div", "record-id mono", requestId.length > 24 ? requestId.slice(0, 24) + "…" : requestId || "—");
      request.title = requestId;
      when.append(at, request);
      const key = element("td");
      key.dataset.label = "密钥";
      const keyId = safeString(call.key_id);
      key.append(element("div", "", names.get(keyId) || (keyId ? "已移除的密钥" : "未分配")));
      if (keyId) key.append(element("div", "record-key-id mono", keyId));
      const result = element("td");
      result.dataset.label = "结果";
      const badge = element("span");
      renderResultBadge(badge, call);
      result.append(badge);
      const errorCode = code(call.error_code);
      if (errorCode) result.append(element("div", isRefusal(call) ? "record-refusal mono" : "record-error mono", errorCode));
      const elapsed = element("td", "", duration(call.duration_ms));
      elapsed.dataset.label = "耗时";
      const usage = tokenUsage(call);
      const tokens = element("td", usage.known ? "" : "muted", usage.known ? count(integer(call.input_tokens) + integer(call.output_tokens)) : "—");
      tokens.dataset.label = "Token";
      tokens.title = usage.known ? "输入 " + count(call.input_tokens) + " / 输出 " + count(call.output_tokens) : "Token 用量" + usage.label;
      const actions = element("td");
      const detail = element("button", "text-button", "详情");
      detail.type = "button";
      detail.setAttribute("aria-label", "查看 " + date(call.at) + " 的调用详情");
      detail.addEventListener("click", () => openDetails(call, detail));
      actions.append(detail);
      row.append(when, key, result, elapsed, tokens, actions);
      fragment.append(row);
    }
    $("records-body").replaceChildren(fragment);
    $("records-empty").hidden = calls.length > 0;
    const filtering = !!(state.filterKey || state.filterResult);
    text($("records-empty-title"), filtering ? "没有符合条件的调用" : "还没有调用记录");
    text($("records-empty-message"), filtering ? "试试选择其他密钥或调用结果。" : "审计请求完成后会出现在这里。");
    text($("page-label"), "第 " + state.page + " / " + pages + " 页 · 共 " + count(calls.length) + " 条");
    $("previous-page").disabled = state.page <= 1;
    $("next-page").disabled = state.page >= pages;
  }

  function svgElement(tag, attributes = {}, value) {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [name, content] of Object.entries(attributes)) node.setAttribute(name, String(content));
    if (value !== undefined) node.textContent = String(value);
    return node;
  }

  function renderTrend() {
    const HOUR = 3600000;
    const end = Math.floor(Date.now() / HOUR) * HOUR;
    const hours = Array.from({ length: 24 }, (_, i) => ({ at: end - (23 - i) * HOUR, requests: 0, successes: 0, failures: 0 }));
    const byHour = new Map(hours.map((hour) => [hour.at, hour]));
    for (const bucket of state.snapshot.buckets) {
      const parsed = asDate(bucket.hour);
      const hour = parsed && byHour.get(Math.floor(parsed.getTime() / HOUR) * HOUR);
      if (!hour) continue;
      hour.requests += integer(bucket.requests);
      hour.successes += integer(bucket.successes);
      hour.failures += integer(bucket.failures);
    }
    const total = hours.reduce((sum, hour) => sum + hour.requests, 0);
    const failed = hours.reduce((sum, hour) => sum + hour.failures, 0);
    text($("trend-summary"), count(total) + " 次请求 · " + count(failed) + " 次失败 · 24 个小时分桶，含当前未结束小时 / 本地时间");
    const chart = $("trend-chart");
    const chartStyle = window.getComputedStyle(chart);
    const chartWidth = Math.max(280, chart.clientWidth - parseFloat(chartStyle.paddingLeft) - parseFloat(chartStyle.paddingRight));
    const svg = svgElement("svg", { viewBox: "0 0 " + chartWidth + " 148", preserveAspectRatio: "xMidYMid meet", "aria-hidden": "true" });
    const peak = Math.max(1, ...hours.map((hour) => Math.max(hour.requests, hour.successes + hour.failures)));
    const max = Math.max(2, Math.ceil(peak / 2) * 2);
    const left = 32;
    const top = 10;
    const height = 106;
    const span = chartWidth - 44;
    const step = span / 24;
    for (const fraction of [0, 0.5, 1]) {
      const y = top + height * (1 - fraction);
      svg.append(svgElement("line", { x1: left, x2: left + span, y1: y, y2: y, class: "chart-grid" }));
      svg.append(svgElement("text", { x: left - 8, y: y + 3, "text-anchor": "end", class: "chart-axis" }, compact(Math.round(max * fraction))));
    }
    hours.forEach((hour, index) => {
      const group = svgElement("g");
      group.append(svgElement("title", {}, date(hour.at, true) + "：" + count(hour.requests) + " 次请求，成功 " + count(hour.successes) + "，失败 " + count(hour.failures)));
      const x = left + index * step + step * 0.2;
      const width = step * 0.6;
      const successHeight = hour.successes / max * height;
      const failureHeight = hour.failures / max * height;
      if (successHeight) group.append(svgElement("rect", { x, y: top + height - successHeight, width, height: successHeight, rx: 2, class: "chart-bar-success" }));
      if (failureHeight) group.append(svgElement("rect", { x, y: top + height - successHeight - failureHeight, width, height: failureHeight, rx: 2, class: "chart-bar-failure" }));
      svg.append(group);
      if ([0, 6, 12, 18, 23].includes(index)) {
        svg.append(svgElement("text", { x: left + index * step + step / 2, y: 139, "text-anchor": index === 0 ? "start" : index === 23 ? "end" : "middle", class: "chart-axis" }, hourFormat.format(new Date(hour.at))));
      }
    });
    $("trend-chart").replaceChildren(svg);
    $("trend-chart").setAttribute("aria-label", "最近 24 个小时，共 " + count(total) + " 次请求，成功 " + count(hours.reduce((sum, hour) => sum + hour.successes, 0)) + " 次，失败 " + count(failed) + " 次。按小时统计，含当前未结束的小时。");
    $("trend-empty").hidden = total > 0;
  }

  function openKeyDialog(mode, key = null, opener = document.activeElement) {
    if (state.mutationPending) return;
    state.dialogContext = { mode, id: key ? safeString(key.id) : "" };
    state.dialogOpener = opener;
    $("key-form").reset();
    showMessage("key-form-error", "");
    $("key-name-field").hidden = mode === "delete";
    $("key-secret-field").hidden = mode !== "add";
    $("delete-warning").hidden = mode !== "delete";
    $("key-name").required = mode !== "delete";
    $("key-secret").required = mode === "add";
    $("key-dialog-submit").className = "button " + (mode === "delete" ? "button-danger" : "button-primary");
    if (mode === "add") {
      text($("key-dialog-title"), "添加 OpenAI 密钥");
      text($("key-dialog-description"), "新密钥加入可用列表，不会抢占当前正常使用的密钥。");
      text($("key-dialog-submit"), "添加密钥");
    } else if (mode === "edit") {
      text($("key-dialog-title"), "编辑密钥名称");
      text($("key-dialog-description"), "名称只用于管理和调用记录中识别，不会修改密钥内容。");
      $("key-name").value = safeString(key.name, 160);
      text($("key-dialog-submit"), "保存名称");
    } else {
      text($("key-dialog-title"), "删除密钥");
      text($("key-dialog-description"), "确认删除“" + (safeString(key.name, 160) || safeString(key.id)) + "”？");
      text($("delete-warning"), "删除后该密钥不再用于新请求，已经发出的请求仍可完成。如需恢复，须重新添加密钥原文。");
      text($("key-dialog-submit"), "删除此密钥");
    }
    $("key-dialog-submit").disabled = false;
    $("key-dialog").showModal();
    (mode === "delete" ? $("key-dialog-cancel") : $("key-name")).focus();
  }

  async function mutate(path, options, successMessage, context = null) {
    if (state.mutationPending || !state.authenticated) return;
    const epoch = state.epoch;
    state.mutationPending = true;
    state.mutationKeyId = context?.id || "";
    renderKeys();
    if (context && state.dialogContext === context) {
      $("key-dialog-submit").disabled = true;
      text($("key-dialog-submit"), "正在保存…");
      $("key-form").setAttribute("aria-busy", "true");
    }
    try {
      await api(path, options);
      if (epoch !== state.epoch) return;
      if (context && state.dialogContext === context && $("key-dialog").open) $("key-dialog").close();
      notice(successMessage);
      if (state.refreshPromise) await state.refreshPromise;
      if (epoch === state.epoch && state.authenticated) await refreshState();
    } catch (error) {
      if (epoch !== state.epoch) return;
      if (handleAuthFailure(error)) return;
      const message = errorText(error, true);
      if (context && state.dialogContext === context && $("key-dialog").open) {
        showMessage("key-form-error", message);
      } else {
        notice(message);
      }
      if (error.status === 404) await refreshState();
    } finally {
      if (epoch === state.epoch) {
        state.mutationPending = false;
        state.mutationKeyId = "";
        $("key-form").setAttribute("aria-busy", "false");
        if (context && state.dialogContext === context) {
          $("key-dialog-submit").disabled = false;
          text($("key-dialog-submit"), context.mode === "add" ? "添加密钥" : context.mode === "edit" ? "保存名称" : "删除此密钥");
        }
        renderKeys();
      }
    }
  }

  function renderDiagnostics(call) {
    const items = Array.isArray(call.diagnostics) ? call.diagnostics.slice(0, DIAGNOSTIC_LIMIT) : [];
    const fragment = document.createDocumentFragment();
    for (const item of items) {
      if (!item || (item.source !== "type" && item.source !== "field") || !FIELD_TYPES.has(item.field_type)) continue;
      const category = item.category === "response" ? "整个响应" : DIAGNOSTIC_CATEGORIES.has(item.category) ? item.category : "custom";
      const entry = element("li", "diagnostic-item");
      const heading = element("div", "diagnostic-heading");
      const malformed = ["object", "array", "number"].includes(item.field_type);
      const label = item.refused ? "明确拒答" : malformed ? "字段格式异常" : "未标记拒答";
      const tone = item.refused ? "warning" : malformed ? "danger" : "muted";
      heading.append(element("strong", "", category), element("span", "badge badge-" + tone, label));
      const source = item.source === "type" ? "type=refusal" : "refusal 字段";
      const empty = item.field_empty ? "空标记" : "非空标记";
      const probability = item.has_probability ? "含 probability" : "无 probability";
      const meta = [source, item.field_type, empty, probability];
      if (malformed && item.refused) meta.push("字段格式异常");
      entry.append(heading, element("p", "diagnostic-meta", meta.join(" · ")));
      fragment.append(entry);
    }
    $("diagnostics").hidden = !fragment.childElementCount;
    $("diagnostic-list").replaceChildren(fragment);
  }

  function openDetails(call, opener) {
    state.detailOpener = opener;
    const errorCode = code(call.error_code);
    const names = keyNames();
    const keyId = safeString(call.key_id);
    const usage = tokenUsage(call);
    const tokenCount = (value) => usage.known ? count(value) : "—";
    // Migrated records may contain zero-initialized counts without metadata.
    const hasAnswerCounts = Boolean(call.usage_status || call.upstream_request_id || call.answered_count || call.refusal_count || call.diagnostics?.length);
    const answerCount = (value) => hasAnswerCounts && Number.isInteger(value) ? count(value) : "—";
    renderResultBadge($("detail-result"), call);
    $("detail-refusal").hidden = !isRefusal(call);
    const entries = [
      ["请求 ID", safeString(call.request_id) || "—", true],
      ["上游请求 ID", safeString(call.upstream_request_id, 128) || "—", true],
      ["调用时间", date(call.at, true)],
      ["密钥", (names.get(keyId) || (keyId ? "已移除的密钥" : "未分配")) + (keyId ? " · " + keyId : "")],
      ["模型", safeString(call.model, 100) || "—"],
      ["适配器状态", integer(call.status_code) || "—"],
      ["上游状态", integer(call.upstream_status_code) || "无 HTTP 响应"],
      ["错误代码", errorCode || "无", true],
      ["问题数量", count(call.question_count)],
      ["有效回答数", answerCount(call.answered_count)],
      ["拒答题数", answerCount(call.refusal_count)],
      ["总耗时", duration(call.duration_ms)],
      ["上游耗时", duration(call.upstream_duration_ms)],
      ["Token 用量", usage.label],
      ["输入 Token", tokenCount(call.input_tokens)],
      ["输出 Token", tokenCount(call.output_tokens)],
      ["缓存读取 Token", tokenCount(call.cached_tokens)],
      ["缓存写入 Token", tokenCount(call.cache_write_tokens)],
      ["请求体大小", count(call.request_bytes) + " bytes"],
    ];
    const fragment = document.createDocumentFragment();
    for (const [label, value, mono] of entries) {
      fragment.append(element("dt", "", label), element("dd", mono ? "long-value" : "", value));
    }
    $("call-details").replaceChildren(fragment);
    renderDiagnostics(call);
    $("detail-dialog").showModal();
    $("detail-content").scrollTop = 0;
    $("detail-dialog-done").focus();
  }

  $("auth-retry-button").addEventListener("click", () => authenticate());
  $("auth-return-button").addEventListener("click", () => {
    if (canReopenFromParent()) {
      try {
        // Use the real same-origin parent; query src_url is never a redirect.
        window.parent.location.reload();
        return;
      } catch (_) {
        // A restrictive embedding policy may forbid parent navigation.
      }
    }
    showMessage("login-error", "请返回 Sub2API 管理员后台，重新打开审核管理自定义页面。");
  });

  $("logout-button").addEventListener("click", () => endSession());
  $("refresh-button").addEventListener("click", () => refreshState(true));
  $("auto-refresh-button").addEventListener("click", () => {
    state.paused = !state.paused;
    scheduleRefresh();
    if (!state.paused) refreshState();
  });
  document.addEventListener("visibilitychange", () => {
    scheduleRefresh();
    if (!document.hidden && state.authenticated && !state.paused) refreshState();
  });
  let resizeFrame = null;
  window.addEventListener("resize", () => {
    if (resizeFrame !== null) window.cancelAnimationFrame(resizeFrame);
    resizeFrame = window.requestAnimationFrame(() => {
      resizeFrame = null;
      if (state.authenticated && state.snapshot) renderTrend();
    });
  });
  $("add-key-button").addEventListener("click", (event) => openKeyDialog("add", null, event.currentTarget));
  $("empty-add-key-button").addEventListener("click", (event) => openKeyDialog("add", null, event.currentTarget));
  $("key-list").addEventListener("click", (event) => {
    const button = event.target.closest("button[data-action]");
    if (!button || state.mutationPending) return;
    const key = state.snapshot?.keys.find((item) => item.id === button.dataset.keyId);
    if (!key) return;
    if (button.dataset.action === "toggle") {
      const enabled = !key.enabled || key.status === "auth_failed";
      mutate("api/keys/" + encodeURIComponent(key.id), { method: "PATCH", body: { enabled } }, enabled ? "密钥已启用，后续新请求可按可用性选择它。" : "密钥已停用，已经发出的请求仍可完成。", { id: key.id });
    } else {
      openKeyDialog(button.dataset.action, key, button);
    }
  });

  $("key-form").addEventListener("submit", (event) => {
    event.preventDefault();
    const context = state.dialogContext;
    if (!context || state.mutationPending) return;
    showMessage("key-form-error", "");
    const name = $("key-name").value.trim();
    if (context.mode !== "delete" && !name) {
      showMessage("key-form-error", "请填写便于识别的密钥名称。");
      $("key-name").focus();
      return;
    }
    if (context.mode !== "delete" && Array.from(name).length > 80) {
      showMessage("key-form-error", "密钥名称最多 80 个字符，请缩短名称后再保存。");
      $("key-name").focus();
      return;
    }
    if (context.mode === "add") {
      const key = $("key-secret").value;
      if (!key || !/^[\x21-\x7e]{1,4096}$/.test(key)) {
        showMessage("key-form-error", "请输入有效密钥，不要包含空格或换行。");
        $("key-secret").focus();
        return;
      }
      mutate("api/keys", { method: "POST", body: { name, key } }, "密钥已添加，当前可用密钥将继续使用。", context);
    } else if (context.mode === "edit") {
      mutate("api/keys/" + encodeURIComponent(context.id), { method: "PATCH", body: { name } }, "密钥名称已更新。", context);
    } else {
      mutate("api/keys/" + encodeURIComponent(context.id), { method: "DELETE" }, "密钥已删除，已经发出的请求仍可完成。", context);
    }
  });

  for (const id of ["key-dialog-close", "key-dialog-cancel"]) $(id).addEventListener("click", () => $("key-dialog").close());
  $("key-dialog").addEventListener("close", () => {
    $("key-secret").value = "";
    state.dialogContext = null;
    const opener = state.dialogOpener;
    if (state.authenticated) (opener?.isConnected && !opener.disabled ? opener : $("keys-title")).focus({ preventScroll: true });
  });
  for (const id of ["detail-dialog-close", "detail-dialog-done"]) $(id).addEventListener("click", () => $("detail-dialog").close());
  $("detail-dialog").addEventListener("close", () => {
    const opener = state.detailOpener;
    if (state.authenticated) (opener?.isConnected ? opener : $("records-title")).focus({ preventScroll: true });
  });
  $("key-filter").addEventListener("change", (event) => {
    state.filterKey = event.target.value;
    state.page = 1;
    renderRecords(true);
  });
  $("result-filter").addEventListener("change", (event) => {
    state.filterResult = event.target.value;
    state.page = 1;
    renderRecords(true);
  });
  $("previous-page").addEventListener("click", () => {
    state.page--;
    renderRecords(true);
  });
  $("next-page").addEventListener("click", () => {
    state.page++;
    renderRecords(true);
  });
  $("records-body").addEventListener("focusout", () => {
    window.setTimeout(() => {
      if (state.recordsPending && !$("records-body").contains(document.activeElement)) renderRecords();
    }, 0);
  });
  if (bootstrap.invalid) {
    showAuthView({ title: "登录信息无效", description: "入口中的登录信息不完整或格式不正确，请从 Sub2API 管理员自定义页面重新打开。" });
  } else {
    authenticate();
  }
})();
