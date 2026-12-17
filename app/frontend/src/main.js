const api = window.go.main.App;
const $ = (sel, root = document) => root.querySelector(sel);
const HOME = '/root';
const WORKSPACE = '/root/workspace';

const hostPlatformReady = (async () => {
  try {
    const info = await window.runtime?.Environment?.();
    if (info?.platform) return info.platform;
  } catch (_) { /* 浏览器预览等非 Wails 环境走 UA 兜底 */ }
  const ua = navigator.userAgent || '';
  if (/Windows/i.test(ua)) return 'windows';
  if (/Mac OS X|Macintosh/i.test(ua)) return 'darwin';
  return 'linux';
})();
let hostPlatform = '';
hostPlatformReady.then((p) => {
  hostPlatform = p;
  document.documentElement.dataset.platform = p;
  applyPlatformUI();
});

let panes = [];
// 页签 = 一组 pane（split 树）。root 为 {k:'leaf',id,el} 或 {k:'split',dir,ratio,el,a,b,parent,slot}
let groups = [];
let activeId = null;    // 当前聚焦的 pane id
let activeGid = null;   // 当前页签（group）id
let seq = 0;
let gseq = 0;
let currentDir = WORKSPACE;
let selectedPath = null;
let treeRows = [];
let rawFeedOpen = false;
let fsRefreshTimer = null;
let treeRequestGeneration = 0;
const pendingOpens = new Map();
let attachNonceSeq = 0;
const fileTombstones = new Map();
let fileMutationSeq = 0;
let sbWidth = Number(localStorage.getItem('pwnbox.sbWidth') || 196);

const statusEl = $('#stState');
let baseStatus = '就绪';
const stack = $('#stack');
const tabs = $('#tabs');
const treeEl = $('#fileTree');
const ctxMenu = $('#ctxMenu');
const tabMenu = $('#tabMenu');

function setStatus(text, kind = '', sticky = false) {
  if (sticky) baseStatus = text;
  statusEl.textContent = text;
  statusEl.dataset.kind = kind;
  statusEl.parentElement.dataset.kind = kind;
}

function toast(text, kind = '') {
  setStatus(text, kind);
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => setStatus(baseStatus, 'ok'), 2600);
}

// 应用内确认弹窗，替代 WebView2 原生 confirm（原生框不跟主题）。
// danger=true 时确定键为实心红，且默认焦点落在「取消」上，防误触回车。
// 所有请求共享一个可见实例；并发调用只排队，不会共同响应同一次点击。
const confirmQueue = [];
let confirmActive = null;
let confirmPumpTimer = null;

function askConfirm(options = {}) {
  const returnFocus = confirmActive?.returnFocus
    || confirmQueue[0]?.returnFocus
    || document.activeElement;
  return new Promise((resolve) => {
    confirmQueue.push({ options, resolve, returnFocus });
    if (!confirmActive && confirmPumpTimer === null) showNextConfirm();
  });
}

function showNextConfirm() {
  confirmPumpTimer = null;
  if (confirmActive || !confirmQueue.length) return;

  const entry = confirmQueue.shift();
  const {
    title = '确认操作', message = '', detail = '', okText = '确定', cancelText = '取消', danger = false,
  } = entry.options;
  const layer = $('#modalLayer');
  const okBtn = $('#modalOk');
  const cancelBtn = $('#modalCancel');
  const detailEl = $('#modalDetail');
  confirmActive = entry;

  $('#modalTitle').textContent = title;
  $('#modalMsg').textContent = message;
  $('#modalDot').classList.toggle('danger', danger);
  detailEl.textContent = detail;
  detailEl.hidden = !detail;
  okBtn.textContent = okText;
  cancelBtn.textContent = cancelText;
  okBtn.classList.toggle('solid-danger', danger);
  okBtn.classList.toggle('primary', !danger);

  let done = false;
  const finish = (value) => {
    if (done) return;
    done = true;
    okBtn.removeEventListener('click', onOk);
    cancelBtn.removeEventListener('click', onCancel);
    layer.removeEventListener('click', onBackdrop);
    document.removeEventListener('keydown', onKey, true);
    layer.hidden = true;
    if (confirmActive === entry) confirmActive = null;
    entry.resolve(value);

    if (confirmQueue.length) {
      // 让当前 click/keydown 完整结束后再挂下一组 listener，避免同一次点击
      // 继续落到刚显示的下一个确认框。
      confirmPumpTimer = setTimeout(showNextConfirm, 0);
    } else if (entry.returnFocus?.isConnected && entry.returnFocus.focus) {
      entry.returnFocus.focus();
    }
  };
  const onOk = () => finish(true);
  const onCancel = () => finish(false);
  const onBackdrop = (e) => { if (e.target === layer) finish(false); };
  // 捕获阶段拦 Esc/Tab：弹窗打开时键盘和焦点必须留在弹窗内，不能漏给 xterm
  const onKey = (e) => {
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); finish(false); return; }
    if (e.key !== 'Tab') return;
    e.preventDefault();
    const order = [cancelBtn, okBtn];
    const i = order.indexOf(document.activeElement);
    const step = e.shiftKey ? -1 : 1;
    order[(i + step + order.length) % order.length].focus();
  };

  layer.hidden = false;
  okBtn.addEventListener('click', onOk);
  cancelBtn.addEventListener('click', onCancel);
  layer.addEventListener('click', onBackdrop);
  document.addEventListener('keydown', onKey, true);
  (danger ? cancelBtn : okBtn).focus();
}

// 状态栏只反映「当前聚焦 pane」的连接状态：关栏/拆浮窗产生的会话事件不再污染它，
// 切页签或重连成功时会自动复位。
function syncConnStatus() {
  const p = activePane();
  if (!p) { setStatus(baseStatus, 'ok'); return; }
  if (p.type !== 'term') { setStatus('就绪', 'ok', true); return; }
  if (p.conn === 'dead') setStatus('终端已断开 · 可新建终端', 'error');
  else if (p.conn === 'down') setStatus('终端连接中断', 'error');
  else if (p.conn === 'connecting') setStatus('终端连接中…', 'busy');
  else setStatus('已连接', 'ok', true);
}

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

// 以下三个是客户机（Linux 容器）内路径，固定用 POSIX 语义；宿主路径用 joinHostPath。
function joinPath(dir, name) {
  if (!name) return dir;
  if (name.startsWith('/')) return name;
  const base = String(dir || '').replace(/\/+$/, '');
  return (base || '') + '/' + name;
}

function baseName(p) {
  const parts = String(p || '').split('/').filter(Boolean);
  return parts[parts.length - 1] || '/';
}

function dirName(p) {
  const s = String(p || '').replace(/\/+$/, '');
  const i = s.lastIndexOf('/');
  return i <= 0 ? '/' : s.slice(0, i);
}

function pathWithin(path, root) {
  const p = String(path || '');
  const r = String(root || '').replace(/\/+$/, '') || '/';
  return r === '/' ? p.startsWith('/') : p === r || p.startsWith(r + '/');
}

function remapPath(path, oldRoot, newRoot) {
  const value = String(path || '');
  const oldValue = String(oldRoot || '').replace(/\/+$/, '') || '/';
  const newValue = String(newRoot || '').replace(/\/+$/, '') || '/';
  if (!pathWithin(value, oldValue)) return value;
  if (oldValue === '/') {
    if (newValue === '/') return value;
    return value === '/' ? newValue : newValue + value;
  }
  const suffix = value.slice(oldValue.length);
  return newValue === '/' ? (suffix || '/') : newValue + suffix;
}

function tombstoneForPath(path) {
  for (const [root, token] of fileTombstones) {
    if (pathWithin(path, root)) return { root, token };
  }
  return null;
}

function isPathTombstoned(path) {
  return Boolean(tombstoneForPath(path));
}

function clearPathTombstone(path) {
  for (const root of fileTombstones.keys()) {
    if (pathWithin(path, root) || pathWithin(root, path)) fileTombstones.delete(root);
  }
}

const ICON_MAP = {
  py: 'Py', pyc: 'Py', sh: 'Sh', bash: 'Sh', zsh: 'Sh',
  c: 'C', h: 'H', cpp: 'C+', cc: 'C+', hpp: 'H+',
  so: 'so', gdb: 'G', bin: 'B', elf: 'E', out: 'E',
  txt: 'T', md: 'M', json: 'J', yml: 'Y', yaml: 'Y', toml: 'T', ini: 'T',
  zip: 'Z', tar: 'Z', gz: 'Z', xz: 'Z', '7z': 'Z',
  png: 'I', jpg: 'I', jpeg: 'I', gif: 'I', bmp: 'I', webp: 'I',
  db: 'D', sqlite: 'D', lock: 'L', log: 'L', pem: 'K', key: 'K',
};

function extOf(name) {
  const i = name.lastIndexOf('.');
  return i > 0 ? name.slice(i + 1).toLowerCase() : '';
}

function iconOf(name, kind) {
  if (kind === 'dir') return '▸';
  const ext = extOf(name);
  if (ICON_MAP[ext]) return ICON_MAP[ext];
  if (name.startsWith('.')) return '⚙';
  return '▢';
}

const ICON_CLASS_TOKEN = /^[a-z0-9][a-z0-9_-]{0,31}$/i;
function iconCls(name, kind) {
  if (kind === 'dir') return 'dir';
  const ext = extOf(String(name || ''));
  // 扩展名来自文件名，不能未经约束直接拼进 class 属性。
  return ICON_CLASS_TOKEN.test(ext) ? `ext-${ext.toLowerCase()}` : 'file';
}

function langOf(path) {
  const ext = path.split('.').pop().toLowerCase();
  if (ext === 'py') return 'Python';
  if (ext === 'sh') return 'Shell';
  if (ext === 'c' || ext === 'h') return 'C';
  return 'Plain Text';
}

/* ---------- panes ---------- */

function paneById(id) { return panes.find((p) => p.id === id); }
function activePane() { return paneById(activeId); }
function groupById(gid) { return groups.find((g) => g.id === gid); }
function activeGroup() { return groupById(activeGid); }

function ensureGroupMembers(g) {
  if (!g) return [];
  if (!(g.paneIds instanceof Set)) {
    g.paneIds = new Set(panes.filter((p) => p.gid === g.id).map((p) => p.id));
  } else {
    for (const id of g.paneIds) {
      const p = paneById(id);
      if (!p || p.gid !== g.id) g.paneIds.delete(id);
    }
  }
  for (const p of panes) if (p.gid === g.id) g.paneIds.add(p.id);
  return [...g.paneIds].map(paneById).filter((p) => p && p.gid === g.id && !p.closing);
}

function groupPaneIds(g) {
  return ensureGroupMembers(g).map((p) => p.id);
}

// 在 group 的 split 树里定位叶子，返回 {node, parent, slot}
function findLeaf(g, pid) {
  const walk = (node, parent, slot) => {
    if (!node) return null;
    if (node.k === 'leaf') return node.id === pid ? { node, parent, slot } : null;
    return walk(node.a, node, 'a') || walk(node.b, node, 'b');
  };
  return walk(g.root, null, null);
}

function firstLeaf(node) {
  if (!node) return null;
  return node.k === 'leaf' ? node : (firstLeaf(node.a) || firstLeaf(node.b));
}

// 叶子节点在 DOM 里的落点：父 split 的 cell，或 group 容器本身
function leafHolder(g, parent, slot) {
  if (!parent) return g.el;
  const cell = parent.el.querySelector(slot === 'a' ? '.cell.a' : '.cell.b');
  return cell || parent.el;
}

function makeSplitEl(dir) {
  const el = document.createElement('div');
  el.className = `split ${dir}`;
  el.innerHTML = '<div class="cell a"></div><div class="splitter"></div><div class="cell b"></div>';
  return el;
}

function applyRatio(S) {
  const a = S.el.querySelector('.cell.a');
  const b = S.el.querySelector('.cell.b');
  if (!a || !b) return;
  a.style.flex = `${S.ratio} 1 0`;
  b.style.flex = `${1 - S.ratio} 1 0`;
}

function fitSubtree(node, refresh = false) {
  if (!node) return;
  if (node.k === 'leaf') {
    const p = paneById(node.id);
    if (p && p.term) {
      fitTerm(p.term, p.el);
      if (refresh) p.term.refresh(0, p.term.rows - 1);
    }
    return;
  }
  fitSubtree(node.a, refresh);
  fitSubtree(node.b, refresh);
}

function bindSplitter(S) {
  const sp = S.el.querySelector('.splitter');
  if (!sp) return;
  sp.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    e.stopPropagation();
    sp.setPointerCapture(e.pointerId);
    const box = S.el.getBoundingClientRect();
    const horiz = S.dir === 'h';
    const total = horiz ? box.width : box.height;
    if (total < 40) return;
    const move = (ev) => {
      const pos = horiz ? ev.clientX - box.left : ev.clientY - box.top;
      S.ratio = Math.min(0.88, Math.max(0.12, pos / total));
      applyRatio(S);
      fitSubtree(S);
    };
    const up = () => {
      sp.removeEventListener('pointermove', move);
      sp.removeEventListener('pointerup', up);
      fitSubtree(S, true);
    };
    sp.addEventListener('pointermove', move);
    sp.addEventListener('pointerup', up);
  });
}

// 把 newLeaf 作为 node 的兄弟插成一层 split
function insertSplit(g, node, parent, slot, newLeaf, dir) {
  const S = { k: 'split', dir, ratio: 0.5, el: makeSplitEl(dir), a: node, b: newLeaf, parent, slot };
  node.parent = S; node.slot = 'a';
  newLeaf.parent = S; newLeaf.slot = 'b';
  leafHolder(g, parent, slot).appendChild(S.el);
  S.el.querySelector('.cell.a').appendChild(node.el);
  S.el.querySelector('.cell.b').appendChild(newLeaf.el);
  applyRatio(S);
  bindSplitter(S);
  if (parent) { if (slot === 'a') parent.a = S; else parent.b = S; }
  else g.root = S;
  return S;
}

function renameTab(p, label) {
  if (label.querySelector('input')) return;
  const old = p.title;
  const input = document.createElement('input');
  input.className = 'tab-rename';
  input.value = old;
  label.textContent = '';
  label.appendChild(input);
  input.focus();
  input.select();
  let done = false;
  const finish = (save) => {
    if (done) return;
    done = true;
    const v = input.value.trim();
    if (save && v) { p.title = v; label.textContent = v; }
    else label.textContent = old;
  };
  input.addEventListener('keydown', (e) => {
    e.stopPropagation();
    if (e.key === 'Enter') finish(true);
    else if (e.key === 'Escape') finish(false);
  });
  input.addEventListener('blur', () => finish(true));
  input.addEventListener('click', (e) => e.stopPropagation());
  input.addEventListener('dblclick', (e) => e.stopPropagation());
}

function renderTabs() {
  tabs.querySelectorAll('.tab').forEach((el) => el.remove());
  for (const g of groups) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'tab' + (g.id === activeGid ? ' active' : '');
    btn.dataset.id = g.id;
    const leafs = countLeafs(g.root);
    const memberCount = ensureGroupMembers(g).length;
    const icon = leafs > 1 || memberCount > 1 ? '▥' : '▤';
    const label = document.createElement('span');
    label.className = 'tab-title';
    label.textContent = g.title;
    label.title = leafs > 1 ? '双击重命名 · 本页签已分屏' : '双击重命名';
    label.addEventListener('dblclick', (e) => { e.stopPropagation(); renameTab(g, label); });
    btn.innerHTML = `<span>${icon}</span>`;
    btn.appendChild(label);
    btn.addEventListener('click', () => {
      const last = g.activeId && paneById(g.activeId) ? g.activeId : (firstLeaf(g.root)?.id || '');
      if (last) { activate(last); return; }
      // 整组都被拆成浮窗时，页签负责把浮窗唤到最前
      const dwin = panes.find((x) => x.gid === g.id && x.detached && x.floatWin);
      if (dwin) {
        dwin.floatWin.style.zIndex = String(++floatSeq + 40);
        dwin.floatWin.focus();
      }
    });
    btn.addEventListener('contextmenu', (e) => { e.preventDefault(); showTabCtx(e.clientX, e.clientY, g); });
    tabs.insertBefore(btn, $('#addTab'));
  }
  $('#stTerms').textContent = String(panes.filter((p) => p.type !== 'editor').length);
}

function countLeafs(node) {
  if (!node) return 0;
  return node.k === 'leaf' ? 1 : countLeafs(node.a) + countLeafs(node.b);
}

function activate(id) {
  activeId = id;
  const p = paneById(id);
  if (p) {
    activeGid = p.gid;
    const g = groupById(p.gid);
    if (g) g.activeId = id;
    // 页签级显隐：同一页签内的 pane 因为分屏要全部可见，不再靠 .active 控制 display
    for (const x of groups) x.el.classList.toggle('active', x.id === p.gid);
    for (const q of panes) q.el.classList.toggle('focus', q.id === id);
  }
  renderTabs();
  if (p) {
    if (p.cwd) {
      currentDir = p.cwd;
      $('#toolCwd').textContent = currentDir;
      if (p.pathEl) { p.pathEl.textContent = currentDir; p.pathEl.title = currentDir; }
    }
    const g = groupById(p.gid);
    if (g) {
      for (const q of panes.filter((x) => x.gid === g.id)) {
        if (q.term) fitTerm(q.term, q.el);
      }
    }
    if (p.term) {
      setTimeout(() => fitTerm(p.term, p.el), 20);
      // 字体/布局稳定后再校一次，避免首次打开时按默认 80 列渲染
      setTimeout(() => fitTerm(p.term, p.el), 180);
    }
    // 浮窗 div 本身不可聚焦，焦点要落在终端/编辑器上；同时把浮窗提到最前
    if (p.floatWin) {
      p.floatWin.style.zIndex = String(++floatSeq + 40);
      p.floatWin.focus();
    }
    if (p.term) {
      // 预输入打开时焦点留在面板；焦点已在 pane 内（例如点击 textarea / 面板按钮）则不打扰光标位置
      if (p.preOpen) { if (!p.el.contains(document.activeElement)) focusPreInput(p); }
      else p.term.focus();
    }
    else if (p.textarea) p.textarea.focus();
    if (p.type === 'term') syncConnStatus();
  }
}

function paneHeader(p, meta = '') {
  return `<div class="pane-head">
    ${meta}
    <span class="pane-tools"><button class="pane-pre-btn" data-act="preinput" type="button" title="预输入：多行编辑后推送（Enter 推送 · Shift+Enter 换行 · Esc 收起）"><i class="pre-dot"></i>预输入</button><button data-act="splitH" title="左右分屏 Ctrl+Shift+D">▤</button><button data-act="splitV" title="上下分屏 Ctrl+Shift+E">▥</button><button data-act="detach" title="拆出独立窗口">⧉</button><button data-act="close" title="关闭">×</button></span>
  </div>`;
}

function bindPaneTools(p) {
  p.el.querySelectorAll('[data-act]').forEach((btn) => {
    btn.addEventListener('click', (e) => {
      e.stopPropagation();
      const act = btn.dataset.act;
      if (act === 'close') { confirmDirtyClose(p).then((ok) => { if (ok) closePane(p.id); }); }
      else if (act === 'splitH') splitPane(p, 'h');
      else if (act === 'splitV') splitPane(p, 'v');
      else if (act === 'preinput') { activate(p.id); togglePreInput(p); }
      else p.detached ? p.floatWin.focus() : detachPane(p);
    });
  });
  p.el.addEventListener('mousedown', () => activate(p.id));
}

function terminalLive(p, generation = p?.attachGeneration) {
  return Boolean(p && !p.closing && paneById(p.id) === p && p.term && p.attachGeneration === generation);
}

function terminalWrite(p, text) {
  if (p?.term && !p.closing) p.term.write(text);
}

function newAttachNonce(p, generation) {
  attachNonceSeq += 1;
  return `${p.id}:${generation}:${Date.now()}:${attachNonceSeq}`;
}

function eventNonce(msg) {
  return String(msg?.nonce || msg?.generation || '');
}

function terminalEventScope(p, msg) {
  if (!p) return { stale: true };
  const nonce = eventNonce(msg);
  const inFlight = p.attachInFlightAttempt;
  if (nonce) {
    if (inFlight && nonce === inFlight.nonce) return { current: true, attempt: inFlight, nonce };
    if (p.activeNonce && nonce === p.activeNonce) return { current: true, attempt: null, nonce };
    return { stale: true, nonce };
  }
  // 旧后端没有 nonce 时，attach 期间的事件无法判定来源，记录到当前
  // attempt，resolve 时不会再无条件把连接标为 up。
  const attempt = inFlight || (p.attachQueueDepth ? p.attachAttempt : null);
  return { current: true, attempt, ambiguous: Boolean(attempt), nonce: '' };
}

function recordAttachEvent(p, msg, type) {
  const scope = terminalEventScope(p, msg);
  if (!scope.current || !scope.attempt) return scope;
  if (type === 'closed') {
    scope.attempt.closedDuringAttach = true;
    scope.attempt.result = 'closed-during-attach';
    p.closedDuringAttach = true;
  } else if (type === 'error') {
    scope.attempt.errorDuringAttach = true;
    if (!scope.attempt.closedDuringAttach) scope.attempt.result = 'error-during-attach';
    p.errorDuringAttach = true;
  }
  return scope;
}

async function sendPendingStartup(p, generation, nonce) {
  const command = p?.pendingStartup;
  if (!command || !terminalLive(p, generation) || p.activeNonce !== nonce || p.conn !== 'up') return false;
  try {
    await api.TerminalInput(p.id, command);
    // 只有最新 attach 仍是当前 session 时才清除；否则留给下一次 attach。
    if (p.pendingStartup === command && terminalLive(p, generation) && p.activeNonce === nonce) {
      p.pendingStartup = '';
      p.startup = '';
    }
    return true;
  } catch (error) {
    if (terminalLive(p, generation)) {
      terminalWrite(p, `\r\n\x1b[31m启动命令发送失败: ${error?.message || error}\x1b[0m\r\n`);
    }
    return false;
  }
}

function schedulePendingStartup(p, generation, nonce) {
  clearTimeout(p.startupTimer);
  p.startupTimer = null;
  if (!p.pendingStartup) return;
  p.startupTimer = setTimeout(() => {
    p.startupTimer = null;
    sendPendingStartup(p, generation, nonce);
  }, 350);
}

function queueTerminalAttach(p, cwd, { startup = '', reason = 'initial' } = {}) {
  if (!p || p.closing) return Promise.resolve({ ok: false, stale: true, result: 'stale', generation: p?.attachGeneration || 0 });
  if (startup) p.pendingStartup = startup;
  clearTimeout(p.startupTimer);
  p.startupTimer = null;

  const generation = (p.attachGeneration || 0) + 1;
  const nonce = newAttachNonce(p, generation);
  const attempt = {
    generation,
    nonce,
    reason,
    result: 'pending',
    closedDuringAttach: false,
    errorDuringAttach: false,
  };
  p.attachGeneration = generation;
  p.conn = 'connecting';
  p.attachAttempt = attempt;
  p.closedDuringAttach = false;
  p.errorDuringAttach = false;
  p.attachResult = attempt;
  p.attachQueueDepth = (p.attachQueueDepth || 0) + 1;

  const run = (p.attachChain || Promise.resolve()).catch(() => {}).then(async () => {
    try {
      if (!terminalLive(p, generation)) {
        attempt.result = 'stale';
        return { ok: false, stale: true, result: attempt.result, generation, nonce };
      }
      p.attachInFlight = true;
      p.attachInFlightAttempt = attempt;
      try {
        if (typeof api.AttachTerminalWithNonce === 'function') {
          await api.AttachTerminalWithNonce(p.id, cwd, nonce);
        } else {
          await api.AttachTerminal(p.id, cwd);
        }
      } catch (error) {
        attempt.result = attempt.closedDuringAttach
          ? 'closed-during-attach'
          : attempt.errorDuringAttach ? 'error-during-attach' : 'error';
        const current = terminalLive(p, generation);
        if (current) {
          p.conn = 'down';
          if (p.id === activeId) syncConnStatus();
          if (reason === 'initial') terminalWrite(p, `\r\n\x1b[31m连接失败: ${error?.message || error}\x1b[0m\r\n`);
          else if (reason === 'reconnect') terminalWrite(p, `\x1b[31m[重连失败: ${error?.message || error}]\x1b[0m\r\n`);
        }
        return {
          ok: false, stale: !current, result: attempt.result, error, generation, nonce,
          closedDuringAttach: attempt.closedDuringAttach,
          errorDuringAttach: attempt.errorDuringAttach,
        };
      }

      if (!terminalLive(p, generation)) {
        attempt.result = 'stale';
        // 串行队列保证这里关闭的是当前这条晚到 session，不会误关下一代 attach。
        await api.TerminalClose(p.id).catch(() => {});
        if (p.activeNonce === nonce) p.activeNonce = null;
        return { ok: false, stale: true, result: attempt.result, generation, nonce };
      }
      if (attempt.closedDuringAttach || attempt.errorDuringAttach) {
        attempt.result = attempt.closedDuringAttach ? 'closed-during-attach' : 'error-during-attach';
        p.conn = 'down';
        p.activeNonce = null;
        if (p.id === activeId) syncConnStatus();
        terminalWrite(p, `\x1b[31m[attach 期间连接已${attempt.closedDuringAttach ? '关闭' : '报错'}，未标记为已连接]\x1b[0m\r\n`);
        await api.TerminalClose(p.id).catch(() => {});
        return {
          ok: false, stale: false, result: attempt.result, generation, nonce,
          closedDuringAttach: attempt.closedDuringAttach,
          errorDuringAttach: attempt.errorDuringAttach,
        };
      }

      attempt.result = 'up';
      p.activeNonce = nonce;
      p.hasAttached = true;
      p.conn = 'up';
      if (p.id === activeId) syncConnStatus();
      schedulePendingStartup(p, generation, nonce);
      return { ok: true, stale: false, result: attempt.result, generation, nonce };
    } finally {
      if (p.attachInFlightAttempt === attempt) {
        p.attachInFlight = false;
        p.attachInFlightAttempt = null;
      }
      p.attachQueueDepth = Math.max(0, (p.attachQueueDepth || 1) - 1);
    }
  });
  p.attachChain = run.catch((error) => {
    attempt.result = 'error';
    return { ok: false, stale: true, result: attempt.result, error, generation, nonce };
  });
  return p.attachChain;
}

// ---------- 终端剪贴板 ----------
// 内嵌 WebView 里 navigator.clipboard.readText() 不可靠：macOS/Linux 的 wails:// 不是安全上下文
// （navigator.clipboard 为 undefined），Windows 的 http://wails.localhost 申请 clipboard-read 权限
// 也会被拒；Wails 未注册权限处理。统一改走注入的 window.runtime.ClipboardGetText/SetText（原生剪贴板），
// 只有脱离 Wails 的浏览器预览才退回 navigator.clipboard。
async function clipReadText() {
  if (window.runtime?.ClipboardGetText) return await window.runtime.ClipboardGetText();
  if (navigator.clipboard?.readText) return await navigator.clipboard.readText();
  throw new Error('当前环境不支持读取剪贴板');
}

async function clipWriteText(text) {
  if (window.runtime?.ClipboardSetText) { await window.runtime.ClipboardSetText(text); return; }
  if (navigator.clipboard?.writeText) { await navigator.clipboard.writeText(text); return; }
  throw new Error('当前环境不支持写入剪贴板');
}

// 后端 writeFrame 单帧上限 1MB（app/app.go），超大粘贴分片写入。
const PASTE_FRAME_CHUNK = 64 * 1024;

// ---------- 终端输入增强：粘贴分流 / 多行粘贴确认 / 预输入 ----------
// 边界：终端本体保持原生 PTY 直通（xterm 按键 → onData → TerminalInput 不变，不做本地行缓冲）。
// 这里只在「写入 PTY 之前」加一层编辑与确认：
//   · 单行粘贴 → term.paste() 直接入行（不自动执行，原生键盘交互照旧）
//   · 多行粘贴 → 粘贴确认弹窗（可编辑 / 逐条预览 / 高危标注；出口：填入预输入 或 粘贴并执行）
//   · 预输入面板 → 独立 textarea（不占用 xterm）；Enter 推送时一次性写入 PTY 并补回车执行
const PRE_HISTORY_MAX = 50;
const preHistory = [];
let preHistCursor = -1;
const pasteCtx = { paneId: null };

function normalizeText(text) {
  return String(text == null ? '' : text).replace(/\r\n?/g, '\n');
}

function cmdLinesOf(text) {
  return normalizeText(text).split('\n').map((l) => l.trim()).filter((l) => l && !l.startsWith('#'));
}

function insertAtCursor(el, text) {
  const v = el.value;
  if (typeof el.selectionStart === 'number') {
    const s = v.slice(0, el.selectionStart);
    const e = v.slice(el.selectionEnd);
    el.value = s + text + e;
    const pos = s.length + text.length;
    try { el.setSelectionRange(pos, pos); } catch (_) { /* ignore */ }
  } else {
    el.value = v + text;
  }
}

// 危险命令分类：只用于粘贴确认弹窗里的提示，不拦截、不改写、不执行任何内容。
const DANGER_RM_TARGETS = ['/', '/*', '~', '~/', '~/*', '$HOME', '/root', '/home', '/etc', '/usr', '/var', '/bin', '/sbin', '/boot', '/lib', '/opt', '/dev', '*'];
function isDangerRm(c) {
  const m = c.match(/\brm\s+([^;&|]+)/);
  if (!m) return false;
  const toks = m[1].trim().split(/\s+/);
  const flags = toks.filter((t) => t.charAt(0) === '-');
  if (!flags.some((f) => f === '--recursive' || /^-[a-zA-Z]*[rR]/.test(f))) return false;
  return toks.filter((t) => t.charAt(0) !== '-').some((t) => DANGER_RM_TARGETS.includes(t) || t.includes('/*'));
}
const PASTE_DANGER_RULES = [
  (c) => /\bmkfs(\.[a-z0-9]+)?\b/i.test(c),
  (c) => /\bdd\b[^;&|]*\bof=\/dev\//i.test(c),
  (c) => /(?:^|[^0-9])>\s*\/dev\/(?:sd|nvme|hd|vd|mmcblk)/i.test(c),
  (c) => /\bchmod\s+(?:-\w+\s+)*777\s+\/(?:\s|$)/.test(c),
  (c) => /:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:/.test(c),
  isDangerRm,
];
const PASTE_WARN_RULES = [
  (c) => /\brm\s+/.test(c),
  (c) => /\b(curl|wget)\b[^|;]*\|\s*(?:sudo\s+)?(?:ba|z|da)?sh\b/i.test(c),
  (c) => /\b(chmod|chown)\b[^;&|]*\s-R\b/.test(c),
  (c) => /\b(shutdown|reboot|halt|poweroff)\b/.test(c),
  (c) => /\b(kill(all)?|pkill)\s+-9\b/.test(c),
  (c) => /\bchmod\b[^;&|]*\s777\b/.test(c),
  (c) => /:\s*\(\)\s*\{/.test(c),
];
function classifyPasteLine(cmd) {
  const c = String(cmd || '').trim();
  if (PASTE_DANGER_RULES.some((fn) => fn(c))) return 'danger';
  if (PASTE_WARN_RULES.some((fn) => fn(c))) return 'warn';
  return 'ok';
}

function rememberPreHistory(text) {
  const t = normalizeText(text).replace(/\s+$/, '');
  if (!t) return;
  if (preHistory[preHistory.length - 1] !== t) preHistory.push(t);
  while (preHistory.length > PRE_HISTORY_MAX) preHistory.shift();
  preHistCursor = -1;
}

// 将整段命令文本一次性写入 PTY 并执行（粘贴并执行 / 预输入推送共用）。
// bracketed paste 开启时 term.paste 只把内容插入行编辑缓冲，需再单独发一个裸回车触发执行；
// 未开启时 term.paste 内的换行会逐条执行，末行仍需同一个裸回车提交。两种模式统一为「粘贴 + \r」。
async function sendTextToPty(p, text, opts = {}) {
  if (!p || p.type !== 'term' || p.closing || !p.term) return false;
  const t = normalizeText(text).replace(/\s+$/, '');
  if (!t.trim()) return false;
  if (opts.record !== false) rememberPreHistory(t);
  p.term.focus();
  p.term.paste(t);
  // 等 paste 产生的 onData → TerminalInput 落地，再发回车，避免两条写入乱序
  try { await p.lastInputPromise; } catch (_) { /* onData 已报错 */ }
  if (p.closing || !p.term) return false;
  try {
    await api.TerminalInput(p.id, '\r');
  } catch (err) {
    if (!p.closing) toast('推送失败：' + (err?.message || err), 'error');
    return false;
  }
  return true;
}

// 粘贴入口分流：预输入打开 → 进编辑器；单行 → 直接入行；多行 → 粘贴确认弹窗。
function routeTermPaste(p, raw) {
  if (!p || p.type !== 'term' || p.closing || !p.term) return;
  const text = normalizeText(raw);
  if (!text) return;
  if (p.preOpen) {
    insertPreInput(p, text, true);
    focusPreInput(p);
    return;
  }
  const trimmed = text.replace(/\n+$/, '');
  if (trimmed.indexOf('\n') !== -1) {
    openPasteConfirm(p, text);
    return;
  }
  if (!trimmed) return;
  pasteIntoTermLine(p, trimmed);
}

function pasteIntoTermLine(p, text) {
  if (!p || !p.term || p.closing) return;
  p.term.focus();
  if (text.length <= PASTE_FRAME_CHUNK * 4) {
    p.term.paste(text);
  } else {
    for (let i = 0; i < text.length;) {
      let end = Math.min(i + PASTE_FRAME_CHUNK, text.length);
      const c = text.charCodeAt(end - 1);
      if (c >= 0xd800 && c <= 0xdbff && end < text.length) end += 1; // 不拆代理对
      p.term.paste(text.slice(i, end));
      i = end;
    }
  }
  toast('已粘贴到终端输入行（未执行）', 'ok');
}

/* ---- 多行粘贴确认弹窗 ---- */
function pasteTargetPane() {
  const p = pasteCtx.paneId ? paneById(pasteCtx.paneId) : null;
  return p && p.type === 'term' && !p.closing ? p : null;
}

function openPasteConfirm(p, raw) {
  const layer = $('#pasteLayer');
  if (!layer || !p) return;
  pasteCtx.paneId = p.id;
  $('#pasteEdit').value = normalizeText(raw).replace(/\s+$/, '');
  $('#pasteTarget').textContent = '目标 ' + (p.title || 'shell') + (p.cwd ? ' · ' + p.cwd : '');
  renderPasteConfirm();
  layer.hidden = false;
  const edit = $('#pasteEdit');
  requestAnimationFrame(() => {
    edit.focus();
    try { edit.setSelectionRange(edit.value.length, edit.value.length); } catch (_) { /* ignore */ }
    edit.scrollTop = 0;
  });
}

function closePasteConfirm(restoreFocus = true) {
  const layer = $('#pasteLayer');
  if (!layer || layer.hidden) { pasteCtx.paneId = null; return; }
  layer.hidden = true;
  const p = pasteTargetPane();
  pasteCtx.paneId = null;
  if (!restoreFocus || !p) return;
  if (p.preOpen) focusPreInput(p);
  else if (p.term) p.term.focus();
}

function renderPasteConfirm() {
  const layer = $('#pasteLayer');
  if (!layer) return;
  const edit = $('#pasteEdit');
  const statsEl = $('#pasteStats');
  const warnEl = $('#pasteWarn');
  const previewEl = $('#pastePreview');
  const toPre = $('#pasteToPre');
  const toTerm = $('#pasteToTerm');
  if (!edit || !statsEl || !warnEl || !previewEl || !toPre || !toTerm) return;

  const text = normalizeText(edit.value);
  const rawLines = text.split('\n');
  const cmds = [];
  let ignored = 0;
  rawLines.forEach((raw, i) => {
    const c = raw.trim();
    if (!c || c.startsWith('#')) { ignored += 1; return; }
    cmds.push({ no: i + 1, text: c, kind: classifyPasteLine(c) });
  });
  let dangerN = 0, warnN = 0;
  cmds.forEach((x) => { if (x.kind === 'danger') dangerN += 1; else if (x.kind === 'warn') warnN += 1; });

  statsEl.textContent = cmds.length + ' 条命令 · ' + text.length + ' 字符' + (ignored ? ' · 忽略 ' + ignored + ' 行' : '');

  if (dangerN || warnN) {
    warnEl.hidden = false;
    warnEl.className = 'paste-warn' + (dangerN ? ' danger' : '');
    const parts = [];
    if (dangerN) parts.push('<b>检测到 ' + dangerN + ' 条高危命令</b>');
    if (warnN) parts.push((dangerN ? '另有 ' : '') + warnN + ' 条需注意');
    warnEl.innerHTML = '<span class="pw-ic">' + (dangerN ? '⚠' : '!') + '</span><span>' + parts.join('，') + '。' +
      (dangerN ? '建议先「填入预输入」核对，再推送。' : '确认无误后再执行。') + '</span>';
  } else {
    warnEl.hidden = true;
  }

  if (!cmds.length) {
    previewEl.innerHTML = '<li class="pv-empty">没有可执行的命令（空行与 # 注释行会被忽略）</li>';
  } else {
    previewEl.innerHTML = cmds.map((x) => {
      const tag = x.kind === 'danger' ? '<span class="pv-tag danger">高危</span>'
        : x.kind === 'warn' ? '<span class="pv-tag warn">注意</span>' : '';
      const cls = x.kind === 'danger' ? ' is-danger' : x.kind === 'warn' ? ' is-warn' : '';
      return '<li class="pv-item' + cls + '"><span class="pv-no">' + x.no + '</span><code class="pv-cmd">' + esc(x.text) + '</code>' + tag + '</li>';
    }).join('');
  }

  toPre.disabled = !text.trim();
  toTerm.disabled = !cmds.length;
  toTerm.textContent = cmds.length ? '粘贴并执行（' + cmds.length + ' 条）' : '粘贴并执行';
  toTerm.classList.toggle('danger-outline', dangerN > 0);
}

function bindPasteConfirm() {
  const layer = $('#pasteLayer');
  if (!layer) return;
  const edit = $('#pasteEdit');
  layer.addEventListener('mousedown', (e) => { if (e.target === layer) closePasteConfirm(true); });
  layer.querySelectorAll('[data-paste-close]').forEach((b) => b.addEventListener('click', () => closePasteConfirm(true)));
  edit.addEventListener('input', renderPasteConfirm);
  $('#pasteToPre').addEventListener('click', () => {
    const p = pasteTargetPane();
    const text = edit.value;
    if (!p) { closePasteConfirm(false); return; }
    if (!text.trim()) { toast('没有可填入的内容', ''); return; }
    closePasteConfirm(false);
    openPreInput(p, text);
    toast('已填入预输入，编辑后 Enter 推送', 'ok');
  });
  $('#pasteToTerm').addEventListener('click', () => {
    const p = pasteTargetPane();
    const text = edit.value;
    if (!p) { closePasteConfirm(false); return; }
    const lines = cmdLinesOf(text);
    if (!lines.length) { toast('没有可执行的命令', ''); return; }
    closePasteConfirm(false);
    sendTextToPty(p, text);
    toast('已粘贴并执行 ' + lines.length + ' 条命令', 'ok');
  });
  // 捕获阶段：Esc 关闭、Tab 锁在弹窗内，避免按键漏给 xterm / 全局快捷键
  document.addEventListener('keydown', (e) => {
    if (layer.hidden) return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); closePasteConfirm(true); return; }
    if (e.key !== 'Tab') return;
    const items = [edit, $('#pasteToPre'), $('#pasteToTerm'), layer.querySelector('[data-paste-close]')].filter(Boolean);
    const i = items.indexOf(document.activeElement);
    e.preventDefault();
    const step = e.shiftKey ? -1 : 1;
    items[(i + step + items.length) % items.length]?.focus();
  }, true);
}

/* ---- 预输入面板（每终端 pane 一个） ---- */
function focusPreInput(p, toEnd = true) {
  if (!p || !p.preArea) return;
  try {
    p.preArea.focus();
    if (toEnd) {
      const n = p.preArea.value.length;
      p.preArea.setSelectionRange(n, n);
    }
  } catch (_) { /* ignore */ }
}

function insertPreInput(p, text, atCursor = false) {
  if (!p || !p.preArea) return;
  if (atCursor) insertAtCursor(p.preArea, normalizeText(text));
  else p.preArea.value += normalizeText(text);
  p.preHistCursor = -1;
  syncPreInput(p);
}

function schedulePaneFit(p) {
  if (!p || !p.term) return;
  if (p._preFitRaf) cancelAnimationFrame(p._preFitRaf);
  p._preFitRaf = requestAnimationFrame(() => {
    p._preFitRaf = 0;
    if (!p.term || p.closing) return;
    fitTerm(p.term, p.el);
    p.term.refresh(0, p.term.rows - 1);
  });
}

function syncPreInput(p) {
  if (!p || !p.preArea || !p.preEl) return;
  const a = p.preArea;
  a.style.height = 'auto';
  const sh = a.scrollHeight;
  const maxH = 160;
  const h = Math.min(Math.max(sh, 34), maxH);
  a.style.height = h + 'px';
  a.style.overflowY = sh > maxH ? 'auto' : 'hidden';
  if (p.preStats) {
    const v = a.value;
    p.preStats.textContent = !v.trim() ? '空' : (v.split('\n').length + ' 行 · ' + v.length + ' 字符');
  }
  if (p.preBtn) p.preBtn.classList.toggle('has-draft', !!a.value.trim());
  if (!p.preOpen) return;
  const panelH = p.preEl.offsetHeight;
  if (p._preH !== panelH) {
    p._preH = panelH;
    p.el.style.setProperty('--pre-h', panelH + 'px');
    schedulePaneFit(p);
  }
}

function openPreInput(p, prefill) {
  if (!p || p.type !== 'term' || p.closing || !p.preEl) return;
  if (paneById(p.id) && activeId !== p.id) activate(p.id);
  if (prefill != null) p.preArea.value = normalizeText(prefill);
  p.preOpen = true;
  p.preHistCursor = -1;
  p.preEl.hidden = false;
  p.el.classList.add('pre-open');
  if (p.preBtn) p.preBtn.classList.add('on');
  p._preH = -1;
  syncPreInput(p);
  focusPreInput(p);
}

function closePreInput(p, opts = {}) {
  if (!p || !p.preOpen) return;
  p.preOpen = false;
  p.preEl.hidden = true;
  p.el.classList.remove('pre-open');
  if (p.preBtn) {
    p.preBtn.classList.remove('on');
    p.preBtn.classList.toggle('has-draft', !!(p.preArea && p.preArea.value.trim()));
  }
  p.el.style.removeProperty('--pre-h');
  p._preH = -1;
  schedulePaneFit(p);
  if (opts.focus !== false && p.term) p.term.focus();
}

function togglePreInput(p) {
  if (!p) return;
  if (p.preOpen) closePreInput(p);
  else openPreInput(p);
}

function navigatePreHistory(p, dir) {
  if (!preHistory.length || !p || !p.preArea) return;
  let idx = preHistCursor;
  if (idx === -1) {
    if (dir > 0) return;
    idx = preHistory.length - 1;
  } else {
    idx += dir;
    if (idx >= preHistory.length) {
      preHistCursor = -1;
      p.preArea.value = '';
      syncPreInput(p);
      return;
    }
    if (idx < 0) idx = 0;
  }
  preHistCursor = idx;
  p.preArea.value = preHistory[idx];
  syncPreInput(p);
  try { p.preArea.setSelectionRange(p.preArea.value.length, p.preArea.value.length); } catch (_) { /* ignore */ }
}

function pushPreInput(p) {
  if (!p || !p.preArea || !p.term) return;
  const text = normalizeText(p.preArea.value).replace(/\s+$/, '');
  if (!text.trim()) { toast('预输入为空，没有可推送的内容', ''); return; }
  const lines = cmdLinesOf(text);
  if (!lines.length) { toast('只有注释行，没有可执行的命令', ''); return; }
  p.preArea.value = '';
  closePreInput(p, { focus: false });
  syncPreInput(p);
  sendTextToPty(p, text);
}

function bindTerminalInput(p) {
  const pre = $('.preinput', p.el);
  const area = $('.preinput-area', pre);
  if (!pre || !area) return;
  p.preEl = pre;
  p.preArea = area;
  p.preStats = $('.preinput-stats', pre);
  p.preBtn = $('.pane-pre-btn', p.el);
  p.preOpen = false;
  p.preHistCursor = -1;

  area.addEventListener('input', () => {
    p.preHistCursor = -1;
    syncPreInput(p);
  });
  area.addEventListener('keydown', (e) => {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); closePreInput(p); return; }
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); e.stopPropagation(); pushPreInput(p); return; }
    const key = String(e.key || '').toLowerCase();
    const pasteMod = ((e.ctrlKey && !e.altKey && !e.metaKey) || (e.metaKey && !e.altKey && !e.ctrlKey)) && key === 'v'
      || (!e.ctrlKey && !e.metaKey && !e.altKey && e.shiftKey && key === 'insert');
    if (pasteMod) {
      e.preventDefault();
      e.stopPropagation();
      pasteFromClipboardInto(p);
      return;
    }
    if ((e.key === 'ArrowUp' || e.key === 'ArrowDown') && !e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey) {
      if (area.value.indexOf('\n') !== -1) return; // 多行时 ↑↓ 正常移动光标
      if (e.key === 'ArrowUp') {
        if (area.value === '' || p.preHistCursor !== -1) { e.preventDefault(); navigatePreHistory(p, -1); }
      } else if (p.preHistCursor !== -1) {
        e.preventDefault();
        navigatePreHistory(p, 1);
      }
    }
  });
  pre.querySelectorAll('[data-pre]').forEach((btn) => {
    btn.addEventListener('click', (e) => {
      e.stopPropagation();
      const kind = btn.dataset.pre;
      if (kind === 'push') pushPreInput(p);
      else if (kind === 'close') closePreInput(p);
      else if (kind === 'paste') pasteFromClipboardInto(p);
    });
  });
  // 预输入打开时点击终端（焦点落到 xterm）→ 自动收起面板回到原生直通，草稿仍保留在「预输入」按钮上
  p.el.addEventListener('focusin', (e) => {
    if (!p.preOpen) return;
    if (e.target && e.target.closest && e.target.closest('.xterm')) closePreInput(p, { focus: false });
  }, true);
  // 原生 paste 兜底（右键菜单 / 系统「粘贴」等未经过键位拦截的入口）。
  // 预输入 textarea 内保持原生粘贴，input 事件会同步高度与统计。
  p.el.addEventListener('paste', (e) => {
    if (e.target === p.preArea) return;
    const text = (e.clipboardData && e.clipboardData.getData('text/plain')) || '';
    if (!text) return;
    e.preventDefault();
    e.stopPropagation();
    routeTermPaste(p, text);
  }, true);
}

async function pasteFromClipboardInto(p) {
  if (!p || !p.term || p.closing) return;
  let text = '';
  try {
    text = await clipReadText();
  } catch (err) {
    toast('粘贴失败：' + (err?.message || err), 'error');
    return;
  }
  if (!text || typeof text !== 'string' || !p.term || p.closing) return;
  routeTermPaste(p, text);
}

bindPasteConfirm();

function bindTerminalClipboard(p) {
  const isWin = hostPlatform === 'windows';
  const isMac = hostPlatform === 'darwin';

  const copySelection = async () => {
    const sel = p.term?.getSelection() || '';
    if (!sel) return false;
    try {
      await clipWriteText(sel);
      toast('已复制选中内容', 'ok');
    } catch (err) {
      toast('复制失败：' + (err?.message || err), 'error');
    }
    return true;
  };

  const pasteClipboard = async () => {
    if (!p.term || p.closing) return;
    let text = '';
    try {
      text = await clipReadText();
    } catch (err) {
      toast('粘贴失败：' + (err?.message || err), 'error');
      return;
    }
    if (!text || typeof text !== 'string' || !p.term || p.closing) return;
    // 单行直接入行、多行进入粘贴确认弹窗、预输入打开时进入编辑框
    routeTermPaste(p, text);
  };

  // 单层捕获阶段拦截：命中的组合 preventDefault + stopPropagation，事件到不了 xterm 的隐藏 textarea，
  // 否则 Ctrl+V 会被 xterm 当成 ^V（\x16）发给 PTY 并吞掉浏览器原生 paste。
  p.term.element?.addEventListener('keydown', (e) => {
    if (!p.term || p.closing) return;
    const key = String(e.key || '').toLowerCase();
    const doPaste = () => { e.preventDefault(); e.stopPropagation(); pasteClipboard(); };
    const doCopy = () => { e.preventDefault(); e.stopPropagation(); copySelection(); };

    if (!e.ctrlKey && !e.metaKey && !e.altKey && e.shiftKey && key === 'insert') { doPaste(); return; }

    if (isMac) {
      if (!e.metaKey || e.ctrlKey || e.altKey) return; // Ctrl+* 保留给终端（^C 等）
      if (e.shiftKey && key === 'c') { doCopy(); return; }
      if (e.shiftKey && key === 'v') { doPaste(); return; }
      if (!e.shiftKey && key === 'c') { if (p.term.hasSelection()) doCopy(); return; }
      if (!e.shiftKey && key === 'v') { doPaste(); return; }
      return;
    }

    // Windows / Linux（Linux 不抢 Ctrl+V，保留 bash quoted-insert 的 ^V）
    if (!e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.shiftKey && key === 'c') { doCopy(); return; }
    if (e.shiftKey && key === 'v') { doPaste(); return; }
    if (!e.shiftKey && key === 'c') { if (p.term.hasSelection()) doCopy(); return; }
    if (!e.shiftKey && key === 'v' && isWin) doPaste();
  }, true);

  // 右键：有选区复制，无选区粘贴（Wails 默认关闭 WebView 原生右键菜单）。
  p.term.element?.addEventListener('contextmenu', (e) => {
    if (!p.term || p.closing) return;
    e.preventDefault();
    e.stopPropagation();
    if (p.term.hasSelection()) copySelection();
    else pasteClipboard();
  });
}

async function createTerminal(title = 'shell', cwd = currentDir, startup = '', opts = {}) {
  const id = 's' + (++seq);
  const el = document.createElement('div');
  el.className = 'pane term-wrap';
  el.innerHTML = paneHeader({ id },
    `<span class="pane-path" title="${esc(cwd)}">${esc(cwd)}</span><span class="pane-meta">UTF-8</span><span class="pane-meta">PTY</span>`) +
    '<div class="term-host"></div>' +
    `<div class="preinput" hidden>
      <div class="preinput-row">
        <span class="preinput-prompt" aria-hidden="true">›</span>
        <textarea class="preinput-area" rows="1" spellcheck="false" autocomplete="off" placeholder="预输入命令，可多行编辑后推送（Enter 推送 · Shift+Enter 换行 · Esc 收起）" aria-label="预输入命令"></textarea>
        <div class="preinput-actions">
          <button class="pbtn" data-pre="paste" type="button" title="读取剪贴板并插入预输入">粘贴</button>
          <button class="pbtn primary" data-pre="push" type="button" title="推送到终端（Enter）">推送</button>
          <button class="pbtn ghost" data-pre="close" type="button" title="收起（草稿保留）">收起</button>
        </div>
      </div>
      <div class="preinput-foot">
        <span><kbd>Enter</kbd> 推送</span>
        <span><kbd>Shift</kbd>+<kbd>Enter</kbd> 换行</span>
        <span><kbd>Esc</kbd> 收起</span>
        <span><kbd>↑</kbd><kbd>↓</kbd> 历史</span>
        <span class="preinput-stats"></span>
      </div>
    </div>` +
    '<div class="drop-overlay"><span>放到当前目录</span></div>';
  const overlay = $('.drop-overlay', el);
  const p = {
    id, el, type: 'term', title, cwd, startup, pendingStartup: startup || '',
    startupTimer: null, activeNonce: null, attachAttempt: null, attachInFlightAttempt: null,
    detached: false, floatWin: null, gid: null, pathEl: $('.pane-path', el),
    preEl: null, preArea: null, preStats: null, preBtn: null,
    preOpen: false, preHistCursor: -1, _preH: -1, _preFitRaf: 0,
    lastInputPromise: null,
  };
  panes.push(p);
  bindPaneTools(p);
  mountPane(p, opts);

  p.term = new Terminal({
    fontFamily: "'Cascadia Mono', Consolas, monospace",
    fontSize: 13,
    cursorBlink: true,
    convertEol: false,
    theme: {
      background: '#14110d', foreground: '#e6ddcd', cursor: '#d44a2a',
      selectionBackground: '#d44a2a55', black: '#14110d', green: '#a8c98b',
    },
    allowProposedApi: true,
  });
  p.term.open($('.term-host', el));

  bindTerminalClipboard(p);
  bindTerminalInput(p);

  // bash 的 PROMPT_COMMAND 会发 OSC 7，让文件树跟随终端 cd。
  if (p.term.parser?.registerOscHandler) {
    p.term.parser.registerOscHandler(7, (data) => {
      try {
        const u = new URL(data);
        const path = decodeURIComponent(u.pathname);
        if (path.startsWith('/')) updatePaneCwd(p, path);
      } catch (_) { /* 忽略非标准 OSC 7 */ }
      return true;
    });
  }

  p.term.onData((data) => {
    if (p.closing || !p.term) return;
    // 记录本次写入的 Promise，供「推送 / 粘贴并执行」在补发回车前等待写入落地
    p.lastInputPromise = api.TerminalInput(id, data).catch((err) => {
      if (!p.closing && p.term) p.term.write(`\r\n\x1b[31m${err}\x1b[0m\r\n`);
    });
  });
  installDrop(el, overlay, () => p.cwd || currentDir);
  renderTabs();
  activate(id);

  await queueTerminalAttach(p, cwd, { startup, reason: 'initial' });
  return p;
}

// 把新建的 pane 挂进窗口：opts.anchor 存在则分屏到该 pane，否则新开一个页签
function mountPane(p, opts = {}) {
  const anchor = opts.anchor;
  if (anchor && anchor.gid) {
    const g = groupById(anchor.gid);
    const f = g && findLeaf(g, anchor.id);
    if (f) {
      p.gid = g.id;
      ensureGroupMembers(g);
      g.paneIds.add(p.id);
      insertSplit(g, f.node, f.parent, f.slot, { k: 'leaf', id: p.id, el: p.el }, opts.dir || 'h');
      return g;
    }
  }
  const g = {
    id: 'g' + (++gseq),
    title: opts.title || p.title,
    el: document.createElement('div'),
    root: null,
    activeId: p.id,
    paneIds: new Set([p.id]),
  };
  g.el.className = 'group';
  stack.appendChild(g.el);
  groups.push(g);
  p.gid = g.id;
  g.root = { k: 'leaf', id: p.id, el: p.el };
  g.el.appendChild(p.el);
  return g;
}

// 分屏：在 anchor 所在的 split 层插入一个新终端
async function splitPane(anchor, dir = 'h') {
  const p = anchor && paneById(anchor.id) ? anchor : activePane();
  if (!p) return null;
  return createTerminal('shell', p.cwd || currentDir, '', { anchor: p, dir });
}

function createEditor(path, content, cwd = currentDir) {
  const id = 'e' + (++seq);
  const el = document.createElement('div');
  el.className = 'pane editor-wrap';
  el.innerHTML = `
    <div class="editor-bar"><span class="path" title="${esc(path)}">${esc(path)}</span><span class="tag">${esc(langOf(path))}</span><span class="grow"></span>
      <button data-ed="save">保存 Ctrl+S</button><button class="run" data-ed="run">运行</button>
      <span class="pane-tools"><button data-act="detach" title="拆出独立窗口">⧉</button><button data-act="close" title="关闭">×</button></span></div>
    <div class="editor-main"><div class="editor-gutter"></div><div class="editor-code"><pre></pre><textarea spellcheck="false" autocomplete="off"></textarea><div class="completion"></div></div></div>
    <div class="editor-foot"><span class="state">就绪</span><span class="grow"></span><span>${esc(langOf(path))}</span><span>LF</span></div>`;
  const p = {
    id, el, type: 'editor', title: baseName(path), path, cwd, dirty: false,
    editGeneration: 0, saveQueue: null,
    detached: false, floatWin: null, gid: null, textarea: $('textarea', el), pre: $('pre', el),
    gutter: $('.editor-gutter', el), completion: $('.completion', el), compIndex: 0,
  };
  p.textarea.value = content;
  panes.push(p);
  bindPaneTools(p);
  mountPane(p, { title: baseName(path) });
  bindEditor(p);
  renderTabs();
  activate(id);
  return p;
}

function bindEditor(p) {
  const refresh = () => {
    highlight(p);
    gutter(p);
    p.editGeneration += 1;
    p.dirty = true;
    $('.state', p.el).textContent = '未保存';
    $('.state', p.el).style.color = 'var(--primary)';
    completion(p);
  };
  p.textarea.addEventListener('input', refresh);
  p.textarea.addEventListener('scroll', () => {
    p.pre.scrollTop = p.textarea.scrollTop;
    p.pre.scrollLeft = p.textarea.scrollLeft;
    p.gutter.scrollTop = p.textarea.scrollTop;
  });
  p.textarea.addEventListener('keydown', (e) => {
    if (p.completion.classList.contains('on') && ['ArrowDown', 'ArrowUp', 'Enter', 'Tab', 'Escape'].includes(e.key)) {
      const items = [...p.completion.querySelectorAll('.ci')];
      if (e.key === 'Escape') { p.completion.classList.remove('on'); e.preventDefault(); return; }
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        p.compIndex = (p.compIndex + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % Math.max(1, items.length);
        items.forEach((it, i) => it.classList.toggle('sel', i === p.compIndex));
        e.preventDefault(); return;
      }
      if ((e.key === 'Enter' || e.key === 'Tab') && items[p.compIndex]) {
        acceptCompletion(p, items[p.compIndex].dataset.value);
        e.preventDefault(); return;
      }
    }
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's') {
      saveEditor(p); e.preventDefault(); return;
    }
    if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
      // 文档承诺的 Ctrl+Enter：静默落盘后在本页签终端里跑
      runEditor(p); e.preventDefault(); return;
    }
    if (e.key === 'Tab') {
      const s = p.textarea.selectionStart;
      p.textarea.setRangeText('    ', s, p.textarea.selectionEnd, 'end');
      refresh(); e.preventDefault();
    }
  });
  p.el.querySelectorAll('[data-ed]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (btn.dataset.ed === 'save') saveEditor(p);
      if (btn.dataset.ed === 'run') runEditor(p);
    });
  });
  highlight(p);
  gutter(p);
}

function editorOperationQueue(p) {
  if (!p.saveQueue || !Array.isArray(p.saveQueue.items)) {
    p.saveQueue = { running: false, items: [], idleWaiters: [] };
  }
  return p.saveQueue;
}

function notifyEditorQueueIdle(p, queue) {
  if (queue.running || queue.items.length) return;
  const waiters = queue.idleWaiters.splice(0);
  for (const resolve of waiters) resolve();
}

function drainEditorOperationQueue(p, queue) {
  if (queue.running) return;
  const item = queue.items.shift();
  if (!item) { notifyEditorQueueIdle(p, queue); return; }
  queue.running = true;
  item.started = true;
  Promise.resolve().then(() => item.run()).catch((error) => ({ ok: false, error })).then((result) => {
    if (item.kind === 'save') {
      for (const resolve of item.waiters) resolve(result);
    } else if (item.resolve) {
      item.resolve(result);
    }
    queue.running = false;
    drainEditorOperationQueue(p, queue);
  });
}

async function performEditorSave(p, item) {
  const request = item.request;
  const path = p.path;
  if (p.tombstone || isPathTombstoned(path) || isPathTombstoned(request.path)) {
    return { ok: false, tombstoned: true, current: false, path, generation: request.generation };
  }
  try {
    await api.WriteTextFile(path, request.content);
    const current = paneById(p.id) === p && !p.closing
      && p.path === path
      && p.editGeneration === request.generation
      && p.textarea.value === request.content;
    if (current) {
      p.dirty = false;
      $('.state', p.el).textContent = '已保存';
      $('.state', p.el).style.color = 'var(--success)';
    }
    return { ok: true, current, path, generation: request.generation, content: request.content };
  } catch (error) {
    return { ok: false, current: false, error, path, generation: request.generation, content: request.content };
  }
}

function enqueueEditorSave(p, request) {
  // openFile 保证同一路径只有一个 editor；队列挂在 editor 上，rename/delete
  // barrier 也能和保存共用同一条链。尚未开始的连续 save 合并为最新快照。
  const queue = editorOperationQueue(p);
  return new Promise((resolve) => {
    const last = queue.items[queue.items.length - 1];
    if (last?.kind === 'save' && !last.started) {
      last.request = request;
      last.waiters.push(resolve);
    } else {
      const item = { kind: 'save', request, waiters: [resolve], started: false, run: null };
      item.run = () => performEditorSave(p, item);
      queue.items.push(item);
    }
    drainEditorOperationQueue(p, queue);
  });
}

function enqueueEditorBarrier(p, run) {
  const queue = editorOperationQueue(p);
  let readyResolve;
  const ready = new Promise((resolve) => { readyResolve = resolve; });
  const item = {
    kind: 'barrier',
    started: false,
    ready,
    run: async () => {
      readyResolve();
      return run();
    },
    resolve: null,
  };
  const promise = new Promise((resolve) => { item.resolve = resolve; });
  queue.items.push(item);
  drainEditorOperationQueue(p, queue);
  return { ready, promise };
}

function waitEditorQueueIdle(p) {
  const queue = editorOperationQueue(p);
  if (!queue.running && !queue.items.length) return Promise.resolve();
  return new Promise((resolve) => queue.idleWaiters.push(resolve));
}

function saveEditor(p, silent = false) {
  if (!p || p.type !== 'editor' || p.closing) {
    return Promise.resolve({ ok: false, current: false, error: new Error('editor closed') });
  }
  const request = {
    path: p.path,
    content: p.textarea.value,
    generation: p.editGeneration,
  };
  return enqueueEditorSave(p, request).then((result) => {
    if (!silent && result.ok && result.current) toast('已保存', 'ok');
    if (!silent && !result.ok && !result.tombstoned) toast(result.error?.message || String(result.error), 'error');
    return result;
  });
}

async function saveEditorForRun(p) {
  // 如果保存期间又发生编辑/改名，继续把最新 generation 落盘；绝不拿旧磁盘版本运行。
  while (p && !p.closing) {
    const result = await saveEditor(p, true);
    if (!result.ok) {
      if (!result.tombstoned) toast(result.error?.message || String(result.error), 'error');
      return null;
    }
    if (result.current && result.path === p.path && result.generation === p.editGeneration) return result;
  }
  return null;
}

// 单引号包裹，内部单引号按 POSIX 规则转义
function shq(s) {
  return "'" + String(s).replace(/'/g, "'\\''") + "'";
}

async function runEditor(p) {
  const saved = await saveEditorForRun(p);
  if (!saved) return;
  const runPath = p.path;
  const runGeneration = p.editGeneration;
  const dir = p.cwd || currentDir;

  // 只在普通 shell 面板里跑，避免把命令打进正在运行的 gdb
  const terms = panes.filter((x) => x.type === 'term' && !x.closing && x.term && !/gdb/i.test(x.title || ''));
  let target = terms.find((x) => x.id === activeId) || terms[terms.length - 1];
  if (!target) target = await createTerminal('run', dir);
  if (!target || target.closing || !target.term) return;
  if (p.closing || p.path !== runPath || p.editGeneration !== runGeneration) return;
  activate(target.id);

  const ext = (runPath.split('.').pop() || '').toLowerCase();
  let inner;
  if (ext === 'py') inner = 'python3 ' + shq(runPath);
  else if (ext === 'sh') inner = '/bin/sh ' + shq(runPath);
  else if (ext === 'c') inner = 'gcc ' + shq(runPath) + ' -o /tmp/pwnbox-run && /tmp/pwnbox-run';
  else inner = shq(runPath);

  // 子 shell 里切目录：脚本的相对路径（如 ./pwn2.elf）能正确解析，又不改终端自身 cwd
  const cmd = dir ? `(cd ${shq(dir)} && ${inner})` : inner;
  try {
    // 走 PTY 流式执行：立即返回，输出实时可见，Ctrl+C 可中断。
    // 不能用 RunScript——那是同步等待进程退出，长驻脚本会卡满 120s 超时。
    if (p.path !== runPath || p.editGeneration !== runGeneration) return;
    await api.TerminalInput(target.id, cmd + '\r');
  } catch (err) { toast(err.message || String(err), 'error'); }
}

function highlight(p) {
  const src = p.textarea.value;
  if (langOf(p.path) !== 'Python') {
    p.pre.innerHTML = esc(src) + '\n';
    return;
  }
  // 先对原始源码做匹配收集区间，最后一次性拼 HTML。
  // 不能用链式 replace：那会在已插入的 <span class="..."> 上再次匹配，
  // 把 class="py-com" 里的关键字和引号再包一层，导致标签文字直接显示在编辑器里。
  const rules = [
    { cls: 'py-com', re: /#[^\n]*/g },
    { cls: 'py-str', re: /'''[\s\S]*?'''|"""[\s\S]*?"""|'[^'\n]*'|"[^"\n]*"/g },
    { cls: 'py-kw', re: /\b(?:def|class|if|else|elif|for|while|in|return|import|from|as|with|try|except|lambda|pass|break|continue|not|and|or|None|True|False)\b/g },
    { cls: 'py-num', re: /\b\d+\b/g },
    { cls: 'py-fn', re: /\b(?:p64|p32|flat|cyclic|asm|shellcraft|ELF|context|process|remote|gdb)\b/g },
  ];
  const marks = [];
  for (const { cls, re } of rules) {
    re.lastIndex = 0;
    let m;
    while ((m = re.exec(src)) !== null) {
      if (!m[0]) { re.lastIndex++; continue; }
      marks.push({ start: m.index, end: m.index + m[0].length, cls });
    }
  }
  marks.sort((a, b) => a.start - b.start || (b.end - b.start) - (a.end - a.start));
  let out = '';
  let pos = 0;
  for (const mk of marks) {
    if (mk.start < pos) continue;
    out += esc(src.slice(pos, mk.start));
    out += `<span class="${mk.cls}">${esc(src.slice(mk.start, mk.end))}</span>`;
    pos = mk.end;
  }
  out += esc(src.slice(pos));
  p.pre.innerHTML = out + '\n';
}

function gutter(p) {
  const lines = p.textarea.value.split('\n').length;
  p.gutter.textContent = Array.from({ length: lines }, (_, i) => i + 1).join('\n');
}

const PWN_API = [
  ['p64(x)', 'int → bytes'], ['p32(x)', 'int → bytes'], ['flat(...)', 'pack fields'],
  ['cyclic(n)', 'cyclic pattern'], ['cyclic_find(x)', 'offset'], ['asm(code)', 'assemble'],
  ['shellcraft.amd64.linux.sh()', 'shellcode'], ['context.arch', 'target arch'],
  ['context.log_level', 'log level'], ['process(argv)', 'local process'], ['remote(h, p)', 'remote socket'],
  ['ELF(path)', 'parse ELF'], ['elf.symbols', 'symbols'], ['elf.plt', 'plt'], ['elf.got', 'got'],
  ['gdb.attach(io)', 'attach gdb'], ['io.sendline(b)', 'send line'], ['io.recvuntil(b)', 'recv until'],
];

function completion(p) {
  const pos = p.textarea.selectionStart;
  const before = p.textarea.value.slice(0, pos);
  const m = before.match(/(?:p|elf|io|context|shellcraft)\.([A-Za-z0-9_.]*)$/);
  const word = before.match(/[A-Za-z_][A-Za-z0-9_]*$/)?.[0] || '';
  const candidates = m
    ? PWN_API.filter(([k]) => k.toLowerCase().includes(m[1].toLowerCase()))
    : PWN_API.filter(([k]) => word.length >= 2 && k.toLowerCase().startsWith(word.toLowerCase()));
  if (!candidates.length || langOf(p.path) !== 'Python') {
    p.completion.classList.remove('on'); return;
  }
  p.compIndex = 0;
  p.completion.innerHTML = candidates.slice(0, 8).map(([k, sig], i) =>
    `<div class="ci ${i === 0 ? 'sel' : ''}" data-value="${esc(k)}"><span>${esc(k)}</span><span class="sig">${esc(sig)}</span></div>`).join('');
  p.completion.classList.add('on');
  const lineHeight = 19;
  const lines = before.split('\n').length - 1;
  p.completion.style.top = `${9 + lines * lineHeight - p.textarea.scrollTop + 20}px`;
  p.completion.style.left = `${14 + (before.split('\n').pop().length * 6.6) - p.textarea.scrollLeft}px`;
}

function acceptCompletion(p, value) {
  const pos = p.textarea.selectionStart;
  const before = p.textarea.value.slice(0, pos);
  const m = before.match(/[A-Za-z_][A-Za-z0-9_.]*$/);
  const start = m ? pos - m[0].length : pos;
  p.textarea.setRangeText(value, start, pos, 'end');
  p.completion.classList.remove('on');
  p.textarea.dispatchEvent(new Event('input', { bubbles: true }));
}

// 关闭脏编辑器前确认一次（带文件名，防止误关丢脚本）
async function confirmDirtyClose(p) {
  if (!p || p.type !== 'editor' || !p.dirty) return true;
  return askConfirm({
    title: '有未保存的修改',
    message: `文件 ${baseName(p.path)} 有未保存的修改，确定关闭吗？`,
    okText: '放弃并关闭',
    danger: true,
  });
}

function disposeTerminal(p) {
  if (!p || p.type !== 'term') return;
  // 使所有尚未完成的 AttachTerminal/reconnect 回调失效。
  p.attachGeneration = (p.attachGeneration || 0) + 1;
  p.closing = true;
  clearTimeout(p.reconnectTimer);
  clearTimeout(p.suppressClosedTimer);
  clearTimeout(p.startupTimer);
  p.suppressClosed = false;
  p.suppressTerminalError = false;
  p.activeNonce = null;
  p.attachInFlight = false;
  p.attachInFlightAttempt = null;
  p.preOpen = false;
  if (p._preFitRaf) { cancelAnimationFrame(p._preFitRaf); p._preFitRaf = 0; }
  if (pasteCtx.paneId === p.id) {
    const layer = $('#pasteLayer');
    if (layer) layer.hidden = true;
    pasteCtx.paneId = null;
  }
  const term = p.term;
  p.term = null;
  if (term?.dispose) {
    try { term.dispose(); } catch (_) { /* xterm 已部分销毁时无需重复报错 */ }
  }
}

function closePane(id) {
  const p = paneById(id);
  if (!p || p.closing) return;
  const g = p.gid ? groupById(p.gid) : null;
  if (g) ensureGroupMembers(g);
  const f = g ? findLeaf(g, id) : null;

  p.closing = true;      // 主动关闭：后续 terminal-error/closed 事件不要污染状态栏
  if (p.type === 'term') {
    // 即使 AttachTerminal 仍在握手，也先通知后端关闭；握手晚到时会由
    // queueTerminalAttach 的 generation 检查再次清理该 session。
    api.TerminalClose(id).catch(() => {});
    disposeTerminal(p);
  }
  if (p.floatWin) p.floatWin.remove();
  p.el.remove();
  panes = panes.filter((x) => x.id !== id);

  if (g) {
    g.paneIds?.delete(id);
    if (f) {
      if (f.node === g.root) {
        // detached 成员可能仍属于这个 group；此时只清空 attached 树，不能删 group。
        g.root = null;
      } else {
        // 树剪枝：兄弟节点顶替父 split 的位置
        const parent = f.parent;
        const sibling = f.slot === 'a' ? parent.b : parent.a;
        const holder = leafHolder(g, parent.parent, parent.slot);
        sibling.parent = parent.parent;
        sibling.slot = parent.slot;
        holder.appendChild(sibling.el);
        if (parent.parent) {
          if (parent.slot === 'a') parent.parent.a = sibling;
          else parent.parent.b = sibling;
        } else {
          g.root = sibling;
        }
        parent.el.remove();
        fitSubtree(sibling, true);
      }
    }

    if (!g.paneIds || g.paneIds.size === 0) {
      groups = groups.filter((x) => x.id !== g.id);
      g.el.remove();
    } else if (g.activeId === id) {
      g.activeId = groupPaneIds(g)[0] || null;
    }
  }

  if (activeId === id) {
    // 优先聚焦同组还活着的成员（包括 detached pane），其次退到最后一个页签
    const sameGroup = g && groupPaneIds(g)[0];
    if (sameGroup) activate(sameGroup);
    else {
      const last = [...groups].reverse().find((x) => groupPaneIds(x).length);
      const candidate = last && (firstLeaf(last.root)?.id || groupPaneIds(last)[0]);
      if (candidate) activate(candidate);
      else { activeId = null; activeGid = null; renderTabs(); }
    }
  } else {
    renderTabs();
  }
}

let floatSeq = 0;

// 把 pane 从 split 树里摘掉（不销毁），供「拆出独立窗口」使用
function unmountPane(p) {
  const g = p.gid ? groupById(p.gid) : null;
  if (!g) return null;
  const f = findLeaf(g, p.id);
  if (!f) return g;
  if (f.node === g.root) { g.root = null; return g; }
  const parent = f.parent;
  const sibling = f.slot === 'a' ? parent.b : parent.a;
  const holder = leafHolder(g, parent.parent, parent.slot);
  sibling.parent = parent.parent;
  sibling.slot = parent.slot;
  holder.appendChild(sibling.el);
  if (parent.parent) {
    if (parent.slot === 'a') parent.parent.a = sibling;
    else parent.parent.b = sibling;
  } else {
    g.root = sibling;
  }
  parent.el.remove();
  return g;
}

function detachPane(p) {
  if (p.detached && p.floatWin) {
    p.floatWin.style.zIndex = String(++floatSeq + 40);
    p.floatWin.focus();
    return;
  }
  floatSeq++;
  const win = document.createElement('div');
  win.className = 'float-win';
  win.style.left = (90 + (floatSeq % 4) * 46) + 'px';
  win.style.top = (90 + (floatSeq % 4) * 38) + 'px';
  win.innerHTML = `<div class="fw-bar"><span class="tag">独立窗口</span><span class="grow"></span><button title="归位">×</button></div><div class="fw-body"></div><div class="fw-resize" title="拖动调整大小"></div>`;
  document.body.appendChild(win);
  const body = $('.fw-body', win);
  unmountPane(p);          // 从 split 树摘掉，兄弟节点自动补位
  body.appendChild(p.el);
  p.detached = true;
  p.floatWin = win;
  $('button', $('.fw-bar', win)).addEventListener('click', () => restorePane(p));
  makeDraggable($('.fw-bar', win), win);
  makeResizable(win, p);
  renderTabs();
  activate(p.id);
  // DOM 从 stack 搬进浮窗后 xterm 画布会失效，必须重算尺寸并强制重绘
  if (p.term) setTimeout(() => {
    const term = p.term;
    if (!term || p.closing) return;
    fitTerm(term, p.el);
    term.refresh(0, term.rows - 1);
  }, 40);
  win.addEventListener('focusin', () => activate(p.id));
}

function restorePane(p) {
  if (!p.detached) return;
  p.floatWin.remove();
  p.floatWin = null;
  p.detached = false;
  const g = p.gid ? groupById(p.gid) : null;
  if (g) {
    ensureGroupMembers(g);
    g.paneIds.add(p.id);
  }
  if (g && g.root) {
    const anchor = firstLeaf(g.root);
    const f = anchor && findLeaf(g, anchor.id);
    if (f) insertSplit(g, f.node, f.parent, f.slot, { k: 'leaf', id: p.id, el: p.el }, 'h');
    else { g.root = { k: 'leaf', id: p.id, el: p.el }; g.el.appendChild(p.el); }
  } else if (g) {
    g.root = { k: 'leaf', id: p.id, el: p.el };
    g.el.appendChild(p.el);
  } else {
    mountPane(p, {});
  }
  renderTabs();
  activate(p.id);
  // 浮窗尺寸与主区不同，归位后重算 PTY 列行，避免终端宽度错乱
  if (p.term) setTimeout(() => {
    const term = p.term;
    if (!term || p.closing) return;
    fitTerm(term, p.el);
    term.refresh(0, term.rows - 1);
  }, 40);
}

function makeDraggable(handle, win) {
  let sx = 0, sy = 0, ox = 0, oy = 0;
  handle.addEventListener('pointerdown', (e) => {
    if (e.target.tagName === 'BUTTON') return;
    sx = e.clientX; sy = e.clientY;
    const r = win.getBoundingClientRect(); ox = r.left; oy = r.top;
    handle.setPointerCapture(e.pointerId);
  });
  handle.addEventListener('pointermove', (e) => {
    if (!handle.hasPointerCapture(e.pointerId)) return;
    win.style.left = `${Math.max(0, ox + e.clientX - sx)}px`;
    win.style.top = `${Math.max(0, oy + e.clientY - sy)}px`;
  });
}

function makeResizable(win, p) {
  const handle = $('.fw-resize', win);
  if (!handle) return;
  const MIN_W = 320, MIN_H = 220, EDGE = 8;
  handle.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    e.stopPropagation();
    const r = win.getBoundingClientRect();
    const sx = e.clientX, sy = e.clientY, sw = r.width, sh = r.height;
    handle.setPointerCapture(e.pointerId);
    const move = (ev) => {
      const maxW = innerWidth - r.left - EDGE;
      const maxH = innerHeight - r.top - EDGE;
      const w = Math.max(MIN_W, Math.min(maxW, sw + ev.clientX - sx));
      const h = Math.max(MIN_H, Math.min(maxH, sh + ev.clientY - sy));
      win.style.width = `${w}px`;
      win.style.height = `${h}px`;
      // 边拖边让终端跟着变列行；画布 refresh 放到松手时做，避免拖动卡顿
      if (p.term) fitTerm(p.term, p.el);
    };
    const up = () => {
      handle.removeEventListener('pointermove', move);
      handle.removeEventListener('pointerup', up);
      if (p.term) { fitTerm(p.term, p.el); p.term.refresh(0, p.term.rows - 1); }
    };
    handle.addEventListener('pointermove', move);
    handle.addEventListener('pointerup', up);
  });
}

let cachedScrollbar = -1;
function scrollbarWidth() {
  if (cachedScrollbar >= 0) return cachedScrollbar;
  const d = document.createElement('div');
  d.style.cssText = 'position:absolute;top:-9999px;width:120px;height:120px;overflow-y:scroll';
  document.body.appendChild(d);
  cachedScrollbar = d.offsetWidth - d.clientWidth;
  d.remove();
  return cachedScrollbar;
}

function fitTerm(term, hostEl) {
  const el = $('.term-host', hostEl);
  if (!el || !term) return;
  const w = el.clientWidth;
  const h = el.clientHeight;
  // pane 未激活时 display:none，量不到尺寸，直接跳过等下次 activate
  if (w < 60 || h < 40) return;
  const probe = document.createElement('span');
  probe.style.cssText = 'position:absolute;visibility:hidden;font:13px "Cascadia Mono",Consolas,monospace';
  probe.textContent = 'M'.repeat(80);
  document.body.appendChild(probe);
  const cw = probe.getBoundingClientRect().width / 80 || 8;
  probe.remove();
  // 用 xterm 实际渲染的行高，避免硬编码算错行数
  const rowEl = el.querySelector('.xterm-rows > div');
  const measured = rowEl ? rowEl.getBoundingClientRect().height : 0;
  const ch = measured >= 8 ? measured : 16;
  const cols = Math.max(20, Math.floor((w - 18 - scrollbarWidth()) / cw));
  const rows = Math.max(8, Math.floor((h - 14) / ch));
  if (term.cols !== cols || term.rows !== rows) term.resize(cols, rows);
}
window.addEventListener('resize', () => panes.forEach((p) => p.term && fitTerm(p.term, p.el)));

/* ---------- file tree ---------- */

async function loadTree() {
  const requestDir = currentDir;
  const requestGeneration = ++treeRequestGeneration;
  try {
    const rows = await api.ListFiles(requestDir);
    if (requestGeneration !== treeRequestGeneration || requestDir !== currentDir) return false;
    treeRows = Array.isArray(rows) ? rows : [];
    renderTree();
    return true;
  } catch (err) {
    if (requestGeneration !== treeRequestGeneration || requestDir !== currentDir) return false;
    treeRows = [];
    treeEl.innerHTML = `<div class="tree-row">${esc(err.message || String(err))}</div>`;
    $('#sbCount').textContent = '0 项';
    return false;
  }
}

function renderTree() {
  treeEl.innerHTML = '';
  if (currentDir !== HOME && currentDir !== '/') {
    const row = document.createElement('div');
    row.className = 'tree-row';
    row.innerHTML = '<span class="ic">◂</span><span class="nm">..</span>';
    row.addEventListener('dblclick', () => { currentDir = dirName(currentDir); updateCwd(); loadTree(); });
    treeEl.appendChild(row);
  }
  for (const item of treeRows) {
    const row = document.createElement('div');
    row.className = 'tree-row' + (selectedPath === item.path ? ' active' : '');
    row.draggable = true;
    row.dataset.path = item.path;
    row.innerHTML = `<span class="ic ${iconCls(item.name, item.kind)}">${iconOf(item.name, item.kind)}</span><span class="nm">${esc(item.name)}</span>
      <span class="act"><button data-a="open" title="打开">↗</button><button data-a="rename" title="重命名 F2">✎</button><button class="danger" data-a="delete" title="删除">×</button></span>`;
    row.addEventListener('click', (e) => {
      if (e.target.dataset.a) return;
      selectedPath = item.path;
      treeEl.focus();          // #fileTree 有 tabindex，聚焦后 F2 才收得到
      treeEl.querySelectorAll('.tree-row').forEach((r) => r.classList.toggle('active', r === row));
    });
    row.addEventListener('dblclick', () => {
      if (item.kind === 'dir') { currentDir = item.path; updateCwd(); loadTree(); }
      else openFile(item.path);
    });
    row.addEventListener('contextmenu', (e) => { e.preventDefault(); showCtx(e.clientX, e.clientY, item); });
    row.addEventListener('dragstart', (e) => e.dataTransfer.setData('text/pwnbox-path', item.path));
    row.querySelectorAll('[data-a]').forEach((b) => b.addEventListener('click', (e) => {
      e.stopPropagation();
      if (b.dataset.a === 'open') item.kind === 'dir' ? (currentDir = item.path, updateCwd(), loadTree()) : openFile(item.path);
      if (b.dataset.a === 'rename') renameRow(row, item);
      if (b.dataset.a === 'delete') deletePath(item.path);
    }));
    treeEl.appendChild(row);
  }
  $('#sbCount').textContent = `${treeRows.length} 项`;
}

function updatePaneCwd(p, path) {
  if (!p || p.closing || !path || !path.startsWith('/')) return;
  const changed = p.cwd !== path;
  p.cwd = path;
  if (p.pathEl) {
    p.pathEl.textContent = path;
    p.pathEl.title = path;
  }
  // OSC 7 只拥有事件来源 pane；后台 pane 的 cwd 变化不能改写全局目录。
  if (p.id !== activeId) return;
  if (currentDir !== path) {
    currentDir = path;
    $('#toolCwd').textContent = path;
    clearTimeout(fsRefreshTimer);
    fsRefreshTimer = setTimeout(loadTree, 120);
  } else if (changed) {
    $('#toolCwd').textContent = path;
  }
}

function updateCwd() {
  $('#toolCwd').textContent = currentDir;
  const p = activePane();
  if (p) {
    p.cwd = currentDir;
    if (p.pathEl) { p.pathEl.textContent = currentDir; p.pathEl.title = currentDir; }
  }
}

function updateEditorPathView(p) {
  const pathEl = $('.editor-bar .path', p.el);
  if (pathEl) {
    pathEl.textContent = p.path;
    pathEl.title = p.path;
  }
  const lang = langOf(p.path);
  const tag = $('.editor-bar .tag', p.el);
  if (tag) tag.textContent = lang;
  const foot = p.el.querySelector('.editor-foot');
  if (foot) {
    const langEl = [...foot.querySelectorAll('span')]
      .find((el) => !el.classList.contains('state') && !el.classList.contains('grow') && el.textContent !== 'LF');
    if (langEl) langEl.textContent = lang;
  }
  highlight(p);
}

function remapOpenPaths(oldPath, newPath) {
  if (!oldPath || !newPath || oldPath === newPath) return;
  treeRequestGeneration += 1;
  const oldBase = baseName(oldPath);

  for (const p of panes) {
    const oldPanePath = p.path;
    if (p.type === 'editor' && pathWithin(oldPanePath, oldPath)) {
      const g = p.gid ? groupById(p.gid) : null;
      const keepDefaultTitle = g && (g.title === oldBase || g.title === baseName(oldPanePath));
      p.path = remapPath(oldPanePath, oldPath, newPath);
      p.title = baseName(p.path);
      updateEditorPathView(p);
      if (keepDefaultTitle) g.title = p.title;
    }
    if (p.cwd && pathWithin(p.cwd, oldPath)) {
      p.cwd = remapPath(p.cwd, oldPath, newPath);
      if (p.pathEl) {
        p.pathEl.textContent = p.cwd;
        p.pathEl.title = p.cwd;
      }
    }
  }

  // pending ReadTextFile 也要换到新路径；保留旧 key 作为短期别名，
  // 让重命名前已经发起的第二次打开仍共享同一个 entry。
  const entries = new Set(pendingOpens.values());
  for (const entry of entries) {
    if (!pathWithin(entry.path, oldPath)) continue;
    entry.path = remapPath(entry.path, oldPath, newPath);
    pendingOpens.set(entry.path, entry);
  }

  if (selectedPath && pathWithin(selectedPath, oldPath)) selectedPath = remapPath(selectedPath, oldPath, newPath);
  if (pathWithin(currentDir, oldPath)) {
    currentDir = remapPath(currentDir, oldPath, newPath);
    $('#toolCwd').textContent = currentDir;
  }
  renderTabs();
}

async function openFile(path) {
  const requestedPath = String(path || '');
  if (!requestedPath || isPathTombstoned(requestedPath)) return null;
  const existing = panes.find((p) => p.type === 'editor' && p.path === requestedPath);
  if (existing) { activate(existing.id); return existing; }

  const pending = pendingOpens.get(requestedPath);
  if (pending) {
    const p = await pending.promise;
    if (p && !p.closing) activate(p.id);
    return p;
  }

  const entry = { path: requestedPath, promise: null };
  entry.promise = (async () => {
    let content;
    try {
      content = await api.ReadTextFile(entry.path);
    } catch (err) {
      // 目录可能在读取期间被 move；entry.path 已被重映射时只重试新路径一次。
      if (entry.path === requestedPath) throw err;
      content = await api.ReadTextFile(entry.path);
    }
    const actualPath = entry.path;
    if (entry.tombstone || isPathTombstoned(actualPath)) return null;
    const duplicate = panes.find((p) => p.type === 'editor' && p.path === actualPath);
    if (duplicate) {
      activate(duplicate.id);
      return duplicate;
    }
    const p = createEditor(actualPath, content, currentDir);
    selectedPath = actualPath;
    renderTree();
    return p;
  })().catch((err) => {
    toast(err.message || String(err), 'error');
    return null;
  }).finally(() => {
    for (const [key, value] of pendingOpens) {
      if (value === entry) pendingOpens.delete(key);
    }
  });
  pendingOpens.set(requestedPath, entry);
  return entry.promise;
}

async function newFile() {
  let name = 'untitled';
  let path = joinPath(currentDir, name);
  let i = 1;
  while (treeRows.some((r) => r.path === path)) path = joinPath(currentDir, `untitled-${i++}`);
  try {
    await api.CreateFile(path);
    clearPathTombstone(path);
    await loadTree();
    await openFile(path);
    const row = [...treeEl.querySelectorAll('.tree-row')].find((r) => r.dataset.path === path);
    if (row) renameRow(row, { path, name: baseName(path), kind: 'file' });
  } catch (err) { toast(err.message || String(err), 'error'); }
}

async function newDir() {
  let name = 'untitled_dir';
  let path = joinPath(currentDir, name);
  let i = 1;
  while (treeRows.some((r) => r.path === path)) path = joinPath(currentDir, `untitled_dir-${i++}`);
  try {
    await api.CreateDirectory(path);
    clearPathTombstone(path);
    await loadTree();
    const row = [...treeEl.querySelectorAll('.tree-row')].find((r) => r.dataset.path === path);
    if (row) renameRow(row, { path, name: baseName(path), kind: 'dir' });
  } catch (err) { toast(err.message || String(err), 'error'); }
}

function editorsUnderPath(path) {
  return panes.filter((p) => p.type === 'editor' && pathWithin(p.path, path));
}

function deferred() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}

async function withPathMutation(path, kind, operation, onSuccess = null) {
  const editors = editorsUnderPath(path);
  const pending = kind === 'delete'
    ? [...new Set(pendingOpens.values())].filter((entry) => pathWithin(entry.path, path))
    : [];
  const token = `mutation-${++fileMutationSeq}`;
  const gate = deferred();
  const barriers = editors.map((p) => enqueueEditorBarrier(p, () => gate.promise));
  if (kind === 'delete') {
    fileTombstones.set(path, token);
    for (const p of editors) p.tombstone = token;
    for (const entry of pending) entry.tombstone = token;
  }

  let backendSucceeded = false;
  try {
    await Promise.all(barriers.map((barrier) => barrier.ready));
    await operation();
    backendSucceeded = true;
    if (onSuccess) await onSuccess({ editors, pending, token });
    return true;
  } finally {
    if (kind === 'delete' && !backendSucceeded) {
      if (fileTombstones.get(path) === token) fileTombstones.delete(path);
      for (const p of editors) if (p.tombstone === token) p.tombstone = null;
      for (const entry of pending) if (entry.tombstone === token) entry.tombstone = null;
    }
    gate.resolve();
    await Promise.all(barriers.map((barrier) => barrier.promise));
    if (kind === 'delete' && backendSucceeded) {
      // 等 tombstone 保护住所有已经排在 barrier 后面的 save，再允许未来
      // 在同一路径新建文件时清除它。
      await Promise.all(editors.map(waitEditorQueueIdle));
    }
  }
}

function renameRow(row, item) {
  const nm = $('.nm', row);
  if (!nm) return;
  const input = document.createElement('input');
  input.value = item.name;
  nm.replaceWith(input);
  input.focus();
  input.select();
  let done = false;
  const finish = async (ok) => {
    if (done) return;
    done = true;
    const name = input.value.trim();
    if (!ok || !name || name === item.name) { renderTree(); return; }
    const next = joinPath(dirName(item.path), name);
    try {
      await withPathMutation(
        item.path,
        'rename',
        () => api.RenamePath(item.path, next),
        () => {
          clearPathTombstone(next);
          remapOpenPaths(item.path, next);
        },
      );
      selectedPath = next;
      await loadTree();
      renderTabs();
    } catch (err) { toast(err.message || String(err), 'error'); renderTree(); }
  };
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') finish(true);
    if (e.key === 'Escape') finish(false);
  });
  input.addEventListener('blur', () => finish(true));
}

async function deletePath(path) {
  if (!path || path === HOME) return;
  const ok = await askConfirm({
    title: '删除文件',
    message: '此操作不可撤销，确认删除？',
    detail: path,
    okText: '删除',
    danger: true,
  });
  if (!ok) return;
  try {
    await withPathMutation(path, 'delete', () => api.DeletePath(path), () => {
      for (const p of [...panes]) {
        if (p.path === path || (p.type === 'editor' && p.path.startsWith(path + '/'))) closePane(p.id);
      }
    });
    await loadTree();
  } catch (err) { toast(err.message || String(err), 'error'); }
}

function showCtx(x, y, item) {
  ctxMenu.innerHTML = item
    ? `<button data-c="open">打开</button><button data-c="rename">重命名</button><button data-c="copy">复制路径</button><button class="danger" data-c="delete">删除</button>`
    : `<button data-c="newfile">新建文件</button><button data-c="newdir">新建文件夹</button>`;
  ctxMenu.style.left = `${Math.min(x, innerWidth - 180)}px`;
  ctxMenu.style.top = `${Math.min(y, innerHeight - 120)}px`;
  ctxMenu.classList.add('on');
  ctxMenu.dataset.path = item?.path || currentDir;
  ctxMenu.dataset.kind = item?.kind || 'dir';
  ctxMenu.querySelectorAll('[data-c]').forEach((b) => b.addEventListener('click', () => {
    const p = ctxMenu.dataset.path;
    ctxMenu.classList.remove('on');
    if (b.dataset.c === 'open') item.kind === 'dir' ? (currentDir = p, updateCwd(), loadTree()) : openFile(p);
    if (b.dataset.c === 'rename') renameRow([...treeEl.querySelectorAll('.tree-row')].find((r) => r.dataset.path === p), item);
    if (b.dataset.c === 'copy') { navigator.clipboard?.writeText(p).catch(() => {}); toast('已复制路径', 'ok'); }
    if (b.dataset.c === 'delete') deletePath(p);
    if (b.dataset.c === 'newfile') newFile();
    if (b.dataset.c === 'newdir') newDir();
  }));
}

function collectLeafIds(node, out = []) {
  if (!node) return out;
  if (node.k === 'leaf') out.push(node.id);
  else { collectLeafIds(node.a, out); collectLeafIds(node.b, out); }
  return out;
}

async function closeGroup(g) {
  if (!g) return;
  const members = ensureGroupMembers(g);
  const dirty = members.filter((p) => p.type === 'editor' && p.dirty);
  if (dirty.length) {
    const ok = await askConfirm({
      title: '有未保存的修改',
      message: `这个页签里有 ${dirty.length} 个文件未保存（${dirty.map((p) => baseName(p.path)).join('、')}），确定关闭吗？`,
      okText: '放弃并关闭',
      danger: true,
    });
    if (!ok) return;
  }
  // 关闭确认期间成员可能变化；重新读取集合并覆盖 detached pane。
  for (const p of ensureGroupMembers(g)) closePane(p.id);
}

function showTabCtx(x, y, g) {
  const names = ensureGroupMembers(g);
  tabMenu.innerHTML = `<button data-c="rename">重命名页签</button>
    ${names.length > 1 ? '<button data-c="splitH">左右分屏</button><button data-c="splitV">上下分屏</button>' : ''}
    <button data-c="close">关闭本页签</button>
    <button data-c="others">关闭其他页签</button>
    <button class="danger" data-c="all">关闭所有</button>`;
  tabMenu.style.left = `${Math.min(x, innerWidth - 180)}px`;
  tabMenu.style.top = `${Math.min(y, innerHeight - 140)}px`;
  tabMenu.classList.add('on');
  tabMenu.querySelectorAll('[data-c]').forEach((b) => b.addEventListener('click', () => {
    tabMenu.classList.remove('on');
    const c = b.dataset.c;
    if (c === 'rename') {
      const label = tabs.querySelector(`.tab[data-id="${g.id}"] .tab-title`);
      if (label) renameTab(g, label);
      else activate(firstLeaf(g.root)?.id || '');
    } else if (c === 'splitH' || c === 'splitV') {
      const anchorPane = g.activeId && paneById(g.activeId) ? paneById(g.activeId) : null;
      if (anchorPane) splitPane(anchorPane, c === 'splitH' ? 'h' : 'v');
    } else if (c === 'close') {
      closeGroup(g);
    } else if (c === 'others') {
      for (const other of [...groups]) if (other.id !== g.id) closeGroup(other);
    } else if (c === 'all') {
      for (const other of [...groups]) closeGroup(other);
    }
  }));
}

document.addEventListener('click', (e) => {
  if (!ctxMenu.contains(e.target)) ctxMenu.classList.remove('on');
  if (!tabMenu.contains(e.target)) tabMenu.classList.remove('on');
});

$('#sbAdd').addEventListener('click', newFile);
$('#sbUpload')?.addEventListener('click', () => $('#filePicker').click());
$('#sbToggle').addEventListener('click', () => {
  const sb = $('#fileSidebar');
  if (sb.classList.contains('collapsed')) {
    sb.classList.remove('collapsed');
    sb.style.width = `${sbWidth}px`;
    loadTree();
  } else {
    sbWidth = parseInt(sb.style.width || sbWidth, 10);
    localStorage.setItem('pwnbox.sbWidth', String(sbWidth));
    sb.classList.add('collapsed');
  }
});
$('#fileSidebar').style.width = `${sbWidth}px`;
$('#sbResize').addEventListener('pointerdown', (e) => {
  const sb = $('#fileSidebar');
  const startX = e.clientX;
  const startW = sb.getBoundingClientRect().width;
  $('#sbResize').setPointerCapture(e.pointerId);
  sb.style.transition = 'none';
  const move = (ev) => {
    sbWidth = Math.max(140, Math.min(380, startW + ev.clientX - startX));
    sb.style.width = `${sbWidth}px`;
  };
  const up = () => {
    $('#sbResize').removeEventListener('pointermove', move);
    $('#sbResize').removeEventListener('pointerup', up);
    localStorage.setItem('pwnbox.sbWidth', String(sbWidth));
    sb.style.transition = '';
    panes.forEach((p) => p.term && fitTerm(p.term, p.el));
  };
  $('#sbResize').addEventListener('pointermove', move);
  $('#sbResize').addEventListener('pointerup', up);
});
treeEl.addEventListener('contextmenu', (e) => {
  if (!e.target.closest('.tree-row')) { e.preventDefault(); showCtx(e.clientX, e.clientY, null); }
});
treeEl.addEventListener('keydown', (e) => {
  if (e.key === 'F2' && selectedPath) {
    const row = [...treeEl.querySelectorAll('.tree-row')].find((r) => r.dataset.path === selectedPath);
    if (row) renameRow(row, { path: selectedPath, name: baseName(selectedPath), kind: 'file' });
  }
});

/* ---------- file drop ---------- */

function installDrop(el, overlay, getCwd) {
  el.addEventListener('dragover', (e) => { e.preventDefault(); overlay.classList.add('on'); });
  el.addEventListener('dragleave', (e) => { if (!el.contains(e.relatedTarget)) overlay.classList.remove('on'); });
  el.addEventListener('drop', async (e) => {
    e.preventDefault();
    overlay.classList.remove('on');
    const fromTree = e.dataTransfer.getData('text/pwnbox-path');
    if (fromTree) {
      const dest = joinPath(getCwd(), baseName(fromTree));
      try {
        await withPathMutation(
          fromTree,
          'rename',
          () => api.RenamePath(fromTree, dest),
          () => {
            clearPathTombstone(dest);
            remapOpenPaths(fromTree, dest);
          },
        );
        await loadTree();
        toast(`已移动到 ${dest}`, 'ok');
      }
      catch (err) { toast(err.message || String(err), 'error'); }
      return;
    }
    for (const file of e.dataTransfer.files) {
      try {
        const data = await fileToBase64(file);
        await api.UploadFile(joinPath(getCwd(), file.name), data);
        toast(`已上传 ${file.name}`, 'ok');
      } catch (err) { toast(err.message || String(err), 'error'); }
    }
    loadTree();
  });
}
installDrop(stack, $('#stackDrop'), () => currentDir);

function fileToBase64(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(reader.error);
    reader.onload = () => {
      const bytes = new Uint8Array(reader.result);
      let out = '';
      for (let i = 0; i < bytes.length; i += 0x8000) {
        out += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
      }
      resolve(btoa(out));
    };
    reader.readAsArrayBuffer(file);
  });
}

$('#filePicker').addEventListener('change', async (e) => {
  const picked = [...e.target.files];
  let okCount = 0;
  for (const file of picked) {
    try {
      await api.UploadFile(joinPath(currentDir, file.name), await fileToBase64(file));
      okCount += 1;
    } catch (err) { toast(err.message || String(err), 'error'); }
  }
  e.target.value = '';
  if (okCount) toast(`已上传 ${okCount} 个文件`, 'ok');
  loadTree();
});

/* ---------- events from Go ---------- */

window.runtime.EventsOn('pwnbox:terminal', (msg) => {
  const p = paneById(msg.session);
  if (!p || !p.term || p.closing) return;
  const scope = terminalEventScope(p, msg);
  if (scope.stale) return;
  if (msg.type === 'stdout' || msg.type === 'stderr') p.term.write(msg.data);
  if (msg.type === 'error') {
    const eventScope = recordAttachEvent(p, msg, 'error');
    if (eventScope.attempt && (p.attachInFlightAttempt || p.attachQueueDepth)) return;
    p.term.write(`\r\n\x1b[31m${msg.data}\x1b[0m\r\n`);
    p.conn = 'down';
    if (p.id === activeId) syncConnStatus();
  }
  // shell 正常 exit 属于预期行为，用会自愈的 toast，别把状态栏钉死
  if (msg.type === 'exit') {
    if (scope.attempt && (p.attachInFlightAttempt || p.attachQueueDepth)) {
      recordAttachEvent(p, msg, 'closed');
      return;
    }
    if (p.attachInFlight || p.attachQueueDepth) return;
    p.activeNonce = null;
    p.conn = 'exit';
    if (p.id === activeId) toast(`会话 ${p.title} 已退出`, 'warn');
  }
});
window.runtime.EventsOn('pwnbox:terminal-error', (msg) => {
  const p = paneById(msg.session);
  if (!p || !p.term || p.closing) return;
  const scope = recordAttachEvent(p, msg, 'error');
  if (scope.stale) return;
  // 当前 attach 的事件先进入 attempt；旧 session 的 nonce 事件已在上面过滤。
  if (scope.attempt && (p.attachInFlightAttempt || p.attachQueueDepth)) return;
  if (p.attachInFlight || p.attachQueueDepth) return;
  p.term.write(`\r\n\x1b[31m${msg.data}\x1b[0m\r\n`);
  p.conn = 'down';
  if (p.id === activeId) syncConnStatus();
});

async function handleTerminalClosed(p) {
  if (!p || !p.term || p.closing) return;
  if (p.suppressClosed) {
    p.suppressClosed = false;
    clearTimeout(p.suppressClosedTimer);
    return;
  }
  // AttachTerminal 自己替换旧 session 时会收到 closed；队列中的新请求
  // 已经代表最新意图，不再为它另起一条重连链。
  if (p.attachInFlight || p.attachQueueDepth) return;

  p.activeNonce = null;
  p.term.write('\r\n\x1b[90m[连接已关闭]\x1b[0m\r\n');
  p.reconnects = (p.reconnects || 0) + 1;
  if (p.reconnects > 3) {
    p.conn = 'dead';
    if (p.id === activeId) syncConnStatus();
    p.term.write('\x1b[90m[多次重连失败，请点「+ 终端」新开一个]\x1b[0m\r\n');
    return;
  }
  p.conn = 'down';
  if (p.id === activeId) syncConnStatus();
  p.term.write('\x1b[90m[正在重连…]\x1b[0m\r\n');
  const result = await queueTerminalAttach(p, p.cwd || currentDir, { reason: 'reconnect' });
  if (!result.ok || !terminalLive(p, result.generation)) return;
  p.term.write('\x1b[32m[已重连]\x1b[0m\r\n');
  const generation = result.generation;
  setTimeout(() => {
    if (terminalLive(p, generation)) p.reconnects = 0;
  }, 4000);
}

window.runtime.EventsOn('pwnbox:terminal-closed', (msg) => {
  const p = paneById(msg.session);
  if (!p || !p.term || p.closing) return;
  const scope = recordAttachEvent(p, msg, 'closed');
  if (scope.stale) return;
  if (scope.attempt && (p.attachInFlightAttempt || p.attachQueueDepth)) return;
  if (p.attachInFlight || p.attachQueueDepth) return;
  if (scope.nonce && scope.nonce !== p.activeNonce) return;
  handleTerminalClosed(p);
});

/* ---------- toolbar & navigation ---------- */

$('#newTerm').addEventListener('click', () => createTerminal('shell', currentDir));
$('#newGdb').addEventListener('click', async () => {
  const p = await createTerminal('gdb · pwndbg', currentDir, 'gdb -q\n');
  toast('pwndbg 已就绪，可 target remote 连接调试', 'ok');
});
$('#addTab').addEventListener('click', () => createTerminal('shell', currentDir));
$('#splitH').addEventListener('click', () => splitPane(activePane(), 'h'));
$('#splitV').addEventListener('click', () => splitPane(activePane(), 'v'));

// 分屏快捷键：document 捕获阶段拦截，避免被 xterm 当成普通按键发给 PTY
document.addEventListener('keydown', (e) => {
  if (!e.ctrlKey || !e.shiftKey || e.altKey) return;
  if (!$('#modalLayer').hidden || !$('#pasteLayer').hidden) return;
  const k = e.key.toLowerCase();
  if (k === 'd' || k === 'e') {
    e.preventDefault();
    e.stopPropagation();
    splitPane(activePane(), k === 'd' ? 'h' : 'v');
  }
}, true);

/* ---------- 联动调试：容器写请求 → 应用分屏开 pwndbg ---------- */

const DBG_DIR = WORKSPACE + '/.pwnbox';
let dbgBusy = false;
let dbgSeen = new Set();

async function openDebugPane(req) {
  const anchor = activePane();
  const title = req.title || 'pwndbg';
  const p = await createTerminal('gdb · ' + title, req.cwd || currentDir, req.cmd + '\n',
    anchor ? { anchor, dir: 'h' } : {});
  setStatus('联动调试已开：' + title, 'ok');
  return p;
}

async function pollDebugRequests() {
  if (dbgBusy || document.hidden) return;
  if (!panes.some((p) => p.type === 'term')) return;   // 没有终端时没必要轮询
  dbgBusy = true;
  try {
    const items = await api.ListFiles(DBG_DIR).catch(() => null);
    if (!items || !items.length) return;
    const reqs = items.filter((it) => it.kind !== 'dir' && /^req-.*\.json$/.test(it.name)).sort((a, b) => (a.name < b.name ? -1 : 1));
    for (const it of reqs) {
      if (dbgSeen.has(it.name)) continue;
      dbgSeen.add(it.name);
      let body = '';
      try { body = await api.ReadTextFile(it.path); } catch (_) { continue; }
      await api.DeletePath(it.path).catch(() => {});
      let j = null;
      try { j = JSON.parse(body); } catch (_) { continue; }
      if (j && j.cmd) await openDebugPane(j);
    }
    if (dbgSeen.size > 40) dbgSeen = new Set([...dbgSeen].slice(-20));
  } catch (_) {
    /* 忽略：容器未就绪时静默重试 */
  } finally {
    dbgBusy = false;
  }
}

setInterval(pollDebugRequests, 2000);
$('#resetBtn').addEventListener('click', async () => {
  const ok = await askConfirm({
    title: '重置沙箱',
    message: '容器内所有文件改动会丢失。确认重置？',
    okText: '重置',
    danger: true,
  });
  if (!ok) return;
  setStatus('重置中…', 'busy');
  try {
    panes.filter((p) => p.type === 'term').forEach((p) => closePane(p.id));
    await api.ResetSandbox();
    await api.CreateDirectory(WORKSPACE);
    await createTerminal('shell', WORKSPACE);
    await loadTree();
    toast('沙箱已重置', 'ok');
  } catch (err) { toast(err.message || String(err), 'error'); }
});
$('#destroyBtn').addEventListener('click', async () => {
  const ok = await askConfirm({
    title: '销毁容器',
    message: '做题容器将被销毁，容器内未落盘的内容会丢失。',
    okText: '销毁',
    danger: true,
  });
  if (!ok) return;
  try {
    panes.slice().forEach((p) => closePane(p.id));
    await api.DestroySandbox();
    toast('容器已销毁', 'warn');
  } catch (err) { toast(err.message || String(err), 'error'); }
});

function switchView(view) {
  const btn = document.querySelector(`#nav button[data-view="${view}"]`);
  if (!btn) return;
  document.querySelectorAll('#nav button').forEach((b) => b.classList.toggle('active', b === btn));
  document.querySelectorAll('.view').forEach((v) => v.classList.toggle('active', v.id === `view-${view}`));
  if (view === 'images') { refreshImages(); refreshDisk(); }
  if (view === 'settings') refreshSettings();
  if (view === 'about') initAbout();
}
$('#nav').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-view]');
  if (btn) switchView(btn.dataset.view);
});
$('#envSwitch').addEventListener('click', () => switchView('images'));

/* ---------- about ---------- */

let aboutReady = false;

function openExternal(url) {
  const rt = window.runtime || {};
  if (rt.BrowserOpenURL) rt.BrowserOpenURL(url);
  else window.open(url, '_blank');
}

function initAbout() {
  if (!aboutReady) {
    aboutReady = true;

    // 点邮箱复制，避免手抄错
    $('#aboutMail').addEventListener('click', (e) => {
      e.preventDefault();
      const mail = e.currentTarget.textContent.trim();
      navigator.clipboard?.writeText(mail)
        .then(() => toast('已复制邮箱', 'ok'), () => toast(mail));
    });

    $('#aboutLinks').addEventListener('click', (e) => {
      const btn = e.target.closest('button');
      if (btn?.dataset.url) openExternal(btn.dataset.url);
    });
  }

  if ($('#aboutVersion').textContent === '—') {
    api.AppVersion()
      .then((v) => { $('#aboutVersion').textContent = typeof v === 'string' && v ? v : '—'; })
      .catch(() => {});
  }
}

/* ---------- window controls (frameless) ---------- */

const winRT = window.runtime || {};
$('#winMin').addEventListener('click', () => winRT.WindowMinimise && winRT.WindowMinimise());
$('#winMax').addEventListener('click', () => winRT.WindowToggleMaximise && winRT.WindowToggleMaximise());
$('#winClose').addEventListener('click', () => winRT.Quit && winRT.Quit());

/* ---------- storage ---------- */

function fmtBytes(n) {
  if (!n || n < 0) return '—';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return `${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${units[i]}`;
}

async function refreshDisk() {
  try {
    const d = await api.DiskUsage();
    $('#diskDir').textContent = d.dataDir || '—';
    $('#diskDir').title = d.dataDir || '';
    $('#diskVM').textContent = fmtBytes(d.vmBytes);
    $('#diskImages').textContent = fmtBytes(d.imagesBytes);
    $('#diskKernels').textContent = fmtBytes(d.kernelsBytes);
    $('#diskTotal').textContent = fmtBytes(d.totalBytes);
    const used = d.diskTotal ? ((d.diskTotal - d.diskFree) / d.diskTotal) * 100 : 0;
    $('#diskFree').textContent = d.diskTotal
      ? `磁盘已用 ${used.toFixed(0)}% · 可用 ${fmtBytes(d.diskFree)} / ${fmtBytes(d.diskTotal)}`
      : `可用 ${fmtBytes(d.diskFree)}`;
    $('#diskBar').style.width = `${Math.max(1.5, Math.min(100, used)).toFixed(1)}%`;
  } catch (err) {
    $('#diskDir').textContent = err.message || String(err);
  }
}
$('#diskRefresh') && $('#diskRefresh').addEventListener('click', refreshDisk);
$('#diskOpen') && $('#diskOpen').addEventListener('click', () => api.OpenDataDir().catch((e) => toast(e.message || String(e), 'error')));

async function refreshDataDir() {
  try {
    $('#setDataDir').textContent = await api.DataDir();
    $('#setDataDir').title = $('#setDataDir').textContent;
    $('#setDataDirDefault').textContent = await api.DefaultDataDir();
  } catch (err) { $('#setDataDir').textContent = err.message || String(err); }
}
$('#pickDataDir').addEventListener('click', async () => {
  try {
    const dir = await api.PickDataDir();
    if (!dir) return;
    toast('正在迁移数据…', 'busy');
    await api.SetDataDir(dir);
    await refreshDataDir();
    toast('数据目录已切换，重启应用后生效', 'ok');
  } catch (err) { toast(err.message || String(err), 'error'); }
});
$('#usePortableDir').addEventListener('click', async () => {
  try {
    const dir = await api.DefaultDataDir();
    const ok = await askConfirm({
      title: '切换数据目录',
      message: '将数据目录恢复为默认位置？镜像与内核会复制过去，虚拟机磁盘将重建。',
      detail: dir,
      okText: '继续',
    });
    if (!ok) return;
    toast('正在迁移数据…', 'busy');
    await api.SetDataDir(dir);
    await refreshDataDir();
    toast('数据目录已切换，重启应用后生效', 'ok');
  } catch (err) { toast(err.message || String(err), 'error'); }
});
$('#openDataDir').addEventListener('click', () => api.OpenDataDir().catch((e) => toast(e.message || String(e), 'error')));

/* ---------- 网络代理 ---------- */

const proxyFieldSelectors = ['#proxyMode', '#proxyScheme', '#proxyHost', '#proxyPort', '#proxyUsername', '#proxyPassword'];
let proxyEditGeneration = 0;
let proxyLoadGeneration = 0;
let proxyLoaded = false;
let proxyDirty = false;
let proxySaving = false;

function proxyFields() {
  return proxyFieldSelectors.map((selector) => $(selector)).filter(Boolean);
}

function setProxyFormDisabled(disabled) {
  for (const el of proxyFields()) el.disabled = disabled;
  const save = $('#proxySave');
  if (save) save.disabled = disabled || proxySaving;
}

function syncProxyManualFields() {
  const mode = $('#proxyMode')?.value || 'auto';
  const manual = mode === 'manual';
  const fields = $('#proxyManualFields');
  if (fields) fields.hidden = !manual;
  const hint = $('#proxyHint');
  if (hint) {
    hint.textContent = manual
      ? '手动模式按填写的 HTTP 或 SOCKS5 地址连接；账号和密码可留空。'
      : mode === 'direct'
        ? '强制直连，不使用环境变量、系统代理或本地探测到的代理。'
        : '自动模式优先使用系统代理，必要时探测本地常见代理端口；失效候选会在后续请求重新探测。';
  }
}

function setProxyStatus(text, kind = '') {
  const el = $('#proxyStatus');
  if (!el) return;
  el.textContent = text || '';
  el.dataset.kind = kind;
  el.title = text || '';
}

function markProxyEdited() {
  proxyEditGeneration += 1;
  proxyDirty = true;
  if (proxyLoaded && !proxySaving) setProxyStatus('有未保存修改', 'busy');
}

function applyProxySettings(v) {
  const mode = ['auto', 'direct', 'manual'].includes(v.mode) ? v.mode : 'auto';
  $('#proxyMode').value = mode;
  $('#proxyScheme').value = v.scheme || v.type || 'http';
  $('#proxyHost').value = v.host || '';
  $('#proxyPort').value = v.port || '';
  $('#proxyUsername').value = v.username || '';
  $('#proxyPassword').value = v.password || '';
  syncProxyManualFields();
}

async function refreshProxySettings() {
  if (!api.ProxySettings) {
    proxyLoaded = true;
    setProxyFormDisabled(false);
    return null;
  }
  const requestGeneration = ++proxyLoadGeneration;
  const editGeneration = proxyEditGeneration;
  const dirtyAtStart = proxyDirty;
  if (!proxyLoaded) {
    setProxyFormDisabled(true);
    setProxyStatus('读取中…', 'busy');
  }
  try {
    const v = await api.ProxySettings();
    if (requestGeneration !== proxyLoadGeneration) return null;
    const canApply = !dirtyAtStart && !proxyDirty && editGeneration === proxyEditGeneration;
    if (canApply) {
      applyProxySettings(v);
      proxyDirty = false;
    }
    proxyLoaded = true;
    if (!proxySaving) setProxyFormDisabled(false);
    if (canApply) {
      const effective = v.effectiveProxy || v.effective || '';
      setProxyStatus(effective ? `当前：${effective}` : '', effective ? 'ok' : '');
    } else if (proxyDirty) {
      setProxyStatus('有未保存修改', 'busy');
    }
    return v;
  } catch (err) {
    if (requestGeneration === proxyLoadGeneration) {
      proxyLoaded = true;
      if (!proxyDirty) setProxyStatus(err.message || String(err), 'error');
    }
    return null;
  } finally {
    if (requestGeneration === proxyLoadGeneration && !proxySaving) setProxyFormDisabled(false);
  }
}

for (const el of proxyFields()) {
  const event = el.tagName === 'SELECT' ? 'change' : 'input';
  el.addEventListener(event, markProxyEdited);
}
$('#proxyMode')?.addEventListener('change', syncProxyManualFields);
setProxyFormDisabled(true);

$('#proxySave')?.addEventListener('click', async () => {
  if (!api.SaveProxySettings || proxySaving || !proxyLoaded) return;
  const btn = $('#proxySave');
  const saveGeneration = proxyEditGeneration;
  const values = {
    mode: $('#proxyMode').value,
    scheme: $('#proxyScheme').value,
    type: $('#proxyScheme').value,
    host: $('#proxyHost').value.trim(),
    port: $('#proxyPort').value.trim(),
    username: $('#proxyUsername').value,
    password: $('#proxyPassword').value,
  };
  proxySaving = true;
  ++proxyLoadGeneration; // 使保存开始前已在途的加载响应失效
  setProxyFormDisabled(false);
  setProxyStatus('保存中…', 'busy');
  try {
    await api.SaveProxySettings(values);
    const editedDuringSave = proxyEditGeneration !== saveGeneration;
    if (!editedDuringSave) {
      proxyDirty = false;
      await refreshProxySettings();
      setProxyStatus('已保存，立即生效', 'ok');
    } else {
      // 保存的是旧快照；用户后来输入的字段继续保留，等待下一次保存。
      proxyDirty = true;
      setProxyStatus('已保存，但仍有未保存修改', 'busy');
    }
    toast('网络代理设置已保存', 'ok');
  } catch (err) {
    setProxyStatus(err.message || String(err), 'error');
    toast(err.message || String(err), 'error');
  } finally {
    proxySaving = false;
    setProxyFormDisabled(false);
  }
});

/* ---------- 专业设置 ----------
   常规设置页只留一个入口：这些参数直接进 QEMU 命令行与端口绑定，
   堆在日常设置里迟早被误改。进之前先弹风险确认，进去后每行右侧显示「实际生效值」，
   这样「留空」到底会发生什么一目了然。 */

const advLayer = $('#advLayer');

function setEffText(sel, text) {
  const el = $(sel);
  if (!el) return;
  el.textContent = text || '—';
  el.title = text || '';
}

async function loadAdvancedSettings() {
  try {
    const v = await api.AdvancedSettings();
    $('#advQemuDir').value = v.qemuDir || '';
    $('#advQemuBios').value = v.qemuBios || '';
    $('#advProxyBind').value = v.proxyBind || '';
    $('#advDaemonAddr').value = v.daemonAddr || '';
    setEffText('#advQemuEff', v.effectiveQemu || '未找到（需装 QEMU）');
    setEffText('#advBiosEff', v.effectiveBios || '未找到（需装 QEMU）');
    setEffText('#advProxyEff', v.effectiveProxy || '127.0.0.1');
    setEffText('#advDaemonEff', v.effectiveDaemon || '127.0.0.1:19735');
    $('#advFoot').textContent = `设置文件：${v.settingsPath || '（尚未生成，保存后出现）'}\n数据目录：${v.dataDir || '—'}`;
    return v;
  } catch (err) {
    toast(err.message || String(err), 'error');
    return null;
  }
}

function closeAdvanced() { advLayer.hidden = true; }

$('#openAdvanced') && $('#openAdvanced').addEventListener('click', async () => {
  const ok = await askConfirm({
    title: '进入专业设置',
    message: '此处配置 QEMU 启动参数与本地服务端口，配置错误将导致沙箱无法启动或界面无法连接本地服务。\n右侧灰字是当前实际生效的值；全部留空即恢复自动探测。',
    detail: '如不确定，请点击「取消」以保留当前配置。',
    okText: '我了解，继续',
    danger: true,
  });
  if (!ok) return;
  if (!(await loadAdvancedSettings())) return;
  advLayer.hidden = false;
  loadVMs();
  $('#advQemuDir').focus();
  $('#advQemuDir').select();
});

/* ---------- 运行中的虚拟机 ----------
   多次安装，或上次进程被强制结束/崩溃退出后，QEMU 可能仍在后台占用端口与磁盘镜像，
   导致下次启动失败。此处如实列出（区分当前数据目录与来源不明），
   关闭统一走 daemon 优雅停机（先 sync，再让来宾关机）。 */

let vmBusy = false;

function vmRow(v) {
  const who = v.ours
    ? '<span class="who ours">本数据目录</span>'
    : '<span class="who foreign">来源不明</span>';
  const name = v.name ? `<code>${esc(v.name)}</code>` : '<code>（无状态记录）</code>';
  const pid = `<span>PID ${v.pid}</span>`;
  const extra = [];
  if (v.alive === false) extra.push('进程已退出，状态未清');
  if (v.agentPort) extra.push(`agent ${v.agentPort}`);
  if (!v.name && v.exe) extra.push(esc(v.exe));
  if (v.startedAt) extra.push(`启动于 ${esc(v.startedAt)}`);
  return `<div class="adv-vm-row">${who}${name}${pid}<span>${extra.join(' · ')}</span></div>`;
}

async function loadVMs() {
  const list = $('#advVmList');
  if (!list) return null;
  setEffText('#advVmMeta', '读取中…');
  try {
    const rep = await api.VMProcesses();
    const vms = (rep.vms || []);
    const orphans = (rep.orphans || []);
    const alive = vms.filter((v) => v.alive !== false).length;
    if (!vms.length && !orphans.length) {
      list.innerHTML = '<div class="adv-vm-empty">没有正在运行的虚拟机。</div>';
      setEffText('#advVmMeta', `0 台 · ${rep.home || ''}`);
    } else {
      list.innerHTML = vms.map(vmRow).concat(orphans.map(vmRow)).join('');
      const parts = [`${alive} 台在跑`];
      if (orphans.length) parts.push(`${orphans.length} 个来源不明`);
      setEffText('#advVmMeta', parts.join(' · '));
    }
    return { vms, orphans };
  } catch (err) {
    list.innerHTML = '';
    setEffText('#advVmMeta', '读取失败');
    toast(err.message || String(err), 'error');
    return null;
  }
}

$('#advVmRefresh') && $('#advVmRefresh').addEventListener('click', () => { loadVMs(); });

$('#advVmStop') && $('#advVmStop').addEventListener('click', async () => {
  if (vmBusy) return;
  const rep = await loadVMs();
  if (!rep) return;
  // 只停确认属于本数据目录的；来源不明的要用户明确同意才动
  const names = rep.vms.filter((v) => v.alive !== false && v.name).map((v) => v.name);
  const orphanPids = rep.orphans.map((v) => v.pid);
  if (!names.length && !orphanPids.length) {
    toast('没有需要关闭的虚拟机', 'ok');
    return;
  }
  let foreign = false;
  if (orphanPids.length) {
    foreign = await askConfirm({
      title: '还有来源不明的 QEMU',
      message: `检测到 ${orphanPids.length} 个无状态记录的 QEMU 进程（可能来自其他安装实例、旧数据目录或外部程序）。`,
      detail: '这些进程同样占用端口与磁盘镜像。确认一并关闭吗？如无法确认归属，请选择「取消」，仅关闭当前数据目录下的虚拟机。',
      okText: '全部关闭',
      danger: true,
    });
    // 选取消：只关本数据目录的，不动来源不明的
  }
  vmBusy = true;
  const btn = $('#advVmStop');
  btn.disabled = true;
  try {
    const pids = foreign ? orphanPids : [];
    const res = await api.StopVMProcesses(names, pids, foreign);
    const failed = (res.failed || []);
    if (failed.length) {
      toast(`关闭了 ${res.stopped} 台，${failed.length} 台失败：${failed[0].error}`, 'error');
    } else {
      toast(`已关闭 ${res.stopped} 台虚拟机`, 'ok');
    }
    await loadVMs();
  } catch (err) {
    toast(err.message || String(err), 'error');
  } finally {
    vmBusy = false;
    btn.disabled = false;
  }
});

/* 专业设置里的路径行带「浏览…」：能用选择器就别让人手打路径。
   选完不立刻保存，保存时后端仍会校验（缺 exe / 缺 bios / 含逗号都会被拦）。 */
document.querySelectorAll('.adv-pick').forEach((btn) => {
  btn.addEventListener('click', async () => {
    const input = $('#' + btn.dataset.pick);
    if (!input) return;
    try {
      const dir = await api.PickFolder(btn.dataset.title || '选择目录', input.value.trim());
      if (!dir) return;
      input.value = trimHostDir(dir);
      input.focus();
    } catch (err) {
      toast(err.message || String(err), 'error');
    }
  });
});

$('#advCancel').addEventListener('click', closeAdvanced);
advLayer.addEventListener('click', (e) => { if (e.target === advLayer) closeAdvanced(); });

$('#advSave').addEventListener('click', async () => {
  const btn = $('#advSave');
  btn.disabled = true;
  toast('正在应用专业设置…', 'busy');
  try {
    await api.SaveAdvancedSettings({
      qemuDir: $('#advQemuDir').value.trim(),
      qemuBios: $('#advQemuBios').value.trim(),
      proxyBind: $('#advProxyBind').value.trim(),
      daemonAddr: $('#advDaemonAddr').value.trim(),
    });
    closeAdvanced();
    toast('专业设置已保存', 'ok');
    await loadAdvancedSettings();
    refreshEndpoints();
    refreshSettings();
  } catch (err) {
    // daemon 地址切不过去时后端会回滚，这里只需把原因说清楚
    toast(err.message || String(err), 'error');
  } finally {
    btn.disabled = false;
  }
});

$('#advReset').addEventListener('click', async () => {
  const ok = await askConfirm({
    title: '恢复默认',
    message: '清空全部覆盖项，回到自动探测？如果本地服务地址被改过，会切回默认端口。',
    okText: '恢复默认',
    danger: true,
  });
  if (!ok) return;
  const btn = $('#advReset');
  btn.disabled = true;
  try {
    await api.ResetAdvancedSettings();
    await loadAdvancedSettings();
    toast('已恢复默认', 'ok');
    refreshEndpoints();
    refreshSettings();
  } catch (err) {
    toast(err.message || String(err), 'error');
  } finally {
    btn.disabled = false;
  }
});

/* 设置页顶部的地址展示：跟着实际解析结果走，不再写死 19735 / 9222 */
async function refreshEndpoints() {
  try {
    const env = await api.RuntimeEnv();
    if (env && env.PWNBOX_ADDR) $('#setDaemonAddr').textContent = env.PWNBOX_ADDR;
    if (env && env.PWNBOX_RAW) $('#setRawEndpoint').textContent = `POST http://${env.PWNBOX_RAW}/raw`;
  } catch (err) {
    if ($('#setDaemonAddr')) $('#setDaemonAddr').textContent = err.message || String(err);
  }
}

$('#themeBtn').addEventListener('click', () => {
  const dark = document.documentElement.classList.toggle('dark');
  localStorage.setItem('pwnbox.theme', dark ? 'dark' : 'light');
});
if (localStorage.getItem('pwnbox.theme') === 'dark') document.documentElement.classList.add('dark');

const RAW_SNIPPET = `await fetch('http://127.0.0.1:9222/raw', {
  method: 'POST', headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ action: 'click', selector: '#newTerm' })
});`;
function syncRawUI(on) {
  $('#rawBtn').textContent = on ? 'AI 接管中' : 'AI 接管';
  $('#rawBtn').classList.toggle('on', on);
  $('#rawBtn').setAttribute('aria-pressed', String(on));
  $('#setRaw').textContent = on ? '已开放 · 127.0.0.1:9222' : '未开放';
  const st = $('#stRaw');
  if (st) st.textContent = on ? '127.0.0.1:9222 · 已开放' : '127.0.0.1:9222 · 未开放';
}
$('#rawBtn').addEventListener('click', async () => {
  const btn = $('#rawBtn');
  btn.disabled = true;
  try {
    const on = await api.ToggleRawControl();
    syncRawUI(on);
    toast(on ? 'AI 接管已开放 · 127.0.0.1:9222' : 'AI 接管已关闭', 'ok');
  } catch (err) {
    toast(err.message || String(err), 'error');
  } finally { btn.disabled = false; }
});
$('#copyRaw').addEventListener('click', () => {
  navigator.clipboard?.writeText(RAW_SNIPPET)
    .then(() => toast('已复制接入示例', 'ok'))
    .catch(() => toast('复制失败，请手动选中复制', 'error'));
});

async function refreshRawLog() {
  try {
    const [p, text] = await Promise.all([api.RawLogPath(), api.ReadRawLog()]);
    $('#setRawLogPath').textContent = p;
    $('#setRawLogPath').title = p;
    const lines = text.split('\n').filter(Boolean);
    const box = $('#rawLogBox');
    if (!lines.length) { box.textContent = '尚无外部操作记录'; box.classList.remove('has'); return; }
    box.classList.add('has');
    box.textContent = lines.slice(-30).join('\n'); // 只显示最近 30 条，完整内容用「打开日志」
    box.scrollTop = box.scrollHeight;
  } catch (err) {
    $('#rawLogBox').textContent = '读取失败：' + (err.message || String(err));
  }
}
$('#openRawLog').addEventListener('click', () => api.OpenRawLog().catch((e) => toast(e.message || String(e), 'error')));
$('#clearRawLog').addEventListener('click', async () => {
  const ok = await askConfirm({
    title: '清空外部操作日志',
    message: '清空后无法恢复，确认清空外部操作日志？',
    okText: '清空',
  });
  if (!ok) return;
  try { await api.ClearRawLog(); refreshRawLog(); toast('外部操作日志已清空', 'ok'); }
  catch (e) { toast(e.message || String(e), 'error'); }
});

async function refreshImages() {
  const list = $('#imageList');
  list.innerHTML = '<div class="panel">读取中…</div>';
  try {
    const images = await api.ListImages();
    const current = await api.CurrentImage();
    if (!images.length) { list.innerHTML = '<div class="panel">暂无可用镜像，请先导入离线镜像包</div>'; return; }
    list.innerHTML = images.map((im) => {
      const tag = `${im.name}:${im.tag}`;
      const active = tag === current;
      return `<div class="panel"><div class="section-head"><span class="section-title">${esc(tag)}</span>${active ? '<span class="tag ok">当前</span>' : ''}</div>
        <div class="kv"><label>架构</label><span>amd64</span></div>
        <div class="kv"><label>大小</label><span>${(im.size / 1048576).toFixed(0)} MiB</span></div>
        <div class="kv"><label>Digest</label><span class="mono">${esc(im.digest.slice(0, 24))}…</span></div>
        <button class="btn sm ${active ? '' : 'primary'}" data-img="${esc(tag)}" ${active ? 'disabled' : ''}>${active ? '使用中' : '使用此环境'}</button></div>`;
    }).join('');
    list.querySelectorAll('[data-img]').forEach((b) => b.addEventListener('click', async () => {
      try {
        await api.UseImage(b.dataset.img);
        $('#envName').textContent = b.dataset.img;
        $('#stEnv').textContent = b.dataset.img;
        toast('已切换镜像，点击「重置」生效', 'ok');
        refreshImages();
      } catch (err) { toast(err.message || String(err), 'error'); }
    }));
  } catch (err) { list.innerHTML = `<div class="panel">${esc(err.message || String(err))}</div>`; }
}
$('#refreshImages').addEventListener('click', refreshImages);

/* ---------- 离线镜像导入 ---------- */

const fmtMB = (n) => (n / 1048576).toFixed(0);

window.runtime.EventsOn('pwnbox:import', (p) => {
  const bar = $('#importBar');
  if (!bar) return;
  bar.hidden = false;
  const pct = Math.max(0, Math.min(100, p.percent || 0));
  $('#importFill').style.width = pct + '%';
  $('#importFill').style.background = 'var(--primary-soft)';
  $('#importText').textContent = p.done
    ? '传输完成，正在校验镜像…'
    : `导入中 ${pct}%（${fmtMB(p.read)} / ${fmtMB(p.total)} MB）`;
});

$('#importImage').addEventListener('click', async () => {
  const btn = $('#importImage');
  if (btn.disabled) return;
  btn.disabled = true;
  btn.textContent = '导入中…';

  const bar = $('#importBar');
  bar.hidden = false;
  $('#importFill').style.width = '0%';
  $('#importFill').style.background = 'var(--primary-soft)';
  $('#importText').textContent = '正在选择镜像包…';

  try {
    const im = await (via || api.ImportImage)();
    if (!im || !im.name) {           // 用户取消选择
      toast('已取消导入', 'warn');
      bar.hidden = true;
      return;
    }
    $('#importFill').style.width = '100%';
    $('#importText').textContent = `已导入 ${im.name}:${im.tag}`;
    toast(`已导入 ${im.name}:${im.tag}`, 'ok');
    await refreshImages();
    await refreshDisk();
    setTimeout(() => { if (!btn.disabled) bar.hidden = true; }, 5000);
  } catch (err) {
    const msg = (err && err.message) || String(err);
    $('#importFill').style.width = '100%';
    $('#importFill').style.background = 'var(--danger-soft)';
    $('#importText').textContent = '导入失败：' + msg;
    toast(msg, 'error');
  } finally {
    btn.disabled = false;
    btn.textContent = '导入离线包';
  }
});

async function refreshSettings() {
  try {
    const raw = await api.DaemonHealth();
    const h = JSON.parse(raw);
    const dep = (h.dependencies || []).find((d) => d.name === 'Accelerator');
    const hwOK = dep?.status === 'ok';
    const reported = /^(KVM|HVF|WHPX)\b/i.exec(dep?.detail || '')?.[1]?.toUpperCase();
    const accel = hwOK
      ? (reported || (hostPlatform === 'darwin' ? 'HVF' : hostPlatform === 'linux' ? 'KVM' : 'WHPX'))
      : 'TCG';
    $('#setHealth').textContent = hwOK ? '正常' : (dep?.detail || '检查中');
    $('#setAccel').textContent = hwOK ? `${accel} 硬件加速` : 'TCG 软件模拟';
    $('#stAccel').textContent = accel;
  } catch (err) { $('#setHealth').textContent = err.message || String(err); }
  const rawOn = await api.RawControlEnabled();
  syncRawUI(rawOn);
  refreshRawLog();
  try {
    const release = await api.ReleaseOnClose();
    $('#releaseToggle').checked = release;
    updateReleaseHint(release);
  } catch (err) { $('#releaseHint').textContent = err.message || String(err); }
  refreshAiMode();
  refreshDataDir();
  refreshProxySettings();
  refreshEndpoints();
  try { if ($('#setVersion')) $('#setVersion').textContent = await api.AppVersion(); } catch (_) {}
  try { $('#updCurrent').textContent = await api.AppVersion(); } catch (_) {}
  renderSettingsComponents();
  if (!window.__updChecked) { window.__updChecked = true; checkUpdate(true); }
}
$('#setRaw').textContent = '未开放';

/* ---------- 更新 ---------- */

function renderUpdate(st) {
  $('#updCurrent').textContent = st.current || '—';
  $('#updLatest').textContent = st.latest || '未知';
  const mode = st.updateMode || (st.canAutoUpdate ? 'in-place' : 'manual');
  const apply = $('#updApply');
  apply.dataset.mode = mode;
  if (!st.hasUpdate) {
    $('#updSize').textContent = '—';
    apply.hidden = true;
    $('#updHint').textContent = st.note || '已是最新版本';
    return;
  }
  $('#updSize').textContent = `${fmtBytes(st.downloadSize)}${st.patchAsset ? ' · 差分补丁' : ' · 完整程序'}`;
  if (mode === 'in-place') {
    $('#updHint').textContent = st.components
      ? `程序更新后再装 ${st.components} 个落后组件（见下方列表），镜像与虚拟机体不在程序更新里。`
      : '只替换程序本体，镜像与虚拟机体不受影响。';
    apply.textContent = '下载并安装';
    apply.hidden = false;
  } else if (mode === 'manual') {
    $('#updHint').textContent = st.note || '当前平台需要下载完整应用包并手动安装。';
    apply.textContent = '下载安装包';
    apply.hidden = false;
  } else {
    $('#updHint').textContent = st.note || '当前平台暂不支持应用内更新，请手动下载。';
    apply.hidden = true;
  }
}

async function checkUpdate(quiet) {
  const btn = $('#updCheck');
  if (!quiet) {
    btn.disabled = true;
    btn.textContent = '检查中…';
    $('#updLatest').textContent = '检查中…';
  }
  try {
    const st = await api.CheckUpdate();
    renderUpdate(st);
    if (!quiet) toast(st.hasUpdate ? `发现新版本 ${st.latest}` : '已是最新版本', 'ok');
  } catch (err) {
    const msg = (err && err.message) || String(err);
    $('#updLatest').textContent = '检查失败';
    $('#updHint').textContent = msg;
    if (!quiet) toast(msg, 'error');
  } finally {
    if (!quiet) { btn.disabled = false; btn.textContent = '检查更新'; }
  }
}

$('#updCheck').addEventListener('click', () => checkUpdate(false));

// 宿主路径分隔符：盘符（C:\ 或 C:/）与 UNC（\\server\share）用反斜杠，其余按 Unix 处理。
function hostPathSep(p) {
  const s = String(p || '');
  return (/^(?:[a-zA-Z]:[\\/]|\\\\)/.test(s) || (s.includes('\\') && !s.startsWith('/'))) ? '\\' : '/';
}

// 去掉目录末尾分隔符，但保留根目录（/、C:\、C:/），避免把 D:\ 裁成盘符相对路径 D:。
function trimHostDir(p) {
  const s = String(p || '').trim();
  if (/^(?:[a-zA-Z]:)?[\\/]$/.test(s)) return s;
  return s.replace(/[\\/]+$/, '');
}

function joinHostPath(base, ...parts) {
  const raw = String(base || '').trim();
  const tail = parts
    .map((p) => String(p ?? '').trim().replace(/^[\\/]+|[\\/]+$/g, ''))
    .filter(Boolean);
  if (!raw) return tail.join('/');
  const sep = hostPathSep(raw);
  const stripped = sep === '\\'
    ? raw.replace(/\//g, '\\').replace(/\\+$/, '')
    : raw.replace(/\/+$/, '');
  if (!stripped || /^[a-zA-Z]:$/.test(stripped)) {
    const prefix = stripped + sep;
    return tail.length ? prefix + tail.join(sep) : prefix;
  }
  return [stripped, ...tail].join(sep);
}

// macOS .app 形态：可执行文件在 <App>.app/Contents/MacOS/ 下，安装位置是 .app 的父目录，
// 数据目录默认在 ~/Library/Application Support/pwnbox/data，不随安装位置派生。
function isMacAppBundle(st) {
  if (!st) return false;
  const payloadDir = String(st.payload_dir || '').replace(/\\/g, '/');
  if (/\.app\/Contents\/(?:MacOS|Resources\/payload)$/i.test(payloadDir)) return true;
  return hostPlatform === 'darwin' && /\/Library\/Application Support\/pwnbox\/data\/?$/.test(String(st.default_data_dir || ''));
}

function localDateStamp(d = new Date()) {
  const m = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  return `${d.getFullYear()}${m}${day}`;
}

$('#exportComp')?.addEventListener('click', async () => {
  const btn = $('#exportComp');
  if (btn.disabled) return;
  btn.disabled = true;
  btn.textContent = '导出中…';
  try {
    const dir = trimHostDir(await api.DataDir());
    if (!dir) throw new Error('无法确定数据目录，请先在「数据目录」面板确认路径');
    const dst = joinHostPath(dir, 'export', `pwnbox-components-${localDateStamp()}.zip`);
    await api.ExportComponents(dst);
    const open = await askConfirm({
      title: '离线包已导出',
      message: '组件离线包已生成（不含虚拟机磁盘）。',
      detail: dst,
      okText: '打开数据目录',
      cancelText: '关闭',
    });
    if (open) await api.OpenDataDir();
  } catch (err) {
    toast((err && err.message) || String(err), 'error');
  } finally {
    btn.disabled = false;
    btn.textContent = '导出离线包';
  }
});

// 导入离线包：解压到数据目录，组件状态随后自动刷新
async function importBundle(btn) {
  const label = btn ? btn.textContent : '';
  if (importBusy || compFetchBusy) {
    toast('已有组件正在安装，请等待完成', 'warn');
    return;
  }
  if (btn) { btn.disabled = true; btn.textContent = '导入中…'; }
  document.querySelectorAll('button[data-comp], button[data-import]').forEach((b) => { b.disabled = true; });
  compProgressTarget = $('#setupWizard')?.hidden ? 'settings' : 'wizard';
  // 离线包里带的不只是散文件，往往还有一个 500MB+ 的镜像 tar：
  // 同样要把 Go 侧的字节进度接上，否则「解压离线包」会在 5% 上钉死好几分钟。
  importBusy = true;
  importStartAt = Date.now();
  importLast = { pct: 0, read: 0, total: 0, done: false };
  transferActive = false;
  transferSpan = [85, 96];
  const { bar, txt } = compProgressEls();
  if (bar) bar.hidden = false;
  const clock = setInterval(renderWizardImport, 1000);
  try {
    const note = await api.ImportBundleDialog();
    if (note !== '已取消') {
      if (txt) {
        txt.style.color = note ? 'var(--danger)' : '';
        txt.textContent = note ? `离线包已导入，注意：${note}` : '离线包已导入';
      }
      if (!note && bar) bar.hidden = true;
      toast(note ? `离线包已导入，注意：${note}` : '离线包已导入', note ? 'error' : 'ok');
    } else if (bar) {
      bar.hidden = true;
    }
  } catch (err) {
    const msg = (err && err.message) || String(err);
    if (txt) { txt.style.color = 'var(--danger)'; txt.textContent = '导入失败：' + msg; }
    toast(msg, 'error');
  } finally {
    clearInterval(clock);
    importBusy = false;
    compProgressTarget = null;
    transferActive = false;
    transferSpan = [0, 100];
    if (btn) { btn.disabled = false; btn.textContent = label; }
    await Promise.all([renderComponents(), renderSettingsComponents()]);
  }
}

$('#importComp')?.addEventListener('click', (e) => importBundle(e.currentTarget));
$('#setupBundleImport')?.addEventListener('click', (e) => importBundle(e.currentTarget));

$('#updManual').addEventListener('click', () => {
  try { api.OpenReleases(); } catch (_) { window.runtime?.BrowserOpenURL?.('https://github.com/ProbiusOfficial/pwnbox/releases/latest'); }
});

$('#updApply').addEventListener('click', async () => {
  const btn = $('#updApply');
  if (btn.disabled) return;
  const manual = btn.dataset.mode === 'manual';
  const ok = await askConfirm({
    title: manual ? '下载应用安装包' : '下载并安装更新',
    message: manual
      ? '下载并校验完成后会保存到 Downloads 或用户配置目录，请按提示手动替换。'
      : '更新完成后应用会自动重启，当前终端会话会中断（容器内的文件不受影响）。',
    okText: manual ? '开始下载' : '开始更新',
  });
  if (!ok) return;

  btn.disabled = true;
  btn.textContent = manual ? '下载中…' : '更新中…';
  $('#updCheck').disabled = true;
  $('#updBar').hidden = false;
  $('#updFill').style.width = '0%';
  $('#updFill').style.background = 'var(--primary-soft)';
  $('#updText').textContent = '准备…';

  try {
    await api.ApplyUpdate();
    if (manual) toast('安装包已下载并校验，请按提示手动替换', 'ok');
  } catch (err) {
    const msg = (err && err.message) || String(err);
    $('#updFill').style.width = '100%';
    $('#updFill').style.background = 'var(--danger-soft)';
    $('#updText').textContent = '更新失败：' + msg;
    toast(msg, 'error');
  } finally {
    btn.disabled = false;
    btn.textContent = manual ? '下载安装包' : '下载并安装';
    $('#updCheck').disabled = false;
  }
});

window.runtime?.EventsOn?.('pwnbox:update', (p) => {
  if (!p) return;
  const bar = $('#updBar');
  if (!bar) return;
  bar.hidden = false;
  $('#updFill').style.width = `${p.pct || 0}%`;
  $('#updText').textContent = p.msg || p.phase || '';
  if (p.phase === 'error') {
    $('#updFill').style.background = 'var(--danger-soft)';
    toast(p.msg || '更新失败', 'error');
  }
});

function updateReleaseHint(release) {
  $('#releaseHint').textContent = release
    ? '关闭窗口即停止虚拟机，释放内存；下次启动需冷启约 1 分钟'
    : '关闭窗口仅断开终端，虚拟机保持后台运行，下次启动可直接恢复连接';
}

$('#releaseToggle').addEventListener('change', async (e) => {
  const on = e.target.checked;
  try {
    await api.SetReleaseOnClose(on);
    updateReleaseHint(on);
    toast(on ? '关闭窗口时将释放沙箱内存' : '关闭窗口时保留沙箱', 'ok');
  } catch (err) {
    e.target.checked = !on;
    toast(err.message || String(err), 'error');
  }
});

/* ---------- RAW control ---------- */

function feed(action, detail, ok = true) {
  const body = $('#rawFeedBody');
  const line = document.createElement('div');
  line.innerHTML = `<span class="ev">${esc(action)}</span> ${esc(detail)} <span style="color:${ok ? 'var(--success)' : 'var(--danger)'}">${ok ? 'OK' : 'ERR'}</span>`;
  body.appendChild(line);
  body.scrollTop = body.scrollHeight;
  $('#rawFeed').classList.add('on');
  clearTimeout(feed.timer);
  feed.timer = setTimeout(() => $('#rawFeed').classList.remove('on'), 4500);
}
$('#rawFeedClose').addEventListener('click', () => $('#rawFeed').classList.remove('on'));

function focusMark(el) {
  document.querySelectorAll('.raw-focus').forEach((x) => x.classList.remove('raw-focus'));
  if (el) {
    el.classList.add('raw-focus');
    setTimeout(() => el.classList.remove('raw-focus'), 1800);
    el.scrollIntoView({ block: 'nearest' });
  }
}

function termPane(session) {
  return paneById(session)
    || panes.find((p) => p.type === 'term' && p.id === activeId)
    || panes.find((p) => p.type === 'term');
}

function screenText(p, maxLines = 80) {
  if (!p?.term) return '';
  const b = p.term.buffer.active;
  const out = [];
  for (let i = 0; i < b.length; i++) {
    const line = b.getLine(i);
    if (line) out.push(line.translateToString(true));
  }
  return out.slice(-maxLines).join('\n');
}

async function waitTermDone(p, timeout = 8000) {
  const start = Date.now();
  let lastLen = -1;
  let quietSince = Date.now();
  while (Date.now() - start < timeout) {
    await new Promise((r) => setTimeout(r, 120));
    if (!p?.term) return;
    const b = p.term.buffer.active;
    let last = '';
    for (let i = b.length - 1; i >= 0; i--) {
      const line = b.getLine(i);
      const text = line ? line.translateToString(true).trimEnd() : '';
      if (text) { last = text; break; }
    }
    if (b.length !== lastLen) {
      lastLen = b.length;
      quietSince = Date.now();
    }
    // 提示符回来（# 或 $）且已经跑了一小会儿，视为命令结束
    if (Date.now() - start > 700 && /[#$] $/.test(last)) return;
    // 没有提示符的交互输出，稳定 6s 才返回，避免 gdb/pwndbg 启动期被误判为结束
    if (Date.now() - quietSince > 6000) return;
  }
}

async function postRawResult(requestId, ok, detail, output) {
  if (!requestId) return;
  try {
    await fetch('http://127.0.0.1:9222/raw/result', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ request_id: requestId, ok, detail, output }),
    });
  } catch (_) { /* 回执失败不影响界面动作 */ }
}

window.runtime.EventsOn('pwnbox:raw', async (cmd) => {
  let ok = true;
  let detail = '';
  let output = '';
  try {
    switch (cmd.action) {
      case 'click': {
        const el = document.querySelector(cmd.selector);
        if (!el) throw new Error(`selector not found: ${cmd.selector}`);
        focusMark(el); el.focus(); el.click(); detail = cmd.selector; break;
      }
      case 'type': {
        const el = cmd.selector ? document.querySelector(cmd.selector) : document.activeElement;
        focusMark(el);
        if (el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA')) {
          el.value += cmd.text;
          el.dispatchEvent(new Event('input', { bubbles: true }));
        } else {
          const p = termPane(cmd.session);
          if (!p?.term) throw new Error('no terminal pane');
          await api.TerminalInput(p.id, cmd.text);
        }
        detail = `${cmd.selector || 'terminal'} ← ${cmd.text.slice(0, 24)}`; break;
      }
      case 'key': {
        const el = document.activeElement || document.body;
        focusMark(el);
        el.dispatchEvent(new KeyboardEvent('keydown', { key: cmd.key, bubbles: true }));
        el.dispatchEvent(new KeyboardEvent('keyup', { key: cmd.key, bubbles: true }));
        detail = cmd.key; break;
      }
      case 'eval': {
        let r;
        try {
          // 表达式形式优先，便于 AI 直接拿返回值
          r = await new Function(`return (${cmd.code}\n)`)();
        } catch (_) {
          // 语句形式兜底
          r = await new Function(cmd.code)();
        }
        output = typeof r === 'string' ? r : JSON.stringify(r ?? '');
        detail = `${cmd.code.slice(0, 36)}…`; break;
      }
      case 'terminal-write': {
        const p = termPane(cmd.session);
        if (!p?.term) throw new Error('no terminal pane');
        p.term.write(cmd.text); detail = `${p.title} ← ${cmd.text.slice(0, 24)}`; break;
      }
      case 'screen': {
        const p = termPane(cmd.session);
        if (!p?.term) throw new Error('no terminal pane');
        output = screenText(p);
        detail = `screen ${p.title}`; break;
      }
      case 'exec-visible': {
        const p = termPane(cmd.session);
        if (!p?.term) throw new Error('no terminal pane');
        if (activeId !== p.id) activate(p.id);   // 强制把终端页签切到前台，保证用户看得见
        const text = cmd.text.endsWith('\n') || cmd.text.endsWith('\r') ? cmd.text : cmd.text + '\r';
        await api.TerminalInput(p.id, text);
        await waitTermDone(p, cmd.wait_ms ? Math.min(cmd.wait_ms, 120000) : 8000);
        output = screenText(p);
        detail = `visible: ${cmd.text.slice(0, 48)}`;
        clearTimeout(fsRefreshTimer);
        fsRefreshTimer = setTimeout(loadTree, 200);
        break;
      }
      case 'new-terminal': {
        await createTerminal(cmd.text || 'shell', cmd.cwd || currentDir); detail = 'new terminal'; break;
      }
      case 'open-file': {
        await openFile(cmd.path); detail = cmd.path; break;
      }
      case 'run-file': {
        await api.RunScript(cmd.path, cmd.cwd || currentDir); detail = cmd.path; break;
      }
      case 'upload': {
        await api.UploadFile(cmd.path, cmd.text); await loadTree(); detail = cmd.path; break;
      }
      default: throw new Error(`unknown action: ${cmd.action}`);
    }
  } catch (err) { ok = false; detail = err.message || String(err); }
  feed(cmd.action, detail, ok);
  await postRawResult(cmd.request_id, ok, detail, output);
});

window.runtime.EventsOn('pwnbox:raw-error', (msg) => {
  toast(`外部接口异常：${msg}`, 'error');
  $('#setRaw').textContent = '异常 · ' + msg;
  $('#rawBtn').disabled = false;
  $('#rawBtn').textContent = 'AI 接管';
});

// 任何写文件/上传/删除/重命名后，后端都会发 pwnbox:fs；这里 debounce 重载文件树。
window.runtime.EventsOn('pwnbox:fs', () => {
  clearTimeout(fsRefreshTimer);
  fsRefreshTimer = setTimeout(loadTree, 150);
});
// 兜底轮询：终端内脚本新建的文件也需在 5 秒内出现在侧栏。
setInterval(() => {
  if (document.hidden || !panes.some((p) => p.type === 'term')) return;
  loadTree();
}, 5000);

/* ---------- AI takeover ---------- */

function aiPrompt(mode) {
  const visible = mode !== 'silent';
  return `你是 pwnbox 的 AI 接管者。当前接管模式：${mode}。

硬约束：
${visible
    ? '- 必须让用户看见每一步：命令只能通过 RAW 的 exec-visible / type / terminal-write 发到界面终端，并等待回显。\n- 禁止用 eval 调用 RunCommand/RunScript/UploadFile 等写操作，禁止 run-file。\n- 每次操作后可在 RAW 事件的 detail 里看到命令摘要，用户也能在终端里看到。'
    : '- 允许 eval/RunCommand 静默执行；但每步仍要写 RAW 日志，并在回复里汇报进度。'}

接管前先请求 GET http://127.0.0.1:9222/raw/health，读取 ai_mode / ai_policy 并以它为准。
RAW 端点：POST http://127.0.0.1:9222/raw
带 request_id + wait_ms 时，结果在响应的 result 字段返回。
可见执行示例：
{"action":"exec-visible","text":"cd /root/workspace && ls -l\\n","request_id":"r1","wait_ms":8000}
读屏示例：
{"action":"screen","request_id":"r2","wait_ms":1000}`;
}

async function refreshAiMode() {
  try {
    const mode = await api.AITakeoverMode();
    if ($('#aiMode')) $('#aiMode').value = mode === 'silent' ? 'silent' : 'visible';
    if ($('#aiModeHint')) {
      $('#aiModeHint').textContent = mode === 'silent'
        ? '静默执行：允许 AI 用 eval/RunCommand，界面只显示日志'
        : '界面可见：AI 的命令必须发到终端，你能看到全过程';
    }
  } catch (err) {
    if ($('#aiModeHint')) $('#aiModeHint').textContent = err.message || String(err);
  }
}

$('#aiMode')?.addEventListener('change', async (e) => {
  const mode = e.target.value === 'silent' ? 'silent' : 'visible';
  try {
    await api.SetAITakeoverMode(mode);
    await refreshAiMode();
    toast(mode === 'silent' ? 'AI 已切到静默执行' : 'AI 已切到界面可见', 'ok');
  } catch (err) {
    toast(err.message || String(err), 'error');
  }
});
$('#copyAiPrompt')?.addEventListener('click', async () => {
  try {
    const mode = await api.AITakeoverMode();
    await navigator.clipboard?.writeText(aiPrompt(mode));
    toast('AI 接管提示词已复制', 'ok');
  } catch (err) {
    toast(err.message || String(err), 'error');
  }
});

/* ---------- boot ---------- */

function showBootError(err) {
  const el = $('#bootError');
  if (!el) return;
  $('#bootErrorMsg').textContent = (err && err.message) || String(err);
  el.hidden = false;
  $('#reconnectBtn')?.classList.add('attention');
}

function hideBootError() {
  const el = $('#bootError');
  if (el) el.hidden = true;
  $('#reconnectBtn')?.classList.remove('attention');
}

const BOOT_STEPS = [
  { key: 'daemon', label: '本地服务', chip: '准备本地服务', desc: '启动并检查本地运行时服务' },
  { key: 'vm', label: '虚拟机', chip: '启动虚拟机', desc: '检查硬件加速 · 拉起 QEMU · 等待来宾 Agent' },
  { key: 'image', label: '工具链镜像', chip: '导入工具链镜像', desc: '向虚拟机磁盘写入工具链镜像层' },
  { key: 'container', label: '做题容器', chip: '启动做题容器', desc: '创建并启动做题容器 pwnbox-shell' },
  { key: 'ready', label: '就绪', chip: '就绪', desc: '沙箱已就绪' },
];
const BOOT_STAGE_INDEX = { daemon: 0, vm: 1, image: 2, start: 3, container: 3, ready: 4 };
const BOOT_GUEST_SOURCES = new Set(['kernel', 'init', 'agent', 'containerd', 'guest']);

const bootDom = {
  screen: $('#bootScreen'),
  title: $('#bootTitle'),
  stageChip: $('#bootStageChip'),
  desc: $('#bootDesc'),
  clock: $('#bootClock'),
  clockNote: $('#bootClockNote'),
  steps: $('#bootSteps'),
  logConsole: $('#bootLogConsole'),
  logInner: $('#bootLogInner'),
  logCount: $('#bootLogCount'),
  followChip: $('#bootFollowChip'),
  jumpLatest: $('#bootJumpLatest'),
  vmHealth: $('#bootVmHealth'),
  vmHealthText: $('#bootVmHealthText'),
  promptDock: $('#bootPromptDock'),
  promptElapsed: $('#bootPromptElapsed'),
  promptTag: $('#bootPromptTag'),
  extendedBar: $('#bootExtendedBar'),
  stoppedBar: $('#bootStoppedBar'),
  continueBtn: $('#bootContinue'),
  stopBtn: $('#bootStop'),
  stopLateBtn: $('#bootStopLate'),
  restartBtn: $('#bootRestart'),
};

const bootUI = {
  phase: 'idle',          // idle | running | prompt | continued | ready | stopped
  runId: 0,
  stageIdx: 0,
  allDone: false,
  stageStart: {},
  stageDur: {},
  elapsedMs: 0,
  lastTickAt: 0,
  lastSeq: 0,
  logCount: 0,
  liveRows: new Map(),
  follow: true,
  pingCount: 0,
  thresholdS: 90,
  reminderCountSeen: 0,
  ackedCount: 0,
  promptOpen: false,
  userStopped: false,
  lastGuestAt: 0,
  lastStatusText: '',
  finishingTimer: 0,
  hideTimer: 0,
};

function bootPad(n, len = 2) { return String(n).padStart(len, '0'); }

function bootFmtClock(ms) {
  const sec = Math.max(0, Math.floor(ms / 1000));
  return `${bootPad(Math.floor(sec / 60))}:${bootPad(sec % 60)}`;
}

function bootFmtTs(ts) {
  const d = new Date(ts || Date.now());
  return `${bootPad(d.getHours())}:${bootPad(d.getMinutes())}:${bootPad(d.getSeconds())}.${bootPad(d.getMilliseconds(), 3)}`;
}

function bootFmtDur(ms) {
  const s = Math.max(0, ms) / 1000;
  return s < 10 ? `${s.toFixed(1)}s` : `${Math.round(s)}s`;
}

function bootRenderSteps() {
  const stopped = bootUI.phase === 'stopped';
  const doneAll = bootUI.phase === 'ready' || bootUI.allDone;
  bootDom.steps.innerHTML = BOOT_STEPS.map((def, i) => {
    let st = 'pending';
    if (doneAll || i < bootUI.stageIdx) st = 'done';
    else if (i === bootUI.stageIdx) st = stopped ? 'stopped' : 'active';
    let dur = '';
    if (st === 'done') dur = i === 4 ? '' : bootFmtDur(bootUI.stageDur[i] || 0);
    else if (st === 'active') dur = bootFmtDur(bootUI.elapsedMs - (bootUI.stageStart[i] || 0));
    else if (st === 'stopped') dur = '已停止';
    const cur = st === 'active' || st === 'stopped' ? ' aria-current="step"' : '';
    return `<li class="step" data-state="${st}" data-step="${def.key}"${cur}>` +
      `<span class="step-node" aria-hidden="true"></span>` +
      `<span class="step-label">${def.label}</span>` +
      `<span class="step-dur">${dur}</span></li>`;
  }).join('');
}

function bootUpdateActiveStepDur() {
  const node = bootDom.steps.querySelector('.step[data-state="active"] .step-dur');
  if (node) node.textContent = bootFmtDur(bootUI.elapsedMs - (bootUI.stageStart[bootUI.stageIdx] || 0));
}

function bootScrollToLatest() {
  bootDom.logConsole.scrollTop = bootDom.logConsole.scrollHeight;
}

function bootResumeFollow() {
  bootUI.follow = true;
  bootDom.followChip.dataset.on = '1';
  bootDom.jumpLatest.hidden = true;
  bootScrollToLatest();
}

function bootAddLog(line) {
  if (!line || line.text == null) return;
  if (line.seq) {
    if (line.seq <= bootUI.lastSeq) return;
    bootUI.lastSeq = line.seq;
  }
  const text = String(line.text);
  const source = line.source || 'host';
  const level = line.level || '';
  const ts = line.ts || Date.now();
  if (BOOT_GUEST_SOURCES.has(source)) bootUI.lastGuestAt = performance.now();

  let row = line.key ? bootUI.liveRows.get(line.key) : null;
  if (row && row.isConnected) {
    // 同 key（如 ping-wait）原地更新，避免宿主重试行刷屏
    row.className = `log-line is-live${level ? ` level-${level}` : ''}`;
    row.dataset.src = source;
    row.querySelector('.ts').textContent = bootFmtTs(ts);
    row.querySelector('.src').textContent = source;
    row.querySelector('.msg').textContent = text;
    if (bootUI.follow) bootScrollToLatest();
    return;
  }
  row = document.createElement('div');
  row.className = `log-line${level ? ` level-${level}` : ''}${line.key ? ' is-live' : ''}`;
  row.dataset.src = source;
  const tsEl = document.createElement('span');
  tsEl.className = 'ts';
  tsEl.textContent = bootFmtTs(ts);
  const srcEl = document.createElement('span');
  srcEl.className = 'src';
  srcEl.textContent = source;
  const msgEl = document.createElement('span');
  msgEl.className = 'msg';
  msgEl.textContent = text;
  row.append(tsEl, srcEl, msgEl);
  bootDom.logInner.appendChild(row);
  if (line.key) bootUI.liveRows.set(line.key, row);
  bootUI.logCount += 1;
  while (bootDom.logInner.children.length > 600) bootDom.logInner.firstElementChild.remove();
  bootDom.logCount.textContent = `${bootUI.logCount} 行`;
  if (bootUI.follow) {
    bootScrollToLatest();
  } else if (bootDom.logConsole.scrollHeight - bootDom.logConsole.scrollTop - bootDom.logConsole.clientHeight > 36) {
    bootDom.jumpLatest.hidden = false;
  }
}

function bootCurrentDesc() {
  if (bootUI.phase === 'ready') return '沙箱已就绪，终端会话已连接';
  if (bootUI.phase === 'stopped') return '已终止本次启动流程，可随时重新开始';
  const idx = Math.min(bootUI.stageIdx, 4);
  if (idx === 1) {
    const n = bootUI.pingCount;
    if (bootUI.phase === 'prompt') return n > 0 ? `等待来宾 Agent 响应 · 已超过提醒阈值（第 ${n} 次重试），等待你的选择` : '等待来宾 Agent 响应 · 已超过提醒阈值，等待你的选择';
    if (bootUI.phase === 'continued') return n > 0 ? `等待来宾 Agent 响应 · 已选择继续等待（第 ${n} 次重试），初始化保持运行` : '等待来宾 Agent 响应 · 已选择继续等待，初始化保持运行';
    if (n > 0) return `检查硬件加速并等待来宾 Agent · 第 ${n} 次重试`;
    return BOOT_STEPS[1].desc;
  }
  return BOOT_STEPS[idx].desc;
}

function bootUpdateVmHealth() {
  let st = 'ok';
  let text = '';
  if (bootUI.phase === 'stopped') {
    st = 'down';
    text = 'VM 已停止';
  } else if (bootUI.phase === 'ready') {
    st = 'ok';
    text = 'VM 运行中 · 已就绪';
  } else if (bootUI.phase === 'idle' || bootUI.stageIdx < 1) {
    st = 'idle';
    text = 'VM 等待拉起';
  } else if (!bootUI.lastGuestAt) {
    st = 'ok';
    text = 'VM 运行中 · 等待串口输出';
  } else {
    const age = Math.max(0, (performance.now() - bootUI.lastGuestAt) / 1000);
    const ageTxt = age < 1 ? `${age.toFixed(1)}s` : `${Math.round(age)}s`;
    if (age <= 12) {
      st = 'ok';
      text = `VM 存活 · 串口 ${ageTxt} 前有输出`;
    } else {
      st = 'quiet';
      text = `VM 存活 · 串口已静默 ${ageTxt}`;
    }
  }
  bootDom.vmHealth.dataset.state = st;
  bootDom.vmHealthText.textContent = text;
}

function bootUpdateHeader() {
  const stopped = bootUI.phase === 'stopped';
  bootDom.screen.classList.toggle('is-stopped', stopped);
  bootDom.screen.classList.toggle('is-prompt', bootUI.phase === 'prompt');
  if (bootUI.phase === 'ready') {
    bootDom.title.textContent = '沙箱已就绪';
    bootDom.stageChip.textContent = '启动完成';
  } else if (stopped) {
    bootDom.title.textContent = '初始化已停止';
    bootDom.stageChip.textContent = '已由用户取消';
  } else {
    bootDom.title.textContent = '正在启动沙箱';
    const idx = Math.min(bootUI.stageIdx, 4);
    bootDom.stageChip.textContent = `阶段 ${idx + 1} / 5 · ${BOOT_STEPS[idx].chip}`;
  }
  bootDom.desc.textContent = bootCurrentDesc();
  bootDom.desc.title = bootDom.desc.textContent;
  bootUpdateVmHealth();
}

function bootUpdateClock() {
  bootDom.clock.textContent = bootFmtClock(bootUI.elapsedMs);
  bootDom.clockNote.textContent = bootUI.phase === 'ready' ? '总耗时' : (bootUI.phase === 'stopped' ? '已停止' : '已用时间');
  bootDom.clock.classList.toggle('warn', bootUI.phase === 'prompt');
  bootDom.clock.classList.toggle('stopped', bootUI.phase === 'stopped');
  if (bootUI.promptOpen) bootDom.promptElapsed.textContent = bootFmtClock(bootUI.elapsedMs);
}

function bootUpdateStatus() {
  if (bootUI.phase === 'idle') return;
  const secs = Math.floor(bootUI.elapsedMs / 1000);
  const step = BOOT_STEPS[Math.min(bootUI.stageIdx, 4)];
  let text = '';
  let kind = 'busy';
  if (bootUI.phase === 'ready') {
    text = '已连接';
    kind = 'ok';
  } else if (bootUI.phase === 'stopped') {
    text = '已取消 · 启动已停止';
    kind = 'error';
  } else if (bootUI.phase === 'prompt') {
    text = `等待确认 · 已用 ${secs}s`;
    kind = 'warn';
  } else if (bootUI.phase === 'continued') {
    text = `继续等待 · ${step.chip} ${secs}s`;
  } else {
    text = `连接中 · ${step.chip} ${secs}s`;
  }
  if (text !== bootUI.lastStatusText) {
    bootUI.lastStatusText = text;
    setStatus(text, kind, true);
  }
  const card = $('#setupWizard');
  if (card && !card.hidden) {
    const msg = $('#setupMsg');
    if (msg) msg.textContent = `正在启动沙箱：${step.label} · 已用 ${secs}s`;
  }
}

function bootBeginUI() {
  window.clearTimeout(bootUI.finishingTimer);
  window.clearTimeout(bootUI.hideTimer);
  bootUI.runId += 1;
  const runId = bootUI.runId;
  bootUI.phase = 'running';
  bootUI.stageIdx = 0;
  bootUI.allDone = false;
  bootUI.stageStart = { 0: 0 };
  bootUI.stageDur = {};
  bootUI.elapsedMs = 0;
  bootUI.lastTickAt = performance.now();
  bootUI.lastSeq = 0;
  bootUI.logCount = 0;
  bootUI.liveRows = new Map();
  bootUI.follow = true;
  bootUI.pingCount = 0;
  bootUI.thresholdS = 90;
  bootUI.reminderCountSeen = 0;
  bootUI.ackedCount = 0;
  bootUI.promptOpen = false;
  bootUI.userStopped = false;
  bootUI.lastGuestAt = 0;
  bootUI.lastStatusText = '';

  bootDom.logInner.innerHTML = '';
  bootDom.logCount.textContent = '0 行';
  bootDom.logConsole.scrollTop = 0;
  if (bootDom.restartBtn) bootDom.restartBtn.disabled = false;
  bootDom.screen.hidden = false;
  bootDom.screen.classList.remove('is-leaving', 'is-prompt', 'is-stopped');
  bootDom.promptDock.hidden = true;
  bootDom.extendedBar.hidden = true;
  bootDom.stoppedBar.hidden = true;
  bootDom.jumpLatest.hidden = true;
  bootDom.followChip.dataset.on = '1';

  bootRenderSteps();
  bootUpdateHeader();
  bootUpdateClock();
  bootUpdateStatus();
  return runId;
}

function bootAdvanceStage(stage, elapsedMs) {
  const idx = BOOT_STAGE_INDEX[stage];
  if (idx == null || idx <= bootUI.stageIdx) return;
  const at = (elapsedMs != null && Number.isFinite(elapsedMs)) ? Math.max(0, elapsedMs) : bootUI.elapsedMs;
  bootUI.stageDur[bootUI.stageIdx] = Math.max(0, at - (bootUI.stageStart[bootUI.stageIdx] || 0));
  bootUI.stageIdx = idx;
  bootUI.stageStart[idx] = at;
  bootRenderSteps();
  bootUpdateHeader();
  bootUpdateStatus();
}

function bootShowPrompt(count) {
  if (!['running', 'continued'].includes(bootUI.phase) || bootUI.promptOpen) return;
  bootUI.phase = 'prompt';
  bootUI.promptOpen = true;
  bootDom.promptElapsed.textContent = bootFmtClock(bootUI.elapsedMs);
  bootDom.promptTag.textContent = count > 0 ? '再次提醒 · 仍可继续等待' : `超出 ${bootUI.thresholdS}s 提醒阈值`;
  bootDom.promptDock.hidden = false;
  bootDom.extendedBar.hidden = true;
  bootUpdateHeader();
  bootUpdateClock();
  bootUpdateStatus();
  if (bootUI.follow) {
    requestAnimationFrame(() => { if (bootUI.follow) bootScrollToLatest(); });
  }
}

async function bootContinue() {
  if (bootUI.phase !== 'prompt' || !bootUI.promptOpen) return;
  if (bootDom.continueBtn) bootDom.continueBtn.disabled = true;
  try {
    await api.ContinueSandboxInit();
    bootUI.ackedCount = bootUI.reminderCountSeen + 1;
    bootUI.promptOpen = false;
    bootUI.phase = 'continued';
    bootDom.promptDock.hidden = true;
    bootDom.extendedBar.hidden = false;
    bootAddLog({
      source: 'host', level: '',
      text: `用户选择继续等待（已持续 ${bootFmtClock(bootUI.elapsedMs)}），保持当前初始化进程`,
      ts: Date.now(),
    });
    bootUpdateHeader();
    bootUpdateClock();
    bootUpdateStatus();
    if (bootUI.follow) requestAnimationFrame(() => { if (bootUI.follow) bootScrollToLatest(); });
  } catch (err) {
    toast(`继续等待失败：${(err && err.message) || err}`, 'error');
  } finally {
    if (bootDom.continueBtn) bootDom.continueBtn.disabled = false;
  }
}

async function bootStopInit() {
  if (!['running', 'prompt', 'continued'].includes(bootUI.phase)) return;
  bootUI.phase = 'stopped';
  bootUI.promptOpen = false;
  bootUI.userStopped = true;
  bootUI.allDone = false;
  bootDom.promptDock.hidden = true;
  bootDom.extendedBar.hidden = true;
  bootUI.follow = true;
  bootDom.followChip.dataset.on = '1';
  bootDom.jumpLatest.hidden = true;
  const t0 = Date.now();
  bootAddLog({ source: 'host', level: 'warn', text: '用户选择停止初始化，正在终止当前启动流程…', ts: t0 });
  bootAddLog({ source: 'vm', level: '', text: '向 QEMU 发送停止信号，回收本次初始化进度…', ts: t0 + 60 });
  bootRenderSteps();
  bootUpdateHeader();
  bootUpdateClock();
  bootUpdateStatus();
  bootScrollToLatest();
  bootDom.stoppedBar.hidden = false;
  // 停止请求（daemon 取消 job + 停 VM）完成前不允许立刻重启，避免踩掉新一次初始化
  if (bootDom.restartBtn) bootDom.restartBtn.disabled = true;
  try {
    await api.StopSandboxInit();
  } catch (err) {
    console.warn('StopSandboxInit failed', err);
  } finally {
    if (bootDom.restartBtn) bootDom.restartBtn.disabled = false;
  }
  bootAddLog({ source: 'vm', level: 'ok', text: '初始化已停止，虚拟机已回收', ts: Date.now() });
  bootUpdateVmHealth();
}

function bootFinishSuccess(runId) {
  if (runId !== bootUI.runId || bootUI.phase === 'stopped') return;
  bootUI.stageDur[bootUI.stageIdx] = Math.max(0, bootUI.elapsedMs - (bootUI.stageStart[bootUI.stageIdx] || 0));
  bootUI.stageIdx = 4;
  bootUI.allDone = true;
  bootUI.phase = 'ready';
  bootUI.promptOpen = false;
  bootDom.promptDock.hidden = true;
  bootDom.extendedBar.hidden = true;
  bootDom.stoppedBar.hidden = true;
  bootRenderSteps();
  bootUpdateHeader();
  bootUpdateClock();
  bootUpdateStatus();
  bootUI.finishingTimer = window.setTimeout(() => {
    if (runId !== bootUI.runId || bootUI.phase !== 'ready') return;
    bootDom.screen.classList.add('is-leaving');
    bootUI.hideTimer = window.setTimeout(() => {
      if (runId === bootUI.runId && bootUI.phase === 'ready') {
        bootDom.screen.hidden = true;
        bootUI.phase = 'idle';
      }
    }, 430);
  }, 750);
}

function bootFailUI(runId) {
  if (runId !== bootUI.runId || bootUI.userStopped) return false;
  window.clearTimeout(bootUI.finishingTimer);
  window.clearTimeout(bootUI.hideTimer);
  bootUI.phase = 'idle';
  bootDom.screen.classList.remove('is-leaving', 'is-prompt', 'is-stopped');
  bootDom.screen.hidden = true;
  bootDom.promptDock.hidden = true;
  bootDom.extendedBar.hidden = true;
  bootDom.stoppedBar.hidden = true;
  return true;
}

function hideBootScreen() {
  window.clearTimeout(bootUI.finishingTimer);
  window.clearTimeout(bootUI.hideTimer);
  bootDom.screen.classList.remove('is-leaving', 'is-prompt', 'is-stopped');
  bootDom.screen.hidden = true;
  bootDom.promptDock.hidden = true;
  bootDom.extendedBar.hidden = true;
  bootDom.stoppedBar.hidden = true;
  if (bootUI.phase !== 'stopped') bootUI.phase = 'idle';
}

function bootOnInitLog(line) {
  if (!line || !['running', 'prompt', 'continued'].includes(bootUI.phase)) return;
  if (line.key === 'ping-wait') {
    const m = /第\s+(\d+)\s*次/.exec(line.text || '');
    if (m) {
      const n = Number(m[1]);
      if (Number.isFinite(n) && n >= bootUI.pingCount) bootUI.pingCount = n;
    } else {
      bootUI.pingCount += 1;
    }
    bootUpdateHeader();
  }
  bootAddLog(line);
}

function bootOnInitState(msg) {
  if (!msg || !['running', 'prompt', 'continued'].includes(bootUI.phase)) return;
  if (Number.isFinite(msg.elapsed_ms) && msg.elapsed_ms > bootUI.elapsedMs) bootUI.elapsedMs = msg.elapsed_ms;
  if (Number.isFinite(msg.threshold_s) && msg.threshold_s > 0) bootUI.thresholdS = msg.threshold_s;
  bootUI.reminderCountSeen = Number.isFinite(msg.reminder_count) ? msg.reminder_count : 0;
  if ((bootUI.phase === 'running' || bootUI.phase === 'continued') &&
      msg.reminder_due && bootUI.reminderCountSeen === bootUI.ackedCount) {
    bootShowPrompt(bootUI.reminderCountSeen);
  }
}

function bootTick() {
  if (bootUI.phase === 'running' || bootUI.phase === 'prompt' || bootUI.phase === 'continued') {
    const now = performance.now();
    const dt = bootUI.lastTickAt ? Math.min(1000, now - bootUI.lastTickAt) : 0;
    bootUI.lastTickAt = now;
    // 本地平滑推进；daemon 的 elapsed_ms 在 bootOnInitState 里只增不减地校准
    bootUI.elapsedMs += Math.max(0, dt);
    bootUpdateClock();
    bootUpdateActiveStepDur();
    bootUpdateStatus();
    bootUpdateVmHealth();
  } else if (bootUI.phase === 'stopped' || bootUI.phase === 'ready') {
    bootUpdateVmHealth();
  }
}

bootDom.logConsole.addEventListener('scroll', () => {
  const gap = bootDom.logConsole.scrollHeight - bootDom.logConsole.scrollTop - bootDom.logConsole.clientHeight;
  const near = gap < 28;
  if (near !== bootUI.follow) {
    bootUI.follow = near;
    bootDom.followChip.dataset.on = near ? '1' : '0';
    if (near) bootDom.jumpLatest.hidden = true;
  }
});
bootDom.followChip.addEventListener('click', () => {
  if (bootUI.follow) {
    bootUI.follow = false;
    bootDom.followChip.dataset.on = '0';
  } else {
    bootResumeFollow();
  }
});
bootDom.jumpLatest.addEventListener('click', bootResumeFollow);
bootDom.continueBtn?.addEventListener('click', bootContinue);
bootDom.stopBtn?.addEventListener('click', bootStopInit);
bootDom.stopLateBtn?.addEventListener('click', bootStopInit);
bootDom.restartBtn?.addEventListener('click', () => {
  if (bootUI.phase === 'stopped' && !bootDom.restartBtn.disabled) boot();
});
window.setInterval(bootTick, 250);

window.runtime.EventsOn('pwnbox:boot', (p) => {
  if (!p || !['running', 'prompt', 'continued'].includes(bootUI.phase)) return;
  const stage = p.stage || 'daemon';
  bootAdvanceStage(stage, p.elapsed != null ? Number(p.elapsed) * 1000 : undefined);
});
window.runtime.EventsOn('pwnbox:init-log', (line) => bootOnInitLog(line));
window.runtime.EventsOn('pwnbox:init-state', (msg) => bootOnInitState(msg));

// reconnect 重新连接沙箱：不重启应用、不重建容器，只把 VM/容器拉回可用状态并重建 PTY 会话。
// 用途：容器重启后残留的 "container is not running"、休眠唤醒后断连、daemon 被外部重启。
let reconnectBusy = false;
let reconnectGeneration = 0;
async function reconnect() {
  if (reconnectBusy) return;
  const generation = ++reconnectGeneration;
  reconnectBusy = true;
  hideBootError();
  const runId = bootBeginUI();
  setStatus('重新连接中…', 'busy');
  try {
    // 幂等：已是就绪状态时直接返回，否则等容器真正可执行命令
    await api.StartSandbox();
    if (generation !== reconnectGeneration || runId !== bootUI.runId) return;
    bootFinishSuccess(runId);
    await api.CreateDirectory(WORKSPACE);
    if (generation !== reconnectGeneration || runId !== bootUI.runId) return;
    await loadTree();
    if (!panes.some((p) => p.type === 'term' && !p.closing)) {
      await createTerminal('shell', WORKSPACE);
    } else {
      // 快照只用于遍历；每个 pane 内部仍由 attachGeneration 串行化。
      for (const p of panes.slice()) {
        if (p.type !== 'term' || p.closing) continue;
        const result = await queueTerminalAttach(p, p.cwd || WORKSPACE, { reason: 'manual' });
        if (generation !== reconnectGeneration || runId !== bootUI.runId) return;
        if (!result.ok && !result.stale) {
          p.conn = 'down';
          const message = result.closedDuringAttach
            ? 'attach 期间连接关闭，未标记为已连接'
            : result.errorDuringAttach
              ? 'attach 期间收到错误，未标记为已连接'
              : (result.error?.message || result.error || '未知错误');
          terminalWrite(p, `\r\n\x1b[31m重新连接失败: ${message}\x1b[0m\r\n`);
        }
      }
      if (generation === reconnectGeneration) syncConnStatus();
    }
    if (generation !== reconnectGeneration || runId !== bootUI.runId) return;
    setStatus('已连接', 'ok', true);
    bootUI.lastStatusText = '已连接';
    toast('已重新连接沙箱', 'ok');
  } catch (err) {
    if (generation !== reconnectGeneration || runId !== bootUI.runId) return;
    if (bootUI.userStopped) return;
    bootFailUI(runId);
    setStatus('连接失败', 'error', true);
    showBootError(err);
  } finally {
    reconnectBusy = false;
  }
}

async function boot() {
  await hostPlatformReady;
  hideBootError();
  setStatus('连接中…', 'busy');
  let runId = 0;
  try {
    // 先做环境自检：缺运行时/缺资产/缺镜像时进安装向导，而不是直接抛错
    const env = await api.EnvStatus();
    if (!env.ready) {
      setStatus('待安装', 'warn', true);
      if (!wizardSuppressed) {
        await openWizard(env);
      } else {
        showBootError(new Error(env.assets_ok
          ? '镜像未就绪。请在「镜像」页点击「导入离线包」，或点击下方「配置环境」重新运行配置向导'
          : '运行环境不完整。请点击下方「配置环境」重新运行配置向导'));
      }
      return;
    }
    const current = await api.CurrentImage();
    $('#envName').textContent = current;
    $('#stEnv').textContent = current;
    // 首次启动需将镜像解包写入空白虚拟机磁盘，TCG 慢启动可能达数分钟：
    // 启动面板实时滚动日志，超过提醒阈值只询问用户，不自动停止。
    runId = bootBeginUI();
    await api.StartSandbox();
    if (runId !== bootUI.runId) return;
    bootFinishSuccess(runId);
    setStatus('已连接', 'ok', true);
    bootUI.lastStatusText = '已连接';
    // 启动成功：向导收起来，后续失败走启动失败面板而不是再弹向导
    wizardSuppressed = true;
    $('#setupWizard').hidden = true;
    // 默认工作目录：干净的 workspace，不把 /root 的点文件摊在文件树里
    await api.CreateDirectory(WORKSPACE);
    await loadTree();
    if (!panes.length) await createTerminal('shell', WORKSPACE);
    refreshSettings();
  } catch (err) {
    if (runId && runId !== bootUI.runId) return;
    if (runId && bootUI.userStopped) return;
    if (runId) bootFailUI(runId); else hideBootScreen();
    setStatus('启动失败', 'error', true);
    $('#setupWizard').hidden = true;
    showBootError(err);
  }
}

$('#bootRetry').addEventListener('click', () => { reconnect(); });
$('#reconnectBtn')?.addEventListener('click', () => { reconnect(); });
$('#bootSettings').addEventListener('click', () => { hideBootError(); switchView('settings'); });
$('#bootWizard')?.addEventListener('click', async () => {
  hideBootError();
  wizardSuppressed = false;
  await openWizard(await api.EnvStatus());
});

/* ---------- 首次运行向导：安装位置 / 数据目录 / 释放 / 导入镜像 ---------- */

const wizard = { step: 1, installDir: '', dataDir: '', status: null, busy: false, failed: false };
// 用户主动关闭向导后，boot() 不得再次自动打开，
// 否则会出现「点击稍后再说无反应」的假象。
let wizardSuppressed = false;

function wizRenderChecks(st) {
  const runtimeMissing = hostPlatform === 'windows' ? '缺失（不完整的分发包）' : '未找到（可在线下载或从源码编译）';
  const qemuMissing = hostPlatform === 'darwin'
    ? '未找到（可执行 brew install qemu 安装）'
    : hostPlatform === 'linux'
      ? '未找到（请用系统包管理器安装，如 apt install qemu-system-x86）'
      : '缺失（不完整的分发包）';
  const items = [
    { ok: st.runtime_ok, label: '运行时', note: st.runtime_ok ? (st.runtime_note || '已找到') : (st.runtime_note || runtimeMissing) },
    { ok: st.qemu_ok, label: 'QEMU', note: st.qemu_ok ? '已找到' : qemuMissing },
    { ok: st.assets_ok, label: '启动资产', note: st.assets_note || '缺失' },
    { ok: st.image_ok, label: '工具链镜像', note: st.image_ok ? st.image_tag : '未导入，稍后可补' },
  ];
  const el = $('#setupChecks');
  if (!el) return;
  el.innerHTML = items.map((i) => `<li data-ok="${i.ok ? 1 : 0}"><span class="mark">${i.ok ? '●' : '○'}</span><b>${esc(i.label)}</b><span>${esc(i.note)}</span></li>`).join('');
  // 完整包的 payload 根包含 qemu/ 与 assets/；macOS 位于 Resources/payload，Windows/Linux 位于 exe 同级。
  if (hostPlatform === 'windows' && !st.payload_ok && (!st.runtime_ok || !st.qemu_ok || !st.assets_ok)) {
    el.insertAdjacentHTML('beforeend', '<li data-ok="0"><span class="mark">○</span><b>安装包</b><span>当前目录没有 qemu/ 与 assets/，请用完整安装包运行</span></li>');
  }
}

function wizShow(step) {
  wizard.step = step;
  $('#setupStep').textContent = step + ' / 3';
  $('#setupStep1').hidden = step !== 1;
  $('#setupStep2').hidden = step !== 2;
  $('#setupStep3').hidden = step !== 3;
  // 复位上一轮留下的残留文案：否则"已导入，正在校验环境…"会和新的阶段叠在一起
  $('#setupMsg').textContent = '';
  const imp = $('#setupImportText');
  if (imp) { imp.style.color = ''; imp.textContent = ''; }
  const impBar = $('#setupImportBar');
  if (impBar) impBar.hidden = true;
  const impFill = $('#setupImportFill');
  if (impFill) impFill.style.width = '0%';
  const next = $('#setupNext');
  const skip = $('#setupSkip');
  next.dataset.retry = '';
  // 释放阶段（第 2 步）没有「稍后再说」，X 一并收起：中途收起遮罩就看不到写入进度了
  const x = $('#setupClose');
  if (x) x.hidden = step === 2;
  if (step === 1) {
    $('#setupTitle').textContent = '安装 pwnbox';
    $('#setupSub').textContent = '释放运行文件与启动资产；完整包会在服务就绪后自动校验并导入工具链镜像。';
    const hasPayload = Boolean(wizard.status && wizard.status.payload_ok);
    next.textContent = hasPayload ? '开始安装' : '下一步（在线下载组件）';
    next.disabled = false;
    skip.hidden = false;
    $('#setupBundle').hidden = true;
  } else if (step === 2) {
    $('#setupTitle').textContent = '正在释放文件';
    $('#setupSub').textContent = '释放运行时、QEMU 与启动资产，随后启动服务并导入包内镜像。';
    next.textContent = '安装中…';
    next.disabled = true;
    skip.hidden = true;
    $('#setupBundle').hidden = true;
  } else {
    $('#setupTitle').textContent = '准备运行组件';
    $('#setupSub').textContent = '首次运行需要下载或导入这些组件，装好一次即可；已就绪的会直接跳过。';
    const bundled = Boolean(wizard.status && wizard.status.bundle_image);
    $('#setupBundle').hidden = !bundled;
    next.textContent = '继续';
    next.disabled = true;
    skip.hidden = false;
    renderComponents();
  }
}

// Windows / Linux / macOS 裸二进制：数据目录默认派生为 <安装位置>/data，随安装位置联动。
// macOS .app：安装位置是 pwnbox.app 的父目录，数据目录默认固定在 Application Support，不联动。
function derivedDataDir(installDir) {
  return installDir ? joinHostPath(installDir, 'data') : '';
}

function renderWizardPaths() {
  const macApp = isMacAppBundle(wizard.status);
  const installEl = $('#setupInstallPath');
  const dataEl = $('#setupDataPath');
  if (installEl) {
    installEl.textContent = wizard.installDir || '（未确定）';
    installEl.title = wizard.installDir || '';
  }
  if (dataEl) {
    dataEl.textContent = wizard.dataDir || '（未确定）';
    dataEl.title = wizard.dataDir || '';
  }
  const tag = $('#setupDataTag');
  const hint = $('#setupPathHint');
  if (macApp) {
    if (tag) tag.textContent = '固定位置';
    if (hint) hint.textContent = '应用将安装为所选目录下的 pwnbox.app（已在该目录则原地安装）；macOS 应用包形态的数据目录默认位于「~/Library/Application Support/pwnbox/data」，不随安装位置变更。';
  } else if (hostPlatform === 'windows') {
    if (tag) tag.textContent = '自动跟随';
    if (hint) hint.textContent = '只需选择一次安装位置：数据目录固定为「安装位置\\data」，默认位于用户目录的 .helloctf\\pwnbox 下；如需安装到其他磁盘，请修改上方路径。';
  } else {
    if (tag) tag.textContent = '自动跟随';
    if (hint) hint.textContent = '只需选择一次安装位置：数据目录固定为「安装位置/data」，默认位于用户目录的 .helloctf/pwnbox 下；如需安装到其他位置，请修改上方路径。';
  }
}

async function openWizard(st) {
  await hostPlatformReady;
  wizard.status = st || (await api.EnvStatus());
  wizard.failed = false;
  wizard.installDir = wizard.status.install_dir || '';
  wizard.dataDir = wizard.status.data_dir || (isMacAppBundle(wizard.status) ? '' : derivedDataDir(wizard.installDir));
  renderWizardPaths();
  wizRenderChecks(wizard.status);
  $('#setupWizard').hidden = false;
  const envReady = wizard.status.runtime_ok && wizard.status.qemu_ok && wizard.status.assets_ok;
  // 环境已铺好、只缺镜像时直接进第 3 步
  wizShow(envReady && !wizard.status.image_ok ? 3 : 1);
}

// 目录选择框：后端返回错误时给出提示，避免"点了没反应"
async function pickFolder(title, def) {
  try {
    return await api.PickFolder(title, def);
  } catch (err) {
    console.error('PickFolder failed:', err);
    toast('无法打开目录选择框，请重试', 'error');
    return '';
  }
}

$('#setupPickInstall')?.addEventListener('click', async () => {
  const macApp = isMacAppBundle(wizard.status);
  const prevDerived = macApp ? '' : derivedDataDir(wizard.installDir);
  const d = await pickFolder(macApp ? '选择 pwnbox.app 安装到的目录' : '选择安装位置', wizard.installDir);
  if (!d) return;
  let picked = trimHostDir(d);
  if (macApp) {
    // 目录框里直接选中 pwnbox.app（或进入 Contents/MacOS）时，归位到 .app 的父目录，
    // 避免 PrepareInstall 把应用包嵌套复制成 pwnbox.app/pwnbox.app。
    const marker = '.app/Contents/MacOS';
    const idx = picked.indexOf(marker);
    const bundlePath = idx >= 0 ? picked.slice(0, idx + 4) : (/\.app$/i.test(picked) ? picked : '');
    if (bundlePath) {
      picked = trimHostDir(dirName(bundlePath));
      toast('已定位到 pwnbox.app 所在目录', 'ok');
    }
  }
  wizard.installDir = picked;
  // 数据目录仍为派生值时随安装目录更新；macOS .app 或已有独立配置（st.data_dir）则保持不变，
  // 避免重装时迁移用户已有数据。
  if (!macApp && (!wizard.dataDir || wizard.dataDir === prevDerived)) {
    wizard.dataDir = derivedDataDir(wizard.installDir);
  }
  renderWizardPaths();
});

window.runtime.EventsOn('pwnbox:install', (p) => {
  const pct = p.total > 0 ? Math.min(100, Math.round((p.done * 100) / p.total)) : 0;
  const fill = $('#setupFill');
  if (fill) fill.style.width = pct + '%';
  const names = {
    start: '准备释放…', runtime: '释放运行时…', qemu: '释放 QEMU…',
    assets: '铺启动资产…', exe: '写入程序…', daemon: '启动服务…',
    image: '校验并导入包内镜像…', done: '安装完成',
  };
  const el = $('#setupPhase');
  if (el) {
    el.style.color = '';
    el.textContent = (names[p.phase] || p.phase) + (p.total ? `  ${pct}% （${fmtMB(p.done)} / ${fmtMB(p.total)} MB）` : '');
  }
});

async function startInstall() {
  wizard.busy = true;
  wizard.failed = false;
  wizShow(2);
  try {
    await api.InstallTo(wizard.installDir, wizard.dataDir);
    // 安装到别的目录时 Go 侧会自己重启，这条返回基本只发生在原地安装
    const st = await api.EnvStatus();
    wizard.status = st;
    wizRenderChecks(st);
    wizard.busy = false;
    wizShow(3);
  } catch (err) {
    wizard.busy = false;
    wizard.failed = true;
    const el = $('#setupPhase');
    if (el) {
      el.style.color = 'var(--danger)';
      el.textContent = '安装失败：' + (err.message || String(err));
    }
    const next = $('#setupNext');
    next.textContent = '重试安装';
    next.disabled = false;
    next.dataset.retry = '1';
  }
}

// 导入为长耗时操作（镜像上传 + daemon 解包），需持续呈现进度，
// 否则用户会误判为无响应。此处统一维护进度状态，由 1 秒一次的时钟刷新已用时间。
let importBusy = false;
let importStartAt = 0;
let importLast = { pct: 0, read: 0, total: 0, done: false };
// 镜像二进制传输阶段：整条进度里占哪一段。组件导入里传输是 70→95，
// 单独导入镜像时就是 0→100。不区分的话，组件事件（70/85/100）会和传输百分比
// 抢同一根进度条，看起来反复回跳。
let transferActive = false;
let transferSpan = [0, 100];

function renderWizardImport() {
  const { bar, fill, txt } = compProgressEls();
  if (!bar || bar.hidden) return;
  const p = importLast;
  const rawPct = Math.max(0, Math.min(100, p.pct || 0));
  const pct = transferActive
    ? transferSpan[0] + Math.round(rawPct * (transferSpan[1] - transferSpan[0]) / 100)
    : rawPct;
  if (fill) fill.style.width = Math.max(0, Math.min(100, pct)) + '%';
  if (!txt) return;
  const secs = importStartAt ? Math.max(0, Math.round((Date.now() - importStartAt) / 1000)) : 0;
  txt.style.color = '';
  if (!p.total) txt.textContent = transferActive ? `导入中… · 已用 ${secs}s` : `正在准备导入… · 已用 ${secs}s`;
  else if (p.done) txt.textContent = `传输完成，正在解包镜像（最慢的一步） · 已用 ${secs}s`;
  else txt.textContent = `导入中 ${rawPct}%（${fmtMB(p.read)} / ${fmtMB(p.total)} MB） · 已用 ${secs}s`;
}

// 向导里的导入进度条：和镜像页共用同一个事件，但两边各自的 DOM 都要更新
window.runtime.EventsOn('pwnbox:import', (p) => {
  importLast = { pct: p.percent || 0, read: p.read || 0, total: p.total || 0, done: !!p.done };
  if ((p.total || 0) > 0) transferActive = true;
  if (wizard.busy && wizard.step === 2) {
    const pct = Math.max(0, Math.min(100, p.percent || 0));
    // InstallTo 为有包内镜像预留 90% 后的尾段，传输事件只负责 90→100。
    const installPct = Math.max(90, Math.min(100, 90 + Math.round(pct * 0.1)));
    const fill = $('#setupFill');
    const phase = $('#setupPhase');
    if (fill) fill.style.width = installPct + '%';
    if (phase) {
      phase.textContent = p.done
        ? '镜像传输完成，正在解包校验…'
        : `导入包内镜像 ${pct}%（${fmtMB(p.read || 0)} / ${fmtMB(p.total || 0)} MB）`;
    }
  }
  if (!importBusy) return;
  renderWizardImport();
});

// 导入完成后环境自检可能还在过渡（daemon 落盘 -> 列表可见），轮询几次再判定
async function waitEnvReady(tries = 25, gap = 400) {
  for (let i = 0; i < tries; i++) {
    try {
      const st = await api.EnvStatus();
      if (st.ready) return st;
    } catch (_) { /* daemon 切换中 */ }
    await new Promise((r) => setTimeout(r, gap));
  }
  return null;
}

async function importFromWizard(via) {
  if (importBusy) return; // 连点不再叠加：第二次点击直接忽略
  importBusy = true;
  importStartAt = Date.now();
  importLast = { pct: 0, read: 0, total: 0, done: false };
  transferActive = false;
  transferSpan = [0, 100];

  const btn = $('#setupBundle');
  const btnLabel = btn ? btn.textContent : '';
  if (btn) {
    btn.disabled = true;
    btn.textContent = '导入中…';
  }
  $('#setupImportBar').hidden = false;
  $('#setupImportFill').style.width = '0%';
  $('#setupImportText').style.color = '';
  renderWizardImport();
  const clock = setInterval(renderWizardImport, 1000);

  try {
    // 必须用调用方给的入口：向导的「使用内置镜像」直接读包内 tar，
    // 不能再走 ImportImage() 弹文件选择框（之前就是这么写的，点内置镜像却弹出选文件）。
    const im = await (via || api.ImportImage)();
    if (!im || !im.name) {
      $('#setupImportText').textContent = '已取消导入';
      return;
    }
    $('#setupImportFill').style.width = '100%';
    $('#setupImportText').textContent = `${im.name}:${im.tag} 已导入，正在校验环境…`;
    const st = await waitEnvReady();
    if (!st) {
      $('#setupImportText').style.color = 'var(--danger)';
      $('#setupImportText').textContent = '镜像已导入，但环境自检未通过，请点状态栏的「重新连接」';
      return;
    }
    wizard.status = st;
    wizardSuppressed = true;
    $('#setupMsg').textContent = '环境就绪，正在启动沙箱…';
    $('#setupImportText').textContent = '首次启动需将镜像解包写入虚拟机磁盘（约 1 分钟）';
    // 卡片暂不收起，作为启动进度显示；boot() 会写入阶段与耗时，启动成功后关闭。
    boot();
  } catch (err) {
    $('#setupImportText').style.color = 'var(--danger)';
    $('#setupImportText').textContent = '导入失败：' + (err.message || String(err));
  } finally {
    clearInterval(clock);
    importBusy = false;
    if (btn) {
      btn.disabled = false;
      btn.textContent = btnLabel;
    }
  }
}

$('#setupNext')?.addEventListener('click', async () => {
  if (wizard.busy) return;
  if (wizard.step === 1) {
    if (wizard.status && wizard.status.payload_ok) { startInstall(); }
    else { prepareOnlineInstall(); }
    return;
  }
  if (wizard.step === 2 && wizard.failed) { startInstall(); return; }
  if (wizard.step === 3) { finishComponents(); return; }
});

// 分发包自带镜像时的一键导入（不用学员去文件对话框里翻 assets/）
$('#setupBundle')?.addEventListener('click', () => {
  if (wizard.busy) return;
  importFromWizard(() => api.ImportBundledImage());
});

/* ---------- 首启：组件清单 ---------- */

const COMP_LABEL = {
  runtime: { name: '运行时', note: '本地守护服务，界面运行所必需' },
  qemu: { name: 'QEMU 虚拟机体', note: 'QEMU 虚拟化组件，启动虚拟机所必需' },
  kernel: { name: '启动内核', note: 'vmlinuz + initramfs' },
  image: { name: '工具链镜像', note: 'pwntools / pwndbg / gdb，可稍后再装' },
};

function compRow(c) {
  const meta = COMP_LABEL[c.id] || { name: c.id, note: '' };
  const stateText = { ok: '已就绪', missing: '未安装', outdated: '可升级', unknown: '未知' }[c.state] || c.state;
  const base = c.detail && c.detail !== stateText ? c.detail : meta.note;
  const detail = [stateText, base, c.size ? fmtBytes(c.size) : ''].filter(Boolean).join(' · ');
  const action = c.state === 'ok' ? '重装' : (c.state === 'outdated' ? '升级' : '下载');
  const kind = c.action || 'download';
  let actions = '';
  if (kind === 'download') {
    actions = `<button class="btn sm ghost comp-import" data-import="${esc(c.id)}" type="button" title="从本地文件安装（网不好时用）">导入</button>
      <button class="btn sm comp-fetch" data-comp="${esc(c.id)}" type="button">${action}</button>`;
  } else if (kind === 'system' || kind === 'bundled') {
    const label = kind === 'system' ? '检查系统组件' : '检查随包组件';
    actions = `<button class="btn sm comp-fetch" data-comp="${esc(c.id)}" type="button" title="${esc(c.detail || label)}">${label}</button>`;
  }
  return `<div class="comp-row" data-id="${esc(c.id)}" data-state="${esc(c.state)}" data-action="${esc(kind)}">
      <span class="comp-dot"></span>
      <span class="comp-name"><b>${esc(meta.name)}</b><i>${esc(detail)}</i></span>
      ${actions}
    </div>`;
}

let compCache = [];

function fillComponentList(list, comps) {
  if (!list) return;
  if (!comps.length) {
    list.innerHTML = `<div class="comp-row" data-state="missing"><span class="comp-dot"></span>
      <span class="comp-name"><b>暂无可用组件清单</b><i>请检查网络，或使用「导入离线包」</i></span></div>`;
    return;
  }
  list.innerHTML = comps.map(compRow).join('');
  list.querySelectorAll('button[data-comp]').forEach((b) => {
    b.addEventListener('click', () => fetchComponent(b.dataset.comp));
  });
  list.querySelectorAll('button[data-import]').forEach((b) => {
    b.addEventListener('click', () => importComponent(b.dataset.import));
  });
}

async function renderComponents() {
  const list = $('#compList');
  if (!list) return;
  let comps = [];
  let why = '';
  try {
    comps = (await api.ComponentsStatus()) || [];
  } catch (err) {
    why = err.message || String(err);
  }
  // 清单为空时读取 Go 侧记录的失败原因（三级降级全部失败时才有值），
  // 以便区分「无网络」与「内置快照异常」。
  if (!comps.length && !why) {
    try { why = await api.ComponentsError(); } catch (_) { /* 早期版本没有这个接口 */ }
  }
  compCache = comps;
  if (!comps.length) {
    list.innerHTML = `<div class="comp-row" data-state="missing"><span class="comp-dot"></span>
      <span class="comp-name"><b>获取组件清单失败</b><i>${esc(why || '请检查网络，或使用「导入离线包」')}</i></span>
      <button class="btn sm ghost" data-retry="1" type="button">重试</button></div>`;
    const retry = list.querySelector('button[data-retry]');
    if (retry) retry.addEventListener('click', () => renderComponents());
    syncComponentsNext();
    return;
  }
  fillComponentList(list, comps);
  syncComponentsNext();
}

// 设置页里的组件区：装完也能补下载（比如镜像当时跳过了）
async function renderSettingsComponents() {
  const list = $('#settingsCompList');
  if (!list) return;
  let comps = [];
  let why = '';
  try {
    comps = (await api.ComponentsStatus()) || [];
  } catch (err) {
    why = err.message || String(err);
  }
  if (!comps.length && !why) {
    try { why = await api.ComponentsError(); } catch (_) { /* 早期版本没有这个接口 */ }
  }
  const el = $('#updComponents');
  if (!comps.length) {
    list.innerHTML = `<div class="comp-row" data-state="missing"><span class="comp-dot"></span>
      <span class="comp-name"><b>获取组件清单失败</b><i>${esc(why || '请检查网络，或使用「导入离线包」')}</i></span>
      <button class="btn sm ghost" data-retry-settings="1" type="button">重试</button></div>`;
    const retry = list.querySelector('button[data-retry-settings]');
    if (retry) retry.addEventListener('click', () => renderSettingsComponents());
    if (el) el.textContent = '读取失败';
    return;
  }
  fillComponentList(list, comps);
  const behind = comps.filter((c) => c.state !== 'ok').length;
  if (el) el.textContent = behind ? `${behind} 项待安装` : '全部就绪';
}

// 组件/离线包进度条：操作发起时锁定在向导或设置页，避免中途收起向导后进度跳到另一块 DOM。
let compProgressTarget = null;
let compFetchBusy = false;

function compProgressEls() {
  const inWizard = compProgressTarget
    ? compProgressTarget === 'wizard'
    : !$('#setupWizard')?.hidden;
  if (inWizard) {
    return { bar: $('#setupImportBar'), fill: $('#setupImportFill'), txt: $('#setupImportText') };
  }
  return { bar: $('#updBar'), fill: $('#updFill'), txt: $('#updText') };
}

function syncComponentsNext() {
  // 空列表不视为就绪：compCache 为空时 every() 返回 true，
  // 会与「组件清单为空」的提示同时出现。
  const ready = compCache.length > 0 && compCache.filter((c) => c.required !== false)
    .every((c) => c.state === 'ok');
  const next = $('#setupNext');
  if (next) {
    next.disabled = !ready;
    next.textContent = ready ? '继续' : '安装必需组件后可继续';
  }
  const hint = $('#compHint');
  if (hint) {
    if (!compCache.length) {
      hint.textContent = '未获取到组件清单：请先点击「重试」，离线环境可使用离线包导入。';
    } else {
      hint.textContent = ready
        ? '必需组件已就绪。首次进入沙箱需将镜像写入虚拟机磁盘（约 1 分钟），后续启动无需重复解包。'
        : '运行时与虚拟机体就绪后方可启动沙箱；工具链镜像可稍后下载。';
    }
  }
}

// 本地导入：网络差或没网时，从 U 盘/网盘拿到的包直接装
async function importComponent(id) {
  if (importBusy || compFetchBusy) {
    toast('已有组件正在安装，请等待完成', 'warn');
    return;
  }
  compProgressTarget = $('#setupWizard')?.hidden ? 'settings' : 'wizard';
  document.querySelectorAll('button[data-comp], button[data-import]').forEach((b) => { b.disabled = true; });
  const { bar, fill, txt } = compProgressEls();
  if (bar) bar.hidden = false;
  if (fill) { fill.style.width = '0%'; fill.style.background = 'var(--primary)'; }
  if (txt) { txt.style.color = ''; txt.textContent = '等待选择文件…'; }

  importBusy = true;
  importStartAt = Date.now();
  importLast = { pct: 0, read: 0, total: 0, done: false };
  transferActive = false;
  transferSpan = [85, 96];
  const clock = setInterval(renderWizardImport, 1000);

  try {
    const note = await api.ImportComponentDialog(id);
    if (note === '已取消') {
      if (bar) bar.hidden = true;
      if (txt) txt.textContent = '';
      return;
    }
    if (note) {
      if (txt) { txt.style.color = 'var(--danger)'; txt.textContent = '已导入，注意：' + note; }
    } else {
      if (bar) bar.hidden = true;
      if (txt) { txt.style.color = ''; txt.textContent = ''; }
    }
    toast(note ? `已导入，注意：${note}` : '组件已就绪', note ? 'error' : 'ok');
  } catch (err) {
    const msg = (err && err.message) || String(err);
    if (txt) { txt.style.color = 'var(--danger)'; txt.textContent = '导入失败：' + msg; }
    toast(msg, 'error');
  } finally {
    clearInterval(clock);
    importBusy = false;
    compProgressTarget = null;
    transferActive = false;
    transferSpan = [0, 100];
    await Promise.all([renderComponents(), renderSettingsComponents()]);
  }
}

async function fetchComponent(id) {
  if (compFetchBusy || importBusy) {
    toast('已有组件正在安装，请等待完成', 'warn');
    return;
  }
  compFetchBusy = true;
  compProgressTarget = $('#setupWizard')?.hidden ? 'settings' : 'wizard';
  document.querySelectorAll('button[data-comp], button[data-import]').forEach((b) => { b.disabled = true; });
  const { bar, fill, txt } = compProgressEls();
  if (bar) bar.hidden = false;
  if (fill) { fill.style.width = '0%'; fill.style.background = 'var(--primary)'; }
  if (txt) { txt.style.color = ''; txt.textContent = '准备下载…'; }
  try {
    await api.FetchComponent(id);
    toast('组件已就绪', 'ok');
    if (bar) bar.hidden = true;
  } catch (err) {
    const msg = (err && err.message) || String(err);
    if (txt) { txt.style.color = 'var(--danger)'; txt.textContent = '安装失败：' + msg; }
    toast(msg, 'error');
  } finally {
    compFetchBusy = false;
    compProgressTarget = null;
    await Promise.all([renderComponents(), renderSettingsComponents()]);
  }
}

// 组件下载进度：向导与设置页按发起位置各自更新
window.runtime?.EventsOn?.('pwnbox:component', (p) => {
  if (!p) return;
  const { bar, fill, txt } = compProgressEls();
  if (bar) bar.hidden = false;
  if (fill) fill.style.width = Math.max(0, Math.min(100, p.pct || 0)) + '%';
  if (txt) {
    txt.style.color = p.phase === 'error' ? 'var(--danger)' : '';
    txt.textContent = p.msg || p.phase || '';
  }
  if (p.phase === 'done') {
    renderComponents();
    renderSettingsComponents();
  }
});

// 裸 exe：没有本地 payload，先备目录再进组件页
async function prepareOnlineInstall() {
  const btn = $('#setupNext');
  btn.disabled = true;
  btn.textContent = '准备中…';
  try {
    await api.PrepareInstall(wizard.installDir, wizard.dataDir);
    btn.disabled = false;
    wizShow(3);
  } catch (err) {
    const msg = (err && err.message) || String(err);
    $('#setupMsg').textContent = '准备安装目录失败：' + msg;
    btn.disabled = false;
    btn.textContent = '下一步（在线下载组件）';
    toast(msg, 'error');
  }
}

// 组件齐备后启动本地服务，再进入沙箱
async function finishComponents() {
  const missing = compCache.filter((c) => c.required !== false && c.state !== 'ok');
  if (missing.length) {
    toast(`还有 ${missing.length} 个必需组件未就绪`, 'warn');
    return;
  }
  const btn = $('#setupNext');
  const txt = $('#setupImportText');
  btn.disabled = true;
  if (txt) {
    txt.style.color = '';
    txt.textContent = '正在启动本地服务…';
  }
  try {
    await api.StartRuntime();
  } catch (err) {
    const msg = (err && err.message) || String(err);
    if (txt) { txt.style.color = 'var(--danger)'; txt.textContent = msg; }
    toast(msg, 'error');
    btn.disabled = false;
    return;
  }
  wizardSuppressed = true;
  $('#setupWizard').hidden = true;
  boot();
}

// 关闭向导 = 「稍后再说」：X、ESC、底部按钮三条入口共用同一套逻辑，
// 否则关闭后 boot() 又自动把向导弹回来，等于关不掉。
async function skipWizard() {
  if (wizard.busy) return; // 释放进行中不许收遮罩，避免丢失进度显示
  wizardSuppressed = true;
  $('#setupWizard').hidden = true;
  // 跳过安装就照常尝试启动，缺什么由启动失败面板与镜像页处理
  try {
    const st = await api.EnvStatus();
    if (st.ready) { boot(); return; }
    setStatus('待安装', 'warn', true);
    showBootError(new Error(st.assets_ok ? '还没有工具链镜像，请到「镜像」页导入离线包' : '运行环境不完整，请点「配置环境」重新运行安装向导'));
  } catch (err) {
    showBootError(err);
  }
}

$('#setupSkip')?.addEventListener('click', () => { skipWizard(); });
$('#setupClose')?.addEventListener('click', () => { skipWizard(); });

// ESC 关闭向导：只在遮罩可见时接管，终端里的 ESC 不受影响
document.addEventListener('keydown', (e) => {
  if (e.key !== 'Escape') return;
  const layer = $('#setupWizard');
  if (!layer || layer.hidden) return;
  e.preventDefault();
  e.stopPropagation();
  skipWizard();
}, true);

// 设置页：卸载面板。
// Windows 读注册表卸载记录；macOS 读设置文件并删除 .app；Linux 无自动卸载器，仅展示目录供手动删除。
const unLayer = $('#unLayer');

function applyPlatformUI() {
  const entry = $('#uninstallEntry');
  const unBtn = $('#uninstallBtn');
  const unHint = $('#uninstallHint');
  const qemuPick = document.querySelector('.adv-pick[data-pick="advQemuDir"]');
  const biosPick = document.querySelector('.adv-pick[data-pick="advQemuBios"]');
  if (hostPlatform === 'darwin') {
    if (entry) entry.textContent = '本面板卸载（或直接将 pwnbox.app 移入废纸篓）';
    if (unBtn) unBtn.textContent = '卸载应用…';
    if (unHint) unHint.textContent = '卸载会删除 pwnbox.app，并可选择是否删除数据目录（含虚拟机磁盘、镜像、做题文件），不可恢复。';
    if (qemuPick) qemuPick.dataset.title = '选择 QEMU 目录（含 qemu-system-x86_64，通常是 /opt/homebrew/bin）';
    if (biosPick) biosPick.dataset.title = '选择固件目录（含 bios-256k.bin，通常是 /opt/homebrew/share/qemu）';
  } else if (hostPlatform === 'linux') {
    if (entry) entry.textContent = '手动删除主程序文件与数据目录';
    if (unBtn) unBtn.textContent = '查看卸载路径';
    if (unHint) unHint.textContent = 'Linux 下不自动删除目录（避免误删共享目录）；面板会核对数据目录标记并列出待清理路径。';
    if (qemuPick) qemuPick.dataset.title = '选择 QEMU 目录（含 qemu-system-x86_64，通常是 /usr/bin）';
    if (biosPick) biosPick.dataset.title = '选择固件目录（含 bios-256k.bin，通常是 /usr/share/qemu）';
  }
}

function closeUninstallPanel() { unLayer.hidden = true; }

async function loadUninstallPlan() {
  await hostPlatformReady;
  let plan = null;
  try {
    plan = await api.UninstallPlan();
  } catch (err) {
    toast(err.message || String(err), 'error');
    return null;
  }
  const isLinux = hostPlatform === 'linux';
  const isMac = hostPlatform === 'darwin';
  $('#unInstall').value = plan.installDir || '';
  $('#unData').value = plan.dataDir || '';
  setEffText('#unInstallEff', isMac && /\.app$/i.test(plan.installDir || '') ? '应用程序包（.app）' : '程序所在目录');
  const confirmBtn = $('#unConfirm');
  if (confirmBtn) {
    confirmBtn.disabled = false;
    confirmBtn.textContent = isLinux ? '查看手动清理路径' : '确认卸载';
  }
  if (plan.trusted && plan.dataDir) {
    setEffText('#unDataEff', `✓ 已核对标记（${plan.source}）`);
    $('#unDataEff').dataset.ok = '1';
  } else if (plan.dataDir) {
    setEffText('#unDataEff', '⚠ 目录里没有 pwnbox 标记，请核对');
    $('#unDataEff').dataset.ok = '0';
  } else {
    setEffText('#unDataEff', '⚠ 未检测到记录，请手动指定');
    $('#unDataEff').dataset.ok = '0';
  }
  const lines = [`记录来源：${plan.source || '—'}`];
  if (plan.portable && !isLinux) {
    lines.push(isMac
      ? '未检测到安装设置记录。请核对数据目录，或留空以仅删除应用。'
      : '未检测到卸载记录（便携运行模式）。请手动选择数据目录，或留空以仅删除程序。');
  }
  if (plan.dataInsideInstall) {
    lines.push('注意：数据目录位于安装目录内，删除安装目录将一并删除数据。');
  }
  if (isLinux) {
    lines.push('Linux 不自动递归删除目录（避免误删 /usr/bin、~/.local/bin 等共享位置）。退出应用并停止虚拟机后，请手动删除主程序文件与数据目录。');
  } else {
    lines.push(isMac
      ? '确认后本应用会退出并删除 pwnbox.app；数据目录仅在上方填写时删除。'
      : '确认后本应用会退出，由卸载程序完成清理；数据目录留空表示保留数据。');
  }
  $('#unFoot').textContent = lines.join('\n');
  return plan;
}

$('#uninstallBtn')?.addEventListener('click', async () => {
  await hostPlatformReady;
  const isLinux = hostPlatform === 'linux';
  const ok = await askConfirm({
    title: isLinux ? '查看卸载路径' : '打开卸载面板',
    message: isLinux
      ? 'Linux 下需手动清理主程序文件与数据目录，面板会先核对数据目录标记。'
      : hostPlatform === 'darwin'
        ? '卸载会删除 pwnbox.app，并可选择是否删除数据目录（含虚拟机磁盘、已导入镜像、做题文件），不可恢复。'
        : '卸载会删除安装目录与数据目录（含虚拟机磁盘、已导入镜像、做题文件），不可恢复。',
    detail: '面板里会显示检测到的目录，可以手动改数据目录。',
    okText: '继续',
    danger: !isLinux,
  });
  if (!ok) return;
  if (!(await loadUninstallPlan())) return;
  unLayer.hidden = false;
});

$('#unCancel').addEventListener('click', closeUninstallPanel);
unLayer.addEventListener('click', (e) => { if (e.target === unLayer) closeUninstallPanel(); });

$('#unPick').addEventListener('click', async () => {
  try {
    const dir = await api.PickUninstallDataDir();
    if (!dir) return;
    $('#unData').value = dir;
    // 手工选的目录要经过后端验证：这里先标「待验证」，确认卸载时后端会再拦一次
    setEffText('#unDataEff', '待验证（确认时后端核对标记）');
    $('#unDataEff').dataset.ok = '0';
  } catch (err) {
    toast(err.message || String(err), 'error');
  }
});

$('#unConfirm').addEventListener('click', async () => {
  const dataDir = $('#unData').value.trim();
  const installDir = $('#unInstall').value.trim();
  if (hostPlatform === 'linux') {
    await askConfirm({
      title: 'Linux 手动卸载',
      message: '请退出 pwnbox 并确认虚拟机已停止，然后手动清理以下路径（若由包管理器安装，请用包管理器移除）：',
      detail: `主程序（仅删该文件，勿删整个目录）：${installDir ? joinHostPath(installDir, 'pwnbox') : '—'}\n数据目录：${dataDir || '—'}`,
      okText: '知道了',
      cancelText: '关闭',
    });
    return;
  }
  const ok = await askConfirm({
    title: '最后确认',
    message: '确定要删除这些目录吗？删除后无法恢复。',
    detail: `安装目录：${installDir || '—'}\n数据目录：${dataDir || '（不删，保留数据）'}`,
    okText: '删除',
    danger: true,
  });
  if (!ok) return;
  const btn = $('#unConfirm');
  btn.disabled = true;
  try {
    await api.RunUninstaller(dataDir);
    closeUninstallPanel();
    toast('应用即将退出，卸载程序会接着清理目录', 'ok');
  } catch (err) {
    toast(err.message || String(err), 'error');
  } finally {
    btn.disabled = false;
  }
});

boot();
