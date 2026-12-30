// 开源版默认指向本机标准端口（与 background.js / README 一致，不硬编码私有服务器地址）。
// 部署到其他地址时可在插件弹窗「服务器地址」设置中修改（自动持久化到 chrome.storage）。
const DEFAULT_WEB = 'http://localhost:8080'
let WEB = DEFAULT_WEB
async function loadBase() {
  const r = await new Promise((res) => chrome.storage.local.get(['swb_base'], res))
  WEB = (r.swb_base && r.swb_base.trim()) || DEFAULT_WEB
}
// v0.14.2：从 manifest 读取真实版本号显示在标题栏
// 用于排查 Chrome 扩展缓存问题——若角标显示 v0.0.1 则说明插件版本未刷新到最新
try {
  const ver = chrome.runtime.getManifest().version
  const el = document.getElementById('plugin-ver')
  if (el) el.textContent = 'v' + ver
} catch (_) { /* 非扩展环境忽略 */ }
const $ = (id) => document.getElementById(id)

function show(id) {
  ['login', 'loading', 'dash'].forEach((x) => $(x).classList.toggle('hidden', x !== id))
}

function getToken() {
  return new Promise((res) => chrome.storage.local.get(['swb_token'], (r) => res(r.swb_token || '')))
}
function setToken(t, u) {
  return new Promise((res) => chrome.storage.local.set({ swb_token: t, swb_user: u || '' }, res))
}
function clearToken(cb) {
  chrome.storage.local.remove(['swb_token', 'swb_user'], cb)
}

async function api(path, token, opts = {}) {
  const r = await fetch(WEB + path, {
    method: opts.method || 'GET',
    headers: Object.assign({ Authorization: 'Bearer ' + token }, opts.body ? { 'Content-Type': 'application/json' } : {}),
    body: opts.body ? JSON.stringify(opts.body) : undefined
  })
  if (r.status === 401) {
    clearToken(() => show('login'))
    throw new Error('登录已过期，请重新登录')
  }
  return r.json()
}

function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]))
}
function timeOf(t) {
  if (!t) return ''
  const m = /T(\d{2}:\d{2})/.exec(t)
  return m ? m[1] : ''
}

// 先渲染缓存（秒开），再后台刷新
async function load() {
  const token = await getToken()
  if (!token) { show('login'); return }
  // 尝试先展示上次的缓存
  chrome.storage.local.get(['swb_cache'], (r) => {
    if (r.swb_cache) render(r.swb_cache)
  })
  show('loading')
  await refresh(token)
}

async function refresh(token) {
  token = token || (await getToken())
  if (!token) { show('login'); return }
  try {
    const [dash, tasks, me, schedules] = await Promise.all([
      api('/api/dashboard', token),
      api('/api/tasks', token),
      api('/api/auth/me', token).catch(() => null),
      api('/api/schedules', token).catch(() => [])
    ])
    const data = { dash, tasks, me, schedules, ts: Date.now(), err: '' }
    chrome.storage.local.set({ swb_cache: data })
    render(data)
    renderBanner('')
    show('dash')
    // 通知后台刷新角标
    chrome.runtime.sendMessage({ type: 'REFRESH_BADGE' })
  } catch (e) {
    // v0.17.0：不再静默失败。拉取失败时若还展示旧缓存，用户会以为「今日无排班」。
    // 统一给出可定位的原因（地址不通 / 登录过期 / 服务异常）。
    const msg = describeError(e)
    chrome.storage.local.get(['swb_cache'], (r) => {
      const cached = r.swb_cache
      if (cached) {
        render(Object.assign({}, cached, { err: msg }))
      } else {
        const card = $('shift-card')
        if (card) { card.className = 'shift-card off'; card.textContent = '数据加载失败' }
        show('dash')
      }
      show('dash')
      renderBanner(msg)
    })
  }
}

// 把异常转成用户能看懂、能自行动手修复的提示
function describeError(e) {
  const raw = (e && e.message) || '未知错误'
  if (/Failed to fetch|NetworkError|load failed/i.test(raw)) {
    return '连不上服务器（' + WEB + '）。请点上方「⚙ 服务器地址」确认地址填写正确且网络可达。'
  }
  return raw
}

// 顶部错误横幅：有错必显，避免「静默显示成无数据」
function renderBanner(msg) {
  let el = $('err-banner')
  if (!msg) {
    if (el) el.remove()
    return
  }
  if (!el) {
    el = document.createElement('div')
    el.id = 'err-banner'
    el.className = 'err-banner'
    const hd = document.querySelector('.hd')
    if (hd && hd.parentNode) hd.parentNode.insertBefore(el, hd.nextSibling)
  }
  el.textContent = '⚠ ' + msg
}


function render(data) {
  const { dash, tasks, me, schedules, ts } = data
  const todayStr = dash.today || new Date().toISOString().slice(0, 10)

  // 有失败原因时先显示横幅（缓存渲染路径同样要提示，避免误读成「无排班」）
  if (data.err) renderBanner(data.err)

  // ---- 今日班次 ----
  // v0.17.0：优先用服务端算好的 my_shift（姓名/工号/用户名任一命中即当班），
  // 本地匹配只作为老版本服务端的兜底。此前纯本地按姓名匹配，
  // 姓名与排班名单不完全一致时会误判成「今日无排班」。
  let myShift = String(dash.my_shift || '').trim()
  let shiftTime = String(dash.my_shift_time || '').trim()
  const meName = String((dash.me_name || (me && me.name) || '')).trim()
  const meNo = String((dash.me_emp_no || (me && me.emp_no) || '')).trim()
  if (!myShift && me && Array.isArray(schedules)) {
    const keys = [me.name, me.username, me.emp_no, (me.user && me.user.name)]
      .filter(Boolean).map((x) => String(x).trim())
    const mine = schedules.find((s) => s.date === todayStr && Array.isArray(s.people) &&
      s.people.some((p) => keys.includes(String(p).trim())))
    if (mine) myShift = mine.shift || '值班'
  }

  // 姓名（工号）行
  const meLine = $('me-line')
  if (meLine) {
    const who = meName ? (meNo ? meName + '（' + meNo + '）' : meName) : ''
    meLine.textContent = who
    meLine.title = who
    const meHeader = $('me-header')
    if (meHeader) meHeader.textContent = who
  }

  // 班次卡片
  const card = $('shift-card')
  if (card) {
    if (myShift) {
      card.className = 'shift-card on'
      card.innerHTML =
        '<span class="sc-label">今日班次</span>' +
        '<span class="sc-shift">' + esc(myShift) + '</span>' +
        (shiftTime ? '<span class="sc-time">' + esc(shiftTime) + '</span>' : '')
    } else {
      card.className = 'shift-card off'
      card.textContent = '今日无排班'
      card.title = '今日班表中没有匹配到你的姓名或工号；若确有排班，请确认班表里填写的姓名与账号一致'
    }
  }

  // 更新时间
  if (ts) {
    const d = new Date(ts)
    $('updated').textContent = '更新于 ' + String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0')
  }

  // v0.42.1：统计与任务列表按当前视图统一渲染（点顶部「逾期」等格子切换）
  LAST_DATA = data
  renderList()
}

let LAST_DATA = null
let CUR_VIEW = 'today'

const TASK_RANK = (t) => {
  if (t.overdue) return 0
  if (t.running && !t.overdue) return 1
  if (t.starting && !t.running && !t.overdue) return 2
  return 3
}
const taskSortKey = (t) => {
  const w = t.time ? timeOf('T' + t.time) : timeOf(t.deadline)
  return w || '99:99'
}
const TYPE_CH = { daily: '日', weekly: '周', monthly: '月', once: '次' }
const TYPE_TIP = {
  daily: '每日任务 · 每天执行',
  weekly: '每周任务 · 按指定星期执行',
  monthly: '月度任务 · 按截止日执行',
  once: '单次任务'
}
// v0.42.2：网页端「每周」存为 type=daily + week_days，与前端 typeLabel 口径一致
function kindOf(t) {
  if (t.type === 'daily' && String(t.week_days || '').trim()) return 'weekly'
  return TYPE_CH[t.type] ? t.type : ''
}

function computeViews(data) {
  const dash = data.dash || {}
  const list = Array.isArray(data.tasks) ? data.tasks : []
  const pending = list.filter((t) => t.status !== 'done')
  const baseToday = (dash.today_task_list || list.filter((t) => t.due_today))
    .filter((t) => t.status !== 'done')
  // v0.42.4：今日到期但已过执行时间的任务（「今日逾期」）同时属于今日待办，
  // 与网页端「今日」页签口径一致：在「今日待办」中保留、按 TASK_RANK 置顶并显示红色「逾期」标记。
  // 顶部「逾期」入口仍汇总全部逾期（今日 + 历史日期），方便集中清理。
  const overdueTasks = pending.filter((t) => t.overdue)
  const todayTasks = baseToday
  const running = pending.filter((t) => t.running && !t.overdue)
  const starting = todayTasks.filter((t) => t.starting && !t.running && !t.overdue)
  const month = (dash.month_task_list || pending.filter((t) => t.due_this_month))
    .filter((t) => t.status !== 'done')
  return { overdueTasks, todayTasks, running, starting, month }
}

function renderList() {
  if (!LAST_DATA) return
  const dash = LAST_DATA.dash || {}
  const v = computeViews(LAST_DATA)
  const startingCount = (typeof dash.starting_count === 'number')
    ? dash.starting_count : v.starting.length
  $('st-today').textContent = v.todayTasks.length
  $('st-starting').textContent = startingCount
  $('st-running').textContent = v.running.length
  $('st-over').textContent = v.overdueTasks.length
  $('st-month').textContent = v.month.length

  const BACK = '<a id="back-today">← 返回今日待办</a>'
  const defs = {
    today:    { title: '今日待办', sub: '', list: v.todayTasks, empty: '🎉 今日无待办' },
    overdue:  { title: '逾期任务', sub: BACK, list: v.overdueTasks, empty: '✅ 没有逾期任务' },
    starting: { title: '即将开始', sub: BACK, list: v.starting, empty: '暂无即将开始的任务' },
    running:  { title: '执行中', sub: BACK, list: v.running, empty: '暂无执行中的任务' },
    month:    { title: '本月任务', sub: BACK, list: v.month, empty: '暂无本月任务' }
  }
  const def = defs[CUR_VIEW] || defs.today
  $('list-title').textContent = def.title
  $('list-sub').innerHTML = def.sub
  document.querySelectorAll('.stat').forEach((e) =>
    e.classList.toggle('active', e.dataset.view === CUR_VIEW))
  const back = $('back-today')
  if (back) back.onclick = () => { CUR_VIEW = 'today'; renderList() }

  const ul = $('today-list')
  ul.innerHTML = ''
  const arr = def.list.slice()
  arr.sort((a, b) => {
    const ra = TASK_RANK(a), rb = TASK_RANK(b)
    if (ra !== rb) return ra - rb
    return taskSortKey(a).localeCompare(taskSortKey(b))
  })
  if (!arr.length) {
    ul.innerHTML = '<li class="empty"><span>' + def.empty + '</span></li>'
    return
  }
  // 今日逾期并入今日待办后条目可能超过原先的 14 条；列表容器本身有 max-height + 滚动，
  // 放宽上限避免静默隐藏靠后的任务。
  arr.slice(0, 50).forEach((t) => {
    const li = document.createElement('li')
    li.className = 'task' + (t.overdue ? ' ov' : '')
    li.dataset.id = t.id
    const when = t.time ? timeOf('T' + t.time) : timeOf(t.deadline)
    const who = assigneeTextOf(t)
    const shift = String(t.shift || '').trim()
    const metaBits = []
    if (when) metaBits.push(esc(when))
    if (who) metaBits.push(esc(who))
    const showShiftTag = shift && shift !== '全员'
    const kind = kindOf(t)
    const bubble = kind
      ? '<span class="tyb ' + kind + '" title="' + TYPE_TIP[kind] + '">' + TYPE_CH[kind] + '</span>'
      : ''
    li.innerHTML =
      bubble +
      '<button class="ck" title="标记完成" data-id="' + t.id + '"></button>' +
      (showShiftTag
        ? '<span class="sh ' + esc(shiftClassOf(shift)) + '" title="' + esc(shiftFullOf(shift)) + '">'
          + esc(shiftLabelOf(shift)) + '</span>'
        : '') +
      '<span class="t"><span class="n">' + esc(t.title) + '</span>' +
      '<span class="m">' + metaBits.join(' · ') + '</span></span>' +
      (t.overdue ? '<span class="badge">逾期</span>' : '') +
      (t.running && !t.overdue ? '<span class="badge run">执行中</span>' : '') +
      (t.starting && !t.running && !t.overdue ? '<span class="badge start">即将开始</span>' : '')
    ul.appendChild(li)
  })
  ul.querySelectorAll('.ck').forEach((b) => (b.onclick = () => toggleTask(b)))
}

// 负责人文案：优先服务端下发的 assignee_text（含工号），否则本地解析
function assigneeTextOf(t) {
  if (t.assignee_text) return String(t.assignee_text)
  if (Array.isArray(t.assignee_names) && t.assignee_names.length) return t.assignee_names.join('、')
  if (t.assignees) {
    try { const a = JSON.parse(t.assignees); if (Array.isArray(a) && a.length) return a.join('、') } catch (e) { /* 忽略 */ }
  }
  return t.assignee ? String(t.assignee) : ''
}

// 班次简称：插件只显示班次名，不显示时间段（时间段放 meta 里）
// v0.42.0：班次改多选，后端 shift 字段用英文逗号分隔（如"早班,中班"），展示统一转顿号
function shiftList(s) {
  return String(s || '').split(',').map((x) => x.trim()).filter(Boolean)
}
const SHORT_SHIFT = { '早班': '早', '中班': '中', '晚班': '晚', '夜班': '夜', '早晚': '早晚', '全员': '全', '休息': '休' }
// v0.42.1：固定宽度标签，多班次用单字连写（早中晚/早晚/早中）保证任务名对齐；完整名放 title
function shiftLabelOf(s) {
  const list = shiftList(s)
  if (list.length <= 1) return list[0] || ''
  return list.map((one) => SHORT_SHIFT[one] || one).join('')
}
function shiftFullOf(s) {
  return shiftList(s).join('、')
}
function shiftClassOf(s) {
  const list = shiftList(s)
  const map = { '早班': 's-early', '中班': 's-mid', '晚班': 's-late', '夜班': 's-night', '早晚': 's-both' }
  for (const one of list) if (map[one]) return map[one]
  return ''
}


async function toggleTask(btn) {
  const id = btn.dataset.id
  const li = btn.closest('li')
  const token = await getToken()
  if (!token) { show('login'); return }
  btn.classList.add('busy')
  try {
    const j = await api('/api/tasks/' + id + '/toggle', token, { method: 'POST' })
    // 完成即移除该项
    if (j && j.status === 'done') {
      li.style.transition = 'opacity .2s'
      li.style.opacity = '0'
      setTimeout(() => li.remove(), 180)
    } else {
      btn.classList.add('on')
    }
    // 刷新统计
    refresh(token)
    chrome.runtime.sendMessage({ type: 'REFRESH_BADGE' })
  } catch (e) {
    btn.classList.remove('busy')
    alert(e.message || '操作失败')
  }
}

async function doLogin() {
  const u = $('inp-u').value.trim()
  const p = $('inp-p').value
  const err = $('login-err')
  err.textContent = ''
  if (!u || !p) { err.textContent = '请输入账号和密码'; return }
  const btn = $('btn-login')
  btn.disabled = true; btn.textContent = '登录中…'
  try {
    const r = await fetch(WEB + '/api/auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username: u, password: p, client_type: 'extension' })
    })
    const j = await r.json()
    if (!r.ok || !j.token) throw new Error(j.error || '登录失败')
    await setToken(j.token, u)
    show('loading')
    await refresh(j.token)
  } catch (e) {
    err.textContent = e.message || '登录失败'
    btn.disabled = false; btn.textContent = '登 录'
  }
}

// 事件
$('btn-login').onclick = doLogin
$('inp-p').onkeydown = (e) => { if (e.key === 'Enter') doLogin() }
$('inp-u').onkeydown = (e) => { if (e.key === 'Enter') $('inp-p').focus() }
document.querySelectorAll('.stat').forEach((e) => { e.onclick = () => { CUR_VIEW = e.dataset.view || 'today'; renderList() } })
$('btn-refresh').onclick = () => refresh()
$('btn-open-web').onclick = () => chrome.tabs.create({ url: WEB + '/login' })
$('btn-open-today').onclick = () => chrome.tabs.create({ url: WEB + '/tasks' })
$('btn-open-sched').onclick = () => chrome.tabs.create({ url: WEB + '/schedule' })
$('btn-logout').onclick = () => clearToken(() => show('login'))
$('btn-save-base').onclick = async () => {
  let v = $('inp-base').value.trim()
  if (!v) v = DEFAULT_WEB
  if (!/^https?:\/\//i.test(v)) v = 'https://' + v
  v = v.replace(/\/+$/, '')
  await new Promise((res) => chrome.storage.local.set({ swb_base: v }, res))
  WEB = v
  $('base-err').textContent = '已保存，正在刷新…'
  await refresh()
  $('base-err').textContent = ''
}
chrome.storage.local.get(['swb_user'], (r) => { if (r.swb_user) $('inp-u').value = r.swb_user })
chrome.storage.local.get(['swb_base'], (r) => { if (r.swb_base) $('inp-base').value = r.swb_base })

// ===== 任务到点提醒设置 =====
const chkRemind = $('chk-remind')
const inpLead = $('inp-lead')
function showRemindMsg(s) {
  const el = $('remind-msg')
  el.textContent = s
  setTimeout(() => { if (el.textContent === s) el.textContent = '' }, 2500)
}
chrome.storage.local.get(['swb_remind_enabled', 'swb_lead_min'], (r) => {
  chkRemind.checked = r.swb_remind_enabled !== false
  inpLead.value = r.swb_lead_min || 5
})
chkRemind.onchange = () => {
  chrome.storage.local.set({ swb_remind_enabled: chkRemind.checked }, () =>
    showRemindMsg(chkRemind.checked ? '已开启提醒' : '已关闭提醒'))
}
inpLead.onchange = () => {
  const v = Math.max(0, Math.min(120, Number(inpLead.value) || 0))
  inpLead.value = v
  chrome.storage.local.set({ swb_lead_min: v }, () => showRemindMsg('提前 ' + v + ' 分钟提醒'))
}

loadBase().then(load)
