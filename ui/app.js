(function () {
  var PREF_KEY = 'intern.ui.prefs';
  var VALID_MODES = { light: true, dark: true };
  var VALID_PALETTES = { warm: true, neutral: true, cold: true };
  var VALID_FONTS = { figtree: true, system: true, mono: true };

  var root = document.documentElement;
  var workspace = document.getElementById('workspace');
  var sidebar = document.getElementById('sidebar');
  var sidebarToggle = document.getElementById('sidebar-toggle');
  var sidebarResizer = document.getElementById('sidebar-resizer');
  var mobileScrim = document.getElementById('mobile-scrim');
  var displayToggle = document.getElementById('display-toggle');
  var displayPopover = document.getElementById('display-popover');
  var fontDec = document.getElementById('font-dec');
  var fontInc = document.getElementById('font-inc');
  var fontSizeValue = document.getElementById('font-size-value');
  var liveStatusEl = document.getElementById('live-status');
  var liveLabelEl = document.getElementById('live-label');
  var searchInput = document.getElementById('task-search');
  var taskListEl = document.getElementById('task-list');
  var reviewPane = document.getElementById('review-pane');
  var emptyStateEl = document.getElementById('empty-state');
  var taskViewEl = document.getElementById('task-view');
  var taskHeaderEl = document.getElementById('task-header');
  var effectsSectionEl = document.getElementById('effects-section');
  var filterBarEl = document.getElementById('filter-bar');
  var timelineEl = document.getElementById('timeline');
  var inspectorEl = document.getElementById('inspector');
  var inspectorResizer = document.getElementById('inspector-resizer');
  var inspectorTitleEl = document.getElementById('inspector-title');
  var inspectorBodyEl = document.getElementById('inspector-body');
  var inspectorExpandBtn = document.getElementById('inspector-expand');
  var inspectorCloseBtn = document.getElementById('inspector-close');

  var prefs = loadPrefs();
  var state = {
    loaded: false,
    live: false,
    connected: false,
    botUser: '',
    events: [],
    traces: [],
    selectedTaskKey: null,
    selectedTraceSeq: null,
    inspectorFull: false,
    filter: 'effects',
    search: '',
    expandedGroups: {},
    lastTriggerEl: null,
    sse: null
  };

  function loadPrefs() {
    var def = {
      mode: 'light',
      palette: 'warm',
      font: 'figtree',
      fontSize: 15,
      sidebarWidth: 304,
      inspectorWidth: 440,
      sidebarCollapsed: false
    };
    try {
      var raw = localStorage.getItem(PREF_KEY);
      if (!raw) return def;
      var parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== 'object') return def;
      if (VALID_MODES[parsed.mode]) def.mode = parsed.mode;
      if (VALID_PALETTES[parsed.palette]) def.palette = parsed.palette;
      if (VALID_FONTS[parsed.font]) def.font = parsed.font;
      if (typeof parsed.fontSize === 'number') def.fontSize = clamp(Math.round(parsed.fontSize), 14, 20);
      if (typeof parsed.sidebarWidth === 'number') def.sidebarWidth = clamp(Math.round(parsed.sidebarWidth), 220, 480);
      if (typeof parsed.inspectorWidth === 'number') def.inspectorWidth = clamp(Math.round(parsed.inspectorWidth), 300, 720);
      if (typeof parsed.sidebarCollapsed === 'boolean') def.sidebarCollapsed = parsed.sidebarCollapsed;
    } catch (e) {}
    return def;
  }

  function savePrefs() {
    try {
      localStorage.setItem(PREF_KEY, JSON.stringify(prefs));
    } catch (e) {}
  }

  function applyPrefs() {
    root.setAttribute('data-mode', prefs.mode);
    root.setAttribute('data-palette', prefs.palette);
    root.setAttribute('data-font', prefs.font);
    root.style.setProperty('--base-size', prefs.fontSize + 'px');
    root.style.setProperty('--sidebar-width', prefs.sidebarWidth + 'px');
    root.style.setProperty('--inspector-width', prefs.inspectorWidth + 'px');
    if (prefs.sidebarCollapsed) {
      root.setAttribute('data-sidebar-collapsed', 'true');
    } else {
      root.removeAttribute('data-sidebar-collapsed');
    }
    syncPrefControls();
  }

  function syncPrefControls() {
    var btns = displayPopover.querySelectorAll('.seg-btn');
    for (var i = 0; i < btns.length; i++) {
      var b = btns[i];
      var key = b.getAttribute('data-pref');
      var val = b.getAttribute('data-val');
      b.setAttribute('aria-pressed', prefs[key] === val ? 'true' : 'false');
    }
    fontSizeValue.textContent = prefs.fontSize + 'px';
    fontDec.disabled = prefs.fontSize <= 14;
    fontInc.disabled = prefs.fontSize >= 20;
    syncSidebarAria();
  }

  function isMobile() {
    return window.innerWidth <= 768;
  }

  function isMobileDrawerOpen() {
    return root.getAttribute('data-mobile-drawer') === 'open';
  }

  function syncSidebarAria() {
    if (isMobile()) {
      sidebarToggle.setAttribute('aria-expanded', isMobileDrawerOpen() ? 'true' : 'false');
    } else {
      sidebarToggle.setAttribute('aria-expanded', prefs.sidebarCollapsed ? 'false' : 'true');
    }
  }

  function openMobileDrawer() {
    closeDisplayPopover(false);
    root.setAttribute('data-mobile-drawer', 'open');
    mobileScrim.hidden = false;
    syncSidebarAria();
  }

  function closeMobileDrawer(restoreFocus) {
    root.removeAttribute('data-mobile-drawer');
    mobileScrim.hidden = true;
    syncSidebarAria();
    if (restoreFocus) sidebarToggle.focus();
  }

  function openDisplayPopover() {
    if (isMobileDrawerOpen()) closeMobileDrawer(false);
    displayPopover.hidden = false;
    displayToggle.setAttribute('aria-expanded', 'true');
  }

  function closeDisplayPopover(restoreFocus) {
    if (displayPopover.hidden) return;
    displayPopover.hidden = true;
    displayToggle.setAttribute('aria-expanded', 'false');
    if (restoreFocus) displayToggle.focus();
  }

  function clamp(v, min, max) {
    return Math.max(min, Math.min(max, v));
  }

  function isErrorStatus(status) {
    return status === 'error' || status === 'denied' || status === 'timeout';
  }

  function isEffectTrace(tr) {
    return tr.category === 'effect' || tr.category === 'approval' || tr.category === 'error' || isErrorStatus(tr.status);
  }

  function isMilestoneTrace(tr) {
    return isEffectTrace(tr) || tr.category === 'milestone';
  }

  function parseTimestampMs(raw) {
    if (typeof raw === 'number' && raw > 0) {
      return raw > 1e12 ? raw : raw * 1000;
    }
    if (typeof raw === 'string' && raw) {
      var parsed = Date.parse(raw);
      if (!isNaN(parsed)) return parsed;
    }
    return 0;
  }

  function formatRelativeTime(ms) {
    if (!ms) return '';
    var diff = Math.max(0, Math.floor((Date.now() - ms) / 1000));
    if (diff < 45) return 'just now';
    if (diff < 3600) return Math.floor(diff / 60) + 'm ago';
    if (diff < 86400) return Math.floor(diff / 3600) + 'h ago';
    return Math.floor(diff / 86400) + 'd ago';
  }

  function formatClockTime(ms) {
    if (!ms) return '';
    var d = new Date(ms);
    return pad2(d.getHours()) + ':' + pad2(d.getMinutes()) + ':' + pad2(d.getSeconds());
  }

  function formatFullTime(ms) {
    if (!ms) return '';
    var d = new Date(ms);
    return d.getFullYear() + '-' + pad2(d.getMonth() + 1) + '-' + pad2(d.getDate()) + ' ' +
      pad2(d.getHours()) + ':' + pad2(d.getMinutes()) + ':' + pad2(d.getSeconds());
  }

  function pad2(n) {
    return n < 10 ? '0' + n : String(n);
  }

  function formatDuration(ms) {
    if (!ms || ms <= 0) return '';
    if (ms < 1000) return ms + 'ms';
    if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
    var m = Math.floor(ms / 60000);
    var s = Math.round((ms % 60000) / 1000);
    return m + 'm ' + s + 's';
  }

  function formatCount(n) {
    if (n >= 10000) return (n / 1000).toFixed(1) + 'k';
    return String(n);
  }

  function channelTitle(ev) {
    if (!ev) return 'Unattached';
    if (ev.channelType === 'dm') return 'DM ' + (ev.channelName || ev.author || ev.channelId);
    return '#' + (ev.channelName || ev.channelId);
  }

  function buildTasks() {
    var byKey = {};
    var order = [];

    for (var i = 0; i < state.events.length; i++) {
      var ev = state.events[i];
      var key = 'event:' + ev.seq;
      var ts = parseTimestampMs(ev.createdAt);
      var task = {
        key: key,
        eventSeq: ev.seq,
        event: ev,
        channel: channelTitle(ev),
        scope: ev.scope || (ev.channelType === 'dm' ? 'private' : 'shared'),
        author: ev.author || '',
        prompt: ev.body || '',
        timestampMs: ts,
        traces: [],
        effectCount: 0,
        errorCount: 0
      };
      byKey[key] = task;
      order.push(task);
    }

    var unattached = null;
    for (var j = 0; j < state.traces.length; j++) {
      var tr = state.traces[j];
      var target = tr.eventSeq ? byKey['event:' + tr.eventSeq] : null;
      if (!target) {
        if (!unattached) {
          unattached = {
            key: 'unattached',
            eventSeq: 0,
            event: null,
            channel: 'Unattached',
            scope: '',
            author: '',
            prompt: 'Activity recorded outside an active chat event.',
            timestampMs: 0,
            traces: [],
            effectCount: 0,
            errorCount: 0
          };
          order.push(unattached);
        }
        target = unattached;
      }
      target.traces.push(tr);
      var trMs = parseTimestampMs(tr.timestamp);
      if (trMs > target.timestampMs && target.key === 'unattached') {
        target.timestampMs = trMs;
      }
      if (isEffectTrace(tr)) target.effectCount++;
      if (isErrorStatus(tr.status)) target.errorCount++;
    }

    order.sort(function (a, b) {
      if (a.key === 'unattached' && b.key !== 'unattached') return 1;
      if (b.key === 'unattached' && a.key !== 'unattached') return -1;
      if (b.timestampMs !== a.timestampMs) return b.timestampMs - a.timestampMs;
      return b.eventSeq - a.eventSeq;
    });

    var q = state.search.trim().toLowerCase();
    if (!q) return order;

    return order.filter(function (task) {
      if (task.channel.toLowerCase().indexOf(q) !== -1) return true;
      if (task.author.toLowerCase().indexOf(q) !== -1) return true;
      if (task.prompt.toLowerCase().indexOf(q) !== -1) return true;
      for (var k = 0; k < task.traces.length; k++) {
        var t = task.traces[k];
        if ((t.summary || '').toLowerCase().indexOf(q) !== -1) return true;
        if ((t.command || '').toLowerCase().indexOf(q) !== -1) return true;
        if ((t.tool || '').toLowerCase().indexOf(q) !== -1) return true;
        if ((t.kind || '').toLowerCase().indexOf(q) !== -1) return true;
        if (t.links) {
          for (var l = 0; l < t.links.length; l++) {
            if ((t.links[l].label || '').toLowerCase().indexOf(q) !== -1) return true;
            if ((t.links[l].url || '').toLowerCase().indexOf(q) !== -1) return true;
          }
        }
      }
      return false;
    });
  }

  function findTraceBySeq(seq) {
    for (var i = 0; i < state.traces.length; i++) {
      if (state.traces[i].seq === seq) return state.traces[i];
    }
    return null;
  }

  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = text;
    return node;
  }

  function renderStatus() {
    var online = state.live && state.connected;
    liveStatusEl.setAttribute('data-live', online ? 'true' : 'false');
    if (online) {
      liveLabelEl.textContent = state.botUser ? 'Live @' + state.botUser : 'Live';
    } else if (state.live) {
      liveLabelEl.textContent = 'Disconnected';
    } else {
      liveLabelEl.textContent = 'Offline';
    }
  }

  function renderAll() {
    var prevTaskScroll = taskListEl.scrollTop;
    var prevReviewScroll = reviewPane.scrollTop;

    renderStatus();
    var tasks = buildTasks();

    var selectedTask = null;
    for (var i = 0; i < tasks.length; i++) {
      if (tasks[i].key === state.selectedTaskKey) {
        selectedTask = tasks[i];
        break;
      }
    }
    if (!selectedTask && tasks.length > 0) {
      selectedTask = tasks[0];
      state.selectedTaskKey = selectedTask.key;
    }

    renderTaskList(tasks, selectedTask);

    if (!state.loaded) {
      emptyStateEl.hidden = true;
      taskViewEl.hidden = true;
    } else if (!selectedTask) {
      taskViewEl.hidden = true;
      renderEmptyState();
    } else {
      emptyStateEl.hidden = true;
      taskViewEl.hidden = false;
      renderTaskHeader(selectedTask);
      renderEffectsSection(selectedTask);
      renderFilterBar(selectedTask);
      renderTimeline(selectedTask);
    }

    renderInspector();

    taskListEl.scrollTop = prevTaskScroll;
    reviewPane.scrollTop = prevReviewScroll;
  }

  function renderEmptyState() {
    emptyStateEl.hidden = false;
    emptyStateEl.textContent = '';
    if (state.search.trim()) {
      emptyStateEl.appendChild(el('h2', 'empty-title', 'No matching tasks'));
      emptyStateEl.appendChild(el('p', 'empty-body', 'Clear the search query to see all recorded tasks and traces.'));
      return;
    }
    emptyStateEl.appendChild(el('h2', 'empty-title', 'No tasks recorded yet'));
    var p = el('p', 'empty-body', 'Start ');
    p.appendChild(el('span', 'empty-code', 'intern acp'));
    p.appendChild(document.createTextNode(' (or '));
    p.appendChild(el('span', 'empty-code', 'intern daemon'));
    p.appendChild(document.createTextNode(' with '));
    p.appendChild(el('span', 'empty-code', 'intern hook post-tool'));
    p.appendChild(document.createTextNode('). Incoming chat tasks and external effects will stream here automatically.'));
    emptyStateEl.appendChild(p);
  }

  function renderTaskList(tasks, selectedTask) {
    taskListEl.textContent = '';
    if (!state.loaded) return;
    if (tasks.length === 0) {
      taskListEl.appendChild(el('div', 'task-empty', state.search.trim() ? 'No tasks match this filter.' : 'No tasks yet.'));
      return;
    }
    var frag = document.createDocumentFragment();
    for (var i = 0; i < tasks.length; i++) {
      (function (task) {
        var btn = el('button', 'task-item');
        btn.type = 'button';
        btn.setAttribute('role', 'option');
        btn.setAttribute('data-task-key', task.key);
        btn.setAttribute('aria-selected', selectedTask && selectedTask.key === task.key ? 'true' : 'false');

        var top = el('div', 'task-item-top');
        top.appendChild(el('span', 'task-channel', task.channel));
        if (task.timestampMs) {
          top.appendChild(el('span', 'task-time', formatRelativeTime(task.timestampMs)));
        }
        btn.appendChild(top);

        btn.appendChild(el('div', 'task-snippet', task.prompt));

        var meta = el('div', 'task-meta');
        if (task.author) {
          meta.appendChild(el('span', '', '@' + task.author));
        }
        var effWord = task.effectCount === 1 ? ' effect' : ' effects';
        meta.appendChild(el('span', '', formatCount(task.effectCount) + effWord));
        if (task.errorCount > 0) {
          var errWord = task.errorCount === 1 ? ' error' : ' errors';
          meta.appendChild(el('span', 'task-err-count', formatCount(task.errorCount) + errWord));
        }
        btn.appendChild(meta);

        btn.addEventListener('click', function () {
          state.selectedTaskKey = task.key;
          if (state.selectedTraceSeq != null) {
            var cur = findTraceBySeq(state.selectedTraceSeq);
            if (!cur || (task.eventSeq > 0 ? cur.eventSeq !== task.eventSeq : cur.eventSeq !== 0)) {
              state.selectedTraceSeq = null;
              state.inspectorFull = false;
            }
          }
          if (isMobileDrawerOpen()) closeMobileDrawer(false);
          reviewPane.scrollTop = 0;
          renderAll();
        });
        frag.appendChild(btn);
      })(tasks[i]);
    }
    taskListEl.appendChild(frag);
  }

  function renderTaskHeader(task) {
    taskHeaderEl.textContent = '';
    var meta = el('div', 'task-header-meta');
    meta.appendChild(el('span', 'task-header-channel', task.channel));
    if (task.scope) {
      meta.appendChild(el('span', '', task.scope));
    }
    if (task.author) {
      meta.appendChild(el('span', '', '@' + task.author));
    }
    if (task.eventSeq > 0) {
      meta.appendChild(el('span', 'task-header-time', 'event #' + task.eventSeq));
    }
    if (task.timestampMs) {
      meta.appendChild(el('span', 'task-header-time', formatFullTime(task.timestampMs)));
    }
    taskHeaderEl.appendChild(meta);
    taskHeaderEl.appendChild(el('p', 'task-prompt', task.prompt));
  }

  function renderEffectsSection(task) {
    var items = [];
    var seenLinks = {};

    for (var i = 0; i < task.traces.length; i++) {
      var tr = task.traces[i];
      if (!isEffectTrace(tr)) continue;

      if (tr.links && tr.links.length > 0) {
        for (var j = 0; j < tr.links.length; j++) {
          var link = tr.links[j];
          if (!link.url || seenLinks[link.url]) continue;
          seenLinks[link.url] = true;
          items.push({
            type: 'link',
            kind: link.kind || tr.kind || 'link',
            label: link.label || link.url,
            url: link.url,
            isError: isErrorStatus(tr.status),
            trace: tr
          });
        }
      }

      if (!tr.links || tr.links.length === 0 || isErrorStatus(tr.status)) {
        var effKind = tr.kind || tr.category || 'effect';
        var effLabel = tr.summary || tr.tool || 'action';
        if (effLabel.toLowerCase().indexOf(effKind.toLowerCase() + ' ') === 0) {
          effLabel = effLabel.slice(effKind.length + 1);
        }
        items.push({
          type: 'trace',
          kind: effKind,
          label: effLabel,
          isError: isErrorStatus(tr.status),
          trace: tr
        });
      }
    }

    if (items.length === 0) {
      effectsSectionEl.hidden = true;
      effectsSectionEl.textContent = '';
      return;
    }

    effectsSectionEl.hidden = false;
    effectsSectionEl.textContent = '';

    var head = el('div', 'section-head');
    head.appendChild(el('h2', 'section-title', 'External effects'));
    head.appendChild(el('span', 'section-count', formatCount(items.length)));
    effectsSectionEl.appendChild(head);

    var list = el('div', 'effects-list');
    for (var k = 0; k < items.length; k++) {
      (function (item) {
        if (item.type === 'link') {
          var a = el('a', 'effect-item is-link' + (item.isError ? ' is-error' : ''));
          a.href = item.url;
          a.target = '_blank';
          a.rel = 'noopener noreferrer';
          a.appendChild(el('span', 'effect-kind', item.kind));
          a.appendChild(el('span', 'effect-text', item.label));
          list.appendChild(a);
        } else {
          var b = el('button', 'effect-item' + (item.isError ? ' is-error' : ''));
          b.type = 'button';
          b.appendChild(el('span', 'effect-kind', item.kind));
          b.appendChild(el('span', 'effect-text', item.label));
          b.addEventListener('click', function () {
            openInspector(item.trace.seq, b);
          });
          list.appendChild(b);
        }
      })(items[k]);
    }
    effectsSectionEl.appendChild(list);
  }

  function renderFilterBar(task) {
    var effCount = 0;
    var mileCount = 0;
    for (var i = 0; i < task.traces.length; i++) {
      if (isEffectTrace(task.traces[i])) effCount++;
      if (isMilestoneTrace(task.traces[i])) mileCount++;
    }
    var defs = [
      { id: 'effects', label: 'Effects', count: effCount },
      { id: 'milestones', label: 'Milestones', count: mileCount },
      { id: 'all', label: 'All', count: task.traces.length }
    ];
    filterBarEl.textContent = '';
    for (var j = 0; j < defs.length; j++) {
      (function (d) {
        var btn = el('button', 'filter-tab');
        btn.type = 'button';
        btn.setAttribute('role', 'tab');
        btn.setAttribute('data-filter', d.id);
        btn.setAttribute('aria-selected', state.filter === d.id ? 'true' : 'false');
        btn.appendChild(document.createTextNode(d.label));
        btn.appendChild(el('span', 'filter-count', formatCount(d.count)));
        btn.addEventListener('click', function () {
          state.filter = d.id;
          renderAll();
        });
        filterBarEl.appendChild(btn);
      })(defs[j]);
    }
  }

  function buildTraceRow(tr) {
    var row = el('div', 'trace-row');
    row.setAttribute('role', 'button');
    row.tabIndex = 0;
    row.setAttribute('data-trace-seq', String(tr.seq));
    row.setAttribute('aria-selected', state.selectedTraceSeq === tr.seq ? 'true' : 'false');

    row.appendChild(el('span', 'trace-kind', tr.kind || tr.category || 'trace'));

    var main = el('span', 'trace-main');
    main.appendChild(el('span', 'trace-summary', tr.summary || tr.tool || 'trace'));

    if (tr.links && tr.links.length > 0) {
      var linksWrap = el('span', 'trace-links');
      for (var i = 0; i < tr.links.length; i++) {
        var ln = tr.links[i];
        var a = el('a', 'trace-inline-link', ln.label || ln.url);
        a.href = ln.url;
        a.target = '_blank';
        a.rel = 'noopener noreferrer';
        a.addEventListener('click', function (ev) {
          ev.stopPropagation();
        });
        linksWrap.appendChild(a);
      }
      main.appendChild(linksWrap);
    }
    row.appendChild(main);

    var right = el('span', 'trace-right');
    if (isErrorStatus(tr.status)) {
      var errLabel = tr.status;
      if (tr.status === 'error' && tr.exitCode !== undefined && tr.exitCode !== null) {
        errLabel = 'exit ' + tr.exitCode;
      }
      right.appendChild(el('span', 'trace-status-error', errLabel));
    } else if (tr.status === 'approved') {
      right.appendChild(el('span', 'trace-status-ok', 'approved'));
    }
    var dur = formatDuration(tr.durationMs);
    if (dur) {
      right.appendChild(el('span', '', dur));
    }
    var clock = formatClockTime(parseTimestampMs(tr.timestamp));
    if (clock) {
      right.appendChild(el('span', '', clock));
    }
    row.appendChild(right);

    row.addEventListener('click', function () {
      openInspector(tr.seq, row);
    });
    row.addEventListener('keydown', function (ev) {
      if (ev.target !== row) return;
      if (ev.key === 'Enter' || ev.key === ' ') {
        ev.preventDefault();
        openInspector(tr.seq, row);
      }
    });
    return row;
  }

  function renderTimeline(task) {
    timelineEl.textContent = '';
    var filtered = [];
    for (var i = 0; i < task.traces.length; i++) {
      var tr = task.traces[i];
      if (state.filter === 'effects' && !isEffectTrace(tr)) continue;
      if (state.filter === 'milestones' && !isMilestoneTrace(tr)) continue;
      filtered.push(tr);
    }

    if (filtered.length === 0) {
      var msg = 'No traces recorded for this task yet.';
      if (task.traces.length > 0 && state.filter === 'effects') {
        msg = 'No external effects or errors in this task. Switch to Milestones or All to inspect local steps.';
      } else if (task.traces.length > 0 && state.filter === 'milestones') {
        msg = 'No milestones in this task. Switch to All to inspect read steps.';
      }
      timelineEl.appendChild(el('div', 'timeline-empty', msg));
      return;
    }

    var frag = document.createDocumentFragment();
    if (state.filter !== 'all') {
      for (var j = 0; j < filtered.length; j++) {
        frag.appendChild(buildTraceRow(filtered[j]));
      }
      timelineEl.appendChild(frag);
      return;
    }

    var idx = 0;
    while (idx < filtered.length) {
      var cur = filtered[idx];
      if (cur.category === 'read' && !isErrorStatus(cur.status)) {
        var group = [cur];
        var next = idx + 1;
        while (next < filtered.length && filtered[next].category === 'read' && !isErrorStatus(filtered[next].status)) {
          group.push(filtered[next]);
          next++;
        }
        if (group.length >= 2) {
          frag.appendChild(buildReadGroup(group));
          idx = next;
          continue;
        }
      }
      frag.appendChild(buildTraceRow(cur));
      idx++;
    }
    timelineEl.appendChild(frag);
  }

  function buildReadGroup(group) {
    var groupKey = 'reads:' + group[0].seq;
    var expanded = Boolean(state.expandedGroups[groupKey]);
    var wrap = el('div', 'read-group');

    var toggle = el('button', 'read-group-toggle');
    toggle.type = 'button';
    toggle.setAttribute('aria-expanded', expanded ? 'true' : 'false');
    toggle.appendChild(el('span', '', 'Read ' + group.length + ' items'));
    toggle.appendChild(el('span', 'trace-right', expanded ? 'Hide' : 'Show'));

    var itemsBox = el('div', 'read-group-items');
    itemsBox.hidden = !expanded;
    if (expanded) {
      for (var i = 0; i < group.length; i++) {
        itemsBox.appendChild(buildTraceRow(group[i]));
      }
    }

    toggle.addEventListener('click', function () {
      state.expandedGroups[groupKey] = !state.expandedGroups[groupKey];
      renderAll();
    });

    wrap.appendChild(toggle);
    wrap.appendChild(itemsBox);
    return wrap;
  }

  function openInspector(seq, triggerEl) {
    state.selectedTraceSeq = seq;
    if (triggerEl) state.lastTriggerEl = triggerEl;
    renderAll();
    inspectorBodyEl.scrollTop = 0;
  }

  function closeInspector(restoreFocus) {
    if (state.selectedTraceSeq == null) return;
    var prevSeq = state.selectedTraceSeq;
    state.selectedTraceSeq = null;
    state.inspectorFull = false;
    renderAll();
    if (restoreFocus) {
      var row = timelineEl.querySelector('[data-trace-seq="' + prevSeq + '"]');
      if (row) {
        row.focus();
      } else if (state.lastTriggerEl && document.body.contains(state.lastTriggerEl)) {
        state.lastTriggerEl.focus();
      } else {
        reviewPane.focus();
      }
    }
  }

  function renderInspector() {
    var tr = state.selectedTraceSeq != null ? findTraceBySeq(state.selectedTraceSeq) : null;
    if (!tr) {
      inspectorEl.hidden = true;
      inspectorResizer.hidden = true;
      workspace.removeAttribute('data-inspector-open');
      workspace.removeAttribute('data-inspector-full');
      return;
    }

    inspectorEl.hidden = false;
    inspectorResizer.hidden = state.inspectorFull;
    workspace.setAttribute('data-inspector-open', 'true');
    if (state.inspectorFull) {
      workspace.setAttribute('data-inspector-full', 'true');
      inspectorExpandBtn.textContent = 'Split view';
    } else {
      workspace.removeAttribute('data-inspector-full');
      inspectorExpandBtn.textContent = 'Full view';
    }

    inspectorTitleEl.textContent = '';
    inspectorTitleEl.appendChild(el('span', '', tr.kind || tr.category || 'trace'));
    if (isErrorStatus(tr.status)) {
      inspectorTitleEl.appendChild(el('span', 'trace-status-error', tr.status));
    } else if (tr.status === 'approved') {
      inspectorTitleEl.appendChild(el('span', 'trace-status-ok', tr.status));
    } else {
      inspectorTitleEl.appendChild(el('span', 'kv-key', tr.status || 'ok'));
    }

    inspectorBodyEl.textContent = '';
    inspectorBodyEl.appendChild(el('h3', 'inspector-summary', tr.summary || tr.tool || 'trace'));

    var kv = el('div', 'kv-grid');
    var rows = [
      ['Source', tr.source],
      ['Tool', tr.tool],
      ['Category', tr.category],
      ['Status', tr.status],
      ['Exit code', tr.exitCode !== undefined && tr.exitCode !== null ? String(tr.exitCode) : ''],
      ['Duration', formatDuration(tr.durationMs)],
      ['Time', formatFullTime(parseTimestampMs(tr.timestamp))],
      ['Directory', tr.cwd]
    ];
    for (var i = 0; i < rows.length; i++) {
      if (!rows[i][1]) continue;
      kv.appendChild(el('span', 'kv-key', rows[i][0]));
      kv.appendChild(el('span', 'kv-val', rows[i][1]));
    }
    inspectorBodyEl.appendChild(kv);

    if (tr.links && tr.links.length > 0) {
      var lBlock = el('div', 'inspector-block');
      lBlock.appendChild(el('h4', 'section-title', 'Links'));
      var lList = el('div', 'inspector-links');
      for (var j = 0; j < tr.links.length; j++) {
        var ln = tr.links[j];
        var lRow = el('div', 'inspector-link-row');
        lRow.appendChild(el('span', 'effect-kind', ln.kind || 'url'));
        var a = el('a', '', ln.label ? ln.label + ' (' + ln.url + ')' : ln.url);
        a.href = ln.url;
        a.target = '_blank';
        a.rel = 'noopener noreferrer';
        lRow.appendChild(a);
        lList.appendChild(lRow);
      }
      lBlock.appendChild(lList);
      inspectorBodyEl.appendChild(lBlock);
    }

    if (tr.command) {
      var cBlock = el('div', 'inspector-block');
      var cHead = el('div', 'inspector-block-head');
      cHead.appendChild(el('h4', 'section-title', 'Command'));
      var copyBtn = el('button', 'btn-ghost', 'Copy');
      copyBtn.type = 'button';
      copyBtn.addEventListener('click', function () {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(tr.command).then(function () {
            copyBtn.textContent = 'Copied';
            setTimeout(function () { copyBtn.textContent = 'Copy'; }, 1500);
          }).catch(function () {});
        }
      });
      cHead.appendChild(copyBtn);
      cBlock.appendChild(cHead);
      cBlock.appendChild(el('pre', 'code-block', tr.command));
      inspectorBodyEl.appendChild(cBlock);
    }

    if (tr.output) {
      var oBlock = el('div', 'inspector-block');
      oBlock.appendChild(el('h4', 'section-title', 'Output'));
      oBlock.appendChild(el('pre', 'code-block output-block', tr.output));
      inspectorBodyEl.appendChild(oBlock);
    }
  }

  function upsertEvent(ev) {
    for (var i = 0; i < state.events.length; i++) {
      if (state.events[i].seq === ev.seq) {
        state.events[i] = ev;
        return;
      }
    }
    state.events.push(ev);
  }

  function upsertTrace(tr) {
    for (var i = 0; i < state.traces.length; i++) {
      if (state.traces[i].seq === tr.seq) {
        state.traces[i] = tr;
        return;
      }
    }
    state.traces.push(tr);
  }

  function fetchInitialState() {
    fetch('/api/state', { cache: 'no-store' })
      .then(function (r) { return r.json(); })
      .then(function (data) {
        state.loaded = true;
        state.live = Boolean(data.live);
        state.connected = Boolean(data.connected);
        state.botUser = data.botUser || '';
        state.events = Array.isArray(data.events) ? data.events : [];
        state.traces = Array.isArray(data.traces) ? data.traces : [];
        renderAll();
      })
      .catch(function () {
        state.loaded = true;
        state.live = false;
        renderAll();
      });
  }

  function connectStream() {
    if (typeof EventSource === 'undefined') return;
    if (state.sse) state.sse.close();
    var es = new EventSource('/api/stream');
    state.sse = es;

    es.addEventListener('status', function (e) {
      try {
        var st = JSON.parse(e.data);
        state.live = Boolean(st.live);
        if (typeof st.connected === 'boolean') state.connected = st.connected;
        if (typeof st.botUser === 'string') state.botUser = st.botUser;
        renderStatus();
      } catch (err) {}
    });

    es.addEventListener('event', function (e) {
      try {
        var ev = JSON.parse(e.data);
        upsertEvent(ev);
        renderAll();
      } catch (err) {}
    });

    es.addEventListener('trace', function (e) {
      try {
        var tr = JSON.parse(e.data);
        upsertTrace(tr);
        renderAll();
      } catch (err) {}
    });
  }

  function bindResizer(handle, getStart, onDrag) {
    handle.addEventListener('pointerdown', function (e) {
      e.preventDefault();
      handle.classList.add('dragging');
      handle.setPointerCapture(e.pointerId);
      var startX = e.clientX;
      var initial = getStart();

      function onMove(ev) {
        onDrag(initial, ev.clientX - startX);
      }

      function onUp() {
        handle.classList.remove('dragging');
        handle.removeEventListener('pointermove', onMove);
        handle.removeEventListener('pointerup', onUp);
        handle.removeEventListener('pointercancel', onUp);
        savePrefs();
      }

      handle.addEventListener('pointermove', onMove);
      handle.addEventListener('pointerup', onUp);
      handle.addEventListener('pointercancel', onUp);
    });
    handle.addEventListener('keydown', function (e) {
      if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
      e.preventDefault();
      var step = e.shiftKey ? 48 : 16;
      onDrag(getStart(), e.key === 'ArrowRight' ? step : -step);
      savePrefs();
    });
  }

  sidebarToggle.addEventListener('click', function () {
    if (isMobile()) {
      if (isMobileDrawerOpen()) {
        closeMobileDrawer(false);
      } else {
        openMobileDrawer();
      }
      return;
    }
    prefs.sidebarCollapsed = !prefs.sidebarCollapsed;
    applyPrefs();
    savePrefs();
  });

  mobileScrim.addEventListener('click', function () {
    closeMobileDrawer(true);
  });

  displayToggle.addEventListener('click', function (e) {
    e.stopPropagation();
    if (displayPopover.hidden) {
      openDisplayPopover();
    } else {
      closeDisplayPopover(false);
    }
  });

  displayPopover.addEventListener('click', function (e) {
    var btn = e.target.closest('.seg-btn');
    if (!btn) return;
    var key = btn.getAttribute('data-pref');
    var val = btn.getAttribute('data-val');
    prefs[key] = val;
    applyPrefs();
    savePrefs();
  });

  fontDec.addEventListener('click', function () {
    prefs.fontSize = clamp(prefs.fontSize - 1, 14, 20);
    applyPrefs();
    savePrefs();
  });

  fontInc.addEventListener('click', function () {
    prefs.fontSize = clamp(prefs.fontSize + 1, 14, 20);
    applyPrefs();
    savePrefs();
  });

  document.addEventListener('click', function (e) {
    if (!displayPopover.hidden && !displayPopover.contains(e.target) && e.target !== displayToggle) {
      closeDisplayPopover(false);
    }
  });

  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    if (!displayPopover.hidden) {
      e.preventDefault();
      e.stopPropagation();
      closeDisplayPopover(true);
      return;
    }
    if (isMobileDrawerOpen()) {
      e.preventDefault();
      e.stopPropagation();
      closeMobileDrawer(true);
      return;
    }
    if (state.selectedTraceSeq != null) {
      e.preventDefault();
      e.stopPropagation();
      closeInspector(true);
    }
  });

  searchInput.addEventListener('input', function () {
    state.search = searchInput.value;
    renderAll();
  });

  inspectorExpandBtn.addEventListener('click', function () {
    state.inspectorFull = !state.inspectorFull;
    renderInspector();
  });

  inspectorCloseBtn.addEventListener('click', function () {
    closeInspector(true);
  });

  window.addEventListener('resize', function () {
    if (!isMobile() && isMobileDrawerOpen()) {
      closeMobileDrawer(false);
    }
    syncSidebarAria();
  });

  bindResizer(sidebarResizer, function () {
    return prefs.sidebarWidth;
  }, function (initial, dx) {
    prefs.sidebarWidth = clamp(Math.round(initial + dx), 220, 480);
    root.style.setProperty('--sidebar-width', prefs.sidebarWidth + 'px');
  });

  bindResizer(inspectorResizer, function () {
    return prefs.inspectorWidth;
  }, function (initial, dx) {
    prefs.inspectorWidth = clamp(Math.round(initial - dx), 300, 720);
    root.style.setProperty('--inspector-width', prefs.inspectorWidth + 'px');
  });

  applyPrefs();
  fetchInitialState();
  connectStream();
})();
