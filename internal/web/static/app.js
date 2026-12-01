const protection = document.querySelector('#protection');
const unmanaged = document.querySelector('#unmanaged-live');
const lazyViews = {
  dns: document.querySelector('#dns-live'),
  access: document.querySelector('#access-live'),
};
const liveViews = {'no-gestionadas': unmanaged, ...lazyViews};
let currentView;
const nav = document.querySelector('.tabs');
const dialog = document.querySelector('#delete-dialog');
const confirmDelete = document.querySelector('#confirm-delete');
const deleteError = document.querySelector('#delete-error');
const refreshButton = document.querySelector('#refresh');
const connection = document.querySelector('#connection');
const notice = document.querySelector('#notice');
const routes = document.querySelector('[data-panel="gestionadas"] .table-wrap');
const routeFilters = document.querySelector('#route-filters');
const routeQuery = document.querySelector('#route-query');
const routeState = document.querySelector('#route-state');
const routeStateLabel = document.querySelector('#route-state-label');
const tabs = Array.from(nav.querySelectorAll('a'));
let targetHost;
let noticeTimer;

function applyRouteFilters() {
  const managed = currentView === 'gestionadas';
  const routeView = managed || currentView === 'no-gestionadas';
  routeFilters.hidden = !routeView;
  routeStateLabel.hidden = !managed;
  if (!routeView) return;

  const panel = document.querySelector('[data-panel="' + currentView + '"]');
  if (!panel) return;
  const query = routeQuery.value.trim().toLowerCase();
  const status = managed ? routeState.value : '';
  let visible = 0;
  const rows = panel.querySelectorAll('[data-route-state]');
  for (const row of rows) {
    const hostname = row.querySelector('.hostname').textContent.toLowerCase();
    const service = row.querySelector('.service code').textContent.toLowerCase();
    row.hidden = (status !== '' && row.dataset.routeState !== status) ||
      (query !== '' && !hostname.includes(query) && !service.includes(query));
    if (!row.hidden) visible++;
  }
  const empty = panel.querySelector('[data-filter-empty]');
  if (empty) empty.hidden = rows.length === 0 || visible !== 0;
}

function showTab() {
  const active = tabs.find(link => link.hash === location.hash) || tabs[0];
  const key = active.hash.slice(1);
  for (const link of tabs) {
    if (link === active) link.setAttribute('aria-current', 'page');
    else link.removeAttribute('aria-current');
  }
  for (const panel of document.querySelectorAll('[data-panel]')) {
    panel.hidden = panel.dataset.panel !== key;
  }
  for (const [view, target] of Object.entries(liveViews)) target.hidden = view !== key;
  if (currentView !== key && Object.hasOwn(lazyViews, key)) {
    loadFragment(key, lazyViews[key]);
  }
  currentView = key;
  applyRouteFilters();
}

function showNotice(message) {
  notice.textContent = message;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => { notice.textContent = ''; }, 4500);
}

function countdown() {
  for (const node of document.querySelectorAll('[data-since]')) {
    const seconds = Math.max(0, Math.ceil((Date.parse(node.dataset.since) + Number(node.dataset.grace) - Date.now()) / 1000));
    node.textContent = Number.isFinite(seconds) ? String(Math.floor(seconds / 60)) + ':' + String(seconds % 60).padStart(2, '0') : '';
  }
}

function showAccess() {
  const protections = new Map(Array.from(protection.querySelectorAll('[data-hostname]'), node => [node.dataset.hostname, node.textContent]));
  for (const cell of document.querySelectorAll('[data-protection]')) {
    cell.dataset.initial ??= cell.textContent;
    cell.textContent = protections.get(cell.dataset.protection) ?? cell.dataset.initial;
  }
  document.querySelector('#unmanaged-count').textContent = unmanaged.querySelector('[data-unmanaged-count]')?.dataset.unmanagedCount ?? '—';
}

const loading = new Set();

async function loadFragment(name, target, fresh = false) {
  if (loading.has(target)) return;
  loading.add(target);
  target.setAttribute('aria-busy', 'true');
  try {
    await htmx.ajax('GET', '/partials/' + name + (fresh ? '?fresh' : ''), {target, swap: 'innerHTML'});
  } catch {
    // htmx dispatches a response or network error for the fallback below.
  } finally {
    loading.delete(target);
    target.removeAttribute('aria-busy');
  }
}

async function refreshLive() {
  refreshButton.disabled = true;
  try {
    if (Object.hasOwn(lazyViews, currentView)) {
      await loadFragment(currentView, lazyViews[currentView], true);
    } else {
      await Promise.all([
        loadFragment('unmanaged', unmanaged, true),
        loadFragment('protection', protection, true),
      ]);
    }
  } finally {
    refreshButton.disabled = false;
  }
}

document.addEventListener('click', async event => {
  const remove = event.target.closest('[data-delete]');
  if (remove) {
    if (document.querySelector('#startup-status').dataset.startup !== 'ready') return;
    targetHost = remove.dataset.delete;
    deleteError.hidden = true;
    document.querySelector('#delete-host').textContent = targetHost;
    dialog.showModal();
    return;
  }
  const copy = event.target.closest('[data-copy]');
  if (copy) {
    try {
      await navigator.clipboard.writeText(copy.dataset.copy);
      showNotice('Copiado');
    } catch {
      const field = document.createElement('textarea');
      field.value = copy.dataset.copy;
      Object.assign(field.style, {position: 'fixed', insetInlineStart: '-9999px'});
      document.body.append(field);
      field.select();
      let copied = false;
      try { copied = document.execCommand('copy'); } catch { /* clipboard restricted */ }
      field.remove();
      copy.focus();
      showNotice(copied ? 'Copiado' : 'No se pudo copiar. Puedes seleccionar el texto.');
    }
  }
});

confirmDelete.addEventListener('click', async () => {
  confirmDelete.disabled = true;
  deleteError.hidden = true;
  const host = targetHost;
  try {
    const response = await fetch('/routes/' + encodeURIComponent(host) + '/delete', {method: 'POST'});
    if (!response.ok) throw new Error('delete failed');
    dialog.close();
    for (const button of document.querySelectorAll('[data-delete]')) {
      if (button.dataset.delete === host) button.closest('tr').remove();
    }
    const counter = unmanaged.querySelector('[data-unmanaged-count]');
    if (counter) counter.dataset.unmanagedCount = unmanaged.querySelectorAll('[data-route-state]').length;
    showAccess();
    showNotice('Ruta borrada');
    htmx.ajax('GET', '/partials/routes', {target: routes, swap: 'innerHTML'});
  } catch {
    if (dialog.open) deleteError.hidden = false;
    else showNotice('No se pudo borrar la ruta');
  } finally {
    confirmDelete.disabled = false;
  }
});

document.body.addEventListener('htmx:afterSwap', event => {
  const target = event.detail.target;
  const panel = target.querySelector('[data-panel]');
  if (panel && Object.values(liveViews).includes(target)) {
    panel.hidden = panel.dataset.panel !== currentView;
  }
  showAccess();
  applyRouteFilters();
  countdown();
});
for (const name of ['htmx:responseError', 'htmx:sendError']) {
  document.body.addEventListener(name, event => {
    const target = event.detail.target;
    if (!Object.values(liveViews).includes(target)) return;
    if (!target.querySelector('[data-panel]')) {
      target.querySelector('.feedback').textContent = 'No se pudo cargar esta vista. Pulsa Actualizar para reintentar.';
    }
    if (!target.hidden) showNotice('No se pudo cargar Cloudflare');
  });
}
document.body.addEventListener('htmx:sseOpen', () => {
  connection.textContent = 'En directo';
  connection.classList.add('online');
});
document.body.addEventListener('htmx:sseError', () => {
  connection.textContent = 'Reconectando';
  connection.classList.remove('online');
});
routeFilters.addEventListener('submit', event => event.preventDefault());
routeQuery.addEventListener('input', applyRouteFilters);
routeState.addEventListener('change', applyRouteFilters);
refreshButton.addEventListener('click', refreshLive);
window.addEventListener('hashchange', showTab);
showTab();
countdown();
setInterval(countdown, 1000);
