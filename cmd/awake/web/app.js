// AgentAwake 面板前端
// 桥接：window.mygo.call("Api.Method", ...args) → Promise

const $ = (id) => document.getElementById(id);
const call = (m, ...a) => window.mygo.call(`Api.${m}`, ...a);

// 主题：默认暗色，先落到 DOM 再等后端状态，避免首帧闪亮色。
let themeHeldUntil = 0;
function applyTheme(theme) {
  const t = theme === 'light' ? 'light' : 'dark';
  document.documentElement.dataset.theme = t;
  const btn = $('themeBtn');
  if (btn) btn.textContent = t === 'light' ? '暗色' : '亮色';
}
applyTheme('dark');

let page = 'status';
let lastLeaseSig = '';
let statusHeightSig = ''; // 上次量高时的状态页内容签名，没变就不重测
const leaseItems = new Map(); // 租约行按 id 复用，新行才播放入场动画
let offsetHeld = false;      // 手指/鼠标在滑条上，轮询不要覆盖显示值
let maxHoursHeld = false;
let firstPage = true;
let lastState = null;        // 最近一次渲染的状态，供按钮回读版本号
const LOG_FIXED_HEIGHT = 600; // 与 Go 侧 logFixedHeight 一致
const reduceMotion = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;

// ---------- Toast（成功/失败提示 + 加载态） ----------
let toastTimer;
let toastLoading = false;

// showToast 显示一条提示；loading=true 时常驻并显示内置转圈图标，
// 直到 hideToast 或下一条提示替换。toast 固定在底部，不占布局高度。
function showToast(msg, loading = false, holdMs = 1800) {
  clearTimeout(toastTimer);
  toastLoading = loading;
  $('toastSpinner').hidden = !loading;
  $('toastText').textContent = msg;
  const el = $('toast');
  el.hidden = false;
  void el.offsetWidth; // 让隐藏→显示的过渡生效
  el.classList.add('show');
  if (!loading) {
    toastTimer = setTimeout(hideToast, holdMs);
  }
}

function hideToast() {
  toastLoading = false;
  clearTimeout(toastTimer);
  const el = $('toast');
  el.classList.remove('show');
  toastTimer = setTimeout(() => {
    if (!el.classList.contains('show')) el.hidden = true;
  }, 220);
}

function toast(msg) {
  showToast(msg, false);
}

// 线性图标（hugeicons 风格：圆角描边、圆头圆角连接，1.6 描边；装饰向，大致贴合即可）
const ICONS = {
  // 睡眠：月亮
  sleep: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6"
    stroke-linecap="round" stroke-linejoin="round"><path d="M20.5 14.8A8.6 8.6 0 1 1 9.2 3.5a7.2 7.2 0 0 0 11.3 11.3Z"/></svg>`,
  // 休眠：小月亮 + Z
  hibernate: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6"
    stroke-linecap="round" stroke-linejoin="round"><path d="M16.8 15.2A6.2 6.2 0 1 1 11 9.4a5.2 5.2 0 0 0 5.8 5.8Z"/><path d="M14.8 3.2h4.4l-4.4 4.6h4.4"/></svg>`,
  // 息屏：显示器 + 斜杠
  display: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6"
    stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4.5" width="18" height="12" rx="2.5"/><path d="M12 16.5V20"/><path d="M9 20h6"/><path d="M5 19.5 19 4.5"/></svg>`,
};

// ---------- 页面 ----------
// 三页：状态 / 日志 / 设置。每个按钮只管自己的页：当前页的按钮显示「返回」
// （回状态页），另一页按钮直跳——两个按钮各司其职，不会同时变「返回」。
function showPage(name) {
  page = name;
  $('pageStatus').hidden = name !== 'status';
  $('pageLog').hidden = name !== 'log';
  $('pageSettings').hidden = name !== 'settings';
  // 切页内容淡入，与 Go 侧 220ms 窗口高度缓动同时发生，不再「内容先跳、窗口后跳」
  const shown = name === 'status' ? $('pageStatus') : name === 'log' ? $('pageLog') : $('pageSettings');
  if (!reduceMotion()) {
    shown.classList.remove('page-enter');
    void shown.offsetWidth;
    shown.classList.add('page-enter');
  }
  $('navBtn').textContent = name === 'settings' ? '返回' : '设置';
  $('navLogBtn').textContent = name === 'log' ? '返回' : '日志';
  const applied = call('SetPage', name).catch(() => {});
  if (name === 'settings') {
    $('pageSettings').scrollTop = 0;
    // 设置页内容固定，窗口高度按内容贴合（等后端确认页面已切过去再量）
    applied.then(fitSettingsWindow);
  }
  if (name === 'status') {
    // 切回状态页先按当前内容量一次（后端 SetPage 已用缓存/公式兜底）
    applied.then(fitStatusWindow);
  }
  if (name === 'log') {
    setVisibleHeight(LOG_FIXED_HEIGHT);
    $('logList').scrollTop = 0;
    loadLog(); // 进页立刻拉，不等 1 秒轮询
  }
  // 更新卡片只属于状态页：切页时立刻按新页面重算，不等下一次轮询。
  if (lastState) renderUpdate(lastState);
}

// measureAppHeight 量出 .app 的自然高度（按内容撑开，不受当前窗口高影响）。
// 做法：临时取消 .app 的 100vh 与 main 的弹性高度，让布局按内容撑开再量，
// 量完立刻还原（同一个任务内完成，不会闪一帧）。
function measureAppHeight(mainEl) {
  const appEl = document.querySelector('.app');
  if (!appEl || !mainEl) return 0;

  const prevAppHeight = appEl.style.height;
  const prevMainFlex = mainEl.style.flex;
  appEl.style.height = 'auto';
  mainEl.style.flex = '0 0 auto';
  const h = Math.ceil(appEl.getBoundingClientRect().height);
  appEl.style.height = prevAppHeight;
  mainEl.style.flex = prevMainFlex;
  return h;
}

// setVisibleHeight 记录当前可见高度（--vis-h），只给 fixed 定位的 toast 用：
// 窗口视口固定为最大高度，toast 要贴在可见区域底部而不是视口底部。
function setVisibleHeight(h) {
  h = Math.min(h, 672); // 与 Go 侧 panelMaxHeight 一致
  document.documentElement.style.setProperty('--vis-h', h + 'px');
}

// fitSettingsWindow 设置页的自然高度交给主进程，窗口贴合内容。
// 量完多留 10px：底部别贴着内容，美观且避免亚像素取整差 1px 裁边。
function fitSettingsWindow() {
  if (page !== 'settings') return;
  const h = measureAppHeight($('pageSettings'));
  if (h > 0) {
    setVisibleHeight(h + 10);
    call('FitHeight', h + 10).catch(() => {});
  }
}

// fitStatusWindow 状态页同理：租约增减、更新卡片展开/收起、报错条
// 出现/关闭都会改变内容高度，量出来让窗口跟着长/缩，而不是后端公式预设。
function fitStatusWindow() {
  if (page !== 'status') return;
  const h = measureAppHeight($('pageStatus'));
  if (h > 0) {
    setVisibleHeight(h + 10);
    call('FitHeight', h + 10).catch(() => {});
  }
}

document.querySelectorAll('main').forEach((m) => {
  m.addEventListener('animationend', (e) => {
    if (e.target === m) m.classList.remove('page-enter');
  });
});
$('navBtn').onclick = () => showPage(page === 'settings' ? 'status' : 'settings');
$('navLogBtn').onclick = () => showPage(page === 'log' ? 'status' : 'log');
$('closeBtn').onclick = () => window.mygo.window.close();

// ---------- 标题栏拖动 ----------
//
// 不用 CSS 的 --app-region: drag：那会走进 mygo 的 HTCAPTION 系统模态
// 移动循环，跨显示器时 WebView2 的边界更新被推迟到松手——拖动中
// 「内容已按新屏缩放、外框还是旧尺寸」。改成：页面只在按下时通知
// 后端（PanelDrag(true)），之后由 Go 以物理像素轮询光标、直接挪窗口
// （见 panelmain.go dragLoop）。物理坐标跨屏连续，不经 DIP 换算，
// 也不会和页面坐标系（两台屏 DIP 锚点不同、边界处有跳变）打架。

const titlebar = document.querySelector('.titlebar');
let panelDragging = false;
if (titlebar) {
  titlebar.addEventListener('pointerdown', (e) => {
    // 按钮和拖动分开：按在按钮上不让窗口跟着走
    if (e.button !== 0 || e.target.closest('button, input, a')) return;
    panelDragging = true;
    e.preventDefault(); // 不进入文本选择；真正的移动由 Go 轮询光标完成
    call('PanelDrag', true).catch(() => {});
  });
  const endDrag = () => {
    if (!panelDragging) return;
    panelDragging = false;
    call('PanelDrag', false).catch(() => {});
  };
  titlebar.addEventListener('pointerup', endDrag);
  titlebar.addEventListener('pointercancel', endDrag);
}

// ---------- Agent 提示词 ----------
let promptText = '';
let promptEditing = false;

$('copyPromptBtn').onclick = async () => {
  try {
    const text = await call('Prompt');
    await call('CopyText', text);
    toast('提示词已复制');
  } catch (e) {
    toast('复制失败');
  }
};

function paintPrompt() {
  $('promptView').textContent = promptText;
  if (!promptEditing) $('promptEditBox').value = promptText;
}

// 编辑框按内容撑开：不要 textarea 自己的滚动条，超出窗口交给页面滚动
function growPromptBox() {
  const box = $('promptEditBox');
  if (!box || box.hidden) return;
  box.style.height = 'auto';
  box.style.height = box.scrollHeight + 'px';
}

async function loadPrompt() {
  try {
    promptText = await call('Prompt');
  } catch {
    promptText = '';
  }
  paintPrompt();
  fitSettingsWindow();
}

function setPromptEditing(on) {
  promptEditing = on;
  $('promptView').hidden = on;
  $('promptEditBox').hidden = !on;
  $('promptEdit').hidden = on;
  $('promptReset').hidden = !on;
  $('promptCancel').hidden = !on;
  $('promptSave').hidden = !on;
  if (on) {
    $('promptEditBox').value = promptText;
    growPromptBox();
    $('promptEditBox').focus();
    fitSettingsWindow();
  } else {
    paintPrompt();
    fitSettingsWindow();
  }
}

$('promptEdit').onclick = () => setPromptEditing(true);
$('promptCancel').onclick = () => setPromptEditing(false);
$('promptEditBox').addEventListener('input', () => {
  growPromptBox();
  fitSettingsWindow();
});
$('promptSave').onclick = async () => {
  const text = $('promptEditBox').value.trim();
  if (!text) {
    toast('提示词不能为空');
    return;
  }
  try {
    await callPending('SetPrompt', text);
    promptText = text;
    setPromptEditing(false);
    toast('提示词已保存');
  } catch (e) {
    toast('保存失败');
  }
};
$('promptReset').onclick = async () => {
  try {
    promptText = await call('DefaultPrompt');
    $('promptEditBox').value = promptText;
    growPromptBox();
    fitSettingsWindow();
    toast('已填入默认提示词，保存后生效');
  } catch (e) {
    toast('读取默认提示词失败');
  }
};

// ---------- 日志页 ----------
// 读 awake.log 的尾部：申请/释放/手动停止/守护进程/错误都在里面。
// 最新在前；1 秒轮询 + 进页立即拉，事件发生后基本上一秒内可见。
let logClearArmed = false; // 清空按钮两段式确认：第一次点亮，3 秒内再点才执行
let logClearTimer;
let lastLogSig = '';

async function loadLog() {
  if (page !== 'log') return;
  let rows = [];
  try {
    rows = await call('Log');
  } catch {
    // 读不到就保持现状，下一秒轮询再试
    return;
  }
  // 只有内容真的变了才重建 DOM：最后一行（最新）的时间+文本变化即代表有新事件
  const top = rows[0] ? rows[0].time + '|' + rows[0].text : '';
  const sig = rows.length + '|' + top;
  if (sig === lastLogSig) return;
  lastLogSig = sig;

  const box = $('logList');
  // 新行总是插在最前面。如果用户正停在顶部，重建后必须钉回顶部：
  // 否则浏览器的滚动锚定会保留旧锚点，把最新一两行顶出可视区（看起来「顶部被遮住」）。
  const pinnedTop = box.scrollTop <= 8;
  box.innerHTML = '';
  $('logCount').textContent = rows.length >= 300 ? '· 最近 300 行' : (rows.length ? `· ${rows.length} 行` : '');
  if (rows.length === 0) return; // 空态样式由 CSS :empty::after 呈现

  // 泳道：同一张租约的「新建→结束」用一条竖线连起来（最新在上：结束点在上、新建点在下）。
  // Go 侧已算好每行穿过哪些泳道（lanes）以及本行事件在哪个泳道（lane）。
  let maxLane = -1;
  for (const r of rows) {
    for (const l of (r.lanes || [])) if (l > maxLane) maxLane = l;
  }
  const laneColors = ['var(--accent)', '#7fc99b', '#c9a878'];
  const laneX = (l) => 4 + l * 8;
  const gutterW = maxLane >= 0 ? (maxLane + 1) * 8 + 2 : 0;

  for (let ri = 0; ri < rows.length; ri++) {
    const r = rows[ri];
    const el = document.createElement('div');
    el.className = 'lrow' + (r.kind === 'warn' ? ' warn' : '');
    if (gutterW) el.style.paddingLeft = (gutterW + 4) + 'px';

    if (gutterW) {
      const gut = document.createElement('div');
      gut.className = 'lgutter';
      gut.title = '竖线：同一张租约「新建 → 结束」';
      for (const lane of (r.lanes || [])) {
        const line = document.createElement('span');
        // 第 0 行是日志窗口顶端：延伸到顶端的线（穿过行 / 起点在顶行）向上渐隐，
        // 表示「还在继续」；结束点就在顶行时线只向下，不碰顶端，无需渐隐。
        const reachesTop = ri === 0 && !(r.lane === lane && r.event === 'end');
        line.className = 'lline' + (reachesTop ? ' edge' : '');
        line.style.left = laneX(lane) + 'px';
        line.style.background = laneColors[lane % laneColors.length];
        if (r.lane === lane) {
          // 起点行：线从圆点向上（接更新的行）；结束行：线从圆点向下（接更旧的行）。
          // 上下各多出 1px，盖住行间距，让竖线跨行连续。
          if (r.event === 'start') {
            line.style.top = '-1px';
            line.style.bottom = '50%';
          } else if (r.event === 'end') {
            line.style.top = '50%';
            line.style.bottom = '-1px';
          }
        }
        gut.appendChild(line);
      }
      if (r.lane >= 0 && r.event) {
        const dot = document.createElement('span');
        dot.className = 'ldot' + (r.event === 'end' ? ' end' : r.event === 'mid' ? ' mid' : '');
        dot.style.left = laneX(r.lane) + 'px';
        dot.style.setProperty('--lane', laneColors[r.lane % laneColors.length]);
        gut.appendChild(dot);
      }
      el.appendChild(gut);
    }

    const time = document.createElement('span');
    time.className = 'ltime';
    time.textContent = r.time || '';
    el.appendChild(time);
    const src = document.createElement('span');
    src.className = 'lsrc ' + (r.source || '');
    src.textContent = r.source || '—';
    el.appendChild(src);
    const msg = document.createElement('span');
    msg.className = 'lmsg';
    msg.textContent = r.text;
    msg.title = r.text; // 单行截断，悬停看全文
    el.appendChild(msg);

    // 行右侧悬浮「复制」：复制完整一行（时间 + 来源 + 内容），便于贴给 agent 或 issue
    const line = `${r.time}  [${r.source || '-'}] ${r.text}`;
    const copy = document.createElement('button');
    copy.className = 'lcopy';
    copy.textContent = '复制';
    copy.title = '复制这一行';
    copy.onclick = async (e) => {
      e.stopPropagation();
      try {
        await call('CopyText', line);
        toast('已复制');
      } catch {
        toast('复制失败');
      }
    };
    el.appendChild(copy);
    box.appendChild(el);
  }
  if (pinnedTop) box.scrollTop = 0;
}

$('clearLogBtn').onclick = async () => {
  const btn = $('clearLogBtn');
  if (!logClearArmed) {
    logClearArmed = true;
    btn.textContent = '确认清空';
    btn.classList.add('danger');
    clearTimeout(logClearTimer);
    logClearTimer = setTimeout(disarmLogClear, 3000);
    return;
  }
  disarmLogClear();
  try {
    await callPending('ClearLog');
    toast('已清空');
    lastLogSig = '';
    $('logList').innerHTML = '';
    $('logCount').textContent = '';
    // 清空后补一条「日志已清空」，确认动作已生效
    loadLog();
  } catch {
    toast('清空失败');
  }
};

function disarmLogClear() {
  logClearArmed = false;
  clearTimeout(logClearTimer);
  const btn = $('clearLogBtn');
  btn.textContent = '清空';
  btn.classList.remove('danger');
}

// ---------- 等待 / 异常反馈 ----------
let pending = 0;

// 加载态用底部 Toast 显示，不再在顶部插入进度条（那会挤动整个页面布局）
function beginPending() {
  pending++;
  if (pending === 1) showToast('正在处理…', true);
}

function endPending() {
  pending = Math.max(0, pending - 1);
  if (pending === 0 && toastLoading) hideToast();
}

// 轻量包装：所有桥接调用都带等待指示
async function callPending(method, ...args) {
  beginPending();
  try {
    return await call(method, ...args);
  } finally {
    endPending();
  }
}

function showError(msg) {
  const el = $('alert');
  if (!msg) { el.hidden = true; return; }
  el.querySelector('.alert-text').textContent = msg;
  el.hidden = false;
}
$('alertClose').onclick = () => { showError(''); dismissedError = true; };
let dismissedError = false;
let lastErrorText = '';

// ---------- 渲染 ----------
function setText(el, value) {
  if (el && el.textContent !== value) el.textContent = value;
}

const offsetText = (v) => (v > 0 ? '+' : '') + v + ' px';

// 保持中标题：一行到位，不拆「保持中」+小字两段——
// 有定时到点就「保持至 <最晚到点>」，纯 Agent 就「保持中」，
// 后缀 Agent 数（手动与 Agent 并存时如「保持至 23:33 · Agent ×2」）。
function holdingTitle(activeLeases) {
  let latest = 0;
  let agents = 0;
  for (const l of activeLeases) {
    if (l.mode === 'deadline' && l.until) {
      const t = Date.parse(l.until);
      if (!Number.isNaN(t) && t > latest) latest = t;
    } else {
      agents++;
    }
  }
  let title = latest ? '保持至 ' + untilText(new Date(latest)) : '保持中';
  if (agents) title += ' · Agent ×' + agents;
  return title;
}

function untilText(d) {
  const hhmm = String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  const now = new Date();
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  if (sameDay) return hhmm;
  return String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0') + ' ' + hhmm;
}

function render(s) {
  lastState = s;
  // 左侧徽章：保持中时绿色 pending 转圈 + 生效租约数；空闲灰环 0；出错红环 !
  const badge = $('statusBadge');
  const badgeClass = 'status-badge' + (s.holding ? ' on' : (s.error ? ' err' : ''));
  if (badge.className !== badgeClass) badge.className = badgeClass;
  const activeLeases = (s.leases || []).filter((l) => l.active);
  setText($('badgeNum'), s.holding ? String(activeLeases.length) : (s.error ? '!' : '0'));
  $('screenOffBtn').disabled = !s.holding;
  setText($('statusLabel'), s.holding ? holdingTitle(activeLeases) : s.label);
  setText($('statusSub'), s.holding ? '' : s.sub);
  renderUpdate(s);

  // 后端报错时显示提醒条（用户可关闭；错误内容变了要重新提醒）
  if (s.error) {
    if (s.error !== lastErrorText) {
      lastErrorText = s.error;
      dismissedError = false;
    }
    if (!dismissedError) showError(s.error);
  } else {
    lastErrorText = '';
    dismissedError = false;
    showError('');
  }

  if (s.wantSettings && page !== 'settings') showPage('settings');

  renderChips(s);
  renderLeases(s);

  // 滑条还在焦点里（拖动/键盘调整）时不要用轮询来的旧值覆盖，
  // 否则数字和滑块会一秒跳回旧值一次。
  const offsetRange = $('offsetRange');
  if (!offsetHeld && document.activeElement !== offsetRange) {
    offsetRange.value = s.offsetX;
    setText($('offsetVal'), offsetText(s.offsetX));
  }
  const maxHoursRange = $('maxHoursRange');
  if (!maxHoursHeld && document.activeElement !== maxHoursRange) {
    maxHoursRange.value = s.maxHours;
    setText($('maxHoursVal'), s.maxHours + ' 小时');
  }
  $('showBarSwitch').checked = s.showBar;
  $('pulseSwitch').checked = s.pulse;
  // 刚点完主题按钮的一小段时间里用本地乐观值，别被在途轮询改回去。
  if (Date.now() >= themeHeldUntil) applyTheme(s.theme);

  // 状态页高度响应式：结构签名变了才重测自然高度并交给后端调窗口
  //（租约增减、更新卡片展开/收起、报错条出现/关掉）。
  // 签名只看结构（租约 id 与是否活跃），不看详情文本——倒计时每分钟
  // 都在变，看它会导致窗口每分钟量一次高、偶尔跳几像素。
  // toast 是 fixed 悬浮层，不占布局，也不进签名。
  if (page === 'status') {
    const hSig = [
      s.leases.map((l) => l.id + (l.active ? ':1' : ':0')).join(','),
      $('updateCard').hidden,
      updateSig,
      $('alert').hidden,
      $('updateError').hidden,
      $('updateProgress').hidden,
    ].join('|');
    if (hSig !== statusHeightSig) {
      statusHeightSig = hSig;
      fitStatusWindow();
    }
  }
}

// ---------- 更新 ----------
//
// 界面只负责展示与发起检查；下载与替换不在这一版里（见 update.go 的说明）。
// 标题栏的入口只在真的有新版本时出现，平时标题栏和以前一模一样。

let updateDismissed = false; // 用户点了「稍后」：本次运行不再自动展开卡片
let updateSig = '';          // 上次渲染的签名，避免每秒重写 DOM
let updateOpenSent = false;  // 已同步给后端的卡片展开状态（避免每秒重复调用）

function renderUpdate(s) {
  const u = s.update || {};
  const btn = $('updateBtn');
  const card = $('updateCard');
  const ver = $('versionTag');

  // 设置页标题右侧的版本号：统一大写 V 前缀（如 V0.7.0）
  if (s.build) {
    let verText = s.build;
    if (/^v\d/.test(verText)) verText = 'V' + verText.slice(1);
    else if (/^\d+\.\d+/.test(verText)) verText = 'V' + verText;
    setText(ver, verText);
  }

  // 标题栏入口：有新版本时程序名让位，只留图标 + 更新胶囊，省横向空间；
  // 没有新版本时恢复程序名，标题栏和以前一模一样。
  const nameEl = $('appName');
  if (u.available && u.version) {
    btn.hidden = false;
    if (nameEl) nameEl.hidden = true;
    setText(btn, '更新到 ' + u.version);
  } else {
    btn.hidden = true;
    if (nameEl) nameEl.hidden = false;
  }

  // 卡片只出现在状态页：设置页/日志页有自己的内容，别再挤一条横幅。
  // 用户点标题栏的更新入口时，如果不在状态页，先切回去再展开。
  const showCard = !!(u.available && u.version && !updateDismissed && page === 'status');
  card.hidden = !showCard;
  // 卡片展开时把窗口长高（不然手动定时那一行会被挤出窗口），收起时恢复。
  if (showCard !== updateOpenSent) {
    updateOpenSent = showCard;
    call('SetUpdateOpen', showCard).catch(() => {});
  }
  if (showCard) {
    const sig = [u.version, u.notes || '', u.url || ''].join('\u0000');
    if (sig !== updateSig) {
      updateSig = sig;
      setText($('updateTitle'), u.version + ' 可用');
      renderNotes($('updateNotes'), u.notes || '');
      card.dataset.url = u.url || '';
    }
    // 安装进度与失败原因：进度在卡片里一行字，失败原因停在卡片里而不是一闪而过
    const prog = $('updateProgress');
    const bar = $('updateBar');
    if (u.installing) {
      prog.hidden = false;
      bar.hidden = false;
      $('updateBarFill').style.width = (u.progress || 0) + '%';
      setText(prog, (u.stage || '正在更新…') + (u.progress > 0 ? ' ' + u.progress + '%' : ''));
    } else {
      prog.hidden = true;
      bar.hidden = true;
    }
    const errEl = $('updateError');
    if (u.installError) {
      errEl.hidden = false;
      setText(errEl, u.installError);
    } else {
      errEl.hidden = true;
    }
    const busy = !!u.installing;
    $('updateDownload').disabled = busy;
    $('updateSkip').disabled = busy;
    $('updateLater').disabled = busy;
    setText($('updateDownload'), busy ? '更新中…' : '立即更新');
  }

  // 检查状态文案显示在「自动检查更新」卡片的说明行（当前版本卡片已删）
  const status = $('updateHint');
  if (u.installing) {
    setText(status, (u.stage || '正在更新…') + (u.progress > 0 ? ' ' + u.progress + '%' : ''));
  } else if (u.installError) {
    setText(status, '更新失败：' + u.installError);
  } else if (u.error) {
    setText(status, u.error);
  } else if (u.available && u.version) {
    setText(status, '发现新版本 ' + u.version);
  } else if (u.checkedAt) {
    setText(status, '已是最新 · ' + u.checkedAt + ' 检查');
  } else {
    setText(status, '还没有检查过');
  }
  $('autoUpdateSwitch').checked = s.autoCheckUpdate !== false;
}

// renderNotes 把发布说明的 Markdown 原文压成轻量排版。
//
// 说明来自 GitHub API（网络数据），所以一律用 textContent 写入，
// 不拼 innerHTML——发布说明里出现尖括号也不会变成标签。
// 只认三种行：## 标题、- 条目、其它正文；其余语法原样当文字。
function renderNotes(box, text) {
  box.textContent = '';
  const lines = String(text || '').split(/\r?\n/);
  let any = false;
  for (const raw of lines) {
    const line = raw.trimEnd();
    if (!line.trim()) {
      const gap = document.createElement('div');
      gap.className = 'n-gap';
      box.appendChild(gap);
      continue;
    }
    let el;
    if (/^#{1,6}\s+/.test(line)) {
      el = document.createElement('div');
      el.className = 'n-h';
      el.textContent = line.replace(/^#{1,6}\s+/, '');
    } else if (/^[-*]\s+/.test(line)) {
      el = document.createElement('div');
      el.className = 'n-li';
      const span = document.createElement('span');
      span.textContent = line.replace(/^[-*]\s+/, '');
      el.appendChild(span);
    } else {
      el = document.createElement('div');
      el.className = 'n-p';
      el.textContent = line;
    }
    box.appendChild(el);
    any = true;
  }
  if (!any) {
    const el = document.createElement('div');
    el.className = 'n-p';
    el.textContent = '本次更新包含修复与改进。';
    box.appendChild(el);
  }
}

// 三个电源指标块只建一次，之后原地改数值：
// 以前每次电源值变化（创建/结束租约）都清空重建，配合 .chip 的 fade 动画
// 会让三块一起闪一下。
const CHIP_DEFS = [
  ['sleep', '睡眠'],
  ['hibernate', '休眠'],
  ['display', '熄屏'],
];
let chipValues = null;

function renderChips(s) {
  const box = $('powerChips');
  if (!chipValues) {
    box.innerHTML = '';
    chipValues = CHIP_DEFS.map(([key, label]) => {
      const el = document.createElement('div');
      el.className = 'chip';
      el.innerHTML = `${ICONS[key]}<div class="chip-body">
        <span class="chip-label"></span><span class="chip-value"></span></div>`;
      el.querySelector('.chip-label').textContent = label;
      box.appendChild(el);
      return el.querySelector('.chip-value');
    });
  }
  const values = [s.sleep, s.hibernate, s.display];
  chipValues.forEach((el, i) => setText(el, values[i]));
}

// 新行入场：只做 opacity/transform 合成动画，不触发布局；
// 高度变化由窗口裁剪展开完成，避免和窗口动画抢重排。
function startLeaseEnter(el) {
  if (reduceMotion()) return;
  void el.offsetWidth;
  el.classList.add('enter');
  let done = false;
  const clear = () => {
    if (done) return;
    done = true;
    el.classList.remove('enter');
  };
  el.addEventListener('animationend', clear, { once: true });
  setTimeout(clear, 300); // 切后台时 animationend 可能不触发
}

// 退场：脱离文档流变成绝对定位残影，原地淡出后再摘掉 DOM。
// 不占布局高度，所以窗口可以立刻平滑缩到最终高度，不用等动画结束。
function startLeaseLeave(el, onDone) {
  if (reduceMotion()) {
    el.remove();
    onDone();
    return;
  }
  el.classList.remove('enter');
  el.style.top = el.offsetTop + 'px';
  el.style.height = el.offsetHeight + 'px';
  void el.offsetWidth;
  el.classList.add('leave');
  let done = false;
  const finish = () => {
    if (done) return;
    done = true;
    el.remove();
    onDone();
  };
  el.addEventListener('animationend', finish, { once: true });
  setTimeout(finish, 260);
}

function renderLeases(s) {
  const sig = JSON.stringify(s.leases.map(l => [l.id, l.active, l.detail, l.name, l.mode]));
  if (sig === lastLeaseSig) return;
  lastLeaseSig = sig;

  const box = $('leases');
  const ordered = [];
  const seen = new Set();
  for (const l of s.leases) {
    seen.add(l.id);
    let item = leaseItems.get(l.id);
    const isNew = !item;
    if (isNew) {
      const el = document.createElement('div');
      el.className = 'lease';
      el.innerHTML = `<div class="lease-info">
          <div class="lease-top"><span class="lease-name"></span><span class="lease-tag"></span></div>
          <span class="lease-detail"></span>
        </div>`;
      item = {
        el,
        name: el.querySelector('.lease-name'),
        tag: el.querySelector('.lease-tag'),
        detail: el.querySelector('.lease-detail'),
        btn: null,
      };
      leaseItems.set(l.id, item);
    } else if (item.el.classList.contains('leave')) {
      // 退场途中又回来了（轮询间隙状态反复）：取消退场，复用这一行
      item.el.classList.remove('leave');
      item.el.style.removeProperty('top');
      item.el.style.removeProperty('height');
    }
    item.el.classList.toggle('dead', !l.active);
    setText(item.name, l.name);
    setText(item.tag, l.mode === 'deadline' ? '定时' : '等完成');
    setText(item.detail, l.detail || '');
    if (l.active && !item.btn) {
      const b = document.createElement('button');
      b.className = 'btn small';
      b.textContent = '完成';
      b.onclick = () => runAction(b, () => call('Release', l.id), '已通知完成');
      item.el.appendChild(b);
      item.btn = b;
    } else if (!l.active && item.btn) {
      item.btn.remove();
      item.btn = null;
    }
    ordered.push({ item, isNew });
  }

  // 只对新行触发入场动画；已有行按顺序移动不会重播。
  // 退场中的行不参与下标对齐，免得把它们挪来挪去。
  const liveChildren = () => Array.from(box.children).filter(c => !c.classList.contains('leave'));
  ordered.forEach(({ item, isNew }, i) => {
    const cur = liveChildren()[i];
    if (cur !== item.el) box.insertBefore(item.el, cur || null);
    if (isNew) startLeaseEnter(item.el);
  });
  for (const [id, item] of leaseItems) {
    if (!seen.has(id)) {
      leaseItems.delete(id);
      startLeaseLeave(item.el, fitStatusWindow);
    }
  }
  // 最后一个条目退场时立即亮出空态占位，量高一次就算准最终高度，
  // 不用等 DOM 删完再因「暂无租约」出现而二次弹高
  box.classList.toggle('empty', ordered.length === 0);
}

// ---------- 操作 ----------
// 按钮执行中只禁用防重复点击，不改文字（避免按钮行宽度变化），
// 加载反馈统一交给底部 Toast。
async function runAction(btn, fn, done) {
  if (btn.dataset.busy === '1') return;
  btn.dataset.busy = '1';
  btn.disabled = true;
  beginPending();
  try {
    await fn();
    if (done) toast(done);
    dismissedError = false;
  } catch (e) {
    const msg = e && e.message ? String(e.message) : String(e);
    showError('操作失败：' + msg);
    toast(msg.split('\n')[0].slice(0, 48) || '操作失败');
  } finally {
    btn.disabled = false;
    btn.dataset.busy = '0';
    endPending();
    refresh();
  }
}

let lastScreenOffAt = 0;
$('screenOffBtn').onclick = (e) => {
  const now = Date.now();
  // 唤醒屏幕后的第一次点击若还落在按钮上，不重复触发息屏
  if (now - lastScreenOffAt < 3000) return;
  lastScreenOffAt = now;
  e.currentTarget.blur();
  runAction(e.currentTarget, () => call('ScreenOff'), '已发送息屏请求');
};

$('holdBtns').addEventListener('click', (e) => {
  const b = e.target.closest('button');
  if (!b) return;
  if (b.id === 'stopBtn') {
    runAction(b, () => call('Stop'), '已全部停止');
  } else if (b.dataset.until) {
    runAction(b, () => call('HoldUntil', b.dataset.until), `保持到 ${b.dataset.until}`);
  }
});

// ---------- 手动保持时长：− [1h] + ----------
// ± 每次半小时，只改中间显示；点中间才开始保持。
// 每次打开面板都从 1 小时开始，不记住上次的值。范围 30 分钟 – 12 小时。
const HOLD_STEP = 30;
const HOLD_MIN = 30;
const HOLD_MAX = 12 * 60;
const HOLD_DEFAULT = 60;
let holdMinutes = HOLD_DEFAULT;

function holdText(m) {
  if (m < 60) return `${m}m`;
  const h = m / 60;
  return `${Number.isInteger(h) ? h : h.toFixed(1)}h`;
}

function paintHold() {
  $('holdTime').textContent = holdText(holdMinutes);
  $('holdMinus').disabled = holdMinutes <= HOLD_MIN;
  $('holdPlus').disabled = holdMinutes >= HOLD_MAX;
}

$('holdMinus').onclick = () => {
  holdMinutes = Math.max(HOLD_MIN, holdMinutes - HOLD_STEP);
  paintHold();
};
$('holdPlus').onclick = () => {
  holdMinutes = Math.min(HOLD_MAX, holdMinutes + HOLD_STEP);
  paintHold();
};
$('holdTime').onclick = (e) => {
  runAction(e.currentTarget, () => call('HoldMinutes', holdMinutes), `保持 ${holdText(holdMinutes)}`);
};
paintHold();

const offsetRange = $('offsetRange');
const maxHoursRange = $('maxHoursRange');

// 拖动期间锁住显示值，哪怕焦点意外丢失也不让 1 秒轮询把数字改回旧值
function holdSlider(el, setHeld) {
  el.addEventListener('pointerdown', () => setHeld(true));
  el.addEventListener('pointerup', () => setTimeout(() => setHeld(false), 200));
  el.addEventListener('pointercancel', () => setHeld(false));
}
holdSlider(offsetRange, (v) => { offsetHeld = v; });
holdSlider(maxHoursRange, (v) => { maxHoursHeld = v; });

offsetRange.addEventListener('input', (e) => {
  setText($('offsetVal'), offsetText(Number(e.target.value)));
});
offsetRange.addEventListener('change', async (e) => {
  await call('SetOffset', Number(e.target.value));
  refresh();
});
$('resetOffset').onclick = async () => {
  await call('SetOffset', 0);
  toast('位置已重置');
  refresh();
};
$('showBarSwitch').addEventListener('change', async (e) => {
  await call('SetShowBar', e.target.checked);
});
$('pulseSwitch').addEventListener('change', async (e) => {
  await call('SetPulse', e.target.checked);
  refresh();
});
$('themeBtn').onclick = async () => {
  const current = document.documentElement.dataset.theme === 'light' ? 'light' : 'dark';
  const next = current === 'light' ? 'dark' : 'light';
  // 先本地切换，再持久化；1.2s 内忽略轮询带回的旧值。
  themeHeldUntil = Date.now() + 1200;
  applyTheme(next);
  try {
    await call('SetTheme', next);
    toast(next === 'light' ? '已切换亮色' : '已切换暗色');
  } catch {
    themeHeldUntil = 0;
    applyTheme(current);
    toast('切换失败');
  }
};
maxHoursRange.addEventListener('input', (e) => {
  setText($('maxHoursVal'), e.target.value + ' 小时');
});
maxHoursRange.addEventListener('change', async (e) => {
  await call('SetMaxHours', Number(e.target.value));
  refresh();
});

// ---------- 更新：交互 ----------
$('updateBtn').onclick = () => {
  // 不在状态页时先切回去，卡片才有地方展开。
  if (page !== 'status') showPage('status');
  const card = $('updateCard');
  card.hidden = !card.hidden;
  updateDismissed = card.hidden;
};
$('updateLater').onclick = () => { $('updateCard').hidden = true; updateDismissed = true; };
$('updateSkip').onclick = async () => {
  const u = (lastState && lastState.update) || {};
  if (u.version) {
    try { await call('SkipUpdate', u.version); } catch {}
  }
  $('updateCard').hidden = true;
  updateDismissed = true;
  toast('这个版本不再提示');
};
$('updateDownload').onclick = async () => {
  // 面板内直接更新：下载、校验、替换、重启都在本进程完成，不去打开浏览器。
  try {
    const ok = await call('InstallUpdate');
    if (!ok) toast('更新已在进行中');
  } catch {
    toast('更新启动失败');
  }
};
// 标题栏版本号：点跳到 GitHub 发布页（最新版）
$('versionTag').onclick = (e) => {
  e.preventDefault();
  call('OpenReleasePage', '').catch(() => toast('打开发布页失败'));
};
// 版本号旁「检查」按钮：只 toast 提示，按钮文案不变；结果由轮询带回
$('refreshUpdateBtn').onclick = () => {
  toast('正在检查更新…');
  call('CheckUpdate').then(() => setTimeout(refresh, 1200)).catch(() => {
    toast('检查失败');
  });
};
$('autoUpdateSwitch').addEventListener('change', async (e) => {
  await call('SetAutoCheckUpdate', e.target.checked);
  toast(e.target.checked ? '已开启自动检查' : '已关闭自动检查');
});

// ---------- 轮询 ----------
let refreshing = false;

async function refresh() {
  if (refreshing) return;   // 上一次还没回来，不要堆积请求
  refreshing = true;
  try {
    const s = await call('State');
    if (s) render(s);
  } catch (err) {
    showError('无法读取状态：' + (err && err.message ? err.message : err));
  } finally {
    refreshing = false;
  }
  // 日志页可见时顺带刷新（事件发生后一秒内就能看到）
  if (page === 'log') await loadLog();
}

refresh();
loadPrompt();
(async () => {
  try { showPage(await call('InitialPage')); } catch { showPage('status'); }
  try {
    const demo = await call('InitialToast');
    if (demo) setTimeout(() => toast(demo), 300);
  } catch {}
})();
setInterval(refresh, 1000);

// 字体加载完成后可能换行方式变了，重新量一次设置页高度
if (document.fonts && document.fonts.ready) {
  document.fonts.ready.then(fitSettingsWindow).catch(() => {});
}
