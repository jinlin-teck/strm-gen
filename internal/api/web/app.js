(() => {
  const $ = id => document.getElementById(id);

  const SOURCE_LABEL = {
    openlist: 'OpenList',
    tree_115: '115 目录树',
    local_fs: '本地 NAS',
  };

  const MODE_LABEL = {
    alist_url: 'OpenList 直链',
    alist_path: 'OpenList 路径',
    http_url: 'HTTP 链接',
    raw_path: '原始路径',
    path_replace: '前缀替换',
  };

  const THEME_MODES = ['auto', 'light', 'dark'];
  const THEME_TEXT = {
    auto: '主题：自动',
    light: '主题：浅色',
    dark: '主题：深色',
  };

  let authStatus = null;
  let config = null;
  let tasks = [];
  let editingId = null;
  let editingSourceType = 'openlist';
  let trUrlEncodeTouched = false;
  let fsUrlEncodeTouched = false;
  let copySrc = null;
  let currentView = 'tasks';
  let sourceFilter = 'all';
  let searchQuery = '';
  let currentPage = 1;
  let toastTimer = null;
  let pollFastTimer = null;
  let pollSlowTimer = null;
  const PAGE_SIZE = 10;

  function esc(s) {
    return String(s ?? '').replace(/[&<>"']/g, c => (
      { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
    ));
  }

  function toast(msg, isErr = false) {
    const el = $('toast');
    el.textContent = msg;
    el.className = 'toast show' + (isErr ? ' err' : '');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { el.className = 'toast'; }, 2800);
  }

  function fmtTime(iso) {
    if (!iso) return '—';
    return new Date(iso).toLocaleString('zh-CN', { hour12: false });
  }

  // --- 主题管理 ---
  function getTheme() {
    const saved = localStorage.getItem('strm_gen_theme');
    return THEME_MODES.includes(saved) ? saved : 'auto';
  }

  function applyTheme(mode) {
    if (mode === 'auto') {
      document.documentElement.removeAttribute('data-theme');
    } else {
      document.documentElement.setAttribute('data-theme', mode);
    }
    localStorage.setItem('strm_gen_theme', mode);
    document.querySelectorAll('.theme-toggle-btn').forEach(btn => {
      btn.textContent = btn.id === 'btn-theme-auth' ? (mode === 'dark' ? '☾' : mode === 'light' ? '☀' : '◐') : THEME_TEXT[mode];
    });
  }

  function cycleTheme() {
    const cur = getTheme();
    const next = THEME_MODES[(THEME_MODES.indexOf(cur) + 1) % THEME_MODES.length];
    applyTheme(next);
  }

  // --- 请求封装 ---
  async function api(path, opts = {}) {
    const { skipAuthRedirect, headers, ...fetchOpts } = opts;
    const res = await fetch(path, {
      headers: { 'Content-Type': 'application/json', ...(headers || {}) },
      ...fetchOpts,
    });
    const data = await res.json().catch(() => ({}));
    const bypass = skipAuthRedirect || path === '/api/auth/login' || path === '/api/auth/setup';
    if (res.status === 401 && !bypass) {
      stopPolling();
      await bootstrapAuth();
      throw new Error(data.error || '登录状态已失效，请重新登录');
    }
    if (!res.ok) {
      throw new Error(data.error || ('HTTP ' + res.status));
    }
    return data;
  }

  // --- 认证视图与主视图切换 ---
  function showAuthAlert(msg) {
    const el = $('auth-alert');
    if (!msg) {
      el.classList.add('hidden');
      el.textContent = '';
      return;
    }
    el.textContent = msg;
    el.className = 'alert err';
  }

  function showAuthScreen(status) {
    $('app-shell').classList.add('hidden');
    $('auth-screen').classList.remove('hidden');
    showAuthAlert('');

    if (status.setup_required) {
      $('auth-title').textContent = '初始化 strm-gen';
      $('auth-subtitle').textContent = '首次使用请创建管理员账号，或显式关闭认证';
      $('setup-form').classList.remove('hidden');
      $('login-form').classList.add('hidden');
      $('setup-token').value = '';
      $('setup-username').value = status.username || 'admin';
      $('setup-password').value = '';
      $('setup-password-confirm').value = '';
      $('btn-setup-skip').classList.toggle('hidden', !status.allow_skip_setup);
      $('btn-setup-submit').disabled = !status.setup_token_configured;
      $('btn-setup-skip').disabled = !status.setup_token_configured;
      if (!status.setup_token_configured) {
        showAuthAlert(status.setup_token_too_short
          ? 'STRM_GEN_SETUP_TOKEN 长度至少为 16 位，请更换更长令牌后重启服务。'
          : '请在服务端设置 STRM_GEN_SETUP_TOKEN 环境变量并重启服务。');
      }
    } else {
      $('auth-title').textContent = '登录 strm-gen';
      $('auth-subtitle').textContent = '多数据源媒体 STRM 生成台';
      $('setup-form').classList.add('hidden');
      $('login-form').classList.remove('hidden');
      $('login-username').value = '';
      $('login-password').value = '';
    }
  }

  function showMainShell(status) {
    $('auth-screen').classList.add('hidden');
    $('app-shell').classList.remove('hidden');

    const authed = !!status.enabled;
    $('account-username').textContent = authed ? `管理员 · ${status.username || 'admin'}` : '免认证模式（内网）';
    $('btn-logout').classList.toggle('hidden', !authed);
  }

  function switchView(view) {
    currentView = view;
    ['tasks', 'sources', 'security'].forEach(v => {
      $(`view-${v}`).classList.toggle('hidden', v !== view);
      $(`view-${v}`).classList.toggle('active', v === view);
    });
    document.querySelectorAll('.nav-item').forEach(btn => {
      btn.classList.toggle('active', btn.dataset.view === view);
    });
  }

  // --- 数据加载与渲染 ---
  function fillGlobalForms() {
    if (!config) return;
    $('alist-url').value = config.alist?.base_url || '';
    $('alist-token').value = config.alist?.token || '';
    $('alist-ua').value = config.alist?.user_agent || '';
    $('alist-wait').value = config.alist?.wait_time ?? 0;

    $('server-listen').value = config.server?.listen || ':8080';
  }

  function fillSecurityForm() {
    if (!authStatus || !config) return;
    const enabled = !!authStatus.enabled;
    const badge = $('sec-status-badge');
    badge.textContent = enabled ? '已开启登录认证' : '免认证运行';
    badge.className = 'badge ' + (enabled ? 'green' : 'amber');
    $('sec-enabled').checked = enabled;
    $('sec-enabled').disabled = !!authStatus.env_auth_managed;
    $('sec-session-hours').value = authStatus.session_hours || 168;
    $('sec-api-key').value = config.server?.auth?.api_key || '';
    // 免认证模式下后端要求请求头 X-Setup-Token 才允许修改凭据/API Key，WebUI 不携带该头故统一锁定
    const disabledMode = !!authStatus.disabled_mode;
    $('sec-api-key').disabled = !!(authStatus.env_api_key || disabledMode);
    $('btn-gen-apikey').disabled = !!(authStatus.env_api_key || disabledMode);
    $('btn-save-auth-settings').disabled = disabledMode;
    const secEnvBanner = $('sec-env-banner');
    secEnvBanner.classList.toggle('hidden', !(authStatus.env_managed || disabledMode));
    if (disabledMode) {
      secEnvBanner.innerHTML = authStatus.setup_token_required
        ? '当前为免认证模式：管理员凭据、API Key 与认证策略已锁定，如需变更请通过 API 在请求头携带 <code>X-Setup-Token</code>（值同 <code>STRM_GEN_SETUP_TOKEN</code>）。'
        : '当前为免认证模式：未配置可用的 <code>STRM_GEN_SETUP_TOKEN</code>（至少 16 位），管理员凭据、API Key 与认证策略已锁定；如需变更请编辑 <code>config.yaml</code> 并重启服务，或设置环境变量后重启。';
    } else {
      secEnvBanner.innerHTML = '当前部分认证配置由环境变量（<code>STRM_GEN_AUTH_*</code> / <code>STRM_GEN_API_KEY</code>）托管，WebUI 对应项仅作只读展示。';
    }
    $('sec-username').value = authStatus.username || 'admin';
    $('sec-cur-pass-wrap').classList.toggle('hidden', !authStatus.has_password);
    $('sec-cur-pass').value = '';
    $('sec-new-pass').value = '';
    $('sec-new-pass2').value = '';
    ['sec-cur-pass', 'sec-new-pass', 'sec-new-pass2', 'btn-update-password'].forEach(id => {
      $(id).disabled = !!(authStatus.env_auth_managed || disabledMode);
    });
    $('sec-username').disabled = !!(authStatus.env_auth_managed || authStatus.env_username || disabledMode);
    $('sec-status-desc').textContent = disabledMode
      ? '当前未开启认证；管理员凭据、API Key 与认证策略已锁定，需通过 API 携带 X-Setup-Token 或编辑 config.yaml 重启后变更'
      : (enabled
        ? '所有配置读写与任务控制均受登录会话或 API Key 保护'
        : '当前未开启认证，建议仅在内网受信任环境中运行');
  }

  async function loadAllData() {
    const [cfg, taskList, status] = await Promise.all([
      api('/api/config'),
      api('/api/tasks'),
      fetch('/api/auth/status').then(r => r.json()),
    ]);
    config = cfg;
    tasks = taskList;
    authStatus = status;
    fillGlobalForms();
    fillSecurityForm();
    renderTasks();
  }

  async function refreshTasks() {
    tasks = await api('/api/tasks');
    renderTasks();
  }

  async function updateConfig(updater) {
    const latest = await api('/api/config');
    const next = JSON.parse(JSON.stringify(latest));
    if (updater(next) === false) return false;
    await api('/api/config', { method: 'PUT', body: JSON.stringify(next) });
    await loadAllData();
    return true;
  }

  function renderKPIs() {
    let openCount = 0, treeCount = 0, localCount = 0;
    let runningCount = 0, enabledCount = 0, cronCount = 0, failedCount = 0;
    for (const t of tasks) {
      const st = t.source_type || 'openlist';
      if (st === 'tree_115') treeCount++;
      else if (st === 'local_fs') localCount++;
      else openCount++;

      if (t.running) runningCount++;
      if (t.enabled !== false) enabledCount++;
      if (t.cron) cronCount++;
      if (t.last_error || (t.stats && t.stats.failed > 0)) failedCount++;
    }
    $('kpi-total').textContent = tasks.length;
    $('kpi-dist').textContent = `OpenList ${openCount} · 115 ${treeCount} · NAS ${localCount}`;
    $('kpi-running').textContent = runningCount;
    $('kpi-enabled').textContent = enabledCount;
    $('kpi-cron').textContent = `${cronCount} 个已设置定时`;
    $('kpi-failed').textContent = failedCount;
  }

  function renderTasks() {
    renderKPIs();
    const box = $('task-list');
    const pager = $('task-pager');
    const q = searchQuery.trim().toLowerCase();

    const filtered = tasks.filter(t => {
      const st = t.source_type || 'openlist';
      if (sourceFilter !== 'all' && st !== sourceFilter) return false;
      if (!q) return true;
      return [t.id, t.name, t.source_dir, t.target_dir, t.tree_file]
        .some(v => String(v || '').toLowerCase().includes(q));
    });

    const total = filtered.length;
    const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));
    if (currentPage > totalPages) currentPage = totalPages;
    if (currentPage < 1) currentPage = 1;
    const pageTasks = filtered.slice((currentPage - 1) * PAGE_SIZE, currentPage * PAGE_SIZE);

    if (!total) {
      if (tasks.length) {
        box.innerHTML = '<div class="empty">没有匹配当前筛选条件的任务</div>';
      } else {
        box.replaceChildren($('empty-tasks').content.cloneNode(true));
        box.querySelector('[data-create]').onclick = () => openTaskModal(null);
      }
      pager.classList.add('hidden');
      return;
    }

    box.innerHTML = pageTasks.map(t => {
      const srcType = t.source_type || 'openlist';
      let statusHTML = '<span class="status-line">尚未运行</span>';
      if (t.running) {
        statusHTML = '<span class="status-line"><span class="spinner"></span>正在扫描并生成…</span>';
      } else if (t.last_error) {
        statusHTML = `<span class="status-line err">上次失败：${esc(t.last_error)}</span>`;
      } else if (t.last_end) {
        const s = t.stats || {};
        statusHTML = `<span class="status-line">
          <span>上次 ${esc(fmtTime(t.last_end))}</span>
          <span class="stat-pill">扫描 ${s.scanned ?? 0}</span>
          <span class="stat-pill">新增 ${s.created ?? 0}</span>
          <span class="stat-pill">跳过 ${s.skipped ?? 0}</span>
          ${s.deleted ? `<span class="stat-pill">删除 ${s.deleted}</span>` : ''}
          ${s.downloaded ? `<span class="stat-pill">伴生 ${s.downloaded}</span>` : ''}
          ${s.baseline_skipped ? `<span class="stat-pill">基线跳过 ${s.baseline_skipped}</span>` : ''}
          ${s.failed ? `<span class="stat-pill err">失败 ${s.failed}</span>` : ''}
        </span>`;
      }

      const extraMeta = [];
      if (srcType === 'tree_115') {
        extraMeta.push(`目录树：<code>${esc(t.tree_file)}</code>`);
        if (t.mode === 'http_url' && t.public_url) extraMeta.push(`HTTP 前缀：<code>${esc(t.public_url)}</code>`);
        if (t.mode === 'path_replace') extraMeta.push(`前缀替换：<code>${esc(t.url_prefix || t.source_dir)} → ${esc(t.prefix_to || '（去除）')}</code>`);
      } else if (srcType === 'local_fs') {
        if (t.mode === 'http_url' && t.public_url) extraMeta.push(`HTTP 前缀：<code>${esc(t.public_url)}</code>`);
        if (t.mode === 'path_replace') extraMeta.push(`前缀替换：<code>${esc(t.url_prefix || t.source_dir)} → ${esc(t.prefix_to || '（去除）')}</code>`);
        if (t.sentinel_file) extraMeta.push(`哨兵：<code>${esc(t.sentinel_file)}</code>`);
      } else {
        if (t.mode === 'path_replace') extraMeta.push(`前缀替换：<code>${esc(t.url_prefix)} → ${esc(t.prefix_to || '（去除）')}</code>`);
        if (t.mode === 'alist_url' && t.public_url) extraMeta.push(`公网地址：<code>${esc(t.public_url)}</code>`);
      }
      if (t.next_run) extraMeta.push(`下次定时：${esc(fmtTime(t.next_run))}`);

      return `<article class="task ${t.enabled === false ? 'is-disabled' : ''}">
        <div class="task-head">
          <span class="name">${esc(t.name || t.id)}</span>
          ${t.name && t.name !== t.id ? `<span class="task-id">${esc(t.id)}</span>` : ''}
          <span class="badge src-${esc(srcType)}">${esc(SOURCE_LABEL[srcType] || srcType)}</span>
          <span class="badge">${esc(MODE_LABEL[t.mode] || t.mode)}</span>
          ${t.enabled === false ? '<span class="badge red">已禁用</span>' : ''}
          ${t.cron ? `<span class="badge amber">定时 ${esc(t.cron)}</span>` : '<span class="badge gray">仅手动</span>'}
          ${t.only_new ? '<span class="badge gray">仅新增</span>' : ''}
          ${t.sync_delete ? '<span class="badge gray">同步删除</span>' : ''}
          ${t.overwrite ? '<span class="badge gray">覆盖</span>' : ''}
          ${t.download?.enable ? '<span class="badge gray">伴生本地化</span>' : ''}
        </div>
        <div class="task-paths">
          <div>源目录：<code>${esc(t.source_dir)}</code></div>
          <div>输出到：<code>${esc(t.target_dir)}</code></div>
        </div>
        ${extraMeta.length ? `<div class="task-meta">${extraMeta.map(x => `<span>${x}</span>`).join('')}</div>` : ''}
        <div class="task-foot">
          ${statusHTML}
          <div class="task-actions">
            <button type="button" class="btn ghost sm" data-run="${esc(t.id)}" ${t.running || t.enabled === false ? 'disabled' : ''}>运行</button>
            <button type="button" class="btn ghost sm" data-toggle="${esc(t.id)}">${t.enabled === false ? '启用' : '禁用'}</button>
            <button type="button" class="btn ghost sm" data-edit="${esc(t.id)}">编辑</button>
            <button type="button" class="btn ghost sm" data-copy="${esc(t.id)}">复制</button>
            <button type="button" class="btn danger sm" data-del="${esc(t.id)}">删除</button>
          </div>
        </div>
      </article>`;
    }).join('');

    if (totalPages > 1) {
      pager.classList.remove('hidden');
      pager.innerHTML = `
        <button type="button" class="btn ghost sm" id="pager-prev" ${currentPage === 1 ? 'disabled' : ''}>上一页</button>
        <span>第 ${currentPage} / ${totalPages} 页（共 ${total} 条）</span>
        <button type="button" class="btn ghost sm" id="pager-next" ${currentPage === totalPages ? 'disabled' : ''}>下一页</button>
      `;
      $('pager-prev').onclick = () => { if (currentPage > 1) { currentPage--; renderTasks(); } };
      $('pager-next').onclick = () => { if (currentPage < totalPages) { currentPage++; renderTasks(); } };
    } else {
      pager.classList.add('hidden');
    }
  }

  // --- 多源任务弹窗 ---
  function setModalSourceType(srcType) {
    editingSourceType = srcType;
    $('t-tree-checksum-hint').classList.toggle('hidden', srcType !== 'tree_115');
    document.querySelectorAll('#t-source-tabs .source-tab').forEach(btn => {
      btn.classList.toggle('active', btn.dataset.source === srcType);
    });
    ['openlist', 'tree_115', 'local_fs'].forEach(s => {
      $(`panel-${s}`).classList.toggle('hidden', s !== srcType);
    });
    $('task-source-test-msg').textContent = '';
    $('task-source-test-msg').className = 'muted';
    syncModeFields();
  }

  function syncModeFields() {
    if (editingSourceType === 'openlist') {
      const m = $('t-ol-mode').value;
      $('ol-public-wrap').classList.toggle('hidden', m !== 'alist_url');
      $('ol-replace-wrap').classList.toggle('hidden', m !== 'path_replace');
    } else if (editingSourceType === 'tree_115') {
      const m = $('t-tr-mode').value;
      $('tr-public-wrap').classList.toggle('hidden', m !== 'http_url');
      $('tr-replace-wrap').classList.toggle('hidden', m !== 'path_replace');
      $('tr-urlencode-wrap').classList.toggle('hidden', m === 'raw_path');
    } else if (editingSourceType === 'local_fs') {
      const m = $('t-fs-mode').value;
      $('fs-public-wrap').classList.toggle('hidden', m !== 'http_url');
      $('fs-replace-wrap').classList.toggle('hidden', m !== 'path_replace');
      $('fs-urlencode-wrap').classList.toggle('hidden', m === 'raw_path');
    }
  }

  function isHTTPPrefix(s) {
    return /^https?:\/\//i.test(String(s || '').trim());
  }

  function openTaskModal(task) {
    editingId = task ? task.id : null;
    $('modal-title').textContent = task ? '编辑任务' : '新建任务';
    $('t-id').value = task?.id || '';
    $('t-id').disabled = !!task;
    $('t-name').value = task?.name || '';
    $('t-cron').value = task?.cron || '';
    $('t-target').value = task?.target_dir || '';
    $('t-concurrency').value = task?.concurrency || 50;
    $('t-exts').value = (task?.video_exts || []).join(', ');
    $('t-enabled').checked = task?.enabled !== false;
    $('t-overwrite').checked = !!task?.overwrite;
    $('t-only-new').checked = !!task?.only_new;
    $('t-sync').checked = !!task?.sync_delete;
    $('t-min-videos').value = task?.min_videos_for_delete || 1;
    $('t-min-videos-wrap').classList.toggle('hidden', !task?.sync_delete);

    const dl = task?.download || {};
    $('t-dl-enable').checked = !!dl.enable;
    $('dl-field').classList.toggle('hidden', !dl.enable);
    $('t-dl-subtitle').checked = !!dl.subtitle;
    $('t-dl-image').checked = !!dl.image;
    $('t-dl-nfo').checked = !!dl.nfo;
    $('t-dl-other').value = (dl.other_ext || []).join(', ');
    $('t-dl-concurrency').value = dl.concurrency || 5;

    const srcType = task?.source_type || 'openlist';
    // 填充各数据源表单值（未激活页给友好默认值）
    $('t-ol-source').value = srcType === 'openlist' ? (task?.source_dir || '') : '';
    $('t-ol-mode').value = srcType === 'openlist' ? (task?.mode || 'alist_url') : 'alist_url';
    $('t-ol-public').value = srcType === 'openlist' ? (task?.public_url || '') : '';
    $('t-ol-prefix').value = srcType === 'openlist' ? (task?.url_prefix || '') : '';
    $('t-ol-prefix-to').value = srcType === 'openlist' ? (task?.prefix_to || '') : '';
    $('t-ol-urlencode').checked = srcType === 'openlist' ? (task?.url_encode !== false) : true;
    $('t-ol-withsign').checked = srcType === 'openlist' ? !!task?.with_sign : false;

    const trMode = srcType === 'tree_115' ? (task?.mode || 'http_url') : 'http_url';
    $('t-tr-file').value = srcType === 'tree_115' ? (task?.tree_file || '') : '';
    $('t-tr-source').value = srcType === 'tree_115' ? (task?.source_dir || '') : '';
    $('t-tr-mode').value = trMode;
    $('t-tr-public').value = srcType === 'tree_115' ? (task?.public_url || '') : '';
    $('t-tr-prefix').value = srcType === 'tree_115' ? (task?.url_prefix || '') : '';
    $('t-tr-prefix-to').value = srcType === 'tree_115' ? (task?.prefix_to || '') : '';
    const trDefaultEnc = trMode === 'path_replace' ? isHTTPPrefix(task?.prefix_to) : true;
    $('t-tr-urlencode').checked = srcType === 'tree_115'
      ? (task?.url_encode === undefined ? trDefaultEnc : !!task.url_encode)
      : true;
    const httpAuth = srcType === 'tree_115' ? (task?.http_auth || {}) : {};
    $('t-tr-auth-user').value = httpAuth.username || '';
    $('t-tr-auth-pass').value = httpAuth.password || '';
    $('t-tr-auth-header').value = httpAuth.header || '';
    $('tr-http-auth-details').open = !!(httpAuth.username || httpAuth.password || httpAuth.header);

    const fsMode = srcType === 'local_fs' ? (task?.mode || 'http_url') : 'http_url';
    $('t-fs-source').value = srcType === 'local_fs' ? (task?.source_dir || '') : '';
    $('t-fs-mode').value = fsMode;
    $('t-fs-public').value = srcType === 'local_fs' ? (task?.public_url || '') : '';
    $('t-fs-prefix').value = srcType === 'local_fs' ? (task?.url_prefix || '') : '';
    $('t-fs-prefix-to').value = srcType === 'local_fs' ? (task?.prefix_to || '') : '';
    const fsDefaultEnc = fsMode === 'path_replace' ? isHTTPPrefix(task?.prefix_to) : true;
    $('t-fs-urlencode').checked = srcType === 'local_fs'
      ? (task?.url_encode === undefined ? fsDefaultEnc : !!task.url_encode)
      : true;
    $('t-fs-sentinel').value = srcType === 'local_fs' ? (task?.sentinel_file || '') : '';
    $('t-fs-skipsym').checked = srcType === 'local_fs' ? (task?.skip_symlinks !== false) : true;

    trUrlEncodeTouched = srcType === 'tree_115' && task?.url_encode !== undefined && !!task.url_encode !== trDefaultEnc;
    fsUrlEncodeTouched = srcType === 'local_fs' && task?.url_encode !== undefined && !!task.url_encode !== fsDefaultEnc;
    setModalSourceType(srcType);
    $('modal-mask').classList.add('show');
  }

  function readTreeHTTPAuth() {
    const username = $('t-tr-auth-user').value.trim();
    const password = $('t-tr-auth-pass').value;
    const header = $('t-tr-auth-header').value.trim();
    if (!username && !password && !header) return undefined;
    return { username, password, header };
  }

  function buildTaskFromModal() {
    const base = {
      id: $('t-id').value.trim(),
      name: $('t-name').value.trim(),
      enabled: $('t-enabled').checked,
      source_type: editingSourceType,
      cron: $('t-cron').value.trim(),
      target_dir: $('t-target').value.trim(),
      overwrite: $('t-overwrite').checked,
      sync_delete: $('t-sync').checked,
      min_videos_for_delete: $('t-sync').checked ? (parseInt($('t-min-videos').value, 10) || 1) : 0,
      only_new: $('t-only-new').checked,
      concurrency: parseInt($('t-concurrency').value, 10) || 50,
      video_exts: $('t-exts').value.split(',').map(s => s.trim()).filter(Boolean),
      download: {
        enable: $('t-dl-enable').checked,
        subtitle: $('t-dl-subtitle').checked,
        image: $('t-dl-image').checked,
        nfo: $('t-dl-nfo').checked,
        other_ext: $('t-dl-other').value.split(',').map(s => s.trim()).filter(Boolean),
        concurrency: parseInt($('t-dl-concurrency').value, 10) || 5,
      },
    };

    if (editingSourceType === 'openlist') {
      const mode = $('t-ol-mode').value;
      return {
        ...base,
        source_dir: $('t-ol-source').value.trim(),
        mode,
        public_url: mode === 'alist_url' ? $('t-ol-public').value.trim() : '',
        url_prefix: mode === 'path_replace' ? $('t-ol-prefix').value.trim() : '',
        prefix_to: mode === 'path_replace' ? $('t-ol-prefix-to').value.trim() : '',
        url_encode: mode === 'path_replace' ? $('t-ol-urlencode').checked : true,
        with_sign: mode === 'path_replace' ? $('t-ol-withsign').checked : false,
      };
    }

    if (editingSourceType === 'tree_115') {
      const mode = $('t-tr-mode').value;
      const out = {
        ...base,
        tree_file: $('t-tr-file').value.trim(),
        source_dir: $('t-tr-source').value.trim(),
        mode,
        public_url: mode === 'http_url' ? $('t-tr-public').value.trim() : '',
        url_prefix: mode === 'path_replace' ? $('t-tr-prefix').value.trim() : '',
        prefix_to: mode === 'path_replace' ? $('t-tr-prefix-to').value.trim() : '',
        url_encode: mode === 'raw_path' ? undefined : $('t-tr-urlencode').checked,
      };
      const httpAuth = readTreeHTTPAuth();
      if (httpAuth) out.http_auth = httpAuth;
      return out;
    }

    const fsMode = $('t-fs-mode').value;
    return {
      ...base,
      source_dir: $('t-fs-source').value.trim(),
      mode: fsMode,
      public_url: fsMode === 'http_url' ? $('t-fs-public').value.trim() : '',
      url_prefix: fsMode === 'path_replace' ? $('t-fs-prefix').value.trim() : '',
      prefix_to: fsMode === 'path_replace' ? $('t-fs-prefix-to').value.trim() : '',
      url_encode: fsMode === 'raw_path' ? undefined : $('t-fs-urlencode').checked,
      sentinel_file: $('t-fs-sentinel').value.trim(),
      skip_symlinks: $('t-fs-skipsym').checked,
    };
  }

  function openCopyDialog(src) {
    copySrc = src;
    const existing = config?.tasks || tasks;
    let newId = `${src.id}-copy`;
    let n = 2;
    while (existing.some(t => t.id === newId)) newId = `${src.id}-copy-${n++}`;
    $('copy-id').value = newId;
    $('btn-copy-confirm').disabled = false;
    $('copy-mask').classList.add('show');
    $('copy-id').focus();
    $('copy-id').select();
  }

  // --- 轮询控制 ---
  function startPolling() {
    stopPolling();
    pollFastTimer = setInterval(() => {
      if (tasks.some(t => t.running)) refreshTasks().catch(() => {});
    }, 2000);
    pollSlowTimer = setInterval(() => {
      refreshTasks().catch(() => {});
    }, 15000);
  }

  function stopPolling() {
    clearInterval(pollFastTimer);
    clearInterval(pollSlowTimer);
    pollFastTimer = null;
    pollSlowTimer = null;
  }

  async function bootstrapAuth() {
    try {
      const status = await fetch('/api/auth/status').then(r => r.json());
      authStatus = status;
      if (status.setup_required || (status.enabled && !status.authenticated)) {
        stopPolling();
        showAuthScreen(status);
        return;
      }
      showMainShell(status);
      await loadAllData();
      startPolling();
    } catch (e) {
      toast('初始化失败: ' + e.message, true);
    }
  }

  // --- 事件绑定 ---
  document.querySelectorAll('.theme-toggle-btn').forEach(btn => {
    btn.onclick = cycleTheme;
  });

  document.querySelectorAll('.toggle-vis').forEach(btn => {
    btn.onclick = () => {
      const input = $(btn.dataset.target);
      if (!input) return;
      const show = input.type === 'password';
      input.type = show ? 'text' : 'password';
      btn.textContent = show ? '隐藏' : '显示';
    };
  });

  document.querySelectorAll('.nav-item').forEach(btn => {
    btn.onclick = () => switchView(btn.dataset.view);
  });

  // 认证提交
  $('setup-form').onsubmit = async e => {
    e.preventDefault();
    showAuthAlert('');
    const setup_token = $('setup-token').value.trim();
    if (!setup_token) {
      showAuthAlert('请输入初始化令牌');
      return;
    }
    const username = $('setup-username').value.trim() || 'admin';
    const password = $('setup-password').value;
    const confirm = $('setup-password-confirm').value;
    if (password.length < 6) {
      showAuthAlert('密码长度至少为 6 位');
      return;
    }
    if (password !== confirm) {
      showAuthAlert('两次输入的密码不一致');
      return;
    }
    const btn = $('btn-setup-submit');
    btn.disabled = true;
    try {
      await api('/api/auth/setup', {
        method: 'POST',
        body: JSON.stringify({ username, password, setup_token }),
      });
      $('setup-form').reset();
      toast('管理员账号创建成功');
      await bootstrapAuth();
    } catch (err) {
      showAuthAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  };

  $('btn-setup-skip').onclick = async () => {
    showAuthAlert('');
    const setup_token = $('setup-token').value.trim();
    if (!setup_token) {
      showAuthAlert('请输入初始化令牌');
      return;
    }
    const btn = $('btn-setup-skip');
    btn.disabled = true;
    try {
      await api('/api/auth/setup', {
        method: 'POST',
        body: JSON.stringify({ disable: true, setup_token }),
      });
      $('setup-form').reset();
      toast('已切换为免认证模式');
      await bootstrapAuth();
    } catch (err) {
      showAuthAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  };

  $('login-form').onsubmit = async e => {
    e.preventDefault();
    showAuthAlert('');
    const btn = $('btn-login-submit');
    btn.disabled = true;
    try {
      await api('/api/auth/login', {
        method: 'POST',
        body: JSON.stringify({
          username: $('login-username').value.trim(),
          password: $('login-password').value,
          remember: $('login-remember').checked,
        }),
      });
      toast('登录成功');
      await bootstrapAuth();
    } catch (err) {
      showAuthAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  };

  async function doLogout() {
    try {
      await api('/api/auth/logout', { method: 'POST' });
    } catch (_) {}
    stopPolling();
    toast('已退出登录');
    await bootstrapAuth();
  }
  $('btn-logout').onclick = doLogout;

  // 筛选与搜索
  $('source-filters').onclick = e => {
    const pill = e.target.closest('.pill');
    if (!pill) return;
    sourceFilter = pill.dataset.filter;
    currentPage = 1;
    document.querySelectorAll('#source-filters .pill').forEach(p => {
      p.classList.toggle('active', p === pill);
    });
    renderTasks();
  };
  $('task-search').oninput = e => {
    searchQuery = e.target.value || '';
    currentPage = 1;
    renderTasks();
  };

  // 全局数据源连接测试与保存
  function showInlineResult(el, ok, text) {
    el.classList.remove('hidden');
    el.className = 'inline-result ' + (ok ? 'ok' : 'err');
    el.textContent = (ok ? '✓ ' : '✗ ') + text;
  }

  $('btn-test-alist').onclick = async () => {
    const el = $('alist-test-result');
    el.classList.remove('hidden');
    el.className = 'inline-result';
    el.textContent = '正在测试 OpenList 连接…';
    try {
      const res = await api('/api/sources/test', {
        method: 'POST',
        body: JSON.stringify({
          source_type: 'openlist',
          base_url: $('alist-url').value.trim(),
          token: $('alist-token').value.trim(),
          user_agent: $('alist-ua').value.trim(),
        }),
      });
      showInlineResult(el, true, `${res.message}${res.details?.base_path ? `（base_path: ${res.details.base_path}）` : ''}`);
    } catch (e) {
      showInlineResult(el, false, e.message);
    }
  };

  $('btn-save-global').onclick = async () => {
    try {
      await updateConfig(next => {
        next.server = { ...(next.server || {}), listen: $('server-listen').value.trim() || ':8080' };
        next.alist = {
          base_url: $('alist-url').value.trim(),
          token: $('alist-token').value.trim(),
          user_agent: $('alist-ua').value.trim(),
          wait_time: parseInt($('alist-wait').value, 10) || 0,
        };
      });
      toast('全局配置已保存并热加载');
    } catch (e) {
      toast(e.message, true);
    }
  };

  // 安全设置与密码修改
  $('btn-gen-apikey').onclick = () => {
    const bytes = new Uint8Array(24);
    crypto.getRandomValues(bytes);
    const hex = Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('');
    $('sec-api-key').value = 'sgk_' + hex;
    toast('已生成新 API Key，请点击「保存安全策略」生效');
  };

  $('btn-copy-apikey').onclick = async () => {
    const val = $('sec-api-key').value.trim();
    if (!val) {
      toast('当前没有可复制的 API Key', true);
      return;
    }
    try {
      await navigator.clipboard.writeText(val);
      toast('已复制 API Key');
    } catch {
      $('sec-api-key').select();
      toast('请手动复制输入框内容');
    }
  };

  $('btn-save-auth-settings').onclick = async () => {
    try {
      const payload = {
        session_hours: parseInt($('sec-session-hours').value, 10) || 168,
      };
      if (!authStatus?.env_auth_managed) {
        payload.enabled = $('sec-enabled').checked;
      }
      if (!authStatus?.env_api_key) {
        payload.api_key = $('sec-api-key').value.trim();
      }
      await api('/api/auth/settings', { method: 'PUT', body: JSON.stringify(payload) });
      toast('安全策略已保存');
      await bootstrapAuth();
    } catch (e) {
      toast(e.message, true);
    }
  };

  $('password-form').onsubmit = async e => {
    e.preventDefault();
    const p1 = $('sec-new-pass').value;
    const p2 = $('sec-new-pass2').value;
    if (p1 !== p2) {
      toast('两次输入的新密码不一致', true);
      return;
    }
    try {
      await api('/api/auth/password', {
        method: 'POST',
        body: JSON.stringify({
          current_password: $('sec-cur-pass').value,
          username: $('sec-username').value.trim(),
          new_password: p1,
        }),
      });
      toast('账号密码已更新');
      await bootstrapAuth();
      switchView('security');
    } catch (err) {
      toast(err.message, true);
    }
  };

  // 任务弹窗交互
  $('btn-new-task').onclick = () => openTaskModal(null);
  $('btn-cancel-task').onclick = () => $('modal-mask').classList.remove('show');
  $('btn-close-task').onclick = () => $('modal-mask').classList.remove('show');
  $('modal-mask').onclick = e => { if (e.target === $('modal-mask')) $('modal-mask').classList.remove('show'); };

  $('t-source-tabs').onclick = e => {
    const tab = e.target.closest('.source-tab');
    if (!tab) return;
    setModalSourceType(tab.dataset.source);
  };
  $('t-ol-mode').onchange = syncModeFields;
  $('t-tr-urlencode').onchange = () => { trUrlEncodeTouched = true; };
  $('t-fs-urlencode').onchange = () => { fsUrlEncodeTouched = true; };
  $('t-tr-mode').onchange = () => {
    trUrlEncodeTouched = false;
    const m = $('t-tr-mode').value;
    if (m === 'http_url') $('t-tr-urlencode').checked = true;
    if (m === 'path_replace') $('t-tr-urlencode').checked = isHTTPPrefix($('t-tr-prefix-to').value);
    syncModeFields();
  };
  $('t-tr-prefix-to').oninput = () => {
    if ($('t-tr-mode').value === 'path_replace' && !trUrlEncodeTouched) {
      $('t-tr-urlencode').checked = isHTTPPrefix($('t-tr-prefix-to').value);
    }
  };
  $('t-fs-mode').onchange = () => {
    fsUrlEncodeTouched = false;
    const m = $('t-fs-mode').value;
    if (m === 'http_url') $('t-fs-urlencode').checked = true;
    if (m === 'path_replace') $('t-fs-urlencode').checked = isHTTPPrefix($('t-fs-prefix-to').value);
    syncModeFields();
  };
  $('t-fs-prefix-to').oninput = () => {
    if ($('t-fs-mode').value === 'path_replace' && !fsUrlEncodeTouched) {
      $('t-fs-urlencode').checked = isHTTPPrefix($('t-fs-prefix-to').value);
    }
  };

  document.querySelectorAll('.cron-chips .chip').forEach(btn => {
    btn.onclick = () => { $('t-cron').value = btn.dataset.cron || ''; };
  });
  $('t-sync').onchange = () => {
    $('t-min-videos-wrap').classList.toggle('hidden', !$('t-sync').checked);
  };
  $('t-dl-enable').onchange = () => {
    $('dl-field').classList.toggle('hidden', !$('t-dl-enable').checked);
  };

  $('btn-test-task-source').onclick = async () => {
    const msg = $('task-source-test-msg');
    msg.textContent = '正在探测数据源…';
    msg.className = 'muted';
    try {
      let body = { use_saved: true, source_type: editingSourceType };
      if (editingSourceType === 'openlist') {
        body = { ...body, source_dir: $('t-ol-source').value.trim() };
      } else if (editingSourceType === 'tree_115') {
        const mode = $('t-tr-mode').value;
        body = {
          ...body,
          mode,
          tree_file: $('t-tr-file').value.trim(),
          source_dir: $('t-tr-source').value.trim(),
          public_url: mode === 'http_url' ? $('t-tr-public').value.trim() : '',
        };
        const httpAuth = readTreeHTTPAuth();
        if (httpAuth) body.http_auth = httpAuth;
      } else {
        body = {
          ...body,
          source_dir: $('t-fs-source').value.trim(),
          sentinel_file: $('t-fs-sentinel').value.trim(),
        };
      }
      const res = await api('/api/sources/test', { method: 'POST', body: JSON.stringify(body) });
      msg.textContent = '✓ ' + res.message;
      msg.className = 'test-ok';
    } catch (e) {
      msg.textContent = '✗ ' + e.message;
      msg.className = 'test-err';
    }
  };

  $('btn-save-task').onclick = async () => {
    const task = buildTaskFromModal();
    if (!task.id || !task.source_dir || !task.target_dir) {
      toast('任务 ID、源目录、输出目录为必填项', true);
      return;
    }
    try {
      await updateConfig(next => {
        const list = next.tasks || [];
        if (editingId === null) {
          if (list.some(t => t.id === task.id)) throw new Error('任务 ID 已存在');
          next.tasks = [...list, task];
        } else {
          if (!list.some(t => t.id === editingId)) throw new Error('任务已被删除，无法保存');
          next.tasks = list.map(t => (t.id === editingId ? task : t));
        }
      });
      $('modal-mask').classList.remove('show');
      toast('任务已保存并热加载');
    } catch (e) {
      toast(e.message, true);
    }
  };

  // 复制弹窗
  $('btn-copy-cancel').onclick = () => $('copy-mask').classList.remove('show');
  $('btn-copy-close').onclick = () => $('copy-mask').classList.remove('show');
  $('copy-mask').onclick = e => { if (e.target === $('copy-mask')) $('copy-mask').classList.remove('show'); };
  $('btn-copy-confirm').onclick = async () => {
    const btn = $('btn-copy-confirm');
    const newId = $('copy-id').value.trim();
    if (!newId) {
      toast('任务 ID 不能为空', true);
      return;
    }
    btn.disabled = true;
    try {
      let createdTask = null;
      await updateConfig(next => {
        const list = next.tasks || [];
        if (list.some(t => t.id === newId)) throw new Error('任务 ID 已存在');
        const srcTask = list.find(t => t.id === copySrc.id);
        if (!srcTask) throw new Error('原任务已不存在');
        const dup = JSON.parse(JSON.stringify(srcTask));
        dup.id = newId;
        dup.name = `${srcTask.name || srcTask.id} 副本`;
        dup.enabled = false;
        dup.sync_delete = false;
        dup.cron = '';
        next.tasks = [...list, dup];
        createdTask = dup;
      });
      $('copy-mask').classList.remove('show');
      toast('任务已复制');
      if (createdTask) openTaskModal(createdTask);
    } catch (err) {
      toast(err.message, true);
      btn.disabled = false;
    }
  };

  // 任务列表按钮委托
  $('task-list').onclick = async e => {
    const btn = e.target.closest('button');
    if (!btn) return;
    const { run, edit, del, toggle, copy } = btn.dataset;
    if (run) {
      btn.disabled = true;
      try {
        await api(`/api/tasks/${encodeURIComponent(run)}/run`, { method: 'POST' });
        toast('任务已触发');
        await refreshTasks();
      } catch (err) {
        toast(err.message, true);
        btn.disabled = false;
      }
    } else if (toggle) {
      btn.disabled = true;
      try {
        let enabledAfter = false;
        await updateConfig(next => {
          const list = next.tasks || [];
          const target = list.find(t => t.id === toggle);
          if (!target) throw new Error('任务不存在');
          enabledAfter = target.enabled === false;
          next.tasks = list.map(t => (t.id === toggle ? { ...t, enabled: enabledAfter } : t));
        });
        toast(enabledAfter ? '任务已启用' : '任务已禁用');
      } catch (err) {
        toast(err.message, true);
        btn.disabled = false;
      }
    } else if (copy) {
      const src = (config?.tasks || tasks).find(t => t.id === copy);
      if (src) openCopyDialog(src);
    } else if (edit) {
      const t = (config?.tasks || []).find(item => item.id === edit) || tasks.find(item => item.id === edit);
      if (t) openTaskModal(t);
    } else if (del) {
      if (!confirm(`确定删除任务「${del}」？（不会删除已生成的本地 .strm 文件）`)) return;
      btn.disabled = true;
      try {
        await updateConfig(next => {
          next.tasks = (next.tasks || []).filter(t => t.id !== del);
        });
        toast('任务已删除');
      } catch (err) {
        toast(err.message, true);
        btn.disabled = false;
      }
    }
  };

  // --- 启动入口 ---
  (async () => {
    applyTheme(getTheme());
    try {
      const ver = await fetch('/api/version').then(r => r.json());
      $('app-version').textContent = 'v' + (ver.version || 'dev');
    } catch (_) {}
    await bootstrapAuth();
  })();
})();
