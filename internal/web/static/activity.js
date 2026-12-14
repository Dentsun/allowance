// Live activity log for the agent page. Rows are seller- and model-influenced data, so they are only ever set as text.
(() => {
  const list = document.getElementById('activity');
  if (!list || !window.EventSource) return;
  const status = document.getElementById('activity-status');
  const say = (text) => { if (status) status.textContent = text; };
  const json = (value) => { const s = JSON.stringify(value); return s === undefined ? '' : s; };
  const node = (tag, text, className) => {
    const el = document.createElement(tag);
    el.textContent = text;
    if (className) el.className = className;
    return el;
  };
  const io = (text) => { const el = node('code', text, 'io'); el.title = text; return el; };

  const source = new EventSource(list.dataset.stream);
  // A boosted link in the header can swap this page out without a reload; the stream must not outlive its list.
  const gone = () => { if (list.isConnected) return false; source.close(); return true; };

  source.addEventListener('open', () => say('Live.'));
  source.addEventListener('activity', (event) => {
    if (gone()) return;
    let row;
    try { row = JSON.parse(event.data); } catch { return; }
    const time = node('time', String(row.created_at).slice(11, 19));
    time.dateTime = String(row.created_at).slice(0, 19) + 'Z';
    const li = document.createElement('li');
    li.append(time, ' ', node('strong', row.tool || row.kind || 'task'), ' ', io(json(row.input)), ' ', io(json(row.output)));
    list.prepend(li);
    // A purchase changed: offer a reload link, never reload by itself (the owner may be mid-click on Confirm).
    if (row.kind === 'purchase') { const line = document.getElementById('purchase-update'); if (line) line.hidden = false; }
    while (list.children.length > 200) list.lastElementChild.remove();
  });
  source.addEventListener('error', () => {
    if (gone()) return;
    say(source.readyState === EventSource.CLOSED ? 'The live log stopped. Reload the page to resume.' : 'Reconnecting…');
  });
  window.addEventListener('pagehide', () => source.close());
})();
