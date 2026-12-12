import { createSharedGallery } from './shared-gallery.js'
import { legacyWidgetStorage, acknowledgeWidgetStorage } from './widget-storage-migration.js'

// Load account preferences before choosing a workspace or opening the socket.
await PrismPreferences.ready

// Dashboard — Frontend

// ─── State ───────────────────────────────────────────────────────────────────

let ws = null
let appInitialized = false
let isStreaming = false
let activeRunStatus = 'idle'
let chatOpen = false
let currentAssistantEl = null
let currentAssistantContent = ''
const widgets = new Map()
let pendingImages = []      // {data: raw base64, name: original filename} waiting to be sent
let pendingAttachments = [] // images queued by add_attachment, injected into next assistant bubble
let pendingFiles  = [] // {name, text, path} uploaded file attachments waiting to be sent
// The workspace whose dashboard we return to. The live chat session
// (currentSessionID) follows the view: a workspace id on a dashboard, or the
// global ASSISTANT session while viewing a global app.
let lastWorkspace = PrismPreferences.getItem('active-workspace') || 'default'
let currentSessionID = lastWorkspace
let pendingRoomDraft = null
let activeRoomGroup = null

// Identity for chat avatars: the current user + their personal agent.
let ME = { uid: '', name: 'You', isAdmin: false, terminalAvailable: true }
let WIDGET_HOSTING = null
let MY_GROUPS = [] // groups the user can share widgets within (multi-user)
let AGENT_NAME = 'Agent'
// Apps disabled platform-wide by the global admin (Admin → Platform).
let DISABLED_APPS = new Set()
async function loadIdentity() {
  await Promise.allSettled([
    fetch('/api/profile').then(r => r.json()).then(p => {
      ME.uid = p.userId ?? ''; ME.name = p.displayName || p.email || 'You'
    }),
    // This only decides what the UI offers; the endpoints enforce permissions.
    fetch('/api/me').then(r => r.json()).then(identity => {
      ME.isAdmin = !!identity.isAdmin; ME.terminalAvailable = identity.terminalAvailable !== false
      WIDGET_HOSTING = identity.widgetHosting || null
    }),
    fetch('/api/agent/name', { cache: 'no-store' }).then(r => r.json()).then(d => { AGENT_NAME = d.name || 'Agent' }),
    fetch('/api/platform').then(r => r.json()).then(d => { DISABLED_APPS = new Set(d.disabledApps || []) }),
    fetch('/api/my/groups').then(r => r.json()).then(d => {
      // Members receive groupId/groupName; global admins receive id/name.
      MY_GROUPS = (d.groups || []).map(g => ({ groupId: g.groupId ?? g.id, groupName: g.groupName ?? g.name }))
    })
  ])
  refreshShareAffordances()
}

// Show the per-widget share button (and the header gallery button) only when
// the user belongs to a group — sharing is a multi-user, group-scoped feature.
function refreshShareAffordances() {
  const on = MY_GROUPS.length > 0
  document.querySelectorAll('.widget-share').forEach(b => { b.style.display = on ? '' : 'none' })
  const sb = document.getElementById('shared-btn')
  if (sb) { sb.style.display = on ? 'flex' : 'none'; sb.onclick = () => openSharedGallery() }
}
function applyDisabledApps() {
  for (const a of DISABLED_APPS) {
    const el = document.querySelector(`.rail-item[data-app="${a}"]`)
    if (el) el.style.display = 'none'
  }
  const phone = document.querySelector('.rail-item[data-app="telephony"]')
  if (phone) {
    phone.style.display = voxWorkspaceAvailable && !DISABLED_APPS.has('telephony') ? '' : 'none'
    phone.title = APP_TITLES.telephony
    phone.querySelector('.rail-label').textContent = APP_TITLES.telephony
  }
}

// Dock label for global pages: the agent's configured name (Settings → Agent),
// so what users configure is what the dock says. Refreshes async in case the
// name was just changed in Settings.
function agentDockLabel() { return '🌐 ' + AGENT_NAME }
function refreshAgentDockLabel() {
  fetch('/api/agent/name', { cache: 'no-store' }).then(r => r.json()).then(d => {
    AGENT_NAME = d.name || 'Agent'
    if (currentView.type !== 'board') setChatAgentLabel(agentDockLabel())
  }).catch(() => {})
}
function avatarInitials(name) { return (name || '?').trim().split(/\s+/).map(w => w[0] || '').slice(0, 2).join('').toUpperCase() || '?' }
// Small round avatar (initials + image overlay that self-removes on 404).
function avatarChip(scope, name, size) {
  const px = size || 24, fs = Math.round(px * 0.42)
  return `<span class="chat-avatar" style="position:relative;display:inline-flex;width:${px}px;height:${px}px;border-radius:50%;overflow:hidden;background:var(--accent);color:#fff;align-items:center;justify-content:center;font-weight:600;font-size:${fs}px;flex:0 0 auto;vertical-align:middle">${escHtml(avatarInitials(name))}<img src="/api/avatar?scope=${encodeURIComponent(scope)}" alt="" style="position:absolute;inset:0;width:100%;height:100%;object-fit:cover" onerror="this.remove()"></span>`
}
const userChip = () => ME.uid !== '' ? avatarChip('u' + ME.uid, ME.name, 22) : ''
const agentChip = () => ME.uid !== '' ? avatarChip('agent-u' + ME.uid, AGENT_NAME, 22) : ''

function updateSettingsLink() {
  const link = document.getElementById('settings-link')
  if (!link) return
  link.href = '/settings.html#profile'
  // Open Settings inside the shell (so the chat dock stays available) on a plain
  // click; let ctrl/cmd/middle-click open the full page in a new tab.
  link.onclick = (e) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button === 1) return
    e.preventDefault()
    setView({ type: 'settings' })
  }
}
function updateAdminLink() {
  const link = document.getElementById('admin-link')
  if (!link) return
  // Open the Admin console inside the shell (logo, theme, chat dock stay) on a
  // plain click, exactly like Settings; ctrl/cmd/middle-click opens the tab.
  link.onclick = (e) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button === 1) return
    e.preventDefault()
    setView({ type: 'admin' })
  }
}
let batchLoading = false
let batchLoadingTimer = null
// Window geometry/open state is persisted server-side (set_plugin_state); the
// frontend keeps no localStorage layout. Kept here only as a no-op anchor.
let notifications = []   // [{id, title, message, level, read, createdAt}]
let notifPanelOpen = false

// ─── Dashboard windows ──────────────────────────────────────────────────────
// Widgets are free-floating windows (see windows.js). Their geometry and
// open/closed state live server-side in each widget's meta.json — persisted via
// set_plugin_state — so a board looks the same across reloads and devices.

const dashboard = () => document.getElementById('dashboard')
let cascadeN = 0

// Stagger new windows so they never stack exactly on top of each other.
function nextCascade(w, h) {
  const step = 28, base = 24
  const c = dashboard()
  const maxX = Math.max(base, c.clientWidth - w - base)
  const maxY = Math.max(base, c.clientHeight - h - base)
  const x = Math.min(base + cascadeN * step, maxX)
  const y = Math.min(base + cascadeN * step, maxY)
  cascadeN = (cascadeN + 1) % 12
  return { x, y }
}

function persistState(id, patch) {
  send({ type: 'set_plugin_state', id, ...patch })
}

// ─── WebSocket ────────────────────────────────────────────────────────────────

let connectionAttempt = 0
async function connect() {
  const attempt = ++connectionAttempt
  if (!await PrismPreferences.ensureReady() || attempt !== connectionAttempt) return
  if (!approvalInitialized) {
    approvalMode = PrismPreferences.getItem('prism-approval') === 'manual' ||
      (!PrismPreferences.getItem('prism-approval') && PrismPreferences.legacyManualApproval()) ? 'manual' : 'auto'
    approvalInitialized = true
    syncApprovalSelect()
  }
  const proto = location.protocol === 'https:' ? 'wss' : 'ws'
  const socket = new WebSocket(`${proto}://${location.host}/ws?session=${encodeURIComponent(currentSessionID)}`)
  ws = socket

  ws.onopen  = () => { if (ws !== socket) return; notifyDataChanged({topic:'*',reason:'reconnected'}); closeSecretDialog(); secretRequestID = null; clearChat(); batchLoading = true; send({ type: 'approval_mode', content: approvalMode }); if (currentContext) send({ type: 'set_context', content: currentContext }); if (pendingChats.has(currentSessionID)) send({type:'chat_request_status',requestId:pendingChats.get(currentSessionID).payload.requestId}); renderChatStatus() }
  ws.onclose = () => { if (ws !== socket) return; globalThis.PrismAgentActivity?.reset('chat'); setContainerBadge('unknown'); renderChatStatus(); setTimeout(() => { if (ws === socket) connect() }, 2000) }
  ws.onerror = () => {}
  ws.onmessage = (e) => {
    if (ws !== socket) return
    try { handleServerMsg(JSON.parse(e.data)) }
    catch(err) { console.error('[ws] message error:', err) }
  }
}

function send(obj) {
  if (ws?.readyState !== WebSocket.OPEN) return false
  try { ws.send(JSON.stringify(obj)); return true } catch (_) { return false }
}

// When the agent uses a PIM tool, refresh the matching app iframe if it's open
// so changes the agent makes via chat show up without a manual reload.
const PIM_TOOL_APP = { email:'email', calendar: 'calendar', event: 'calendar', events: 'calendar', note: 'notes', notes: 'notes', task: 'tasks', tasks: 'tasks', cron: 'tasks' }
const pendingPimTools = {}
function trackPimTool(msg) {
  if(msg.tool==='email'){let args=msg.input||{};if(typeof args==='string'){try{args=JSON.parse(args)}catch(_){args={}}}if(['list','read','search','folders','rules','rule_preview'].includes(args.action))return;}
  const app = PIM_TOOL_APP[msg.tool]; if (app) pendingPimTools[msg.id] = {app, native: ['note','notes','task','tasks','calendar','event','events'].includes(msg.tool)} }
function maybeRefreshApp(msg) {
  const tracked = pendingPimTools[msg.id]
  delete pendingPimTools[msg.id]
  // Native committed writes arrive from the server for all authorized browsers.
  if (tracked?.native) return
  // Retain the legacy refresh for custom/file tools that may edit a notes vault.
  const app = tracked?.app || (currentView?.type === 'app' && currentView.name === 'notes' ? 'notes' : null)
  if (app) notifyDataChanged({topic: app, reason: 'tool_result'})
}

function notifyDataChanged(change) {
  const topic = change.topic || change.app || '*'
  const app = ['notes', 'tasks', 'calendar', 'email'].includes(topic) ? topic : undefined
  const message = {...change, type: 'data-changed', topic, app}
  if (currentView?.type === 'app' && (topic === '*' || currentView.name === app)) {
    document.getElementById('app-frame')?.contentWindow?.postMessage(message, location.origin)
  }
  document.querySelectorAll('.widget-body iframe').forEach(frame => frame.contentWindow?.postMessage(message, '*'))
}

// Only the currently displayed built-in app can answer this browser's editor RPC.
const pendingEditorRequests = new Map()
let activeEditorSource = null
function deliverEditorRequest(pending) {
  if (pending.delivered) return
  pending.delivered = true
  pending.source.postMessage({...pending.message, type:'editor-request'}, location.origin)
}
function markEditorReady(source, app) {
  const frame = document.getElementById('app-frame')
  if (frame?.contentWindow !== source || currentView?.type !== 'app' || currentView.name !== app) return
  activeEditorSource = source
  for (const pending of pendingEditorRequests.values()) {
    if (pending.source === source && pending.socket === ws) deliverEditorRequest(pending)
  }
}
function requestActiveEditor(msg) {
  const frame = document.getElementById('app-frame')
  if (currentView?.type !== 'app' || !['email','notes','tasks','calendar'].includes(currentView.name) || !frame?.contentWindow) {
    send({type:'editor_response', id:msg.id, data:{error:'Open a note, email composer, task form or calendar form in this browser first.'}})
    return
  }
  const source = frame.contentWindow, socket = ws
  // Resolve slightly before the server's deadline. If the bridge never starts,
  // the agent gets a useful error instead of the generic 30-second timeout.
  const delay = Math.max(0, msg.expires_at - Date.now() - 250)
  const timer = setTimeout(() => {
    const pending = pendingEditorRequests.get(msg.id)
    if (!pending) return
    pendingEditorRequests.delete(msg.id)
    if (pending.socket === ws) send({type:'editor_response', id:msg.id, data:{error:'The editor app did not become ready. Keep it open and read it again.'}})
  }, delay)
  const pending = {source, socket, timer, message:msg, delivered:false}
  pendingEditorRequests.set(msg.id, pending)
  if (activeEditorSource === source) deliverEditorRequest(pending)
}

// ─── Server messages ──────────────────────────────────────────────────────────

function handleServerMsg(msg, replaying = false) {
  if (!replaying && msg.type !== 'run_replay') globalThis.PrismAgentActivity?.handle(msg)
  switch (msg.type) {
    case 'chat_receipt': receiveChatReceipt(msg); break
    case 'conversation_event': receiveConversationEvent(msg); break
    case 'history_error': historyLoading = false; renderHistoryButton(); appendError(msg.content); break
    case 'run_replay':
      clearChat()
      activeRunStatus = msg.status
      globalThis.PrismAgentActivity?.replay(msg.status, msg.events || [])
      handleServerMsg(msg.history, true)
      for (const event of msg.events || []) handleServerMsg(event, true)
      setStreaming(['running','waiting_for_input','waiting_for_approval'].includes(msg.status))
      renderChatStatus()
      break
    case 'run_user': appendUserMessage(msg.content, msg.images); break
    case 'run_status':
      activeRunStatus = msg.status
      if (!['running','waiting_for_input','waiting_for_approval'].includes(msg.status)) finalizeStream()
      loadSessions()
      setStreaming(['running','waiting_for_input','waiting_for_approval'].includes(msg.status))
      renderChatStatus()
      if (msg.status === 'interrupted') appendError('The server stopped during this task. Review the saved results, then choose Resume or send a follow-up. An action without a saved result may already have taken place.')
      if (msg.status === 'failed') appendError('The task failed. Review the error above before continuing.')
      if (msg.status === 'timed_out') appendError('The task reached its time limit. Review the results before continuing.')
      break
    case 'data_changed': notifyDataChanged(msg); break
    case 'editor_request': requestActiveEditor(msg); break
    case 'stream':          appendStream(msg.content); break
    case 'stream_end':      finalizeStream(); break
    case 'attachment':      pendingAttachments.push(msg); break
    case 'tool_use':        appendToolUse(msg); trackPimTool(msg); break
    case 'tool_result':     appendToolResult(msg); maybeRefreshApp(msg); break
    case 'progress':        appendProgress(msg.content); break
    case 'plugin_load':
      addWidget(msg)
      clearTimeout(batchLoadingTimer)
      batchLoadingTimer = setTimeout(() => { batchLoading = false; refreshBoardContext() }, 0)
      break
    case 'plugin_unload':   removeWidget(msg.id); refreshBoardContext(); break
    case 'container_status':
      setContainerBadge(msg.status)
      if (msg.model) setCurrentModel(msg.model)
      if (msg.sessionID) { currentSessionID = msg.sessionID; loadSessions() }
      break
    case 'model_set':       setCurrentModel(msg.model); break
    case 'chat_reset':             window.PrismChatContext?.forget(currentSessionID); clearChat(); break
    case 'chat_history':           receiveChatHistory(msg); break
    case 'notification':           receiveNotification(msg); break
    case 'notifications_history':  loadNotificationsHistory(msg.notifications); break
    case 'notifications_read':     markNotificationsReadLocal(); break
    case 'notification_deleted':   removeNotificationLocal(msg.id); break
    case 'error':
      if (pendingChats.has(currentSessionID)) { pendingChats.get(currentSessionID).uncertain = true; renderChatStatus() }
      appendError(msg.content); break
    case 'tools_list':
    case 'tools_updated':
    case 'mcp_updated':
      break
    case 'secret_request': showSecretDialog(msg.name, msg.description, msg.id); break
    case 'approval_request': appendApprovalRequest(msg); break
    case 'open_file':    break  // handled via file_content callback
    case 'file_content': openEditor(msg.path, msg.content); break
    case 'saved':       editorOnSaved(msg.path); break
    case 'file_tree': case 'file_changed': break
  }
}

// ─── Dashboard ────────────────────────────────────────────────────────────────

const WIDGET_SANDBOX = 'allow-scripts allow-same-origin allow-forms allow-popups allow-downloads allow-modals allow-popups-to-escape-sandbox'

function widgetFrameURL() {
  if (!WIDGET_HOSTING?.frameURL || !WIDGET_HOSTING?.grantURL) return null
  try {
    const url = new URL(WIDGET_HOSTING.frameURL, location.href)
    const grant = new URL(WIDGET_HOSTING.grantURL, location.href)
    if (!['http:', 'https:'].includes(url.protocol) || url.origin === location.origin || grant.origin !== location.origin) return null
    url.searchParams.set('parent', location.origin)
    const vars = window.PrismTheme.currentVars()
    for (const [parameter, token] of Object.entries({bg:'--bg1',fg:'--text',muted:'--text2',accent:'--accent',border:'--border',scheme:'color-scheme'})) url.searchParams.set(parameter, vars[token])
    return url
  } catch (_) { return null }
}

function widgetForMessage(event) {
  return [...widgets.values()].find(rec => rec.widgetOrigin === event.origin &&
    rec.el?.querySelector('.widget-body iframe')?.contentWindow === event.source)
}

function revealThemedWidget(rec, source, origin, stamp) {
  if (!rec.contentReady) return
  const vars = window.PrismTheme.currentVars()
  const expected = ['--bg1','--text','--text2','--accent','--border','color-scheme'].map(key => vars[key]).join('|')
  if (stamp !== expected) {
    source.postMessage({type:'prism-theme',vars}, origin)
    return
  }
  const frame = rec.el?.querySelector('.widget-body iframe')
  if (frame?.contentWindow === source) {
    clearTimeout(rec.loadingTimer)
    rec.loadingEl?.remove()
    rec.loadingEl = null
    frame.style.visibility = ''
  }
}

function widgetLoadingError(rec) {
  clearTimeout(rec.loadingTimer)
  const loader = rec.loadingEl
  if (!loader) return
  loader.dataset.state = 'error'
  loader.setAttribute('aria-busy', 'false')
  loader.querySelector('.widget-loader-status').textContent = 'The widget could not be opened. Reload the page to try again.'
}

function authorizeWidget(rec, source, origin, render) {
  if (rec.authorizing === source) return
  rec.authorizing = source
  fetch(WIDGET_HOSTING.grantURL, {
    method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({session: rec.sessionID})
  }).then(async response => {
    if (!response.ok) throw new Error('Widget access unavailable')
    return response.json()
  }).then(grant => {
    if (typeof grant.token !== 'string' || widgets.get(rec.id) !== rec ||
        rec.el?.querySelector('.widget-body iframe')?.contentWindow !== source || rec.widgetOrigin !== origin) return
    if (render) {
      rec.storageMigration = legacyWidgetStorage(rec.content, origin)
      source.postMessage({type:'prism-widget-render', grant:grant.token,
        html:window.PrismTheme.composeWidgetDoc(rec.content, rec.sessionID), storage:rec.storageMigration}, origin)
    } else source.postMessage({type:'prism-widget-authorize', grant:grant.token}, origin)
    rec.authorizedAt = Date.now()
  }).catch(() => {
    if (widgets.get(rec.id) === rec && rec.el?.querySelector('.widget-body iframe')?.contentWindow === source && rec.widgetOrigin === origin) {
      if (render) widgetLoadingError(rec)
      if (render) source.postMessage({type:'prism-widget-error'}, origin)
      showToast({title:'Widget',message:'Unable to open the widget. Reload the page to retry.',level:'error'})
    }
  }).finally(() => { if (rec.authorizing === source) rec.authorizing = null })
}

function refreshWidgetAuthorization() {
  for (const rec of widgets.values()) {
    const source = rec.el?.querySelector('.widget-body iframe')?.contentWindow
    if (source && rec.authorizedAt && Date.now() - rec.authorizedAt >= 60 * 60 * 1000) authorizeWidget(rec, source, rec.widgetOrigin, false)
  }
}
setInterval(refreshWidgetAuthorization, 60 * 60 * 1000)
document.addEventListener('visibilitychange', () => { if (!document.hidden) refreshWidgetAuthorization() })
window.addEventListener('focus', refreshWidgetAuthorization)

// addWidget handles a plugin_load: create (or update) the widget record from
// its persisted meta, then mount it as a window if it is open. `meta` carries
// id, title, content, cols, height, locked, open and the saved x/y/w/h.
function addWidget(meta) {
  const id = meta.id
  const prev = widgets.get(id)

  const cols = Math.max(1, Math.min(3, meta.cols || 1))
  const defW = cols === 1 ? 340 : cols === 2 ? 500 : 700
  const defH = (meta.height > 0 ? meta.height : 260) + 26  // + header/border

  // Open/closed and geometry: explicit meta wins, else keep the previous
  // instance's, else fall back to defaults / cascade.
  const open = (meta.open === undefined) ? (prev ? prev.open : true) : (meta.open !== false)
  let w = +meta.w || prev?.w || defW
  let h = +meta.h || prev?.h || defH
  // x/y: unlike w/h, 0 is a legitimate saved position (dragged to the exact
  // left/top edge) — `||` would treat it as falsy and wrongly fall through to
  // the cascade below every reload. Only a genuinely absent value (this
  // plugin_load carries no geometry at all — a fresh agent add/update, see
  // handlers_tools.go's onPluginAdd) should count as "never positioned".
  const isSet = (v) => v !== undefined && v !== null
  let x = isSet(meta.x) ? +meta.x : (isSet(prev?.x) ? prev.x : undefined)
  let y = isSet(meta.y) ? +meta.y : (isSet(prev?.y) ? prev.y : undefined)
  if (x === undefined || y === undefined) { const c = nextCascade(w, h); x = c.x; y = c.y }

  const rec = {
    id, title: meta.title || id, content: meta.content || '',
    sessionID: currentSessionID,
    cols, height: meta.height || 280, locked: !!meta.locked,
    open, x, y, w, h, el: null, win: null,
  }
  // Reconnecting replays persisted widgets. Keep an identical running app;
  // agent updates omit `open` and still explicitly replace its document.
  const metadata = ['title','content','sessionID','cols','height','locked','open','x','y','w','h']
  if (meta.open !== undefined && prev && prev.loadingEl?.dataset.state !== 'error' && metadata.every(key => prev[key] === rec[key]) &&
      (open ? prev.el?.isConnected : !prev.el)) return
  clearTimeout(prev?.loadingTimer)
  if (prev?.win) prev.win.destroy()
  if (prev?.el) prev.el.remove()
  widgets.set(id, rec)
  if (open) mountWindow(rec)
  renderDock()
  updateEmptyState()

  // A plugin_load with no open/geometry comes from a fresh agent add/update
  // (the server callback). Persist the chosen window placement so it survives a
  // reload. Server-driven restores always carry `open`, so they never re-save.
  if (meta.open === undefined && open) {
    persistState(id, { open: true, x: rec.x, y: rec.y, w: rec.w, h: rec.h })
  }
}

// mountWindow builds the window DOM and wires drag/resize for an open widget.
function mountWindow(rec) {
  const el = document.createElement('div')
  el.className = 'widget-window'
  el.id = 'widget-' + rec.id
  el.style.left = rec.x + 'px'
  el.style.top = rec.y + 'px'
  el.style.width = rec.w + 'px'
  el.style.height = rec.h + 'px'

  const card = document.createElement('div')
  card.className = 'widget-card'

  const hdr = document.createElement('div')
  hdr.className = 'widget-header'

  const titleEl = document.createElement('span')
  titleEl.className = 'widget-title'
  titleEl.textContent = rec.title

  const shareBtn = document.createElement('button')
  shareBtn.className = 'widget-min widget-share'
  shareBtn.textContent = '⤴'
  shareBtn.title = 'Share this widget with a group'
  shareBtn.style.display = MY_GROUPS.length ? '' : 'none'
  shareBtn.addEventListener('click', (e) => { e.stopPropagation(); shareWidget(rec.id, rec.title) })

  const minBtn = document.createElement('button')
  minBtn.className = 'widget-min'
  minBtn.textContent = '–'
  minBtn.title = 'Minimize (keep in dock)'
  minBtn.addEventListener('click', () => minimizeWidget(rec.id))

  hdr.append(titleEl, shareBtn, minBtn)

  const body = document.createElement('div')
  body.className = 'widget-body'
  rec.contentReady = false
  rec.authorizedAt = 0
  const loader = document.createElement('div')
  loader.className = 'widget-loader'
  loader.setAttribute('aria-busy', 'true')
  loader.innerHTML = '<svg class="widget-loader-mark" viewBox="-2 -1 48 25" aria-hidden="true">' +
    '<path d="M22 1 9 21h26Z"/><path class="widget-loader-ray" d="m28.5 11 15.5-6" opacity=".45"/>' +
    '<path class="widget-loader-ray" d="M28.5 11H44" opacity=".7"/><path class="widget-loader-ray" d="m28.5 11 15.5 6" opacity=".45"/>' +
    '<path class="widget-loader-beam" d="M0 11h15.5"/></svg>' +
    '<p class="widget-loader-status" role="status" aria-live="polite">Opening widget…</p>'
  rec.loadingEl = loader
  body.appendChild(loader)

  const frameURL = widgetFrameURL()
  if (frameURL) {
    const iframe = document.createElement('iframe')
    iframe.style.visibility = 'hidden'
    rec.widgetOrigin = frameURL.origin
    iframe.src = frameURL.href
    iframe.referrerPolicy = 'no-referrer'
    // These browser APIs previously inherited the dashboard's same-origin
    // policy. Keep them available on the content origin, with the browser's
    // ordinary permission prompts and the installation's response policy.
    const browserFeatures = ['autoplay', 'camera', 'microphone', 'geolocation', 'fullscreen',
      'clipboard-read', 'clipboard-write', 'display-capture', 'encrypted-media', 'picture-in-picture',
      'screen-wake-lock', 'accelerometer', 'gyroscope', 'magnetometer', 'midi', 'usb', 'serial', 'hid', 'gamepad']
    const supported = document.featurePolicy?.features()
    iframe.allow = browserFeatures.filter(feature => !supported || supported.includes(feature)).map(feature => feature + " 'src'").join('; ')
    iframe.setAttribute('sandbox', WIDGET_SANDBOX)
    body.appendChild(iframe)
  } else {
    widgetLoadingError(rec)
  }

  card.append(hdr, body)
  el.appendChild(card)
  dashboard().appendChild(el)

  rec.el = el
  if (frameURL) rec.loadingTimer = setTimeout(() => {
    if (widgets.get(rec.id) === rec && rec.el === el) widgetLoadingError(rec)
  }, 15000)
  rec.win = window.PrismWindows.makeWindow(el, {
    handle: hdr,
    container: dashboard(),
    onChange: (g) => {
      rec.x = g.x; rec.y = g.y; rec.w = g.w; rec.h = g.h
      persistState(rec.id, g)
    },
  })
}

// Minimize: hide the window but keep the widget (file stays on disk).
function minimizeWidget(id) {
  const rec = widgets.get(id)
  if (!rec) return
  clearTimeout(rec.loadingTimer)
  if (rec.win) { rec.win.destroy(); rec.win = null }
  if (rec.el) { rec.el.remove(); rec.el = null }
  rec.open = false
  persistState(id, { open: false })
  renderDock()
  updateEmptyState()
}

// Restore a minimized widget back into an open window.
function restoreWidget(id) {
  const rec = widgets.get(id)
  if (!rec || rec.open) return
  rec.open = true
  // Same 0-vs-unset trap as addWidget: rec.x/y are already resolved numbers
  // by this point (never undefined), so this only re-cascades a widget that
  // genuinely has no position yet — a minimized widget parked at the exact
  // left/top edge (0,0) must stay there on restore, not jump away.
  if (rec.x === undefined || rec.y === undefined) { const c = nextCascade(rec.w, rec.h); rec.x = c.x; rec.y = c.y }
  mountWindow(rec)
  persistState(id, { open: true, x: rec.x, y: rec.y, w: rec.w, h: rec.h })
  renderDock()
  updateEmptyState()
}

// Permanently delete a widget (removes the files server-side, after confirm).
async function deleteWidget(id) {
  const rec = widgets.get(id)
  if (rec?.locked) { showToast({ title: 'Widget locked', message: 'Unlock it before deleting.', level: 'warning' }); return }
  const title = rec?.title || id
  const session = currentSessionID
  try {
    const preview = await PrismResources.request(session, null, { widget: id })
    const ids = await PrismResources.confirm(`Delete “${title}”`, preview)
    if (ids === null) return
    const result = await PrismResources.request(session, { action: 'cleanup', widget: id, ids, dry_run: false })
    if ((result.removed || []).includes(`widget:${session}/${id}`)) {
      if (currentSessionID === session) { removeWidget(id); refreshBoardContext() }
      showToast({ title: 'Widget deleted', message: PrismResources.summary(result), level: 'info' })
    } else showToast({ title: 'Widget retained', message: 'It is locked or still in use. Refresh the resource inventory.', level: 'warning' })
  } catch (error) { showToast({ title: 'Deletion failed', message: error.message, level: 'error' }) }

}

// removeWidget handles a plugin_unload (server confirmed the widget is gone).
function removeWidget(id) {
  const rec = widgets.get(id)
  clearTimeout(rec?.loadingTimer)
  if (rec?.win) rec.win.destroy()
  if (rec?.el) rec.el.remove()
  widgets.delete(id)
  renderDock()
  updateEmptyState()
}

// ─── Widget dock ────────────────────────────────────────────────────────────
// A taskbar of every widget on the board: open ones are highlighted, minimized
// ones dimmed. Click toggles minimize/restore; the trash button deletes for good.
function renderDock() {
  const dock = document.getElementById('widget-dock')
  if (!dock) return
  dock.innerHTML = ''
  if (widgets.size === 0) { dock.style.display = 'none'; return }
  dock.style.display = 'flex'

  for (const rec of widgets.values()) {
    const chip = document.createElement('div')
    chip.className = 'dock-chip' + (rec.open ? ' open' : '')

    const btn = document.createElement('button')
    btn.className = 'dock-chip-label'
    btn.title = rec.open ? 'Minimize' : 'Reopen'
    btn.textContent = rec.title
    btn.addEventListener('click', () => rec.open ? minimizeWidget(rec.id) : restoreWidget(rec.id))

    const del = document.createElement('button')
    del.className = 'dock-chip-del'
    del.textContent = '🗑'
    del.title = 'Delete permanently'
    del.addEventListener('click', (e) => { e.stopPropagation(); deleteWidget(rec.id) })

    chip.append(btn, del)
    dock.appendChild(chip)
  }

  // Tidy-up control (only worthwhile with 2+ open windows).
  if ([...widgets.values()].filter(r => r.open).length >= 2) {
    const tidy = document.createElement('button')
    tidy.className = 'dock-tidy'
    tidy.textContent = '▦ Tidy up'
    tidy.title = 'Arrange the open windows into a uniform grid'
    tidy.addEventListener('click', tidyWindows)
    dock.appendChild(tidy)
  }
}

// Arrange all open windows of the current workspace into a uniform, aligned grid.
function tidyWindows() {
  if (currentView.type !== 'board') return
  const cont = dashboard()
  const open = [...widgets.values()].filter(r => r.el && r.open && r.el.offsetParent !== null)
  const n = open.length
  if (!n) return
  const gap = 12, pad = 12
  const W = cont.clientWidth, H = cont.clientHeight
  let cols = Math.min(Math.max(Math.round(Math.sqrt(n * (W / Math.max(H, 1)))), 1), n)
  const rows = Math.ceil(n / cols)
  const cellW = Math.max(200, Math.floor((W - pad * 2 - gap * (cols - 1)) / cols))
  const cellH = Math.max(120, Math.floor((H - pad * 2 - gap * (rows - 1)) / rows))
  open.sort((a, b) => (a.y - b.y) || (a.x - b.x)) // keep current reading order
  open.forEach((r, i) => {
    const col = i % cols, row = Math.floor(i / cols)
    const g = { x: pad + col * (cellW + gap), y: pad + row * (cellH + gap), w: cellW, h: cellH }
    r.el.style.left = g.x + 'px'; r.el.style.top = g.y + 'px'
    r.el.style.width = g.w + 'px'; r.el.style.height = g.h + 'px'
    r.x = g.x; r.y = g.y; r.w = g.w; r.h = g.h
    persistState(r.id, g)
  })
}
window.tidyWindows = tidyWindows

function updateEmptyState() {
  const anyOpen = [...widgets.values()].some(w => w.open)
  document.getElementById('empty-state').style.display = anyOpen ? 'none' : 'flex'
}

// ─── Chat drawer ──────────────────────────────────────────────────────────────

window.toggleChat = function() {
  chatOpen = !chatOpen
  if (appInitialized) globalThis.PrismAgentActivity?.select(currentView?.type === 'app' && currentView.name === 'room' && !chatOpen ? 'room' : 'chat')
  document.getElementById('chat-drawer').classList.toggle('open', chatOpen)
  document.getElementById('chat-fab').classList.toggle('active', chatOpen)
  if (chatOpen) {
    // Start at the newest messages — restoreChatHistory may have scrolled while
    // the drawer was still hidden, so re-scroll once it's laid out.
    requestAnimationFrame(scrollChat)
    setTimeout(() => document.getElementById('chat-input').focus(), 50)
  }
}

// Layout preference: open the chat on load if the user chose so (Settings → Appearance).
if (PrismPreferences.getItem('prism-chat-default') === 'open') toggleChat()

// ─── Context-aware chat ─────────────────────────────────────────────────────────
// Tells the agent what the user is currently looking at (workspace, app, the
// open email/note…) so "summarize this" / "reply to it" resolve on their own.
let currentContext = ''
function setContext(text) {
  currentContext = text || ''
  const bar = document.getElementById('chat-context-bar')
  if (bar) {
    bar.textContent = currentContext
    bar.style.display = currentContext ? '' : 'none'
  }
  send({ type: 'set_context', content: currentContext })
}

// Context-aware suggestion chips above the chat input. Apps emit their own via
// postMessage({type:'suggest', items:[{label, prompt, send}]}); clicking a chip
// pre-fills the chat (and sends it when send:true) so cross-app actions are
// discoverable without dedicated buttons.
let viewSuggestions = []
function setSuggestions(items) {
  viewSuggestions = Array.isArray(items) ? items : []
  renderSuggestions()
}
function renderSuggestions() {
  const host = document.getElementById('chat-suggestions')
  if (!host) return
  host.innerHTML = ''
  if (!viewSuggestions.length) { host.style.display = 'none'; return }
  host.style.display = 'flex'
  for (const s of viewSuggestions) {
    const b = document.createElement('button')
    b.className = 'suggest-chip'
    b.textContent = s.label
    b.onclick = () => {
      const input = document.getElementById('chat-input')
      input.value = s.prompt
      if (!chatOpen) toggleChat()
      autoResizeTextarea(input)
      if (s.send) sendChat()
      else input.focus()
    }
    host.appendChild(b)
  }
}

document.querySelectorAll('.empty-examples span').forEach(el => {
  el.addEventListener('click', () => {
    document.getElementById('chat-input').value = el.dataset.prompt
    if (!chatOpen) toggleChat()
    document.getElementById('chat-input').focus()
  })
})

// ─── Chat UI ─────────────────────────────────────────────────────────────────

const conversationEventIDs = new Set()
const pendingChats = new Map()
const chatDrafts = new Map()
let historyBefore = 0, historyLoading = false

function renderChatStatus() {
  const el = document.getElementById('chat-delivery-status')
  if (!el) return
  const pending = pendingChats.get(currentSessionID)
  const connected = ws?.readyState === WebSocket.OPEN
  const labels = {running:'Working…',waiting_for_input:'Waiting for your input',waiting_for_approval:'Waiting for approval',completed:'Completed',stopped:'Stopped',failed:'Failed',interrupted:'Interrupted',timed_out:'Time limit reached'}
  el.textContent = !connected ? 'Reconnecting…' : pending ? (pending.uncertain ? 'Receipt unconfirmed. Retry send to check the request again.' : 'Waiting for server receipt…') : (labels[activeRunStatus] || '')
  if (pending?.uncertain && connected) {
    const retry = document.createElement('button'); retry.className = 'btn'; retry.textContent = 'Retry send'
    retry.onclick = () => { if (send(pending.payload)) { pending.uncertain = false; renderChatStatus() } }
    el.append(' ', retry)
  }
  if (activeRunStatus === 'interrupted' && connected && !pending && !isStreaming) {
    const resume = document.createElement('button'); resume.className = 'btn'; resume.textContent = 'Resume'
    resume.title = 'Continue from the saved conversation'
    resume.onclick = resumeInterruptedChat
    el.append(' ', resume)
  }
  const input = document.getElementById('chat-input')
  if (input) input.readOnly = !!pending && !pending.widget && !pending.preserveDraft
}

function resumeInterruptedChat() {
  if (activeRunStatus !== 'interrupted' || isStreaming || pendingChats.has(currentSessionID)) return
  sendChat({continuation: true, text: 'Continue.'})
}

function replyToWidgetChat(widget, status, error) {
  if (!widget) return
  if (widget.id) {
    try { widget.source.postMessage({type:'prism-chat-response',id:widget.id,status,error},widget.origin) } catch (_) {}
  } else if (error) showToast({title:'Widget message',message:error,level:'warning'})
}

function receiveConversationEvent(msg) {
  if (msg.session !== currentSessionID || msg.role !== 'assistant' || typeof msg.content !== 'string' || !/^\d+$/.test(String(msg.id))) return
  const id=String(msg.id),host=document.getElementById('chat-messages')
  if(conversationEventIDs.has(id)||[...host.querySelectorAll('[data-conversation-id]')].some(node=>node.dataset.conversationId===id))return
  conversationEventIDs.add(id)
  const wasAtBottom=chatWasAtBottom(),message=document.createElement('div')
  message.className='chat-msg assistant';message.dataset.conversationId=id
  const time=msg.createdAt?fmtTime(new Date(msg.createdAt)):fmtTime(new Date())
  message.innerHTML='<div class="chat-msg-role">'+agentChip()+' '+escHtml(AGENT_NAME)+' <span class="chat-msg-time">'+escHtml(time)+'</span></div><div class="chat-msg-content">'+renderMarkdown(msg.content)+'</div>'
  host.append(message);prepareChatImages(message)
  if(wasAtBottom)scrollChat(true)
}

function receiveChatReceipt(msg) {
  const pending = pendingChats.get(currentSessionID)
  if (!pending || pending.payload.requestId !== msg.requestId) return
  if (['unknown','unavailable'].includes(msg.status)) {
    pending.uncertain = true
    replyToWidgetChat(pending.widget, 'unconfirmed', 'Message acceptance could not be confirmed. Check the chat before sending again.')
    renderChatStatus(); return
  }
  if (['invalid','conflict','rejected'].includes(msg.status)) {
    pendingChats.delete(currentSessionID)
    replyToWidgetChat(pending.widget, 'rejected', 'The server did not accept the message.')
    renderChatStatus(); appendError(pending.widget ? 'The widget message was not accepted.' : 'The message was not accepted. Your draft has been kept.'); return
  }
  pendingChats.delete(currentSessionID)
  replyToWidgetChat(pending.widget, 'accepted')
  if (!msg.replayed) appendUserMessage(pending.payload.content, pending.payload.images, pending.payload.files)
  const input = document.getElementById('chat-input')
  if (!pending.widget && !pending.preserveDraft && input.value.trim() === pending.payload.content) input.value = ''
  autoResizeTextarea(input)
  // A previously started upload may have finished while waiting for the receipt.
  // Clear only the attachments actually included in the accepted request.
  pendingImages = pendingImages.filter(image=>!pending.images.includes(image))
  pendingFiles = pendingFiles.filter(file=>!pending.files.includes(file))
  renderPreviews(); renderChatStatus()
}

function renderHistoryButton() {
  const button = document.getElementById('chat-history-more')
  if (button) { button.hidden = !historyBefore; button.disabled = historyLoading; button.textContent = historyLoading ? 'Loading…' : 'Load older messages' }
}
function loadOlderChat() {
  if (!historyBefore || historyLoading) return
  historyLoading = send({type:'chat_history_page',before:historyBefore}); renderHistoryButton()
}
window.loadOlderChat = loadOlderChat

function receiveChatHistory(msg) {
  const host = document.getElementById('chat-messages')
  const oldHeight = host.scrollHeight, oldTop = host.scrollTop
  const existing = msg.prepend ? Array.from(host.childNodes) : []
  if (msg.prepend) host.replaceChildren()
  const streaming = isStreaming
  restoreChatHistory(msg.messages)
  if (msg.prepend) {
    host.append(...existing)
    // An attachment result and the following answer may straddle a page.
    for (const tool of host.querySelectorAll('.chat-msg.tool')) {
      let next = tool.nextElementSibling
      while (next && !next.classList.contains('user')) {
        if (next.classList.contains('assistant')) { for (const card of tool.querySelectorAll('.chat-response-attachments')) next.append(card); break }
        next = next.nextElementSibling
      }
    }
    host.scrollTop = oldTop + host.scrollHeight - oldHeight
    setStreaming(streaming)
  }
  historyBefore = msg.hasMore ? msg.before : 0; historyLoading = false; renderHistoryButton()
}

function sendChat(widgetRequest) {
  if (!PrismPreferences.isReady()) {
    if (widgetRequest?.widget) replyToWidgetChat(widgetRequest.widget, 'rejected', 'Account preferences are unavailable. Reload them before sending a message.')
    PrismPreferences.ensureReady().then(ready => { if (ready && !ws) connect() })
    return
  }
  // Widget and continuation messages preserve the user's separate draft.
  const widget = widgetRequest?.widget
  const preserveDraft = !!widget || widgetRequest?.continuation === true
  const input = document.getElementById('chat-input')
  const text = preserveDraft ? widgetRequest.text.trim() : input.value.trim()
  if (isStreaming || pendingChats.has(currentSessionID)) {
    if (widget) replyToWidgetChat(widget, 'rejected', 'The agent is busy. Wait for the current message to finish before sending again.')
    return
  }
  if (!text && (preserveDraft || (!pendingImages.length && !pendingFiles.length))) {
    if (widget) replyToWidgetChat(widget, 'rejected', 'Enter a message first.')
    return
  }

  const selectedImages = preserveDraft ? [] : pendingImages.slice()
  const selectedFiles = preserveDraft ? [] : pendingFiles.slice()
  const images = selectedImages.map(image => image.data)
  const imageNames = selectedImages.map(image => image.name)
  const requestId = crypto.randomUUID?.() || Array.from(crypto.getRandomValues(new Uint8Array(16)), n=>n.toString(16).padStart(2,'0')).join('')
  const request = { type: 'chat', requestId, content: text, images: images.length ? images : undefined, imageNames: images.length ? imageNames : undefined, files: selectedFiles.length ? selectedFiles : undefined, disabledTools: getDisabledTools() }
  if (!send(request)) {
    if (widget) replyToWidgetChat(widget, 'rejected', 'Connection unavailable. The message was not sent.')
    else showToast({ title: 'Connection unavailable', message: 'Your message and attachments have been kept. Retry when the connection is restored.', level: 'warning' })
    return
  }

  pendingChats.set(currentSessionID, {payload:request,images:selectedImages,files:selectedFiles,widget,preserveDraft})
  renderChatStatus()
}

window.sendChat = sendChat

window.handleChatKey = function(e) {
  // Ctrl/⌘+Enter belongs to the terminal toggle, not to sending the message.
  if (e.key === 'Enter' && !e.shiftKey && !e.ctrlKey && !e.metaKey) {
    e.preventDefault()
    sendChat()
  }
  setTimeout(() => autoResizeTextarea(e.target), 0)
}

window.resetChat = async function() {
  const session = currentSessionID, socket = ws
  if (!await prismConfirm({
    title: 'Clear this conversation?',
    message: 'Messages and the conversation summary in this workspace will be permanently deleted. Saved memories, skills, widgets and files will be kept.',
    confirmText: 'Clear chat', danger: true,
  })) return
  // A confirmation opened in another workspace must never clear the new one.
  if (currentSessionID !== session || ws !== socket) return
  send({ type: 'reset_chat' })
  pendingImages = []; pendingFiles = []; pendingAttachments = []; renderPreviews()
}

window.cancelChat = function() {
  send({ type: 'cancel' })
  setStreaming(false)
  finalizeStream()
}

function autoResizeTextarea(el) {
  el.style.height = 'auto'
  el.style.height = Math.min(el.scrollHeight, 180) + 'px'
}

function setStreaming(v) {
  // A text segment can end while tools (or subagents) are still working.
  // Only the server task status ends a background task.
  v = v || ['running','waiting_for_input','waiting_for_approval'].includes(activeRunStatus)
  isStreaming = v
  const btn = document.getElementById('send-btn')
  if (v) {
    btn.classList.add('loading')
    btn.innerHTML = '◼'
    btn.onclick = cancelChat
  } else {
    btn.classList.remove('loading')
    btn.innerHTML = '<svg width="15" height="15" viewBox="0 0 16 16" fill="none"><path d="M1 8L15 1L8 15L7 9L1 8Z" fill="currentColor"/></svg>'
    btn.onclick = sendChat
  }
}

function fmtTime(date) {
  return date.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
}

function appendUserMessage(text, images, files) {
  const msgs = document.getElementById('chat-messages')
  const div = document.createElement('div')
  div.className = 'chat-msg user'
  let imagesHtml = ''
  if (images && images.length > 0) {
    imagesHtml = '<div class="chat-msg-images">' +
      images.map(b64 => `<img src="data:image/png;base64,${b64}" alt="image">`).join('') +
      '</div>'
  }
  let filesHtml = ''
  if (files && files.length > 0) {
    filesHtml = '<div class="chat-msg-files">' +
      files.map(f => `<span class="chat-msg-file-chip" title="${escHtml(f.name)}">📄 ${escHtml(f.name)}</span>`).join('') +
      '</div>'
  }
  const timeStr = fmtTime(new Date())
  div.innerHTML = `<div class="chat-msg-role">${userChip()} You <span class="chat-msg-time">${timeStr}</span></div>${imagesHtml}${filesHtml}<div class="chat-msg-content">${escHtml(window.PrismSmileys?.text(text) ?? text)}</div>`
  msgs.appendChild(div)
  prepareChatImages(div)
  scrollChat(true) // the user just sent this — always jump to it
}

function appendStream(content) {
  const wasAtBottom = chatWasAtBottom()
  if (!currentAssistantEl) {
    const msgs = document.getElementById('chat-messages')
    const div = document.createElement('div')
    div.className = 'chat-msg assistant'
    const timeStr = fmtTime(new Date())
    div.innerHTML = `<div class="chat-msg-role">${agentChip()} ${escHtml(AGENT_NAME)} <span class="chat-msg-time">${timeStr}</span></div><div class="chat-msg-content cursor"></div>`
    msgs.appendChild(div)
    currentAssistantEl = div.querySelector('.chat-msg-content')
    currentAssistantContent = ''
  }
  currentAssistantContent += content
  currentAssistantEl.innerHTML = renderMarkdown(currentAssistantContent)
  prepareChatImages(currentAssistantEl)
  currentAssistantEl.classList.add('cursor')
  if (wasAtBottom) scrollChat(true)
}

function showChatImagePreview(image) {
  const dialog = document.createElement('dialog')
  dialog.className = 'chat-image-preview'
  dialog.setAttribute('aria-label', image.alt || 'Image preview')
  const close = document.createElement('button')
  close.type = 'button'
  close.className = 'chat-image-preview-close'
  close.textContent = '×'
  close.setAttribute('aria-label', navigator.language?.startsWith('fr') ? 'Fermer' : 'Close')
  close.onclick = () => dialog.close()
  const preview = document.createElement('img')
  preview.src = image.currentSrc || image.src
  preview.alt = image.alt
  dialog.append(close, preview)
  dialog.addEventListener('click', event => {
    if (event.target === dialog) dialog.close()
  })
  // Let the native dialog handle Escape without also closing the chat dock.
  dialog.addEventListener('keydown', event => {
    if (event.key === 'Escape') event.stopPropagation()
  })
  dialog.addEventListener('close', () => {
    dialog.remove()
    if (image.isConnected) image.focus()
  }, { once: true })
  document.body.appendChild(dialog)
  dialog.showModal()
}

function prepareChatImages(container) {
  for (const image of container.querySelectorAll('.chat-msg-images img, .tool-block-images img, .chat-msg-content img')) {
    image.tabIndex = 0
    image.setAttribute('role', 'button')
    image.setAttribute('aria-label', (navigator.language?.startsWith('fr') ? 'Agrandir' : 'Enlarge') + ' ' + (image.alt || 'image'))
    image.onclick = event => {
      event.preventDefault()
      showChatImagePreview(image)
    }
    image.onkeydown = event => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault()
        image.click()
      }
    }
  }
}

function appendResponseAttachment(parent, attachment) {
  const box = document.createElement('div')
  box.className = 'tool-block-images chat-response-attachments'
  for (const b64 of attachment.images || []) {
    const image = document.createElement('img')
    image.src = 'data:image/jpeg;base64,' + b64
    image.alt = attachment.title || 'attachment'
    box.appendChild(image)
  }
  if (attachment.path && attachment.path.startsWith('/api/chat/attachment?')) {
    const name = attachment.title || 'attachment'
    const downloadLabel = navigator.language?.startsWith('fr') ? 'Télécharger' : 'Download'
    const extension = name.match(/\.([a-z0-9]{1,10})$/i)?.[1].toUpperCase()
    if (!attachment.images?.length && /^(JPE?G|PNG|GIF|WEBP)$/.test(extension || '')) {
      const image = document.createElement('img')
      image.src = attachment.path + '&preview=1'
      image.alt = name
      image.loading = 'lazy'
      box.appendChild(image)
    }
    const link = document.createElement('a')
    link.className = 'chat-attachment-card'
    link.href = attachment.path
    link.download = name
    link.title = name
    link.setAttribute('aria-label', downloadLabel + ' ' + name)
    const icon = document.createElement('span')
    icon.className = 'chat-attachment-icon'
    icon.setAttribute('aria-hidden', 'true')
    icon.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6M8 13h8M8 17h5"/></svg>'
    const details = document.createElement('span')
    details.className = 'chat-attachment-details'
    const filename = document.createElement('span')
    filename.className = 'chat-attachment-name'
    filename.textContent = name
    const meta = document.createElement('span')
    meta.className = 'chat-attachment-meta'
    meta.textContent = (extension ? extension + ' · ' : '') + downloadLabel
    details.append(filename, meta)
    const action = document.createElement('span')
    action.className = 'chat-attachment-download'
    action.setAttribute('aria-hidden', 'true')
    action.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3v12m-4-4 4 4 4-4M5 16v4h14v-4"/></svg>'
    link.append(icon, details, action)
    box.appendChild(link)
  }
  if (box.childNodes.length) {
    parent.appendChild(box)
    prepareChatImages(box)
    return box
  }
}

function finalizeStream() {
  const wasAtBottom = chatWasAtBottom()
  if (!currentAssistantEl && pendingAttachments.length) appendStream('')
  if (currentAssistantEl) {
    currentAssistantEl.classList.remove('cursor')
    currentAssistantEl.innerHTML = renderMarkdown(currentAssistantContent)
    prepareChatImages(currentAssistantEl)
    if (pendingAttachments.length > 0) {
      const assistantDiv = currentAssistantEl.closest('.chat-msg.assistant')
      if (assistantDiv) {
        pendingAttachments.forEach(attachment => appendResponseAttachment(assistantDiv, attachment))
      }
      pendingAttachments = []
    }
    currentAssistantEl = null
    currentAssistantContent = ''
  }
  setStreaming(false)
  if (wasAtBottom) scrollChat(true)
}

// Live tool progress (e.g. deep_research step-by-step) — a muted log line.
function appendProgress(text) {
  const msgs = document.getElementById('chat-messages')
  if (!msgs) return
  const wasAtBottom = chatWasAtBottom()
  const div = document.createElement('div')
  div.className = 'chat-progress'
  div.textContent = text || ''
  msgs.appendChild(div)
  if (wasAtBottom) scrollChat(true) // live tool progress: follow only if the user hasn't scrolled up
}

function appendToolUse(msg) {
  const wasAtBottom = chatWasAtBottom()
  if (currentAssistantEl) {
    currentAssistantEl.classList.remove('cursor')
    currentAssistantEl = null
    currentAssistantContent = ''
  }

  const msgs = document.getElementById('chat-messages')
  const div = document.createElement('div')
  div.className = 'chat-msg tool'
  div.id = 'tool-' + msg.id

  let inputStr = ''
  try {
    const inp = typeof msg.input === 'string' ? JSON.parse(msg.input) : msg.input
    inputStr = formatToolInput(msg.tool, inp)
  } catch { inputStr = String(msg.input) }

  div.innerHTML = `
    <div class="tool-block">
      <div class="tool-block-header">
        <span class="tool-block-name">${escHtml(msg.tool)}</span>
        <span class="tool-block-input-inline">${escHtml(inputStr)}</span>
      </div>
      <div class="tool-block-output running" id="tool-out-${msg.id}"><span class="tool-spinner"></span> Running…</div>
    </div>`
  msgs.appendChild(div)
  if (wasAtBottom) scrollChat(true)
}

function appendToolResult(msg) {
  document.getElementById('tool-approve-' + msg.id)?.remove()
  const wasAtBottom = chatWasAtBottom()
  const el = document.getElementById('tool-out-' + msg.id)
  if (!el) {
    console.error('[prism] tool_result orphan — no element for id:', msg.id, msg)
    return
  }
  if (el) {
    el.classList.remove('running', 'approval')
    el.textContent = msg.output || '(no output)'
    if (msg.output?.startsWith('ERROR')) el.classList.add('error')
    if (msg.images?.length || msg.image_urls?.length) {
      const toolBlock = el.closest('.tool-block')
      if (toolBlock) {
        const imgContainer = document.createElement('div')
        imgContainer.className = 'tool-block-images'
        const sources = [...(msg.images || []).map(b64 => 'data:image/jpeg;base64,' + b64),
          ...(msg.image_urls || []).filter(url => {
            if (typeof url !== 'string' || !url.startsWith('/api/chat/attachment?')) return false
            try { return new URL(url, location.href).origin === location.origin } catch { return false }
          })]
        sources.forEach(src => {
          const img = document.createElement('img')
          img.src = src
          img.alt = 'Tool image'
          imgContainer.appendChild(img)
        })
        toolBlock.appendChild(imgContainer)
        prepareChatImages(imgContainer)
      }
    }
  }
  if (wasAtBottom) scrollChat(true)
}

function appendError(text) {
  const msgs = document.getElementById('chat-messages')
  const wasAtBottom = chatWasAtBottom()
  const div = document.createElement('div')
  div.className = 'chat-msg assistant'
  div.innerHTML = `<div class="chat-msg-content" style="color:var(--red)">${escHtml(text)}</div>`
  msgs.appendChild(div)
  setStreaming(false)
  if (wasAtBottom) scrollChat(true)
}

function clearChat() {
  activeRunStatus = 'idle'
  conversationEventIDs.clear()
  pendingAttachments = []
  document.getElementById('chat-messages').innerHTML = ''
  currentAssistantEl = null
  currentAssistantContent = ''
  setStreaming(false)
  historyBefore = 0; historyLoading = false; renderHistoryButton()
}

function restoreChatHistory(messages) {
  if (!messages || messages.length === 0) return
  const msgs = document.getElementById('chat-messages')
  const sep = document.createElement('div')
  sep.className = 'chat-history-sep'
  sep.textContent = '— previous conversation —'
  msgs.appendChild(sep)
  let responseAttachments = []
  for (const m of messages) {
    const timeStr = m.createdAt ? fmtTime(new Date(m.createdAt)) : ''
    const timeBadge = timeStr ? ` <span class="chat-msg-time">${timeStr}</span>` : ''
    if (m.role === 'user') {
      responseAttachments = []
      const div = document.createElement('div')
      div.className = 'chat-msg user'
      div.innerHTML = `<div class="chat-msg-role">${userChip()} You${timeBadge}</div><div class="chat-msg-content">${escHtml(window.PrismSmileys?.text(m.content) ?? m.content)}</div>`
      msgs.appendChild(div)
    } else if (m.role === 'assistant' && m.content) {
      if(m.id && conversationEventIDs.has(String(m.id)))continue
      const div = document.createElement('div')
      div.className = 'chat-msg assistant'
      if(m.id)div.dataset.conversationId=String(m.id)
      div.innerHTML = `<div class="chat-msg-role">${agentChip()} ${escHtml(AGENT_NAME)}${timeBadge}</div><div class="chat-msg-content">${renderMarkdown(m.content)}</div>`
      msgs.appendChild(div)
      for (const attachment of responseAttachments) div.appendChild(attachment)
      responseAttachments = []
      prepareChatImages(div)
    } else if (m.role === 'error') {
      appendError(m.content)
    } else if (m.role === 'tool') {
      let inputStr = ''
      try {
        const inp = typeof m.toolInput === 'string' ? JSON.parse(m.toolInput) : m.toolInput
        inputStr = formatToolInput(m.toolName, inp)
      } catch { inputStr = '' }
      const isError = m.content && m.content.startsWith('ERROR')
      const div = document.createElement('div')
      div.className = 'chat-msg tool'
      div.innerHTML = `
        <div class="tool-block">
          <div class="tool-block-header">
            <span class="tool-block-name">${escHtml(m.toolName || 'tool')}</span>
            <span class="tool-block-input-inline">${escHtml(inputStr)}</span>
          </div>
          <div class="tool-block-output${isError ? ' error' : ''}">${escHtml(m.content || '(no output)')}</div>
        </div>`
      msgs.appendChild(div)
      if (m.toolName === 'add_attachment') {
        try {
          const result = JSON.parse(m.content)
          if (result.attachment) {
            const box = appendResponseAttachment(div, {path: result.attachment.url, title: result.attachment.name})
            if (box) responseAttachments.push(box)
          }
        } catch {}
      }
    }
  }
  const sep2 = document.createElement('div')
  sep2.className = 'chat-history-sep'
  sep2.textContent = '— now —'
  msgs.appendChild(sep2)
  scrollChat(true) // history just loaded: land at the bottom, on "— now —"
}

// Follow the conversation only while the user is already parked at the bottom.
// Streaming calls this on every token — and constantly during a long "Thinking…" — so
// scrolling unconditionally pinned the view down and made it impossible to scroll up
// and read while the agent worked. Scrolling up now means "leave me alone"; coming back
// within SCROLL_SLACK of the bottom resumes the follow. force=true only for things the
// user just caused (their own message, restoring history).
const SCROLL_SLACK = 80 // px — close enough to the bottom to keep following
function chatAtBottom(msgs) {
  return msgs.scrollHeight - msgs.scrollTop - msgs.clientHeight <= SCROLL_SLACK
}
function scrollChat(force = false) {
  const msgs = document.getElementById('chat-messages')
  if (!msgs) return
  if (force || chatAtBottom(msgs)) msgs.scrollTop = msgs.scrollHeight
}
// Capture "should we auto-follow" BEFORE a DOM mutation that can grow
// scrollHeight — checking after the mutation (as scrollChat() alone does)
// conflates "the user scrolled up" with "the content just grew out from under
// a still-at-bottom scrollTop": a table, a code block or a big streamed chunk
// can add more than SCROLL_SLACK in one step, which reads as "not at bottom"
// and silently, permanently stops auto-follow for the rest of the reply even
// though the user never touched the scrollbar. Call this first, mutate, then
// `if (wasAtBottom) scrollChat(true)`.
function chatWasAtBottom() {
  const msgs = document.getElementById('chat-messages')
  return msgs ? chatAtBottom(msgs) : true
}

function formatToolInput(tool, inp) {
  if (!inp) return ''
  switch (tool) {
    case 'exec_command':      return '$ ' + (inp.command || '')
    case 'write_file':        return `→ ${inp.path}`
    case 'read_file':         return `← ${inp.path}`
    case 'list_files':        return `ls ${inp.path || '.'}`
    case 'apt_install':       return `apt install ${inp.packages}`
    case 'pip_install':       return `pip install ${inp.packages}`
    case 'install_packages':  return `${inp.manager} install ${inp.packages}`
    case 'docker_manage':     return `docker ${inp.action}${inp.name ? ' ' + inp.name : ''}`
    case 'widget':            return inp.action === 'add' || inp.action === 'update' ? `${inp.action} "${inp.title || inp.id}"` : `${inp.action} widget${inp.id ? ': ' + inp.id : 's'}`
    case 'cron':              return inp.action === 'add' ? `${inp.schedule} → ${inp.name}` : `${inp.action}${inp.name ? ': ' + inp.name : ' jobs'}`
    case 'rag_manage':        return `rag ${inp.action}${inp.collection ? ': ' + inp.collection : ' collections'}`
    case 'secrets':           return `secrets ${inp.action}${inp.name ? ': ' + inp.name : ''}`
    case 'mcp':               return `⬡ ${inp.action}${inp.name ? ': ' + inp.name : ''}`
    case 'add_widget':        return `"${inp.title}" — cols=${inp.cols||1} height=${inp.height||280}px`
    case 'remove_widget':     return `remove widget: ${inp.id}`
    case 'http_request':      return `${inp.method||'GET'} ${inp.url}`
    case 'web_search':        return `🔍 ${inp.query}`
    case 'browser_get':       return `🌐 ${inp.url}`
    case 'notify':            return inp.delay_seconds > 0 ? `🔔 in ${inp.delay_seconds}s — ${inp.title}` : `🔔 ${inp.title}`
    case 'rag_list':          return inp.collection ? `rag: ${inp.collection}` : 'rag: list collections'
    case 'rag_search':        return `rag: "${inp.query}" in ${inp.collection}`
    case 'rag_ingest':        return `rag: ingest "${inp.source}" → ${inp.collection}`
    case 'cron_list':         return '(list jobs)'
    case 'cron_add':          return `${inp.schedule} → ${inp.name}`
    case 'cron_remove':          return `remove: ${inp.name}`
    case 'update_system_prompt': return `✏️ update personality`
    case 'mcp_add_server':    return `⬡ ${inp.name} — ${inp.url}`
    case 'mcp_remove_server': return `⬡ remove: ${inp.name}`
    case 'mcp_list_servers':  return '(list MCP servers)'
    default: return JSON.stringify(inp)
  }
}

// ─── Notifications ────────────────────────────────────────────────────────────

const NOTIF_ICONS = { info: 'ℹ', success: '✓', warning: '⚠', error: '✕' }
const NOTIF_COLORS = { info: 'var(--accent)', success: 'var(--green)', warning: 'var(--yellow)', error: 'var(--red)' }

function loadNotificationsHistory(notifs) {
  notifications = notifs || []
  renderNotifPanel()
  renderNotifBadge()
}

function receiveNotification(notif) {
  // Avoid duplicates
  if (notifications.find(n => n.id === notif.id)) return
  notifications.push(notif)
  renderNotifPanel()
  renderNotifBadge()
  showToast(notif)
  sendBrowserNotification(notif)
}

function renderNotifBadge() {
  const badge = document.getElementById('notif-badge')
  const btn   = document.getElementById('notif-btn')
  if (!badge) return
  const unread = notifications.filter(n => !n.read).length
  if (unread > 0) {
    badge.textContent = unread > 99 ? '99+' : unread
    badge.style.display = 'flex'
    btn.classList.add('has-notif')
  } else {
    badge.style.display = 'none'
    btn.classList.remove('has-notif')
  }
}

function renderNotifPanel() {
  const list = document.getElementById('notif-list')
  if (!list) return
  if (notifications.length === 0) {
    list.innerHTML = '<div class="notif-empty">No notifications</div>'
    return
  }
  list.innerHTML = ''
  // Show newest first
  const sorted = [...notifications].reverse()
  for (const n of sorted) {
    const el = document.createElement('div')
    el.className = 'notif-item' + (n.read ? ' read' : '')
    const color  = NOTIF_COLORS[n.level] || NOTIF_COLORS.info
    const icon   = NOTIF_ICONS[n.level]  || NOTIF_ICONS.info
    const timeStr = n.createdAt ? fmtTime(new Date(n.createdAt)) : ''
    el.innerHTML = `
      <span class="notif-icon" style="color:${color}">${icon}</span>
      <div class="notif-body">
        <div class="notif-title">${escHtml(n.title)}</div>
        ${n.message ? `<div class="notif-msg">${escHtml(n.message)}</div>` : ''}
      </div>
      <span class="notif-time">${timeStr}</span>
      <button class="notif-delete" onclick="deleteNotification(${n.id})" title="Delete">✕</button>`
    list.appendChild(el)
  }
}

window.markAllNotifRead = function() {
  send({ type: 'mark_notifications_read' })
}

window.deleteNotification = function(id) {
  send({ type: 'delete_notification', id: String(id) })
}

function markNotificationsReadLocal() {
  notifications.forEach(n => n.read = true)
  renderNotifPanel()
  renderNotifBadge()
}

function removeNotificationLocal(id) {
  notifications = notifications.filter(n => String(n.id) !== String(id))
  renderNotifPanel()
  renderNotifBadge()
}

window.toggleNotifPanel = function() {
  notifPanelOpen = !notifPanelOpen
  const panel = document.getElementById('notif-panel')
  if (!panel) return
  panel.style.display = notifPanelOpen ? 'flex' : 'none'
  if (notifPanelOpen) {
    markAllNotifRead()
    renderNotifPanel()
  }
}

// Toast notification
// Themed confirmation dialog — replaces the browser's confirm() so destructive
// actions get a Prism-styled, theme-aware modal. Returns a Promise resolving
// true on confirm, false on cancel / Escape / backdrop click.
function prismConfirm({ title = 'Confirm', message = '', confirmText = 'Confirm', cancelText = 'Cancel', danger = false } = {}) {
  return new Promise((resolve) => {
    const overlay = document.createElement('div')
    overlay.className = 'pc-overlay'
    const confirmClass = danger ? 'pc-btn-danger' : 'pc-btn-confirm'
    overlay.innerHTML = `
      <div class="pc-card" role="dialog" aria-modal="true">
        <div class="pc-title">${escHtml(title)}</div>
        ${message ? `<div class="pc-msg">${escHtml(message)}</div>` : ''}
        <div class="pc-actions">
          <button class="pc-btn pc-btn-cancel">${escHtml(cancelText)}</button>
          <button class="pc-btn ${confirmClass}">${escHtml(confirmText)}</button>
        </div>
      </div>`
    const done = (val) => {
      overlay.classList.remove('visible')
      window.removeEventListener('keydown', onKey)
      setTimeout(() => overlay.remove(), 180)
      resolve(val)
    }
    const onKey = (e) => {
      if (e.key === 'Escape') { e.preventDefault(); done(false) }
      else if (e.key === 'Enter' && !e.ctrlKey && !e.metaKey) { e.preventDefault(); done(true) }
    }
    overlay.querySelector('.pc-btn-cancel').onclick = () => done(false)
    overlay.querySelector('.' + confirmClass).onclick = () => done(true)
    overlay.onclick = (e) => { if (e.target === overlay) done(false) }
    window.addEventListener('keydown', onKey)
    document.body.appendChild(overlay)
    requestAnimationFrame(() => overlay.classList.add('visible'))
    setTimeout(() => overlay.querySelector('.' + confirmClass).focus(), 20)
  })
}

function showToast(notif) {
  const toast = document.createElement('div')
  toast.className = 'notif-toast notif-toast-' + (notif.level || 'info')
  const color = NOTIF_COLORS[notif.level] || NOTIF_COLORS.info
  const icon  = NOTIF_ICONS[notif.level]  || NOTIF_ICONS.info
  toast.innerHTML = `
    <span class="notif-toast-icon" style="color:${color}">${icon}</span>
    <div class="notif-toast-body">
      <div class="notif-toast-title">${escHtml(notif.title)}</div>
      ${notif.message ? `<div class="notif-toast-msg">${escHtml(notif.message)}</div>` : ''}
    </div>
    <button class="notif-toast-close">×</button>`
  toast.querySelector('.notif-toast-close').onclick = () => toast.remove()
  toast.onclick = (e) => { if (e.target.className !== 'notif-toast-close') { toast.remove(); if (!notifPanelOpen) toggleNotifPanel() } }
  document.getElementById('toast-container').appendChild(toast)
  setTimeout(() => toast.classList.add('visible'), 10)
  setTimeout(() => { toast.classList.remove('visible'); setTimeout(() => toast.remove(), 300) }, 6000)
}

// Browser notifications
function sendBrowserNotification(notif) {
  if (document.hasFocus()) return
  if (!('Notification' in window)) return
  if (Notification.permission === 'granted') {
    new Notification(notif.title, { body: notif.message || '', icon: '/favicon.ico' })
  } else if (Notification.permission !== 'denied') {
    Notification.requestPermission()
  }
}

// Close notif panel when clicking outside
document.addEventListener('click', e => {
  const panel  = document.getElementById('notif-panel')
  const btn    = document.getElementById('notif-btn')
  if (notifPanelOpen && !panel?.contains(e.target) && e.target !== btn && !btn?.contains(e.target)) {
    notifPanelOpen = false
    if (panel) panel.style.display = 'none'
  }
})

// ─── Secret dialog ────────────────────────────────────────────────────────────

let secretRequestID = null
function showSecretDialog(name, description, id) {
  secretRequestID = id
  const overlay = document.getElementById('secret-overlay')
  const dialog  = document.getElementById('secret-dialog')
  const desc    = document.getElementById('secret-dialog-desc')
  const input   = document.getElementById('secret-dialog-input')
  desc.textContent = description || `Valeur pour "${name}"`
  input.value = ''
  overlay.classList.add('visible')
  dialog.classList.add('visible')
  setTimeout(() => input.focus(), 80)
}

function closeSecretDialog() {
  document.getElementById('secret-overlay').classList.remove('visible')
  document.getElementById('secret-dialog').classList.remove('visible')
  document.getElementById('secret-dialog-input').value = ''
}

window.cancelSecretDialog = function() {
  closeSecretDialog()
  if (send({ type: 'secret_response', id: secretRequestID, content: '' })) globalThis.PrismAgentActivity?.resume()
}

window.submitSecretDialog = function() {
  const val = document.getElementById('secret-dialog-input').value
  if (!val) return
  closeSecretDialog()
  if (send({ type: 'secret_response', id: secretRequestID, content: val })) globalThis.PrismAgentActivity?.resume()
}

window.handleSecretKey = function(e) {
  if (e.key === 'Enter' && !e.ctrlKey && !e.metaKey) { e.preventDefault(); submitSecretDialog() }
  if (e.key === 'Escape') { e.preventDefault(); cancelSecretDialog() }
}

// ─── Sessions ─────────────────────────────────────────────────────────────────

// ─── View router (rail: apps + boards) ─────────────────────────────────────────

const APP_TITLES = { email: 'Email', notes: 'Notes', tasks: 'Tasks', calendar: 'Calendar', activity: 'Activity', room: 'Room', telephony: navigator.language?.startsWith('fr') ? 'Téléphonie' : 'Telephony' }
const ASSISTANT = 'assistant'            // reserved session: the global super-agent
let currentView = { type: 'board' }      // { type:'board', workspace } | { type:'app', name }
let allSessions = []
let voxWorkspaceAvailable = false

// gotoSession reconnects the chat/WS to a different session (workspace or the
// global assistant). It does NOT change the view — setView decides the session.
function personalSessionID(id) {
  return ME.uid > 0 && !/^u\d+-/.test(id) ? `u${ME.uid}-${id}` : id
}
function gotoSession(id) {
  id = personalSessionID(id)
  if (id === currentSessionID) return
  globalThis.PrismAgentActivity?.reset('chat')
  window.PrismChatContext?.close()
  chatDrafts.set(currentSessionID, {text:document.getElementById('chat-input').value,images:pendingImages,files:pendingFiles})
  batchLoading = true
  clearChat()
  cascadeN = 0
  for (const wid of [...widgets.keys()]) removeWidget(wid)
  currentSessionID = id
  updateSettingsLink()
  const draft = chatDrafts.get(id)
  document.getElementById('chat-input').value = draft?.text || ''
  pendingImages = draft?.images || []
  pendingFiles = draft?.files || []
  renderPreviews()
  notifications = []
  renderNotifPanel()
  renderNotifBadge()
  if (ws) { ws.onclose = null; ws.close() }
  connect()
}

// setChatAgentLabel shows who you're talking to in the chat header.
function setChatAgentLabel(text) {
  const el = document.getElementById('chat-agent')
  if (el) el.textContent = text
  const scope = document.getElementById('chat-scope')
  if (scope) scope.textContent = currentSessionID.replace(/^u\d+-/,'') === ASSISTANT ? 'General assistant · your personal conversations and apps' : 'Workspace · ' + boardName(currentSessionID)
}

function boardName(id) {
  const s = allSessions.find(x => x.id === id)
  return s ? s.name : id
}

let viewNavigation = 0
// Every shell entry point (rail, workspace, settings and deep links) honors the
// current app's save guard before replacing its iframe. Initial navigation stays
// synchronous when no editor is open. Only the latest requested destination wins.
function setView(view) {
  const navigation = ++viewNavigation, previousView = currentView
  let leave
  try {
    if (previousView?.type === 'app') leave = document.getElementById('app-frame')?.contentWindow?.PrismLinks?.beforeLeave
  } catch (_) {
    showToast({title:'Navigation',message:'Could not close the current editor. Your changes are still here.',level:'error'})
    return false
  }
  if (typeof leave !== 'function') { applyView(view); return true }
  return Promise.resolve().then(() => leave()).then(allowed => {
    if (!allowed || navigation !== viewNavigation || previousView !== currentView) return false
    applyView(view)
    return true
  }).catch(() => {
    if (navigation === viewNavigation) showToast({title:'Navigation',message:'Could not save or close the current editor. Your changes are still here.',level:'error'})
    return false
  })
}

let appFrameNavigation = 0
function syncAppFrameTheme(frame) {
  const child = frame.contentWindow, doc = frame.contentDocument
  const vars = window.PrismTheme.currentVars()
  child.PrismTheme?.syncFromParent()
  for (const [key, value] of Object.entries(vars)) doc.documentElement.style.setProperty(key, value)
  doc.documentElement.style.backgroundColor = 'var(--bg1)'
  doc.documentElement.style.color = 'var(--text)'
  for (const key of ['data-theme','data-theme-group','data-theme-mode','data-chat-surface']) {
    const value = document.documentElement.getAttribute(key)
    if (value !== null) doc.documentElement.setAttribute(key, value)
  }
}
function openAppFrame(frame, href) {
  const navigation = ++appFrameNavigation, target = new URL(href, location.href)
  let previousDocument, previousURL
  try { previousDocument = frame.contentDocument; previousURL = new URL(frame.contentWindow.location.href) } catch (_) {}
  const hashOnly = previousDocument?.readyState === 'complete' && previousURL?.origin === target.origin &&
    previousURL.pathname === target.pathname && previousURL.search === target.search && previousURL.hash !== target.hash
  if (hashOnly) {
    syncAppFrameTheme(frame)
    frame.style.visibility = ''
    frame.src = href
    return
  }
  frame.style.visibility = 'hidden'
  frame.onload = async () => {
    if (navigation !== appFrameNavigation) return
    try {
      const doc = frame.contentDocument, loaded = new URL(frame.contentWindow.location.href)
      if (!doc || doc === previousDocument || loaded.origin !== location.origin || loaded.href === 'about:blank') return
      if (loaded.pathname !== target.pathname && !['/login','/signup'].includes(loaded.pathname)) return
      if (loaded.pathname === target.pathname && loaded.search !== target.search) return
      await frame.contentWindow.PrismPreferences?.ready
      if (navigation !== appFrameNavigation || frame.contentDocument !== doc) return
      syncAppFrameTheme(frame)
      frame.style.visibility = ''
    } catch (_) {
      if (navigation === appFrameNavigation) showToast({title:'Window',message:'The window could not be opened. Reload the page to try again.',level:'error'})
    }
  }
  frame.src = href
}

// applyView switches the main pane between the board canvas (widgets) and a
// full-pane app iframe. Apps are the same HTML used by board widgets, just
// maximized — same REST data underneath.
function applyView(view) {
  // A contentWindow object can survive iframe navigation. Require the newly
  // loaded document to announce readiness before routing editor calls to it.
  activeEditorSource = null
  currentView = view
  activeRoomGroup = null
  globalThis.PrismAgentActivity?.reset('room')
  globalThis.PrismAgentActivity?.select(view.type === 'app' && view.name === 'room' && !chatOpen ? 'room' : 'chat')
  if(view.type!=='app'||view.name!=='room')pendingRoomDraft=null
  const dash  = document.getElementById('dashboard')
  const dock  = document.getElementById('widget-dock')
  const frame = document.getElementById('app-frame')
  const title = document.getElementById('view-title')
  document.getElementById('chat-drawer').style.display = ''
  document.getElementById('chat-fab').style.display = ''

  document.querySelectorAll('.rail-item').forEach(el => el.classList.remove('active'))

  if (view.type === 'settings') {
    // Settings in the app-frame so the chat dock stays — the agent helps with
    // configuration (connecting accounts, OAuth). Settings is a global page, so
    // the chat follows the same rule as the other global apps: the assistant.
    gotoSession(ASSISTANT)
    openAppFrame(frame, `/settings.html#${view.tab || 'profile'}`)
    frame.style.display = ''
    dash.style.display = 'none'
    dock.style.display = 'none'
    if (title) title.textContent = 'Settings'
    setChatAgentLabel(agentDockLabel()); refreshAgentDockLabel()
    setContext('Viewing the Settings page. The user may be configuring email, a Notes vault, CalDAV, Todoist, or Google Calendar (OAuth). Help them set it up step by step using prism_help.')
    setSuggestions([
      ...(DISABLED_APPS.has('email') ? [] : [{ label: '✉ Connect my mailbox', prompt: 'Help me connect my mailbox, step by step.' }]),
      ...(DISABLED_APPS.has('calendar') ? [] : [{ label: '🔗 Connect Google Calendar', prompt: 'Walk me through connecting my Google Calendar, step by step.' }]),
      ...(DISABLED_APPS.has('notes') ? [] : [{ label: '🗂 Connect my notes vault', prompt: 'Help me connect my Obsidian/Logseq vault to Notes.' }]),
      { label: '❓ What can you do?', prompt: 'What can you do in Prism?' },
    ])
    return
  }
  if (view.type === 'admin') {
    // Admin console in the app-frame so the Prism shell (logo, theme selector,
    // chat dock) stays around it — exactly like Settings. The /admin page is
    // themed via /style.css + /theme.js. Global page → global assistant.
    gotoSession(ASSISTANT)
    openAppFrame(frame, '/admin')
    frame.style.display = ''
    dash.style.display = 'none'
    dock.style.display = 'none'
    if (title) title.textContent = 'Administration'
    setChatAgentLabel(agentDockLabel()); refreshAgentDockLabel()
    setContext('Viewing the Administration console (users, groups, tool policy, shared agent).')
    setSuggestions([])
    return
  }
  if (view.type === 'app') {
    if (DISABLED_APPS.has(view.name) || (view.name === 'telephony' && !voxWorkspaceAvailable)) { applyView({ type: 'board', workspace: lastWorkspace }); return }
    // Global apps → chat is the global assistant.
    gotoSession(ASSISTANT)
    const params = new URLSearchParams({ session: ASSISTANT })
    if (['email', 'notes', 'tasks', 'calendar'].includes(view.name) && typeof view.id === 'string') params.set('id', view.id)
    if (view.name === 'email' && typeof view.folder === 'string') params.set('folder', view.folder)
    if (view.name === 'room' && view.group) params.set('group', String(view.group))
    if (view.name === 'telephony') {
      if (['chat', 'logs', 'outbound', 'settings'].includes(view.tab)) params.set('tab', view.tab)
      if (view.group) params.set('group', view.group)
    }
    openAppFrame(frame, `/apps/${view.name}.html?${params}`)
    frame.style.display = ''
    dash.style.display = 'none'
    dock.style.display = 'none'
    if (title) title.textContent = APP_TITLES[view.name] || view.name
    document.querySelector(`.rail-item[data-app="${view.name}"]`)?.classList.add('active')
    setChatAgentLabel(agentDockLabel()); refreshAgentDockLabel()
    setContext(`Viewing the ${APP_TITLES[view.name] || view.name} app`)
    setSuggestions([]) // the app posts its own context-specific suggestions
  } else {
    // Workspace dashboard → chat is that workspace's agent.
    const ws_id = personalSessionID(view.workspace || lastWorkspace)
    view.workspace = ws_id
    lastWorkspace = ws_id
    if (PrismPreferences.isReady()) PrismPreferences.setItem('active-workspace', ws_id)
    gotoSession(ws_id)
    ++appFrameNavigation
    frame.onload = null
    frame.style.visibility = 'hidden'
    frame.style.display = 'none'
    frame.src = 'about:blank'
    dash.style.display = ''
    renderDock()
    if (title) title.textContent = boardName(ws_id)
    document.querySelector(`.rail-item[data-board-id="${CSS.escape(ws_id)}"]`)?.classList.add('active')
    setChatAgentLabel(boardName(ws_id))
    refreshBoardContext()
    setSuggestions([
      { label: '➕ Add a widget', prompt: 'Add a widget to this dashboard: ' },
      { label: '📊 Build a dashboard', prompt: 'Build me a dashboard for ' },
    ])
  }
}

let referenceNavigation = 0
async function openPrismReference(view) {
  const generation = ++referenceNavigation, previousView = currentView, navigation = ++viewNavigation
  const frame = document.getElementById('app-frame')
  if (view.type === 'app' && view.name !== 'room' && currentView?.type === 'app' && view.name === currentView.name && frame?.contentWindow === activeEditorSource) {
    frame.contentWindow.postMessage({type:'open-reference-object',href:window.PrismLinks.href(view)},location.origin)
    return true
  }
  if (view.type === 'app' && view.name === 'room') {
    let available = false
    if (Number.isSafeInteger(view.group) && view.group > 0) {
      try {
        const response = await fetch('/api/room/activity?group=' + encodeURIComponent(view.group) + '&limit=1', {cache:'no-store'})
        available = response.ok
      } catch (_) {}
    }
    if (generation !== referenceNavigation || previousView !== currentView || navigation !== viewNavigation) return true
    if (!available) {
      showToast({title:'Room',message:'This Room is unavailable to your account.',level:'error'})
      return false
    }
  }
  if (view.type === 'board') {
    const id = personalSessionID(view.workspace)
    let known = false
    try {
      const response = await fetch('/api/sessions?includeSystem=1', {cache:'no-store'})
      if (response.ok) known = ((await response.json()).sessions || []).some(session => session.id === id)
    } catch (_) {}
    if (generation !== referenceNavigation || previousView !== currentView || navigation !== viewNavigation) return true
    if (!known) {
      showToast({title:'Workspace',message:'This workspace is unavailable.',level:'error'})
      return false
    }
    view = {...view, workspace: id}
  }
  if (!await setView(view)) return false
  if (view.chat === 'open' && !chatOpen) toggleChat()
  return true
}
window.PrismLinks?.bind(openPrismReference)

// Tell the agent which workspace it's looking at (id + existing widgets) so
// "build a dashboard here" / "add a widget" target this workspace. Re-posted
// when widgets load or change since they arrive asynchronously.
function refreshBoardContext() {
  if (currentView.type !== 'board') return
  const ws_id = currentView.workspace
  const titles = [...widgets.values()].map(r => r.title).filter(Boolean).slice(0, 20)
  const wlist = titles.length ? ` Existing widgets: ${titles.join(', ')}.` : ' No widgets yet.'
  setContext(`Viewing the "${boardName(ws_id)}" workspace dashboard (workspace id ${ws_id}, ${widgets.size} widget(s)).${wlist} Widgets you create go into THIS workspace — build, add or remove them here when asked.`)
}

let sessionLoadGeneration = 0
async function loadSessions() {
  const generation = ++sessionLoadGeneration
  try {
    const sessions = fetch('/api/sessions', { cache: 'no-store' })
    const availability = fetch('/api/vox-workspace').then(r => r.json()).then(d => !!d.available).catch(() => false)
    const res = await sessions
    if (!res.ok) return
    const data = await res.json()
    if (generation !== sessionLoadGeneration) return
    allSessions = data.sessions || []
    renderBoardList(allSessions)
    // Names arrive async — refresh the title/agent label if on a workspace.
    if (currentView.type === 'board') {
      const t = document.getElementById('view-title')
      if (t) t.textContent = boardName(lastWorkspace)
      setChatAgentLabel(boardName(lastWorkspace))
    }
    // A slow telephony availability check must not hold back workspace status.
    const voxAvailable = await availability
    if (generation !== sessionLoadGeneration) return
    voxWorkspaceAvailable = voxAvailable
    applyDisabledApps()
  } catch {}
}

// ─── Workspace icons (client-side) ──────────────────────────────────────────────
const WS_ICON_KEY = 'prism-workspace-icons'
function wsIcons() { try { return JSON.parse(PrismPreferences.getItem(WS_ICON_KEY) || '{}') } catch { return {} } }
function getWorkspaceIcon(id) { return wsIcons()[id] || '' }
function setWorkspaceIcon(id, emoji) {
  if (!PrismPreferences.isReady()) {
    PrismPreferences.ensureReady().then(ready => { if (ready) { setWorkspaceIcon(id, emoji); renderDock() } })
    return
  }
  const m = wsIcons()
  if (emoji) m[id] = emoji; else delete m[id]
  PrismPreferences.setItem(WS_ICON_KEY, JSON.stringify(m))
}
const escAttr = s => String(s).replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;')

// Line icons (Feather-style) matching the app's aesthetic — they inherit
// currentColor, so they take the theme accent when active.
const WS_ICONS = {
  layout: '<rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/>',
  home: '<path d="M3 11l9-8 9 8"/><path d="M5 10v10h14V10"/>',
  briefcase: '<rect x="2" y="7" width="20" height="14" rx="2"/><path d="M16 21V5a2 2 0 0 0-2-2h-4a2 2 0 0 0-2 2v16"/>',
  rocket: '<path d="M4.5 16.5c-1.5 1.26-2 5-2 5s3.74-.5 5-2c.71-.84.7-2.13-.09-2.91a2.18 2.18 0 0 0-2.91-.09z"/><path d="M12 15l-3-3a22 22 0 0 1 2-3.95A12.88 12.88 0 0 1 22 2c0 2.72-.78 7.5-6 11a22.35 22.35 0 0 1-4 2z"/>',
  code: '<polyline points="16 18 22 12 16 6"/><polyline points="8 6 2 12 8 18"/>',
  terminal: '<polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/>',
  chart: '<line x1="18" y1="20" x2="18" y2="10"/><line x1="12" y1="20" x2="12" y2="4"/><line x1="6" y1="20" x2="6" y2="14"/>',
  activity: '<polyline points="22 12 18 12 15 21 9 3 6 12 2 12"/>',
  flask: '<path d="M9 3v6l-5 9a2 2 0 0 0 2 3h12a2 2 0 0 0 2-3l-5-9V3"/><path d="M8 3h8M7 14h10"/>',
  droplet: '<path d="M12 2.69l5.66 5.66a8 8 0 1 1-11.31 0z"/>',
  calendar: '<rect x="3" y="4" width="18" height="18" rx="2"/><path d="M16 2v4M8 2v4M3 10h18"/>',
  bulb: '<path d="M9 18h6M10 22h4"/><path d="M12 2a7 7 0 0 0-4 12c1 1 1 2 1 3h6c0-1 0-2 1-3a7 7 0 0 0-4-12z"/>',
  globe: '<circle cx="12" cy="12" r="10"/><path d="M2 12h20M12 2a15 15 0 0 1 0 20 15 15 0 0 1 0-20z"/>',
  folder: '<path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  music: '<path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/>',
  camera: '<path d="M23 19a2 2 0 0 1-2 2H3a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h4l2-3h6l2 3h4a2 2 0 0 1 2 2z"/><circle cx="12" cy="13" r="4"/>',
  heart: '<path d="M20.8 4.6a5.5 5.5 0 0 0-7.8 0L12 5.7l-1-1.1a5.5 5.5 0 0 0-7.8 7.8l1 1L12 21l7.8-7.6 1-1a5.5 5.5 0 0 0 0-7.8z"/>',
  star: '<polygon points="12 2 15.1 8.6 22 9.3 17 14 18.2 21 12 17.6 5.8 21 7 14 2 9.3 8.9 8.6 12 2"/>',
  bookmark: '<path d="M19 21l-7-5-7 5V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2z"/>',
  cpu: '<rect x="4" y="4" width="16" height="16" rx="2"/><rect x="9" y="9" width="6" height="6"/><path d="M9 1v3M15 1v3M9 20v3M15 20v3M1 9h3M1 15h3M20 9h3M20 15h3"/>',
  server: '<rect x="2" y="3" width="20" height="8" rx="2"/><rect x="2" y="13" width="20" height="8" rx="2"/><line x1="6" y1="7" x2="6.01" y2="7"/><line x1="6" y1="17" x2="6.01" y2="17"/>',
  database: '<ellipse cx="12" cy="5" rx="9" ry="3"/><path d="M3 5v14a9 3 0 0 0 18 0V5"/><path d="M3 12a9 3 0 0 0 18 0"/>',
  cloud: '<path d="M18 10a4 4 0 0 0-7.7-1.5A4.5 4.5 0 1 0 6 18h12a3.5 3.5 0 0 0 0-7z"/>',
  mail: '<rect x="2" y="4" width="20" height="16" rx="2"/><path d="m2 7 10 6 10-6"/>',
  message: '<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>',
  users: '<path d="M17 21v-2a4 4 0 0 0-4-4H5a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/><path d="M23 21v-2a4 4 0 0 0-3-3.87M16 3.13a4 4 0 0 1 0 7.75"/>',
  zap: '<polygon points="13 2 3 14 12 14 11 22 21 10 12 10 13 2"/>',
  coffee: '<path d="M18 8h1a4 4 0 0 1 0 8h-1"/><path d="M2 8h16v9a4 4 0 0 1-4 4H6a4 4 0 0 1-4-4z"/><line x1="6" y1="1" x2="6" y2="4"/><line x1="10" y1="1" x2="10" y2="4"/><line x1="14" y1="1" x2="14" y2="4"/>',
  book: '<path d="M4 19.5A2.5 2.5 0 0 1 6.5 17H20"/><path d="M6.5 2H20v20H6.5A2.5 2.5 0 0 1 4 19.5z"/>',
  gear: '<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/>',
  // Business
  building: '<rect x="4" y="2" width="16" height="20" rx="1"/><path d="M9 22v-4h6v4"/><path d="M8 6h.01M12 6h.01M16 6h.01M8 10h.01M12 10h.01M16 10h.01M8 14h.01M12 14h.01M16 14h.01"/>',
  dollar: '<line x1="12" y1="1" x2="12" y2="23"/><path d="M17 5H9.5a3.5 3.5 0 0 0 0 7h5a3.5 3.5 0 0 1 0 7H6"/>',
  creditcard: '<rect x="1" y="4" width="22" height="16" rx="2"/><line x1="1" y1="10" x2="23" y2="10"/>',
  cart: '<circle cx="9" cy="21" r="1"/><circle cx="20" cy="21" r="1"/><path d="M1 1h4l2.68 13.39a2 2 0 0 0 2 1.61h9.72a2 2 0 0 0 2-1.61L23 6H6"/>',
  trending: '<polyline points="23 6 13.5 15.5 8.5 10.5 1 18"/><polyline points="17 6 23 6 23 12"/>',
  piechart: '<path d="M21.21 15.89A10 10 0 1 1 8 2.83"/><path d="M22 12A10 10 0 0 0 12 2v10z"/>',
  target: '<circle cx="12" cy="12" r="10"/><circle cx="12" cy="12" r="6"/><circle cx="12" cy="12" r="2"/>',
  clipboard: '<path d="M16 4h2a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2h2"/><rect x="8" y="2" width="8" height="4" rx="1"/>',
  filetext: '<path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/><line x1="16" y1="13" x2="8" y2="13"/><line x1="16" y1="17" x2="8" y2="17"/>',
  phone: '<path d="M22 16.92v3a2 2 0 0 1-2.18 2 19.79 19.79 0 0 1-8.63-3.07 19.5 19.5 0 0 1-6-6 19.79 19.79 0 0 1-3.07-8.67A2 2 0 0 1 4.11 2h3a2 2 0 0 1 2 1.72 12.84 12.84 0 0 0 .7 2.81 2 2 0 0 1-.45 2.11L8.09 9.91a16 16 0 0 0 6 6l1.27-1.27a2 2 0 0 1 2.11-.45 12.84 12.84 0 0 0 2.81.7A2 2 0 0 1 22 16.92z"/>',
  award: '<circle cx="12" cy="8" r="7"/><polyline points="8.21 13.89 7 23 12 20 17 23 15.79 13.88"/>',
  // IT / dev
  gitbranch: '<line x1="6" y1="3" x2="6" y2="15"/><circle cx="18" cy="6" r="3"/><circle cx="6" cy="18" r="3"/><path d="M18 9a9 9 0 0 1-9 9"/>',
  bug: '<path d="M8 2l1.88 1.88M14.12 3.88L16 2"/><path d="M9 7.13v-1a3 3 0 1 1 6 0v1"/><path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6zM12 20v-9"/><path d="M6.53 9C4.6 8.8 3 7.1 3 5M6 13H2M3 21c0-2.1 1.7-3.9 3.8-4M20.97 5c0 2.1-1.6 3.8-3.5 4M22 13h-4M17.2 17c2.1.1 3.8 1.9 3.8 4"/>',
  shield: '<path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/>',
  lock: '<rect x="3" y="11" width="18" height="11" rx="2"/><path d="M7 11V7a5 5 0 0 1 10 0v4"/>',
  key: '<path d="M21 2l-2 2m-7.61 7.61a5.5 5.5 0 1 1-7.78 7.78 5.5 5.5 0 0 1 7.78-7.78zm0 0L15.5 7.5m0 0l3 3L22 7l-3-3m-3.5 3.5L19 4"/>',
  monitor: '<rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/>',
  smartphone: '<rect x="5" y="2" width="14" height="20" rx="2"/><line x1="12" y1="18" x2="12.01" y2="18"/>',
  harddrive: '<line x1="22" y1="12" x2="2" y2="12"/><path d="M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/><line x1="6" y1="16" x2="6.01" y2="16"/><line x1="10" y1="16" x2="10.01" y2="16"/>',
  package: '<path d="M21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16z"/><polyline points="3.27 6.96 12 12.01 20.73 6.96"/><line x1="12" y1="22.08" x2="12" y2="12"/>',
  layers: '<polygon points="12 2 2 7 12 12 22 7 12 2"/><polyline points="2 17 12 22 22 17"/><polyline points="2 12 12 17 22 12"/>',
  network: '<circle cx="18" cy="5" r="3"/><circle cx="6" cy="12" r="3"/><circle cx="18" cy="19" r="3"/><line x1="8.59" y1="13.51" x2="15.42" y2="17.49"/><line x1="15.41" y1="6.51" x2="8.59" y2="10.49"/>',
  wifi: '<path d="M5 12.55a11 11 0 0 1 14.08 0"/><path d="M1.42 9a16 16 0 0 1 21.16 0"/><path d="M8.53 16.11a6 6 0 0 1 6.95 0"/><line x1="12" y1="20" x2="12.01" y2="20"/>',
}
function wsIconSvg(name) {
  const p = WS_ICONS[name]
  if (!p) return ''
  return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${p}</svg>`
}

// editWorkspace opens a small dialog to rename a workspace AND pick its icon.
function editWorkspace(sess) {
  let selected = getWorkspaceIcon(sess.id)
  if (selected && !WS_ICONS[selected]) selected = ''   // drop legacy emoji values
  const ov = document.createElement('div')
  ov.style.cssText = 'position:fixed;inset:0;background:rgba(0,0,0,.5);z-index:700;display:flex;align-items:center;justify-content:center'
  const dlg = document.createElement('div')
  dlg.style.cssText = 'width:min(380px,92vw);background:var(--bg1);border:1px solid var(--border2);border-radius:12px;padding:16px;display:flex;flex-direction:column;gap:12px'
  dlg.innerHTML = `
    <div style="font-weight:600;color:var(--text)">Edit workspace</div>
    <label style="font-size:11px;color:var(--text2)">Name<input id="ws-name" type="text" value="${escAttr(sess.name)}" style="width:100%;margin-top:4px;background:var(--bg2);color:var(--text);border:1px solid var(--border2);border-radius:6px;padding:6px 8px"></label>
    <div style="font-size:11px;color:var(--text2)">Icon</div>
    <div id="ws-icons" style="display:grid;grid-template-columns:repeat(8,1fr);gap:6px;max-height:150px;overflow-y:auto"></div>
    <label style="font-size:11px;color:var(--text2)">Workspace adaptation
      <textarea id="ws-personality" rows="4" placeholder="Extra instructions for this workspace, layered on top of the default personality. Leave blank to use the default as-is." style="width:100%;margin-top:4px;background:var(--bg2);color:var(--text);border:1px solid var(--border2);border-radius:6px;padding:6px 8px;font:inherit;font-size:12px;resize:vertical;box-sizing:border-box"></textarea></label>
    <div style="font-size:10px;color:var(--text3);margin-top:-4px">Edit the default in Settings → Agent. Takes effect on this workspace's next message.</div>
    <div id="ws-status" role="status" style="font-size:12px;color:var(--text2)"></div>
    <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:4px">
      <button id="ws-cancel" style="background:var(--bg2);border:1px solid var(--border2);color:var(--text2);border-radius:6px;padding:5px 12px;cursor:pointer">Cancel</button>
      <button id="ws-save" style="background:var(--accent);color:#fff;border:none;border-radius:6px;padding:5px 14px;cursor:pointer">Save</button>
    </div>`
  ov.appendChild(dlg); document.body.appendChild(ov)

  const grid = dlg.querySelector('#ws-icons')
  function paint() { grid.querySelectorAll('button').forEach(b => { b.style.borderColor = b.dataset.ic === selected ? 'var(--accent)' : 'var(--border2)'; b.style.color = b.dataset.ic === selected ? 'var(--accent)' : 'var(--text2)' }) }
  // "Default" (no icon) first, then all icons.
  for (const name of ['', ...Object.keys(WS_ICONS)]) {
    const b = document.createElement('button'); b.type = 'button'; b.dataset.ic = name
    b.style.cssText = 'aspect-ratio:1;background:var(--bg2);border:1px solid var(--border2);border-radius:7px;display:flex;align-items:center;justify-content:center;cursor:pointer;color:var(--text2)'
    b.innerHTML = name ? wsIconSvg(name).replace('viewBox', 'width="17" height="17" viewBox') : '<span style="font-size:10px">none</span>'
    b.onclick = () => { selected = name; paint() }
    grid.appendChild(b)
  }
  paint()

  const persoEl = dlg.querySelector('#ws-personality')
  const save = dlg.querySelector('#ws-save'), cancel = dlg.querySelector('#ws-cancel')
  const status = dlg.querySelector('#ws-status')
  let persoLoaded = null, loading = true, saving = false
  persoEl.disabled = true; save.disabled = true; status.textContent = 'Loading workspace instructions…'
  async function readResponse(response) {
    if (!response.ok) {
      const text = await response.text()
      let message = text
      try { message = JSON.parse(text).error || text } catch {}
      throw new Error(message || `Request failed (${response.status})`)
    }
    return response
  }
  fetch(`/api/personality?session=${encodeURIComponent(sess.id)}`)
    .then(readResponse).then(r => r.json()).then(d => {
      persoLoaded = d.personality || ''; persoEl.value = persoLoaded
      persoEl.disabled = false; status.textContent = ''
    }).catch(error => { status.textContent = 'Instructions could not be loaded: ' + error.message + '. Reopen this dialog to edit them.' })
    .finally(() => { loading = false; save.disabled = false })

  const close = () => { if (!saving) ov.remove() }
  ov.addEventListener('click', e => { if (e.target === ov) close() })
  cancel.onclick = close
  save.onclick = async () => {
    if (loading || saving) return
    const name = dlg.querySelector('#ws-name').value.trim()
    if (!name) { status.textContent = 'A workspace name is required.'; return }
    saving = true
    const controls = dlg.querySelectorAll('input,textarea,button')
    controls.forEach(el => { el.disabled = true })
    status.textContent = 'Saving…'
    try {
      if (name !== sess.name) {
        await readResponse(await fetch(`/api/sessions/${encodeURIComponent(sess.id)}`, { method: 'PATCH', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name }) }))
        sess.name = name
        loadSessions()
      }
      const perso = persoEl.value.trim()
      if (persoLoaded !== null && perso !== persoLoaded.trim()) {
        await readResponse(await fetch(`/api/personality?session=${encodeURIComponent(sess.id)}`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ personality: perso }) }))
        persoLoaded = perso
      }
      setWorkspaceIcon(sess.id, selected)
      loadSessions()
      if (currentView.type === 'board' && currentSessionID === sess.id) {
        const t = document.getElementById('view-title'); if (t) t.textContent = name
        setChatAgentLabel(name)
      }
      ov.remove()
    } catch (error) {
      status.textContent = 'Could not save all changes: ' + error.message + '. Your edits are kept.'
    } finally {
      saving = false; controls.forEach(el => { el.disabled = false }); persoEl.disabled = persoLoaded === null
    }
  }
  setTimeout(() => dlg.querySelector('#ws-name').focus(), 50)
}

// Shared publications UI; state getters keep it in sync with workspace switches.
const { shareWidget, openSharedGallery } = createSharedGallery({
  getGroups: () => MY_GROUPS, getSession: () => currentSessionID,
  getWidgets: () => widgets, getMe: () => ME, showToast,
})

// ─── Command palette (Ctrl/⌘-K) ─────────────────────────────────────────────────
function openCmdK() {
  if (document.getElementById('cmdk')) return
  const ov = document.createElement('div'); ov.id = 'cmdk'
  ov.style.cssText = 'position:fixed;inset:0;background:rgba(0,0,0,.45);z-index:800;display:flex;align-items:flex-start;justify-content:center;padding-top:12vh'
  const box = document.createElement('div')
  box.style.cssText = 'width:min(520px,92vw);background:var(--bg1);border:1px solid var(--border2);border-radius:12px;overflow:hidden;box-shadow:0 20px 60px rgba(0,0,0,.5)'
  box.innerHTML = `<input id="cmdk-input" placeholder="Jump to an app or workspace…" autocomplete="off" style="width:100%;box-sizing:border-box;background:var(--bg2);color:var(--text);border:none;border-bottom:1px solid var(--border);padding:12px 14px;font-size:14px;outline:none"><div id="cmdk-list" style="max-height:52vh;overflow-y:auto"></div>`
  ov.appendChild(box); document.body.appendChild(ov)
  const input = box.querySelector('#cmdk-input'), list = box.querySelector('#cmdk-list')
  const all = [
    { kind: 'action', label: 'Chat (Ctrl+J)', icon: '❞', run: () => toggleChat() },
    ...(ME.isAdmin && ME.terminalAvailable ? [{ kind: 'action', label: 'Terminal (Ctrl+Enter)', icon: '▸', run: () => toggleTerm(true) }] : []),
    ...(currentView.type === 'board' ? [{ kind: 'action', label: 'Tidy up windows', icon: '▦', run: tidyWindows }] : []),
    ...Object.keys(APP_TITLES).filter(n => !DISABLED_APPS.has(n) && (n !== 'telephony' || voxWorkspaceAvailable)).map(n => ({ kind: 'app', name: n, label: APP_TITLES[n], icon: '✦' })),
    ...allSessions.filter(s => s.id !== ASSISTANT).map(s => {
      const ic = getWorkspaceIcon(s.id)
      const icon = (ic && WS_ICONS[ic]) ? wsIconSvg(ic).replace('viewBox', 'width="16" height="16" viewBox') : (ic || '▣')
      return { kind: 'board', id: s.id, label: s.name, icon }
    }),
  ]
  let filtered = all, sel = 0
  function render() {
    list.innerHTML = ''
    filtered.forEach((it, i) => {
      const row = document.createElement('div')
      row.style.cssText = `display:flex;align-items:center;gap:10px;padding:9px 14px;cursor:pointer;${i === sel ? 'background:var(--bg3)' : ''}`
      row.innerHTML = `<span style="width:20px;text-align:center">${it.icon}</span><span style="flex:1;color:var(--text);font-size:13px">${escAttr(it.label)}</span><span style="font-size:11px;color:var(--text3)">${it.kind === 'app' ? 'App' : it.kind === 'action' ? 'Action' : 'Workspace'}</span>`
      row.onmouseenter = () => { sel = i; render() }
      row.onclick = () => choose(i)
      list.appendChild(row)
    })
  }
  function choose(i) { const it = filtered[i]; if (!it) return; close(); if (it.kind === 'action') it.run(); else if (it.kind === 'app') setView({ type: 'app', name: it.name }); else selectBoard(it.id) }
  function close() { ov.remove(); document.removeEventListener('keydown', onKey, true) }
  function onKey(e) {
    if (e.key === 'Escape') { e.preventDefault(); close() }
    else if (e.key === 'ArrowDown') { e.preventDefault(); sel = Math.min(sel + 1, filtered.length - 1); render() }
    else if (e.key === 'ArrowUp') { e.preventDefault(); sel = Math.max(sel - 1, 0); render() }
    else if (e.key === 'Enter' && !e.ctrlKey && !e.metaKey) { e.preventDefault(); choose(sel) }
  }
  input.addEventListener('input', () => { const q = input.value.toLowerCase(); filtered = all.filter(it => it.label.toLowerCase().includes(q)); sel = 0; render() })
  document.addEventListener('keydown', onKey, true)
  ov.addEventListener('click', e => { if (e.target === ov) close() })
  render(); input.focus()
}
document.addEventListener('keydown', e => {
  if ((e.metaKey || e.ctrlKey) && (e.key === 'k' || e.key === 'K')) { e.preventDefault(); openCmdK() }
  // Ctrl+Enter (or ⌘+Enter) toggles the workspace terminal. It replaced Ctrl+`,
  // which costs AltGr+7 then space on an AZERTY keyboard. Every other Enter handler
  // — chat, dialogs, command palette — now ignores the key while Ctrl/⌘ is held, so
  // the shortcut can never fire an action *and* open the terminal.
  else if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') { e.preventDefault(); toggleTerm() }
  // Ctrl+J (or ⌘+J) toggles the chat drawer — the browser's downloads-panel default
  // is worth overriding here, and the key is reachable without AltGr on AZERTY.
  else if ((e.metaKey || e.ctrlKey) && (e.key === 'j' || e.key === 'J')) { e.preventDefault(); toggleChat() }
})

// ─── Workspace terminal (interactive PTY via xterm.js over WebSocket) ────────────
// Hidden bottom panel toggled with Ctrl+Enter. A real shell in the agent's workspace
// container; the session persists while the page stays open.
let termVisible = false, term = null, termFit = null, termWs = null
function termPanel() {
  let p = document.getElementById('term-panel')
  if (p) return p
  p = document.createElement('div'); p.id = 'term-panel'
  p.innerHTML = `<div id="term-head"><span>Terminal — agent workspace</span><span style="flex:1"></span><span id="term-hint">Ctrl+Enter to toggle</span><button id="term-close" title="Close">✕</button></div><div id="term-body"></div>`
  document.body.appendChild(p)
  p.querySelector('#term-close').onclick = () => toggleTerm(false)
  return p
}
function termTheme() {
  const cs = getComputedStyle(document.documentElement)
  const v = (n, d) => (cs.getPropertyValue(n).trim() || d)
  return { background: v('--bg', '#0b0d12'), foreground: v('--text', '#dce0e8'), cursor: v('--accent', '#7c9bff'), cursorAccent: v('--bg', '#0b0d12'), selectionBackground: v('--accent-dim', 'rgba(124,155,255,.35)') }
}
function termSendResize() {
  if (termWs && termWs.readyState === 1 && term) termWs.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }))
}
function termConnect() {
  const body = termPanel().querySelector('#term-body')
  if (!term) {
    const cs = getComputedStyle(document.documentElement)
    term = new Terminal({ fontFamily: cs.getPropertyValue('--mono').trim() || 'monospace', fontSize: 13, cursorBlink: true, theme: termTheme(), scrollback: 5000 })
    termFit = new FitAddon.FitAddon(); term.loadAddon(termFit)
    term.open(body)
    term.onData(d => { if (termWs && termWs.readyState === 1) termWs.send(new TextEncoder().encode(d)) })
    term.onResize(() => termSendResize())
    window.addEventListener('resize', () => { if (termVisible && termFit) { try { termFit.fit() } catch (_) {} } })
  }
  if (!termWs || termWs.readyState > 1) {
    const proto = location.protocol === 'https:' ? 'wss' : 'ws'
    termWs = new WebSocket(`${proto}://${location.host}/api/terminal`)
    termWs.binaryType = 'arraybuffer'
    termWs.onopen = () => termSendResize()
    termWs.onmessage = (e) => term.write(typeof e.data === 'string' ? e.data : new Uint8Array(e.data))
    termWs.onclose = () => { if (term) term.write('\r\n\x1b[90m[session closed — reopen to reconnect]\x1b[0m\r\n') }
  }
}
function toggleTerm(force) {
  // A shell in the tools container is reserved for admins. The server enforces it;
  // this stops the shortcut from opening a panel that would only show a 403.
  if (!ME.isAdmin || !ME.terminalAvailable) return
  const show = force == null ? !termVisible : force
  const p = termPanel(); termVisible = show; p.classList.toggle('open', show)
  if (show) { termConnect(); setTimeout(() => { try { termFit.fit() } catch (_) {} ; term.focus(); termSendResize() }, 60) }
}
window.addEventListener('prism-theme-change', () => { if (term) term.options.theme = termTheme() })
window.toggleTerm = toggleTerm


// ─── Unread mail badge on the rail Email icon ────────────────────────────────────
let mailBadgeGeneration = 0
async function refreshMailBadge() {
  const generation = ++mailBadgeGeneration
  if (DISABLED_APPS.has('email')) return
  try {
    const response = await fetch('/api/email/unread', { cache: 'no-store' })
    if (!response.ok) return
    const { count } = await response.json()
    if (generation !== mailBadgeGeneration || DISABLED_APPS.has('email')) return
    const iconEl = document.querySelector('.rail-item[data-app="email"] .rail-icon')
    if (!iconEl) return
    let b = iconEl.querySelector('.rail-badge')
    if (count > 0) {
      if (!b) { b = document.createElement('span'); b.className = 'rail-badge'; iconEl.appendChild(b) }
      b.textContent = count > 99 ? '99+' : String(count)
    } else if (b) { b.remove() }
  } catch {}
}

function renderBoardList(sessions) {
  const host = document.getElementById('rail-boards')
  if (!host) return
  host.innerHTML = ''
  for (const sess of sessions) {
    if (sess.id === ASSISTANT) continue   // shown as the dedicated top item
    const item = document.createElement('button')
    item.className = 'rail-item'
    item.dataset.boardId = sess.id
    if (currentView.type === 'board' && sess.id === currentSessionID) item.classList.add('active')
    item.title = sess.name
    item.onclick = () => selectBoard(sess.id)

    const icon = document.createElement('span')
    icon.className = 'rail-icon'
    const ic = getWorkspaceIcon(sess.id)
    if (ic && WS_ICONS[ic]) icon.innerHTML = wsIconSvg(ic)
    else if (ic) icon.textContent = ic                      // legacy emoji value
    else icon.innerHTML = wsIconSvg('layout')
    const label = document.createElement('span')
    label.className = 'rail-label'
    label.textContent = sess.name
    item.append(icon, label)
    if (['running','waiting_for_input','waiting_for_approval'].includes(sess.runStatus)) {
      const badge = document.createElement('span')
      badge.className = 'rail-badge'
      badge.textContent = sess.runStatus.startsWith('waiting') ? '…' : '●'
      badge.title = sess.runStatus.startsWith('waiting') ? 'Waiting for your input' : 'Agent working'
      icon.appendChild(badge)
      item.title += ' — ' + badge.title
    }

    const rename = document.createElement('span')
    rename.className = 'rail-board-act'
    rename.title = 'Edit'
    rename.textContent = '✎'
    rename.onclick = (e) => { e.stopPropagation(); editWorkspace(sess) }
    item.appendChild(rename)

    if (sess.id !== currentSessionID) {
      const del = document.createElement('span')
      del.className = 'rail-board-act'
      del.title = 'Delete'
      del.textContent = '×'
      del.onclick = async (e) => {
        e.stopPropagation()
        try {
          const preview = await PrismResources.request(sess.id, null, { board: 'true' })
          const ids = await PrismResources.confirm(`Delete “${sess.name}”`, preview, true)
          if (ids === null) return
          const response = await fetch(`/api/sessions/${encodeURIComponent(sess.id)}`, {
            method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ resources: ids }),
          })
          const text = await response.text()
          let result
          try { result = JSON.parse(text) } catch {}
          if (!response.ok) throw new Error(result?.error || text || 'Workspace deletion failed.')
          showToast({ title: 'Workspace deleted', message: PrismResources.summary(result || {}), level: 'info' })
          await loadSessions()
        } catch (error) { showToast({ title: 'Deletion failed', message: error.message, level: 'error' }) }
      }
      item.appendChild(del)
    }
    host.appendChild(item)
  }
}

function selectBoard(id) {
  setView({ type: 'board', workspace: id })
  loadSessions()
}

function promptNewSession() {
  let selected = ''
  const ov = document.createElement('div')
  ov.style.cssText = 'position:fixed;inset:0;background:rgba(0,0,0,.5);z-index:700;display:flex;align-items:center;justify-content:center'
  const dlg = document.createElement('div')
  dlg.style.cssText = 'width:min(380px,92vw);background:var(--bg1);border:1px solid var(--border2);border-radius:12px;padding:16px;display:flex;flex-direction:column;gap:12px'
  dlg.innerHTML = `
    <div style="font-weight:600;color:var(--text)">New workspace</div>
    <label style="font-size:11px;color:var(--text2)">Name<input id="nw-name" type="text" placeholder="e.g. Research" style="width:100%;margin-top:4px;background:var(--bg2);color:var(--text);border:1px solid var(--border2);border-radius:6px;padding:6px 8px;box-sizing:border-box"></label>
    <div style="font-size:11px;color:var(--text2)">Icon</div>
    <div id="nw-icons" style="display:grid;grid-template-columns:repeat(8,1fr);gap:6px;max-height:170px;overflow-y:auto"></div>
    <div class="nw-err" style="color:var(--red);font-size:12px;min-height:14px"></div>
    <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:4px">
      <button id="nw-cancel" style="background:var(--bg2);border:1px solid var(--border2);color:var(--text2);border-radius:6px;padding:5px 12px;cursor:pointer">Cancel</button>
      <button id="nw-save" style="background:var(--accent);color:#fff;border:none;border-radius:6px;padding:5px 14px;cursor:pointer">Create</button>
    </div>`
  ov.appendChild(dlg); document.body.appendChild(ov)

  const grid = dlg.querySelector('#nw-icons')
  function paint() { grid.querySelectorAll('button').forEach(b => { b.style.borderColor = b.dataset.ic === selected ? 'var(--accent)' : 'var(--border2)'; b.style.color = b.dataset.ic === selected ? 'var(--accent)' : 'var(--text2)' }) }
  for (const name of ['', ...Object.keys(WS_ICONS)]) {
    const b = document.createElement('button'); b.type = 'button'; b.dataset.ic = name
    b.style.cssText = 'aspect-ratio:1;background:var(--bg2);border:1px solid var(--border2);border-radius:7px;display:flex;align-items:center;justify-content:center;cursor:pointer;color:var(--text2)'
    b.innerHTML = name ? wsIconSvg(name).replace('viewBox', 'width="17" height="17" viewBox') : '<span style="font-size:10px">none</span>'
    b.onclick = () => { selected = name; paint() }
    grid.appendChild(b)
  }
  paint()

  const close = () => ov.remove()
  ov.addEventListener('click', e => { if (e.target === ov) close() })
  dlg.querySelector('#nw-cancel').onclick = close
  dlg.querySelector('#nw-save').onclick = async () => {
    const name = dlg.querySelector('#nw-name').value.trim()
    if (!name) { dlg.querySelector('.nw-err').textContent = 'Name is required.'; return }
    try {
      const res = await fetch('/api/sessions', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name })
      })
      const data = await res.json()
      if (selected) setWorkspaceIcon(data.id, selected)
      close()
      setView({ type: 'board', workspace: data.id })
      loadSessions()
    } catch (e) {
      dlg.querySelector('.nw-err').textContent = 'Failed: ' + e.message
    }
  }
  setTimeout(() => dlg.querySelector('#nw-name').focus(), 50)
}

// Wire the rail app buttons.
document.querySelectorAll('.rail-item[data-app]').forEach(btn => {
  btn.addEventListener('click', () => setView({ type: 'app', name: btn.dataset.app }))
})

window.promptNewSession = promptNewSession

// ─── File / Image upload ──────────────────────────────────────────────────────

// Images also go to vision; other files are saved, with extracted text when available.
function addAttachment(file) {
  if (!file) return
  if (file.type.startsWith('image/')) {
    return addImageFromFile(file)
  } else {
    return addFileAttachment(file)
  }
}
window.addAttachment = addAttachment

function attachmentDraft(session) {
  if(session===currentSessionID)return {images:pendingImages,files:pendingFiles}
  if(!chatDrafts.has(session))chatDrafts.set(session,{text:'',images:[],files:[]})
  return chatDrafts.get(session)
}

function addImageFromFile(file) {
  const session=currentSessionID
  if (!file || !file.type.startsWith('image/')) return
  const reader = new FileReader()
  reader.onload = e => {
    const b64 = e.target.result.split(',')[1]
    attachmentDraft(session).images.push({ data: b64, name: file.name })
    if(session===currentSessionID)renderPreviews()
  }
  reader.readAsDataURL(file)
}

async function addFileAttachment(file) {
  const session=currentSessionID
  const form = new FormData()
  form.append('file', file)
  try {
    const res = await fetch('/api/chat/upload?session='+encodeURIComponent(session), { method: 'POST', body: form })
    if (!res.ok) {
      const msg = await res.text()
      PrismModal.alert(`Could not attach "${file.name}": ${msg}`, { title: "Attachment" })
      return
    }
    const { name, text, path } = await res.json()
    attachmentDraft(session).files.push({ name, text, path })
    if(session===currentSessionID)renderPreviews()
  } catch (err) {
    PrismModal.alert(`Could not attach "${file.name}": ${err}`, { title: "Attachment" })
  }
}

function renderPreviews() {
  const container = document.getElementById('image-previews')
  if (!container) return
  container.innerHTML = ''
  if (pendingImages.length === 0 && pendingFiles.length === 0) {
    container.style.display = 'none'
    return
  }
  container.style.display = 'flex'
  pendingImages.forEach(({ data: b64 }, i) => {
    const wrap = document.createElement('div')
    wrap.className = 'img-preview-wrap'
    const img = document.createElement('img')
    img.src = 'data:image/png;base64,' + b64
    const btn = document.createElement('button')
    btn.className = 'img-preview-remove'
    btn.textContent = '×'
    btn.title = 'Remove'
    btn.addEventListener('click', () => { pendingImages.splice(i, 1); renderPreviews() })
    wrap.appendChild(img)
    wrap.appendChild(btn)
    container.appendChild(wrap)
  })
  pendingFiles.forEach((f, i) => {
    const chip = document.createElement('div')
    chip.className = 'file-preview-chip'
    chip.title = f.name
    chip.innerHTML = `<span class="file-preview-name">📄 ${escHtml(f.name)}</span>`
    const btn = document.createElement('button')
    btn.className = 'img-preview-remove'
    btn.textContent = '×'
    btn.title = 'Remove'
    btn.addEventListener('click', () => { pendingFiles.splice(i, 1); renderPreviews() })
    chip.appendChild(btn)
    container.appendChild(chip)
  })
}

// Paste files, including screenshots, while leaving ordinary text paste alone.
document.addEventListener('paste', e => {
  if (!chatOpen) return
  const items = e.clipboardData?.items
  if (!items) return
  for (const item of items) {
    if (item.kind === 'file') {
      const file = item.getAsFile()
      if (!file) continue
      addAttachment(file)
      e.preventDefault()
    }
  }
})

// ─── Shared config helpers (read by app.js when sending chat messages) ────────

function getDisabledTools() { return PrismToolPreferences.read().disabled || [] }

// ─── Model selector ───────────────────────────────────────────────────────────

window.setModel = function(model) { send({ type: 'set_model', model }) }

// ─── Tool approval mode ───────────────────────────────────────────────────────
// "auto" (default) runs tool calls immediately; "manual" pauses before each one
// until it's approved in chat. The saved preference initializes this connection.
// A change from another page never silently enables tools on an active socket.
let approvalMode = 'auto'
let approvalInitialized = PrismPreferences.isReady()
approvalMode = PrismPreferences.getItem('prism-approval') === 'manual' ||
  (!PrismPreferences.getItem('prism-approval') && PrismPreferences.legacyManualApproval()) ? 'manual' : 'auto'

window.setApprovalMode = function(mode) {
  approvalMode = mode === 'manual' ? 'manual' : 'auto'
  try { PrismPreferences.setItem('prism-approval', approvalMode) } catch (_) {}
  syncApprovalSelect()
  send({ type: 'approval_mode', content: approvalMode })
}

function syncApprovalSelect() {
  const sel = document.getElementById('approval-select')
  if (!sel) return
  sel.value = approvalMode
  sel.classList.toggle('manual', approvalMode === 'manual')
}

// The FULL tool input, untruncated — what a manual approval is actually
// approving. The header's one-line summary is CSS-ellipsized, so it must
// never be the only place the arguments appear.
function fullToolInput(tool, input) {
  try {
    const inp = typeof input === 'string' ? JSON.parse(input) : input
    if (!inp) return ''
    if (tool === 'exec_command' && inp.command) return '$ ' + inp.command
    if (tool === 'write_file' && inp.path) return `→ ${inp.path}\n${inp.content ?? ''}`
    return JSON.stringify(inp, null, 2)
  } catch { return String(input ?? '') }
}

function appendApprovalRequest(msg) {
  const out = document.getElementById('tool-out-' + msg.id)
  if (!out) return
  const block = out.closest('.tool-block')
  if (!block) return
  // Show the complete command/arguments while waiting: approving something
  // you can't read isn't approving.
  out.classList.add('approval')
  out.textContent = fullToolInput(msg.tool, msg.input) || '(no arguments)'
  const bar = document.createElement('div')
  bar.className = 'tool-approve-bar'
  bar.id = 'tool-approve-' + msg.id
  bar.innerHTML = `<span class="ta-waiting">Waiting for your approval…</span><button class="ta-approve">✓ Approve</button><button class="ta-reject">✕ Reject</button>`
  const answer = (verdict) => {
    if (send({ type: 'approval_response', id: msg.id, content: verdict })) globalThis.PrismAgentActivity?.resume()
    bar.remove()
    const o = document.getElementById('tool-out-' + msg.id)
    if (o && verdict === 'approve') { o.classList.remove('approval'); o.innerHTML = '<span class="tool-spinner"></span> Running…' }
  }
  bar.querySelector('.ta-approve').addEventListener('click', () => answer('approve'))
  bar.querySelector('.ta-reject').addEventListener('click', () => answer('reject'))
  block.appendChild(bar)
  scrollChat(true)
}

function setCurrentModel(model) {
  const sel = document.getElementById('model-select')
  let found = false
  for (const opt of sel.options) { if (opt.value === model) { found = true; break } }
  if (!found) {
    const opt = document.createElement('option')
    opt.value = model; opt.textContent = model
    sel.appendChild(opt)
  }
  sel.value = model
}

async function loadModels() {
  try {
    const resp = await fetch('/api/models')
    const data = await resp.json()
    const sel = document.getElementById('model-select')
    const current = sel.value
    sel.innerHTML = ''
    for (const m of (data.models || [])) {
      const opt = document.createElement('option')
      opt.value = m; opt.textContent = data.labels?.[m] || m
      sel.appendChild(opt)
    }
    if (current) sel.value = current
  } catch {}
}

// ─── Status badge ─────────────────────────────────────────────────────────────

function setContainerBadge(status) {
  const badge = document.getElementById('container-badge')
  badge.className = 'badge'
  const map = {
    running:     ['badge-running', 'running'],
    available:   ['badge-running', 'available'],
    exited:      ['badge-stopped', 'stopped'],
    'not found': ['badge-unknown', 'not found'],
    unavailable: ['badge-unknown', 'unavailable'],
  }
  const [cls, label] = map[status] || ['badge-unknown', status]
  badge.classList.add(cls)
  badge.title = 'Container: ' + label
}

// ─── Markdown ─────────────────────────────────────────────────────────────────

function renderMarkdown(text) {
  if (!text) return ''

  let prefixHtml = ''

  // Complete thinking/thought blocks → collapsible details
  text = text.replace(/<th(?:inking|ought|ink)>([\s\S]*?)<\/th(?:inking|ought|ink)>/gi, (_, content) => {
    const trimmed = content.trim()
    if (!trimmed) return ''
    prefixHtml += `<details class="thinking-block"><summary><span class="thinking-icon">💭</span> Reasoning</summary><div class="thinking-content">${escHtml(trimmed).replace(/\n/g, '<br>')}</div></details>`
    return ''
  })

  // Incomplete thinking block during streaming → animated indicator
  let activelyThinking = false
  if (/<th(?:inking|ought|ink)>/i.test(text)) {
    text = text.replace(/<th(?:inking|ought|ink)>[\s\S]*$/i, '')
    activelyThinking = true
  }

  text = text.trim()

  if (!text && !prefixHtml && !activelyThinking) return ''

  let result = prefixHtml
  if (activelyThinking) {
    result += '<div class="thinking-indicator"><span class="thinking-dots"></span>Thinking…</div>'
  }

  if (!text) return result

  text = window.PrismSmileys?.text(text) ?? text

  // A missing parser or sanitizer must still leave the reply readable and inert.
  const plainHtml = escHtml(text).replace(/\n/g, '<br>')
  const markdown = window.marked
  const sanitizer = window.DOMPurify
  if (typeof markdown?.parse !== 'function' || typeof sanitizer?.sanitize !== 'function' || sanitizer.isSupported === false) {
    return result + plainHtml
  }

  // Extract math blocks before marked so it doesn't mangle underscores/stars in LaTeX
  const mathBlocks = []
  // Private-use chars, not \x00: the HTML parser DOMPurify runs would turn a
  // null byte into U+FFFD and the placeholders would never be found again.
  const placeholder = (i) => `\uE000MATH${i}\uE000`
  text = text.replace(/\$\$([\s\S]*?)\$\$/g, (_, inner) => {
    mathBlocks.push({ inner, display: true })
    return placeholder(mathBlocks.length - 1)
  })
  text = text.replace(/\$([^\$\n]+?)\$/g, (_, inner) => {
    mathBlocks.push({ inner, display: false })
    return placeholder(mathBlocks.length - 1)
  })

  let html
  // marked passes raw HTML through. Model output quotes web pages, emails and
  // RAG chunks verbatim, so an <img onerror> in any of those would run here.
  try {
    html = sanitizer.sanitize(markdown.parse(text, { breaks: true, gfm: true }))
  } catch {
    return result + plainHtml
  }

  // Restore math blocks as KaTeX-rendered HTML
  html = html.replace(/\uE000MATH(\d+)\uE000/g, (match, i) => {
    const block = mathBlocks[Number(i)]
    if (!block) return match
    const { inner, display } = block
    try {
      return window.katex.renderToString(inner, { displayMode: display, throwOnError: false, output: 'html', trust: false })
    } catch { return escHtml(display ? `$$${inner}$$` : `$${inner}$`) }
  })

  result += html
  return result
}

function escHtml(str) {
  if (!str) return ''
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
}

// ─── Emoji picker ─────────────────────────────────────────────────────────────

const EMOJI_CATEGORIES = [
  { icon: '😊', name: 'Smileys',    emojis: ['😊','😂','😍','🥰','😎','🤔','😅','🤣','😭','😤','🥲','😏','🤩','😴','🤯','🙄','😬','🤗','😇','🥳','😆','😋','🤭','🫠','😮','😱','😰','😓','🥺','😜'] },
  { icon: '👍', name: 'Gestures',  emojis: ['👍','👎','👏','🙌','🤝','💪','✌️','🤞','🫡','🫶','❤️','💯','🔥','✨','🎉','🎊','👀','💡','💥','🌟','⚡','🏆','🚀','💬','📌'] },
  { icon: '🐶', name: 'Animals',   emojis: ['🐶','🐱','🐭','🐹','🐼','🦊','🐻','🐨','🦁','🐯','🐸','🐧','🐦','🦆','🦅','🦉','🦋','🐝','🦀','🐬','🐳','🦓','🐙','🦑','🦜'] },
  { icon: '🍕', name: 'Food',      emojis: ['🍕','🍔','🍟','🌮','🍜','🍣','🍱','🍦','🎂','🍩','🍪','🍫','☕','🧃','🍺','🥂','🍷','🧁','🍳','🥑','🥐','🍉','🍓','🫐','🥝'] },
  { icon: '💻', name: 'Objects',   emojis: ['💻','📱','🎮','📷','🎵','🎧','📚','📝','💰','🔑','🎯','🌈','⭐','🌙','☀️','🌊','🏔️','🌸','🎸','🛸','🏠','⌚','🔭','🧲','🎲'] },
  { icon: '✅', name: 'Symbols',   emojis: ['✅','❌','⚠️','ℹ️','🔴','🟠','🟡','🟢','🔵','🟣','🔶','🔷','💠','▶️','⏸️','⏹️','🔁','🔀','📌','🏷️','🔖','🔔','❓','❗','➕'] },
]

let emojiPickerEl = null
let emojiPickerOpen = false

function buildEmojiPicker() {
  if (emojiPickerEl) return

  const picker = document.createElement('div')
  picker.className = 'emoji-picker'

  const tabs = document.createElement('div')
  tabs.className = 'emoji-tabs'

  const grid = document.createElement('div')
  grid.className = 'emoji-grid'

  EMOJI_CATEGORIES.forEach((cat, i) => {
    const tab = document.createElement('button')
    tab.className = 'emoji-tab' + (i === 0 ? ' active' : '')
    tab.title = cat.name
    tab.textContent = cat.icon
    tab.onclick = () => {
      tabs.querySelectorAll('.emoji-tab').forEach(t => t.classList.remove('active'))
      tab.classList.add('active')
      fillEmojiGrid(grid, cat.emojis)
    }
    tabs.appendChild(tab)
  })

  fillEmojiGrid(grid, EMOJI_CATEGORIES[0].emojis)
  picker.appendChild(tabs)
  picker.appendChild(grid)

  document.addEventListener('click', e => {
    if (emojiPickerOpen && !picker.contains(e.target) && e.target.id !== 'emoji-btn') {
      picker.style.display = 'none'
      emojiPickerOpen = false
    }
  })

  document.getElementById('chat-input-area').appendChild(picker)
  emojiPickerEl = picker
}

function fillEmojiGrid(grid, emojis) {
  grid.innerHTML = ''
  const shortcuts = Object.entries(window.PrismSmileys?.shortcuts || {})
  emojis.forEach(emoji => {
    const btn = document.createElement('button')
    btn.className = 'emoji-item'
    btn.textContent = emoji
    btn.title = shortcuts.filter(([alias, value]) => value === emoji && /^:[\w+-]+:$/.test(alias)).slice(0, 3).map(([alias]) => alias).join(' ') || emoji
    btn.onclick = () => insertEmoji(emoji)
    grid.appendChild(btn)
  })
}

window.toggleEmojiPicker = function() {
  buildEmojiPicker()
  emojiPickerOpen = !emojiPickerOpen
  emojiPickerEl.style.display = emojiPickerOpen ? 'flex' : 'none'
}

function insertEmoji(emoji) {
  const ta = document.getElementById('chat-input')
  const start = ta.selectionStart
  const end = ta.selectionEnd
  ta.value = ta.value.slice(0, start) + emoji + ta.value.slice(end)
  ta.selectionStart = ta.selectionEnd = start + emoji.length
  ta.focus()
  ta.dispatchEvent(new Event('input'))
}

// ─── File editor ──────────────────────────────────────────────────────────────

let editorPath = null
let cmEditor = null
let editorGeneration = 0

const EXT_MODE = {
  js: 'javascript', mjs: 'javascript', cjs: 'javascript',
  ts: { name: 'javascript', typescript: true },
  jsx: { name: 'javascript', jsx: true },
  tsx: { name: 'javascript', typescript: true, jsx: true },
  json: { name: 'javascript', json: true },
  py: 'python',
  go: 'go',
  css: 'css',
  html: 'htmlmixed', htm: 'htmlmixed',
  xml: 'xml', svg: 'xml',
  md: 'markdown', markdown: 'markdown',
  sh: 'shell', bash: 'shell', zsh: 'shell',
  yaml: 'yaml', yml: 'yaml',
  toml: 'toml',
}

function editorMode(path) {
  const ext = (path.split('.').pop() || '').toLowerCase()
  return EXT_MODE[ext] || null
}

function initCodeMirror() {
  if (cmEditor) return
  cmEditor = CodeMirror(document.getElementById('editor-codemirror'), {
    theme: 'dracula',
    lineNumbers: true,
    indentUnit: 2,
    tabSize: 2,
    indentWithTabs: false,
    lineWrapping: false,
    autofocus: false,
    extraKeys: {
      'Ctrl-S': () => editorSave(),
      'Cmd-S':  () => editorSave(),
      'Escape': () => closeEditor(),
      Tab: cm => {
        if (cm.somethingSelected()) cm.indentSelection('add')
        else cm.replaceSelection('  ', 'end')
      },
    },
  })
}

function showCodeEditor(content, focus, selection) {
  initCodeMirror()
  document.getElementById('editor-plain').style.display = 'none'
  document.getElementById('editor-codemirror').style.display = ''
  cmEditor.setOption('mode', editorMode(editorPath))
  cmEditor.setValue(content)
  cmEditor.clearHistory()
  if (selection) {
    cmEditor.setSelection(cmEditor.posFromIndex(selection.start), cmEditor.posFromIndex(selection.end))
    cmEditor.scrollTo(selection.left, selection.top)
  }
  const generation = editorGeneration
  setTimeout(() => {
    if (!editorPath || generation !== editorGeneration) return
    cmEditor.refresh()
    if (focus) cmEditor.focus()
  }, 50)
}

async function loadCodeEditor(generation) {
  try {
    await window.PrismCodeEditor.load()
    if (!editorPath || generation !== editorGeneration) return
    const plain = document.getElementById('editor-plain')
    showCodeEditor(plain.value, document.activeElement === plain, {
      start: plain.selectionStart, end: plain.selectionEnd, left: plain.scrollLeft, top: plain.scrollTop,
    })
    const status = document.getElementById('editor-status')
    if (status.textContent === 'Loading editor…') status.textContent = ''
    document.getElementById('editor-retry-btn').style.display = 'none'
  } catch (_) {
    if (!editorPath || generation !== editorGeneration) return
    document.getElementById('editor-status').textContent = 'Syntax highlighting unavailable.'
    document.getElementById('editor-retry-btn').style.display = ''
  }
}

function openEditor(path, content) {
  const generation = ++editorGeneration
  editorPath = path
  document.getElementById('editor-filename').textContent = path
  document.getElementById('editor-status').textContent = ''
  document.getElementById('editor-overlay').classList.add('visible')
  document.getElementById('editor-panel').classList.add('open')
  document.getElementById('editor-retry-btn').style.display = 'none'
  if (cmEditor) {
    showCodeEditor(content, true)
  } else {
    const plain = document.getElementById('editor-plain')
    document.getElementById('editor-codemirror').style.display = 'none'
    plain.value = content
    plain.style.display = ''
    plain.focus()
    document.getElementById('editor-status').textContent = 'Loading editor…'
    loadCodeEditor(generation)
  }
}

window.closeEditor = function() {
  editorGeneration++
  editorPath = null
  document.getElementById('editor-overlay').classList.remove('visible')
  document.getElementById('editor-panel').classList.remove('open')
}

window.editorSave = function() {
  if (!editorPath) return
  const content = cmEditor ? cmEditor.getValue() : document.getElementById('editor-plain').value
  send({ type: 'file_save', path: editorPath, data: { content } })
}

window.retryEditor = function() {
  if (!editorPath || cmEditor) return
  document.getElementById('editor-retry-btn').style.display = 'none'
  document.getElementById('editor-status').textContent = 'Loading editor…'
  loadCodeEditor(editorGeneration)
}

window.editorPlainKey = function(event) {
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 's') {
    event.preventDefault()
    editorSave()
  } else if (event.key === 'Escape') {
    event.preventDefault()
    event.stopPropagation()
    closeEditor()
  } else if (event.key === 'Tab' && !event.ctrlKey && !event.metaKey && !event.altKey) {
    event.preventDefault()
    const plain = event.target
    plain.setRangeText('  ', plain.selectionStart, plain.selectionEnd, 'end')
  }
}

function editorOnSaved(path) {
  if (editorPath !== path) return
  const el = document.getElementById('editor-status')
  el.textContent = '✓ Saved'
  const generation = editorGeneration
  setTimeout(() => { if (generation === editorGeneration && el.textContent === '✓ Saved') el.textContent = '' }, 2500)
}

// Listen for postMessage calls from widget iframes (Dashboard API)
window.addEventListener('message', e => {
  // Only our own frames (widgets, apps, settings) may drive the dashboard. A
  // third-party page embedded inside a widget can postMessage(…, '*') to
  // window.top just as easily, and 'sendChat' would hand it the agent.
  const remoteWidget = widgetForMessage(e)
  if (e.origin !== location.origin && !remoteWidget) return
  const d = e.data
  if (!d || !d.type) return
  if (d.type === 'room-activity') {
    const frame = document.getElementById('app-frame')
    const group = Number(d.group)
    if (e.origin !== location.origin || e.source !== frame?.contentWindow || currentView?.type !== 'app' || currentView.name !== 'room' || !Number.isSafeInteger(group) || group <= 0 || group !== activeRoomGroup) return
    if (d.reset) globalThis.PrismAgentActivity?.reset('room')
    else globalThis.PrismAgentActivity?.handle(d.event, 'room')
    return
  }
  if (d.type === 'editor-ready') {
    markEditorReady(e.source, d.app)
    return
  }
  if (d.type === 'prism-widget-ready' && remoteWidget) {
    e.source.postMessage({type:'prism-theme',vars:window.PrismTheme.currentVars()}, e.origin)
    authorizeWidget(remoteWidget, e.source, e.origin, true)
    return
  }
  if (d.type === 'prism-widget-content-ready' && remoteWidget) {
    remoteWidget.contentReady = true
    e.source.postMessage({type:'prism-theme',vars:window.PrismTheme.currentVars()}, e.origin)
    return
  }
  if (d.type === 'prism-widget-load-error' && remoteWidget) {
    widgetLoadingError(remoteWidget)
    return
  }
  if (d.type === 'prism-widget-theme-ready' && remoteWidget) {
    revealThemedWidget(remoteWidget, e.source, e.origin, d.theme)
    return
  }
  if (d.type === 'prism-widget-storage-migrated' && remoteWidget) {
    acknowledgeWidgetStorage(remoteWidget.storageMigration, d.keys, e.origin)
    delete remoteWidget.storageMigration
    return
  }
  if (d.type === 'prism-widget-authorization-needed' && remoteWidget) {
    authorizeWidget(remoteWidget, e.source, e.origin, false)
    return
  }
  if (d.type === 'editor-response') {
    const pending = pendingEditorRequests.get(d.id)
    if (!pending || pending.source !== e.source || pending.socket !== ws) return
    clearTimeout(pending.timer); pendingEditorRequests.delete(d.id)
    const active = document.getElementById('app-frame')?.contentWindow === e.source && currentView?.type === 'app'
    send({type:'editor_response', id:d.id, data:active ? d.result : {error:'The active app changed. Read the editor again.'}})
  } else if (d.type === 'open-reference' && typeof d.href === 'string') {
    const ownedFrame = document.getElementById('app-frame')?.contentWindow === e.source ||
      [...widgets.values()].some(rec => rec.el?.querySelector('.widget-body iframe')?.contentWindow === e.source)
    if (ownedFrame) {
      const view = window.PrismLinks?.parse(d.href)
      if (view) openPrismReference(view)
    }
  } else if (d.type === 'open-agent-draft' && e.source === document.getElementById('app-frame')?.contentWindow && typeof d.text === 'string') {
    const text = d.text.slice(0,16000), group = Number(d.group)
    if (group > 0) {
      if (!Number.isSafeInteger(group) || !MY_GROUPS.some(g => Number(g.groupId) === group)) {
        showToast({title:'Room',message:'This group is not available to your account.',level:'error'}); return
      }
      if(chatOpen)toggleChat()
      const draft = {group, text}
      pendingRoomDraft = draft
      Promise.resolve(setView({type:'app',name:'room',group})).then(opened => {
        if (opened === false && pendingRoomDraft === draft) pendingRoomDraft = null
      })
    } else {
      if (!chatOpen) toggleChat()
      const input=document.getElementById('chat-input')
      if (input.value.trim()) { showToast({title:'Chat',message:'Your current draft is still in the chat. Send or clear it before preparing another question.',level:'info'}); return }
      input.value=text;autoResizeTextarea(input);input.focus()
    }
  } else if (d.type === 'room-ready' && e.source === document.getElementById('app-frame')?.contentWindow && currentView?.name === 'room') {
    const group = Number(d.group)
    if (e.origin !== location.origin || currentView.type !== 'app' || !Number.isSafeInteger(group) || group <= 0 || !MY_GROUPS.some(g => Number(g.groupId) === group)) return
    if (activeRoomGroup !== group) { activeRoomGroup = group; globalThis.PrismAgentActivity?.reset('room') }
    if (pendingRoomDraft && Number(d.group) === pendingRoomDraft.group) {
      e.source.postMessage({type:'room-draft',group:pendingRoomDraft.group,text:pendingRoomDraft.text},location.origin)
      pendingRoomDraft=null
    } else if(pendingRoomDraft) {
      pendingRoomDraft=null;showToast({title:'Room',message:'The requested group could not be opened. No question was sent.',level:'error'})
    }
  } else if (d.type === 'openFile' && d.path) {
    send({ type: 'file_open', path: d.path.replace(/^\/workspace\//, '') })
  } else if (d.type === 'open-settings' && e.origin === location.origin && e.source === document.getElementById('app-frame').contentWindow) {
    setView({ type: 'settings', tab: typeof d.tab === 'string' ? d.tab : 'profile' })
  } else if (d.type === 'close-settings') {
    setView({ type: 'board', workspace: lastWorkspace })
  } else if (d.type === 'context' && typeof d.text === 'string') {
    setContext(d.text)
  } else if (d.type === 'suggest' && Array.isArray(d.items)) {
    setSuggestions(d.items)
  } else if (d.type === 'mail-unread-changed') {
    refreshMailBadge()
  } else if (d.type === 'sendChat' && typeof d.text === 'string') {
    if (!chatOpen) toggleChat()
    sendChat({text:d.text,widget:{source:e.source,origin:e.origin,id:typeof d.id === 'string' ? d.id : null}})
  } else if (d.type === 'notify' && (d.title || d.message)) {
    fetch('/api/notify', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        session: currentSessionID,
        title: d.title || 'Widget',
        message: d.message || '',
        level: d.level || 'info'
      })
    }).then(r => r.json()).then(data => {
      receiveNotification({
        id: data.id,
        title: d.title || 'Widget',
        message: d.message || '',
        level: d.level || 'info',
        read: false,
        createdAt: new Date().toISOString()
      })
    }).catch(() => {
      showToast({ title: d.title || 'Widget', message: d.message, level: d.level || 'info' })
    })
  }
})

// ─── Chat drawer resize ────────────────────────────────────────────────────────

const DRAWER_WIDTH_KEY = 'chat-drawer-width'
const chatDrawer = document.getElementById('chat-drawer')

// Restore saved width
const savedDrawerWidth = PrismPreferences.getItem(DRAWER_WIDTH_KEY)
if (savedDrawerWidth) chatDrawer.style.width = savedDrawerWidth

window.addEventListener('prism-preferences-changed', event => {
  if (!event.detail?.remote) return
  if (event.detail.keys.includes(DRAWER_WIDTH_KEY)) chatDrawer.style.width = PrismPreferences.getItem(DRAWER_WIDTH_KEY) || ''
  if (event.detail.keys.includes(WS_ICON_KEY)) renderDock()
  // Preferences loaded by Retry after an initial connection failure.
  if (appInitialized && !ws && approvalInitialized === false && PrismPreferences.isReady()) connect()
})

{
  const handle = document.getElementById('chat-resize-handle')
  let resizing = false, startX = 0, startWidth = 0

  // While dragging, the cursor moves over the app/widget iframes which would
  // otherwise swallow mousemove events and make the drag stutter.
  const setIframePE = on => document.querySelectorAll('iframe').forEach(f => { f.style.pointerEvents = on ? '' : 'none' })

  handle.addEventListener('mousedown', e => {
    resizing = true
    startX = e.clientX
    startWidth = chatDrawer.offsetWidth
    handle.classList.add('dragging')
    document.body.style.cursor = 'ew-resize'
    document.body.style.userSelect = 'none'
    setIframePE(false)
    e.preventDefault()
  })

  document.addEventListener('mousemove', e => {
    if (!resizing) return
    // Right dock: drag left widens. Left dock: drag right widens.
    const left = document.documentElement.getAttribute('data-chat-side') === 'left'
    const delta = left ? (e.clientX - startX) : (startX - e.clientX)
    const newWidth = Math.min(Math.max(startWidth + delta, 300), window.innerWidth - 60)
    chatDrawer.style.width = newWidth + 'px'
  })

  document.addEventListener('mouseup', () => {
    if (!resizing) return
    resizing = false
    handle.classList.remove('dragging')
    document.body.style.cursor = ''
    document.body.style.userSelect = ''
    setIframePE(true)
    PrismPreferences.setItem(DRAWER_WIDTH_KEY, chatDrawer.style.width)
  })
}


// ─── Auth ─────────────────────────────────────────────────────────────────────

async function submitLogin() {
  const input = document.getElementById('login-input')
  const err   = document.getElementById('login-error')
  const btn   = document.getElementById('login-btn')
  err.style.display = 'none'
  btn.disabled = true
  btn.textContent = '…'
  try {
    const res = await fetch('/api/auth', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: input.value })
    })
    if (res.ok) {
      location.reload()
    } else {
      err.style.display = 'block'
      input.value = ''
      input.focus()
    }
  } finally {
    btn.disabled = false
    btn.textContent = 'Sign in'
  }
}

window.submitLogin = submitLogin

// ─── Init ─────────────────────────────────────────────────────────────────────

async function initApp() {
  const res  = await fetch('/api/auth')
  const data = await res.json()
  if (!data.authenticated) {
    document.getElementById('login-overlay').style.display = 'flex'
    document.getElementById('login-input').focus()
    return
  }

  // On mono-user password login the first anonymous preference request may
  // have failed. Resolve the saved workspace before opening its conversation.
  if (await PrismPreferences.ensureReady() && !ws) {
    lastWorkspace = PrismPreferences.getItem('active-workspace') || 'default'
    currentSessionID = lastWorkspace
  }
  await loadIdentity()
  applyDisabledApps()
  window.PrismTheme.populateSelect(document.getElementById('theme-select'))
  syncApprovalSelect()
  renderDock()
  updateSettingsLink()
  updateAdminLink()
  await loadSessions()
  const requestedApp = new URLSearchParams(location.search)
  const reference = window.PrismLinks?.parse(location.href)
  if (reference) {
    if (!await openPrismReference(reference)) setView({type:'board',workspace:lastWorkspace})
  } else if (requestedApp.get('view') === 'settings') {
    setView({ type: 'settings', tab: requestedApp.get('tab') || 'profile' })
    if (requestedApp.get('chat') === 'open' && !chatOpen) toggleChat()
  } else if (requestedApp.get('app') === 'telephony' && voxWorkspaceAvailable) {
    setView({ type: 'app', name: 'telephony', tab: requestedApp.get('tab'), group: requestedApp.get('group') })
  } else setView({ type: 'board', workspace: lastWorkspace })
  appInitialized = true
  if (!ws) connect()
  loadModels()
  setInterval(loadModels, 30000)
  setInterval(() => { if (!document.hidden) loadSessions() }, 10000)
  refreshMailBadge()
  setInterval(refreshMailBadge, 60000)

  // The tool-block header is one CSS-ellipsized line: click it to unfold the
  // full summary (delegated — covers live blocks and restored history alike).
  document.getElementById('chat-messages')?.addEventListener('click', e => {
    e.target.closest('.tool-block-input-inline')?.classList.toggle('expanded')
  })

  document.addEventListener('keydown', e => {
    if (e.key === 'Escape') {
      if (editorPath) closeEditor()
      else if (notifPanelOpen) toggleNotifPanel()
      else if (chatOpen) toggleChat()
    }
  })
}

initApp()

window.toggleChatSummary = () => PrismChatContext.toggle(currentSessionID)
