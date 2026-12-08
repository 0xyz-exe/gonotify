'use strict';
let token = '';
let eventSource;
const $ = (s) => document.querySelector(s);
function api(path, options = {}) { return fetch(path, { ...options, headers: { Authorization: `Bearer ${token}`, ...(options.body ? { 'Content-Type': 'application/json' } : {}), ...options.headers } }); }
function showJSON(selector, value) { $(selector).textContent = JSON.stringify(value, null, 2); }
async function refresh() {
  const res = await api('/api/v1/notifications');
  if (!res.ok) return;
  const notifications = await res.json();
  $('#rows').replaceChildren(...notifications.map(n => {
    const tr = document.createElement('tr');
    for (const v of [n.id, n.recipient, n.subject, n.status, new Date(n.created_at).toLocaleString()]) {
      const td = document.createElement('td'); td.textContent = v; tr.append(td);
    }
    const actions = document.createElement('td');
    const details = document.createElement('button'); details.type = 'button'; details.textContent = 'Details';
    details.addEventListener('click', () => inspect(n.id)); actions.append(details);
    if (n.status === 'pending' || n.status === 'retry_scheduled') {
      const cancel = document.createElement('button'); cancel.type = 'button'; cancel.textContent = 'Cancel';
      cancel.addEventListener('click', async () => { const result = await api(`/api/v1/notifications/${encodeURIComponent(n.id)}`, { method: 'DELETE' }); $('#result').textContent = result.ok ? 'Cancelled' : `Cancel failed: ${result.status}`; await refresh(); }); actions.append(cancel);
    }
    tr.append(actions); return tr;
  }));
}
async function inspect(id) {
  const [notification, attempts, audit] = await Promise.all([
    api(`/api/v1/notifications/${encodeURIComponent(id)}`),
    api(`/api/v1/notifications/${encodeURIComponent(id)}/attempts`),
    api(`/api/v1/notifications/${encodeURIComponent(id)}/audit`)
  ]);
  if (!notification.ok || !attempts.ok || !audit.ok) { $('#result').textContent = 'Details unavailable'; return; }
  showJSON('#detail-data', await notification.json()); showJSON('#attempt-data', await attempts.json()); showJSON('#audit-data', await audit.json());
  $('#details').hidden = false; $('#details').scrollIntoView({ behavior: 'smooth', block: 'start' });
}
async function loadOperations() {
  const [metrics, inbox, dlq] = await Promise.all([
    fetch('/metrics/workers'), api('/api/v1/inbox'), api('/api/v1/dead-letter')
  ]);
  if (metrics.ok) { const m = await metrics.json(); $('#worker-data').textContent = `Active workers: ${m.active} · Idle workers: ${m.idle}`; }
  if (inbox.ok) {
    const items = await inbox.json();
    $('#inbox-data').replaceChildren(...items.map(item => { const p = document.createElement('p'); p.textContent = `${item.subject} · ${item.read ? 'Read' : 'Unread'} · ${item.delivered_at}`; return p; }));
    if (!items.length) $('#inbox-data').textContent = 'No inbox messages.';
  }
  if (dlq.ok) {
    const failed = await dlq.json();
    $('#dlq-data').replaceChildren(...failed.map(item => {
      const row = document.createElement('div');
      const text = document.createElement('p'); text.textContent = `${item.subject} · ${item.failure_reason || 'Delivery failed'} · ${item.attempts}/${item.max_attempts}`; row.append(text);
      const replay = document.createElement('button'); replay.type = 'button'; replay.textContent = 'Replay';
      replay.addEventListener('click', async () => {
        const result = await api(`/api/v1/dead-letter/${encodeURIComponent(item.id)}/replay`, { method: 'POST', headers: { 'Idempotency-Key': `ui-replay-${item.id}` } });
        $('#result').textContent = result.ok ? 'Replay accepted' : `Replay failed: ${result.status}`;
        await refresh(); await loadOperations();
      }); row.append(replay); return row;
    }));
    if (!failed.length) $('#dlq-data').textContent = 'No failed notifications.';
  }
}
$('#auth').addEventListener('submit', async e => {
  e.preventDefault(); token = $('#key').value;
  const res = await api('/api/v1/notifications');
  if (!res.ok) { $('#result').textContent = 'Invalid API key'; token = ''; return; }
  const session = await api('/api/v1/session', { method: 'POST' });
  if (!session.ok) { $('#result').textContent = 'Session creation failed'; token = ''; return; }
  $('#result').textContent = 'Connected'; await refresh(); await loadOperations();
  if (eventSource) eventSource.close(); eventSource = new EventSource('/api/v1/events');
  eventSource.addEventListener('notification.updated', async e => {
    const p = document.createElement('p'); p.textContent = e.data; $('#events').prepend(p);
    while ($('#events').children.length > 100) $('#events').lastChild.remove(); await refresh(); await loadOperations();
  });
});
$('#create').addEventListener('submit', async e => {
  e.preventDefault(); if (!token) { $('#result').textContent = 'Connect with API key first'; return; }
  const data = Object.fromEntries(new FormData(e.currentTarget));
  const res = await api('/api/v1/notifications', { method: 'POST', body: JSON.stringify(data) });
  $('#result').textContent = res.ok ? 'Accepted' : `Request failed: ${res.status}`;
  if (res.ok) { e.currentTarget.reset(); await refresh(); }
});
