import RFB from './novnc/core/rfb.js';

const $ = (id) => document.getElementById(id);
const viewer = sessionStorage.getItem('viewer') || ('tab-' + Math.random().toString(36).slice(2, 10));
sessionStorage.setItem('viewer', viewer);

let state = null;
let current = null;   // selected host name
let rfb = null;
let reconnectTimer = null;

async function api(method, path, body) {
  const opts = { method, headers: { 'X-Viewer': viewer } };
  if (method !== 'GET') {
    opts.headers['X-AKC'] = '1';
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body || {});
  }
  const r = await fetch(path, opts);
  if (r.status === 401) { location.href = '/login'; throw new Error('logged out'); }
  const data = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(data.error || ('HTTP ' + r.status));
  return data;
}

function setStatus(text, cls) {
  const s = $('status');
  s.textContent = text;
  s.className = 'status ' + (cls || '');
}

function hostState(name) {
  return state && state.hosts.find((h) => h.name === name);
}

function iHaveControl(h) {
  return h && h.controller && h.controller.actor.kind === 'owner' && h.controller.actor.id === viewer;
}

function ctlLabel(h) {
  if (!h.controller) return 'free';
  const a = h.controller.actor;
  if (a.kind === 'owner') return a.id === viewer ? 'you have control' : 'owner (other tab)';
  return 'agent ' + a.id;
}

function render() {
  if (!state) return;
  // stop
  $('stopbanner').classList.toggle('hidden', !state.stopped);
  $('stop').disabled = state.stopped;
  $('stopinfo').textContent = state.stopped ? `Engaged by ${state.stopped_by} at ${new Date(state.stopped_at).toLocaleString()}.` : '';

  // hosts
  const ul = $('hosts');
  ul.replaceChildren();
  for (const h of state.hosts) {
    const li = document.createElement('li');
    li.className = 'host' + (h.name === current ? ' selected' : '') + (h.path === 'none' ? ' nopath' : '');
    const title = document.createElement('div');
    title.className = 'hname';
    title.textContent = h.name;
    const meta = document.createElement('div');
    meta.className = 'hmeta';
    const parts = [];
    parts.push(h.path === 'amt' ? 'AMT' : h.path === 'glkvm' ? 'GL.iNet KVM' : 'no console');
    if (h.has_amt) parts.push(h.power_error ? 'power: ?' : ('power: ' + (h.power || '?')));
    if (h.glkvm) parts.push('KVM ' + h.glkvm);
    if (h.controller) parts.push(ctlLabel(h));
    if (h.session && h.session.connected) parts.push('live');
    meta.textContent = parts.join(' · ');
    li.append(title, meta);
    if (h.description) li.title = h.description;
    li.addEventListener('click', () => select(h.name));
    ul.append(li);
  }

  // glkvm
  const g = state.glkvm;
  $('glkvm').classList.toggle('hidden', !g);
  if (g) {
    $('glkvmstate').textContent = g.host ? `Recorded on ${g.host} (${g.confirmed ? 'confirmed' : 'NOT confirmed'})` : 'Not recorded on any host.';
    const sel = $('glkvmhost');
    if (sel.options.length !== state.hosts.length) {
      sel.replaceChildren(...state.hosts.map((h) => new Option(h.name, h.name)));
    }
    if (g.host && document.activeElement !== sel) sel.value = g.host;
    $('glkvmconfirm').classList.toggle('hidden', !g.host || g.confirmed);
    $('glkvmconfirmhost').textContent = g.host || '';
  }

  // view
  const h = hostState(current);
  $('toolbar').classList.toggle('hidden', !h);
  if (h) {
    $('vhost').textContent = h.name;
    $('vpath').textContent = h.path === 'amt' ? 'AMT' : h.path === 'glkvm' ? 'GL.iNet KVM' + (h.glkvm === 'confirmed' ? '' : ' (unconfirmed)') : 'no console';
    $('vctl').textContent = ctlLabel(h);
    $('vctl').className = 'badge ' + (iHaveControl(h) ? 'ok' : h.controller ? 'warn' : '');
    const mine = iHaveControl(h);
    $('take').classList.toggle('hidden', mine);
    $('release').classList.toggle('hidden', !mine);
    $('sendkey').disabled = !mine;
    $('powerbtn').disabled = !h.has_amt;
    $('shot').href = `/api/hosts/${encodeURIComponent(h.name)}/screenshot`;
    if (rfb) rfb.viewOnly = !mine;
    if (h.session && h.session.last_error && !h.session.connected) {
      setStatus('Console: ' + h.session.last_error, 'err');
    }
  }
}

async function refresh() {
  try {
    state = await api('GET', '/api/state');
    render();
  } catch (e) {
    setStatus('State: ' + e.message, 'err');
  }
  try {
    const entries = await api('GET', '/api/audit?n=40');
    const tb = $('audit');
    tb.replaceChildren(...entries.map((e) => {
      const tr = document.createElement('tr');
      if (e.actor.startsWith('agent:')) tr.className = 'agent';
      if (e.result !== 'ok') tr.classList.add('bad');
      for (const v of [new Date(e.time).toLocaleTimeString(), e.actor, e.host || '', e.action, e.detail || '', e.result]) {
        const td = document.createElement('td');
        td.textContent = v;
        tr.append(td);
      }
      return tr;
    }));
  } catch (e) { /* shown via state */ }
}

function disconnect() {
  clearTimeout(reconnectTimer);
  if (rfb) {
    const r = rfb;
    rfb = null;
    r.disconnect();
  }
  $('screen').replaceChildren();
}

function connect() {
  disconnect();
  const h = hostState(current);
  if (!h) return;
  if (h.path === 'none') {
    setStatus(`${h.name} has no console path: no AMT, and the GL.iNet KVM is not recorded here.`, 'err');
    return;
  }
  setStatus(`Connecting to ${h.name}… (AMT KVM can take ~10 s)`);
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const url = `${proto}//${location.host}/ws/vnc/${encodeURIComponent(h.name)}?viewer=${encodeURIComponent(viewer)}`;
  const r = new RFB($('screen'), url, { wsProtocols: ['binary'] });
  r.scaleViewport = true;
  r.resizeSession = false;
  r.viewOnly = !iHaveControl(h);
  r.focusOnClick = true;
  r.addEventListener('connect', () => {
    if (rfb === r) setStatus(`Live: ${h.name}. View only until you take control.`, 'ok');
  });
  r.addEventListener('disconnect', (ev) => {
    if (rfb !== r) return;
    rfb = null;
    setStatus(`Disconnected from ${h.name}${ev.detail.clean ? '' : ' (error)'}; retrying in 5 s…`, 'err');
    reconnectTimer = setTimeout(() => { if (current === h.name) connect(); }, 5000);
  });
  rfb = r;
}

function select(name) {
  if (current === name && rfb) return;
  current = name;
  location.hash = name;
  render();
  connect();
}

function confirmDialog(text, typeName) {
  return new Promise((resolve) => {
    const d = $('confirm');
    $('confirmtext').textContent = text;
    $('confirmtypebox').classList.toggle('hidden', !typeName);
    $('confirmtype').value = '';
    d.returnValue = '';
    d.onclose = () => {
      const ok = d.returnValue === 'ok' && (!typeName || $('confirmtype').value.trim() === typeName);
      resolve(ok);
    };
    d.showModal();
  });
}

async function act(fn, okText) {
  try {
    const r = await fn();
    if (okText) setStatus(okText, 'ok');
    await refresh();
    return r;
  } catch (e) {
    setStatus(e.message, 'err');
  }
}

$('stop').addEventListener('click', () => act(() => api('POST', '/api/stop'), 'Emergency stop engaged.'));
$('clearstop').addEventListener('click', async () => {
  if (await confirmDialog('Clear the emergency stop? Agents will be able to send input and power actions again.')) {
    act(() => api('POST', '/api/stop/clear'), 'Emergency stop cleared.');
  }
});
$('take').addEventListener('click', () => act(() => api('POST', `/api/hosts/${encodeURIComponent(current)}/control`, { action: 'take' }), 'You have control. Click the screen to type.'));
$('release').addEventListener('click', () => act(() => api('POST', `/api/hosts/${encodeURIComponent(current)}/control`, { action: 'release' }), 'Control released. View only.'));
$('sendkey').addEventListener('change', (ev) => {
  const v = ev.target.value;
  ev.target.value = '';
  if (!rfb || !v) return;
  if (v === 'cad') rfb.sendCtrlAltDel();
  else rfb.sendKey(parseInt(v, 16));
});
$('powerbtn').addEventListener('click', () => $('powermenu').classList.toggle('hidden'));
for (const b of document.querySelectorAll('[data-power]')) {
  b.addEventListener('click', async () => {
    $('powermenu').classList.add('hidden');
    const action = b.dataset.power;
    const h = current;
    const risky = action !== 'on';
    const text = action === 'on' ? `Power on ${h}?` : `Power ${action} ${h}? This cuts the running OS without a clean shutdown.`;
    if (await confirmDialog(text, risky ? h : null)) {
      act(() => api('POST', `/api/hosts/${encodeURIComponent(h)}/power`, { action, confirm: true }), `${h}: ${action} accepted.`);
    }
  });
}
$('full').addEventListener('click', () => $('screen').requestFullscreen());
$('glkvmattach').addEventListener('click', async () => {
  const host = $('glkvmhost').value;
  if (await confirmDialog(`Record that the GL.iNet KVM is now cabled to ${host}? Input stays off until you confirm the screen.`)) {
    await act(() => api('POST', '/api/glkvm/attach', { host }), `KVM recorded on ${host}. Check the screen, then confirm.`);
    if (!hostState(host)?.has_amt) select(host);
  }
});
$('glkvmconfirm').addEventListener('click', async () => {
  const host = state.glkvm.host;
  if (await confirmDialog(`Does the screen you see now belong to ${host}?`)) {
    act(() => api('POST', '/api/glkvm/confirm', { host }), `KVM on ${host} confirmed; input enabled.`);
  }
});

await refresh();
if (location.hash.length > 1 && hostState(decodeURIComponent(location.hash.slice(1)))) {
  select(decodeURIComponent(location.hash.slice(1)));
}
setInterval(refresh, 3000);
