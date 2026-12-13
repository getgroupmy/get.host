/* GET.host dashboard — dependency-free single page app. */
'use strict';

// ---------------------------------------------------------------- helpers

const $app = document.getElementById('app');
let ME = null;
let STATE = { needs_setup: false, version: '' };
let pollers = [];

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === null || v === undefined || v === false) continue;
      if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else if (k === 'class') el.className = v;
      else if (k === 'value') el.value = v;
      else if (k === 'checked') el.checked = !!v;
      else if (k === 'html') el.innerHTML = v; // only used for static trusted icons
      else el.setAttribute(k, v === true ? '' : v);
    }
  }
  for (const c of children.flat(Infinity)) {
    if (c === null || c === undefined || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

async function api(method, path, body, opts = {}) {
  const init = { method, headers: { 'X-GetHost': '1' }, credentials: 'same-origin' };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  const res = await fetch(path, init);
  if (res.status === 401 && !path.startsWith('/api/auth')) {
    ME = null;
    location.hash = '#/login';
    throw new Error('Please sign in');
  }
  if (opts.text) {
    const t = await res.text();
    if (!res.ok) throw new Error(t || res.statusText);
    return t;
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// Streams a plain-text response into a callback (used for install / cleanup output).
async function streamText(path, onChunk) {
  const res = await fetch(path, { method: 'POST', headers: { 'X-GetHost': '1' } });
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    onChunk(dec.decode(value, { stream: true }));
  }
}

function toast(msg, isError) {
  const t = h('div', { class: 'toast' + (isError ? ' error' : '') }, msg);
  document.getElementById('toasts').append(t);
  setTimeout(() => t.remove(), isError ? 7000 : 3500);
}

function guard(fn) {
  return async (...args) => {
    try { await fn(...args); } catch (e) { toast(e.message, true); }
  };
}

function busy(btn, fn) {
  return guard(async (ev) => {
    const b = btn || (ev && ev.currentTarget);
    if (b) b.disabled = true;
    try { await fn(ev); } finally { if (b) b.disabled = false; }
  });
}

function modal(title, body, actions) {
  const bg = h('div', { class: 'modal-bg' });
  const close = () => bg.remove();
  const box = h('div', { class: 'modal' + (actions && actions.wide ? ' wide' : '') }, h('h2', null, title), body);
  const row = h('div', { class: 'actions' });
  (actions && actions.buttons ? actions.buttons(close) : [h('button', { onclick: close }, 'Close')]).forEach((b) => row.append(b));
  box.append(row);
  bg.append(box);
  bg.addEventListener('mousedown', (e) => { if (e.target === bg) close(); });
  document.body.append(bg);
  const first = box.querySelector('input, textarea, select');
  if (first) first.focus();
  return close;
}

function confirmDialog(title, text, okLabel, danger, extra) {
  return new Promise((resolve) => {
    modal(title, h('div', null, h('p', null, text), extra || null), {
      buttons: (close) => [
        h('button', { onclick: () => { close(); resolve(false); } }, 'Cancel'),
        h('button', { class: danger ? 'danger-fill' : 'primary', onclick: () => { close(); resolve(true); } }, okLabel),
      ],
    });
  });
}

function promptDialog(title, label, placeholder) {
  return new Promise((resolve) => {
    const input = h('input', { placeholder: placeholder || '' });
    const submit = (close) => { close(); resolve(input.value.trim()); };
    let closeFn;
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') submit(closeFn); });
    closeFn = modal(title, h('div', { class: 'field' }, h('label', null, label), input), {
      buttons: (close) => [
        h('button', { onclick: () => { close(); resolve(null); } }, 'Cancel'),
        h('button', { class: 'primary', onclick: () => submit(close) }, 'Create'),
      ],
    });
  });
}

function badge(status) {
  return h('span', { class: 'badge s-' + (status || 'unknown') }, status || 'unknown');
}

function ago(ts) {
  if (!ts) return '—';
  const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000);
  if (s < 60) return Math.floor(s) + 's ago';
  if (s < 3600) return Math.floor(s / 60) + 'm ago';
  if (s < 86400) return Math.floor(s / 3600) + 'h ago';
  return Math.floor(s / 86400) + 'd ago';
}

function duration(d) {
  if (!d.started_at) return '';
  const end = d.finished_at ? new Date(d.finished_at) : new Date();
  const s = Math.round((end - new Date(d.started_at)) / 1000);
  return s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's';
}

function bytes(n) {
  if (!n) return '0 B';
  const u = ['B', 'KB', 'MB', 'GB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return n.toFixed(i ? 1 : 0) + ' ' + u[i];
}

function copyField(value, secret) {
  const code = h('code', null, secret ? '•'.repeat(Math.min(32, value.length)) : value);
  let shown = !secret;
  return h('div', { class: 'copy' }, code,
    secret ? h('button', { class: 'small', onclick: (e) => { shown = !shown; code.textContent = shown ? value : '•'.repeat(Math.min(32, value.length)); e.currentTarget.textContent = shown ? 'Hide' : 'Show'; } }, 'Show') : null,
    h('button', { class: 'small', onclick: () => { navigator.clipboard.writeText(value).then(() => toast('Copied')); } }, 'Copy'));
}

function field(label, input, hint) {
  return h('div', { class: 'field' }, h('label', null, label), input, hint ? h('div', { class: 'hint' }, hint) : null);
}

function lines(text) { return (text || '').split('\n').map((s) => s.trim()).filter(Boolean); }

function colorLog(pre, text) {
  for (const line of text.split('\n')) {
    let cls = null;
    if (line.startsWith('$ ')) cls = 'cmd';
    else if (/ERROR|failed|error:/i.test(line)) cls = 'err';
    else if (/successfully|Live at|passed/.test(line)) cls = 'ok';
    pre.append(cls ? h('span', { class: cls }, line + '\n') : document.createTextNode(line + '\n'));
  }
}

const ICONS = {
  dash: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="3" y="3" width="7" height="9" rx="1"/><rect x="14" y="3" width="7" height="5" rx="1"/><rect x="14" y="12" width="7" height="9" rx="1"/><rect x="3" y="16" width="7" height="5" rx="1"/></svg>',
  proj: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
  server: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="3" y="4" width="18" height="7" rx="1.5"/><rect x="3" y="13" width="18" height="7" rx="1.5"/><path d="M7 7.5h.01M7 16.5h.01"/></svg>',
  key: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="8" cy="15" r="4"/><path d="m11 12 9-9M17 6l3 3"/></svg>',
  gear: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3h0a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8v0a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/></svg>',
};

// ---------------------------------------------------------------- layout

function layout(active, ...content) {
  const link = (href, icon, label, key) => h('a', { href, class: active === key ? 'active' : '' }, h('span', { html: ICONS[icon] }), label);
  const main = h('main', { class: 'main' }, content);
  $app.replaceChildren(h('div', { class: 'shell' },
    h('aside', { class: 'sidebar' },
      h('a', { class: 'brand', href: '#/' }, h('img', { src: '/logo.svg', alt: '' }), h('span', null, 'GET', h('b', null, '.'), 'host')),
      h('nav', { class: 'nav' },
        link('#/', 'dash', 'Dashboard', 'dash'),
        link('#/projects', 'proj', 'Projects', 'projects'),
        link('#/servers', 'server', 'Servers', 'servers'),
        link('#/keys', 'key', 'Keys', 'keys'),
        link('#/settings', 'gear', 'Settings', 'settings')),
      h('div', { class: 'spacer' }),
      h('div', { class: 'me' }, h('span', { title: ME ? ME.email : '' }, ME ? ME.email : ''),
        h('button', { class: 'small', onclick: guard(async () => { await api('POST', '/api/auth/logout'); ME = null; location.hash = '#/login'; }) }, 'Sign out'))),
    main));
  return main;
}

function pageHead(title, sub, actions, crumbs) {
  return h('div', { class: 'page-head' },
    h('div', null, crumbs ? h('div', { class: 'crumbs' }, crumbs) : null, h('h1', null, title), sub ? h('div', { class: 'sub' }, sub) : null),
    actions ? h('div', { class: 'row' }, actions) : null);
}

function poll(fn, ms) {
  const id = setInterval(() => { if (document.visibilityState === 'visible') fn(); }, ms);
  pollers.push(id);
}

// ---------------------------------------------------------------- auth pages

function authPage(setup) {
  const email = h('input', { type: 'email', autocomplete: 'username', placeholder: 'you@example.com' });
  const pw = h('input', { type: 'password', autocomplete: setup ? 'new-password' : 'current-password', placeholder: setup ? 'At least 8 characters' : '' });
  const btn = h('button', { class: 'primary', type: 'submit', style: 'width:100%;justify-content:center' }, setup ? 'Create admin account' : 'Sign in');
  const form = h('form', null, field('Email', email), field('Password', pw), btn);
  form.addEventListener('submit', busy(btn, async (e) => {
    e.preventDefault();
    ME = await api('POST', setup ? '/api/auth/setup' : '/api/auth/login', { email: email.value, password: pw.value });
    STATE.needs_setup = false;
    location.hash = '#/';
    route();
  }));
  $app.replaceChildren(h('div', { class: 'auth' }, h('div', { class: 'card' },
    h('div', { class: 'brand' }, h('img', { src: '/logo.svg', alt: '' }), h('span', null, 'GET', h('b', null, '.'), 'host')),
    h('p', { class: 'lead' }, setup ? 'Welcome! Create the first admin account for this instance.' : 'Sign in to deploy and manage your apps.'),
    form)));
  email.focus();
}

// ---------------------------------------------------------------- dashboard

async function dashboardPage() {
  const main = layout('dash', pageHead('Dashboard', 'Everything running on your servers.'));
  const data = await api('GET', '/api/overview');
  const sc = data.status_counts || {};
  const recent = data.recent_deployments || [];
  main.append(
    h('div', { class: 'grid cols-4', style: 'margin-bottom:20px' },
      stat(data.projects, 'Projects', '#/projects'),
      stat(data.resources, 'Resources'),
      stat(sc.running || 0, 'Running'),
      stat((sc.exited || 0) + (sc.degraded || 0) + (sc.restarting || 0), 'Need attention')),
    h('div', { class: 'grid cols-2' },
      h('div', { class: 'card flush' },
        h('div', { style: 'padding:16px 16px 4px' }, h('h2', null, 'Servers')),
        h('table', null, h('tbody', null, data.servers.map((s) =>
          h('tr', { class: 'click', onclick: () => { location.hash = '#/servers/' + s.uuid; } },
            h('td', null, h('b', null, s.name), h('div', { class: 'muted small' }, s.is_local ? 'This machine' : s.user + '@' + s.host)),
            h('td', null, badge(s.status)),
            h('td', { class: 'muted small' }, 'proxy ', s.proxy_status)))))),
      h('div', { class: 'card flush' },
        h('div', { style: 'padding:16px 16px 4px' }, h('h2', null, 'Recent deployments')),
        recent.length === 0 ? h('div', { class: 'empty', style: 'margin:0 16px 16px' }, h('p', null, 'No deployments yet.'), h('a', { class: 'btn', href: '#/projects' }, 'Go to projects')) :
          h('table', null, h('tbody', null, recent.map((d) =>
            h('tr', { class: 'click', onclick: () => { location.hash = '#/d/' + d.uuid; } },
              h('td', null, h('b', null, d.resource_name || 'deleted'), h('div', { class: 'muted small' }, d.commit_message || d.trigger)),
              h('td', null, badge(d.status)),
              h('td', { class: 'muted small right' }, ago(d.created_at)))))))));
  if (data.servers.some((s) => s.proxy_status !== 'running')) {
    main.insertBefore(h('div', { class: 'notice', style: 'margin-bottom:16px' },
      'The reverse proxy is not running on every server. Domains only work once it is started — open the server and click ', h('b', null, 'Start proxy'), '.'), main.children[1]);
  }
  poll(() => { if (location.hash === '#/' || location.hash === '') dashboardPage().catch(() => {}); }, 15000);
}

function stat(n, label, href) {
  const inner = [h('div', { class: 'n' }, n), h('div', { class: 'l' }, label)];
  return href ? h('a', { class: 'tile stat', href }, inner) : h('div', { class: 'tile stat' }, inner);
}

// ---------------------------------------------------------------- projects

async function projectsPage() {
  const main = layout('projects', pageHead('Projects', 'Group related apps, databases and services. Each project has environments such as production and staging.',
    h('button', { class: 'primary', onclick: guard(newProject) }, 'New project')));
  const projects = await api('GET', '/api/projects');
  if (!projects.length) {
    main.append(h('div', { class: 'empty' }, h('p', null, 'No projects yet. A project holds your apps, databases and services.'),
      h('button', { class: 'primary', onclick: guard(newProject) }, 'Create your first project')));
    return;
  }
  main.append(h('div', { class: 'grid cols-3' }, projects.map((p) =>
    h('a', { class: 'tile', href: '#/env/' + p.environments[0].uuid },
      h('div', { class: 'title' }, p.name),
      h('div', { class: 'meta' }, p.description || 'No description'),
      h('div', { class: 'meta' }, p.resource_count + ' resource' + (p.resource_count === 1 ? '' : 's') + ' · ' + p.environments.map((e) => e.name).join(', '))))));
}

async function newProject() {
  const name = await promptDialog('New project', 'Name', 'my-startup');
  if (!name) return;
  const p = await api('POST', '/api/projects', { name });
  location.hash = '#/env/' + p.environments[0].uuid;
}

async function environmentPage(uuid) {
  const data = await api('GET', '/api/environments/' + uuid);
  const p = data.project;
  const envTabs = h('div', { class: 'tabs' }, p.environments.map((e) =>
    h('a', { href: '#/env/' + e.uuid, class: e.uuid === uuid ? 'active' : '' }, e.name)),
    h('a', { href: '#', onclick: guard(async (ev) => {
      ev.preventDefault();
      const name = await promptDialog('New environment', 'Name', 'staging');
      if (!name) return;
      const e = await api('POST', '/api/projects/' + p.uuid + '/environments', { name });
      location.hash = '#/env/' + e.uuid;
    }) }, '+ Environment'));
  const main = layout('projects',
    pageHead(p.name, p.description || null, [
      h('button', { class: 'danger', onclick: guard(async () => {
        if (data.resources.length) {
          if (!(await confirmDialog('Delete environment', `Delete the "${data.environment.name}" environment? It must be empty.`, 'Delete', true))) return;
          await api('DELETE', '/api/environments/' + uuid);
        } else {
          if (!(await confirmDialog('Delete', p.environments.length > 1 ? `Delete the empty "${data.environment.name}" environment?` : `Delete project "${p.name}"?`, 'Delete', true))) return;
          if (p.environments.length > 1) await api('DELETE', '/api/environments/' + uuid);
          else await api('DELETE', '/api/projects/' + p.uuid);
        }
        location.hash = '#/projects';
      }) }, 'Delete'),
      h('a', { class: 'btn primary', href: '#/new/' + uuid }, '+ New resource'),
    ], [h('a', { href: '#/projects' }, 'Projects'), ' / ', p.name]),
    envTabs);
  if (!data.resources.length) {
    main.append(h('div', { class: 'empty' }, h('p', null, 'Nothing here yet. Deploy an app from Git, a Docker image, a database or a one-click service.'),
      h('a', { class: 'btn primary', href: '#/new/' + uuid }, 'Add a resource')));
    return;
  }
  main.append(h('div', { class: 'grid cols-3' }, data.resources.map(resourceTile)));
  poll(async () => {
    if (location.hash !== '#/env/' + uuid) return;
    const d = await api('GET', '/api/environments/' + uuid).catch(() => null);
    if (d) main.querySelector('.grid').replaceChildren(...d.resources.map(resourceTile));
  }, 8000);
}

function kindLabel(r) {
  if (r.kind === 'database') return (r.config.engine || 'database');
  if (r.kind === 'service') return 'service · ' + (r.config.template || 'compose');
  return 'app · ' + (r.config.source === 'image' ? 'image' : (r.config.build_pack || 'git'));
}

function resourceTile(r) {
  return h('a', { class: 'tile', href: '#/r/' + r.uuid },
    h('div', { class: 'title' }, h('span', { class: 'grow' }, r.name), badge(r.status)),
    h('div', { class: 'meta' }, kindLabel(r), ' · ', r.server_name),
    r.urls && r.urls.length ? h('div', { class: 'meta mono' }, r.urls[0].replace(/^https?:\/\//, '')) : null);
}

// ---------------------------------------------------------------- new resource wizard

async function newResourcePage(envUUID) {
  const [envData, servers, templates, engines, keys] = await Promise.all([
    api('GET', '/api/environments/' + envUUID), api('GET', '/api/servers'), api('GET', '/api/templates'), api('GET', '/api/engines'), api('GET', '/api/keys'),
  ]);
  const p = envData.project;
  const main = layout('projects', pageHead('New resource', 'In ' + p.name + ' / ' + envData.environment.name, null,
    [h('a', { href: '#/projects' }, 'Projects'), ' / ', h('a', { href: '#/env/' + envUUID }, p.name), ' / new']));

  const serverSel = h('select', null, servers.map((s) => h('option', { value: s.uuid }, s.name + (s.is_local ? ' (this machine)' : ''))));
  const form = h('div', { class: 'card', style: 'margin-top:16px' });
  const kinds = [
    ['git', 'Git repository', 'Build from GitHub, GitLab or any Git URL. Dockerfile, Nixpacks, Node or static.'],
    ['image', 'Docker image', 'Run any public image, e.g. ghcr.io/org/app:latest.'],
    ['compose', 'Docker Compose', 'Deploy a docker-compose.yml from a Git repository.'],
    ['database', 'Database', 'PostgreSQL, MySQL, MariaDB, MongoDB, Redis or Valkey with backups.'],
    ['service', 'One-click service', 'Uptime Kuma, n8n, Open WebUI, Gitea, Ghost and more.'],
  ];
  const tiles = h('div', { class: 'choices' });
  const pick = (k) => {
    tiles.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.k === k));
    renderForm(k);
  };
  kinds.forEach(([k, t, d]) => tiles.append(h('button', { class: 'choice', 'data-k': k, onclick: () => pick(k) }, h('b', null, t), h('small', null, d))));
  main.append(h('div', { class: 'card' }, h('h2', null, '1. What do you want to deploy?'), tiles,
    servers.length > 1 ? h('div', { class: 'field', style: 'margin:16px 0 0;max-width:340px' }, h('label', null, 'Server'), serverSel) : null), form);

  const create = async (btn, body) => {
    body.server_uuid = serverSel.value;
    const r = await api('POST', '/api/environments/' + envUUID + '/resources', body);
    toast(body.deploy ? 'Created — deployment queued' : 'Created');
    location.hash = '#/r/' + r.uuid;
  };

  function renderForm(k) {
    form.replaceChildren();
    if (k === 'git' || k === 'compose') {
      const url = h('input', { placeholder: 'https://github.com/user/repo.git or git@github.com:user/repo.git' });
      const branch = h('input', { value: 'main' });
      const base = h('input', { value: '/' });
      const pack = h('select', null, [['auto', 'Auto-detect'], ['dockerfile', 'Dockerfile'], ['nixpacks', 'Nixpacks'], ['static', 'Static site (nginx)']].map(([v, l]) => h('option', { value: v }, l)));
      const port = h('input', { type: 'number', value: k === 'compose' ? '80' : '3000' });
      const svc = h('input', { placeholder: 'web' });
      const composePath = h('input', { value: 'docker-compose.yml' });
      const key = h('select', null, h('option', { value: '' }, 'None (public repository or token in URL)'), keys.map((x) => h('option', { value: x.id }, x.name)));
      const domain = h('input', { placeholder: 'https://app.example.com — leave empty to generate one' });
      const btn = h('button', { class: 'primary' }, 'Create & deploy');
      btn.addEventListener('click', busy(btn, () => {
        const cfg = { source: 'git', git_url: url.value.trim(), branch: branch.value.trim(), base_dir: base.value.trim(), port: +port.value, domains: lines(domain.value),
          git_key_id: key.value ? +key.value : null };
        if (k === 'compose') Object.assign(cfg, { build_pack: 'compose', compose_path: composePath.value.trim(), compose_service: svc.value.trim() });
        else cfg.build_pack = pack.value;
        return create(btn, { kind: 'application', config: cfg, generate_domain: k !== 'compose' || !!svc.value.trim(), deploy: true });
      }));
      form.append(h('h2', null, '2. Repository'),
        field('Repository URL', url, 'Private repos: use an SSH URL with a deploy key (Keys page), or an HTTPS URL containing a token.'),
        h('div', { class: 'fields' }, field('Branch', branch), field('Base directory', base, 'Subfolder for monorepos.'),
          k === 'compose' ? field('Compose file', composePath) : field('Build pack', pack, 'Auto: Dockerfile → Nixpacks → Node → static.'),
          k === 'compose' ? field('Service to expose', svc, 'The compose service that receives the domain.') : null,
          field('Port', port, 'The port your app listens on inside the container.'),
          field('Deploy key', key)),
        field('Domain', domain, 'Full URL. Use https:// for an automatic Let’s Encrypt certificate (domain must point to this server).'),
        btn);
    } else if (k === 'image') {
      const image = h('input', { placeholder: 'nginx:alpine' });
      const port = h('input', { type: 'number', value: '80' });
      const domain = h('input', { placeholder: 'https://app.example.com — leave empty to generate one' });
      const btn = h('button', { class: 'primary' }, 'Create & deploy');
      btn.addEventListener('click', busy(btn, () => create(btn, { kind: 'application', generate_domain: true, deploy: true,
        config: { source: 'image', image: image.value.trim(), port: +port.value, domains: lines(domain.value) } })));
      form.append(h('h2', null, '2. Image'), h('div', { class: 'fields' }, field('Image', image), field('Port', port, 'Container port to route traffic to.')), field('Domain', domain), btn);
    } else if (k === 'database') {
      let engine = engines[0].id;
      const et = h('div', { class: 'choices' });
      engines.forEach((e) => et.append(h('button', { class: 'choice' + (e.id === engine ? ' on' : ''), 'data-e': e.id, onclick: () => {
        engine = e.id; et.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.e === engine)); image.placeholder = e.default_image;
      } }, h('b', null, e.name), h('small', null, e.default_image))));
      const name = h('input', { placeholder: 'main-db' });
      const image = h('input', { placeholder: engines[0].default_image });
      const pub = h('input', { type: 'number', placeholder: 'Not published' });
      const btn = h('button', { class: 'primary' }, 'Create & start');
      btn.addEventListener('click', busy(btn, () => create(btn, { kind: 'database', name: name.value.trim(), deploy: true,
        config: { engine, image: image.value.trim(), public_port: pub.value ? +pub.value : 0 } })));
      form.append(h('h2', null, '2. Database'), et, h('div', { class: 'fields', style: 'margin-top:16px' }, field('Name', name), field('Image (optional)', image, 'Override the version, e.g. postgres:16-alpine.'),
        field('Public port (optional)', pub, 'Expose on the host, e.g. 5432, to connect from your laptop.')),
      h('p', { class: 'hint' }, 'Credentials are generated automatically. Daily backups are enabled by default.'), btn);
    } else if (k === 'service') {
      let tpl = null;
      const grid = h('div', { class: 'choices' });
      const domain = h('input', { placeholder: 'https://status.example.com — leave empty to generate one' });
      const btn = h('button', { class: 'primary', disabled: true }, 'Create & deploy');
      templates.forEach((t) => grid.append(h('button', { class: 'choice', 'data-t': t.id, onclick: () => {
        tpl = t.id; btn.disabled = false; grid.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.t === tpl));
      } }, h('span', { class: 'cat' }, t.category), h('b', null, t.name), h('small', null, t.description))));
      btn.addEventListener('click', busy(btn, () => create(btn, { kind: 'service', template: tpl, generate_domain: true, deploy: true, config: { domains: lines(domain.value) } })));
      form.append(h('h2', null, '2. Pick a service'), grid, h('div', { style: 'margin-top:16px' }, field('Domain', domain)), btn);
    }
  }
}

// ---------------------------------------------------------------- resource detail

async function resourcePage(uuid, tab) {
  tab = tab || 'overview';
  const r = await api('GET', '/api/resources/' + uuid);
  const tabs = [['overview', 'Overview'], ['config', 'Configuration']];
  if (r.kind !== 'database') tabs.push(['env', 'Variables']);
  tabs.push(['deployments', r.kind === 'database' ? 'History' : 'Deployments'], ['logs', 'Logs']);
  if (r.kind === 'database') tabs.push(['backups', 'Backups']);
  if (r.kind === 'application') tabs.push(['webhooks', 'Webhooks']);
  tabs.push(['danger', 'Danger zone']);

  const statusBadge = badge(r.status);
  const deployLabel = r.kind === 'database' ? 'Recreate' : 'Deploy';
  const actions = [
    h('button', { onclick: busy(null, async () => { await api('POST', `/api/resources/${uuid}/restart`); toast('Restarted'); }) }, 'Restart'),
    r.status === 'running' || r.status === 'degraded' || r.status === 'restarting'
      ? h('button', { onclick: busy(null, async () => { await api('POST', `/api/resources/${uuid}/stop`); toast('Stopped'); route(); }) }, 'Stop')
      : h('button', { onclick: busy(null, async () => { const res = await api('POST', `/api/resources/${uuid}/start`); if (res.uuid) location.hash = '#/d/' + res.uuid; else { toast('Started'); route(); } }) }, 'Start'),
    h('button', { class: 'primary', onclick: busy(null, async () => { const d = await api('POST', `/api/resources/${uuid}/deploy`, {}); location.hash = '#/d/' + d.uuid; }) }, deployLabel),
  ];
  const main = layout('projects',
    pageHead(h('span', { class: 'row' }, r.name, statusBadge), kindLabel(r) + ' on ' + r.server_name, actions,
      [h('a', { href: '#/projects' }, 'Projects'), ' / ', h('a', { href: '#/env/' + r.environment_uuid }, r.project_name + ' · ' + r.environment_name)]),
    h('div', { class: 'tabs' }, tabs.map(([k, l]) => h('a', { href: `#/r/${uuid}/${k}`, class: k === tab ? 'active' : '' }, l))));
  const body = h('div');
  main.append(body);
  const renderers = { overview: tabOverview, config: tabConfig, env: tabEnv, deployments: tabDeployments, logs: tabLogs, backups: tabBackups, webhooks: tabWebhooks, danger: tabDanger };
  await (renderers[tab] || tabOverview)(r, body);
  poll(async () => {
    const x = await api('GET', '/api/resources/' + uuid).catch(() => null);
    if (x && x.status !== statusBadge.textContent) statusBadge.replaceWith(Object.assign(badge(x.status), {}));
  }, 6000);
}

async function tabOverview(r, body) {
  const deps = r.kind === 'database' ? [] : await api('GET', `/api/resources/${r.uuid}/deployments`);
  const dl = h('dl', { class: 'kv' });
  const add = (k, v) => dl.append(h('dt', null, k), h('dd', null, v));
  if (r.urls.length) add('URLs', h('div', null, r.urls.map((u) => h('div', null, h('a', { href: u, target: '_blank', rel: 'noopener' }, u)))));
  if (r.kind === 'application') {
    const c = r.config;
    if (c.source === 'git') { add('Repository', h('span', { class: 'mono' }, c.git_url)); add('Branch', c.branch); add('Build pack', c.build_pack); }
    else add('Image', h('span', { class: 'mono' }, c.image));
    add('Port', String(c.port));
  }
  if (r.kind === 'database') {
    add('Engine', r.config.engine + ' (' + r.config.image + ')');
    add('Internal URL', copyField(r.internal_url, true));
    if (r.public_url) add('Public URL', copyField(r.public_url, true));
    add('Backups', r.config.backup_schedule + ', keep ' + r.config.backup_retention);
  }
  if (r.kind === 'service') add('Template', r.config.template || 'custom compose');
  add('Container', h('span', { class: 'mono' }, r.container_name));
  add('Server', h('a', { href: '#/servers/' + r.server_uuid }, r.server_name));
  add('Created', new Date(r.created_at).toLocaleString());
  body.append(h('div', { class: 'card' }, dl));
  if (r.kind === 'database') {
    body.append(h('p', { class: 'hint', style: 'margin-top:12px' }, 'Apps on the same server reach this database at the internal URL (Docker network "gethost").'));
  }
  if (deps.length) {
    body.append(h('h2', { style: 'margin:22px 0 10px' }, 'Latest deployments'), deploymentTable(deps.slice(0, 5)));
  }
}

function deploymentTable(deps, withRollback) {
  return h('div', { class: 'card flush' }, h('table', null,
    h('thead', null, h('tr', null, h('th', null, 'Status'), h('th', null, 'Commit'), h('th', null, 'Trigger'), h('th', null, 'Duration'), h('th', null, 'When'), withRollback ? h('th', null, '') : null)),
    h('tbody', null, deps.map((d) => h('tr', { class: 'click', onclick: () => { location.hash = '#/d/' + d.uuid; } },
      h('td', null, badge(d.status)),
      h('td', null, h('span', { class: 'mono' }, (d.commit_sha || '').slice(0, 7) || '—'), ' ', h('span', { class: 'muted' }, (d.commit_message || '').slice(0, 60))),
      h('td', { class: 'muted small' }, d.trigger),
      h('td', { class: 'muted small' }, duration(d)),
      h('td', { class: 'muted small' }, ago(d.created_at)),
      withRollback ? h('td', { class: 'right' }, d.status === 'success' && d.image ? h('button', { class: 'small', onclick: busy(null, async (e) => {
        e.stopPropagation();
        if (!(await confirmDialog('Roll back', 'Redeploy image ' + d.image + '?', 'Roll back'))) return;
        const nd = await api('POST', `/api/deployments/${d.uuid}/rollback`);
        location.hash = '#/d/' + nd.uuid;
      }) }, 'Roll back') : null) : null)))));
}

async function tabDeployments(r, body) {
  const deps = await api('GET', `/api/resources/${r.uuid}/deployments`);
  if (!deps.length) { body.append(h('div', { class: 'empty' }, 'No deployments yet.')); return; }
  body.append(deploymentTable(deps, r.kind === 'application'));
}

async function tabLogs(r, body) {
  const pre = h('pre', { class: 'log' }, 'Loading…');
  const tail = h('select', { style: 'width:auto' }, [100, 300, 1000, 3000].map((n) => h('option', { value: n, selected: n === 300 }, n + ' lines')));
  const auto = h('input', { type: 'checkbox' });
  const load = async () => {
    const t = await api('GET', `/api/resources/${r.uuid}/logs?tail=${tail.value}`, undefined, { text: true }).catch((e) => e.message);
    const atBottom = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 30;
    pre.textContent = t || '(no output)';
    if (atBottom) pre.scrollTop = pre.scrollHeight;
  };
  tail.addEventListener('change', load);
  body.append(h('div', { class: 'row', style: 'margin-bottom:10px' }, h('button', { onclick: guard(load) }, 'Refresh'), tail,
    h('label', { class: 'check', style: 'margin:0' }, auto, 'Auto-refresh')), pre);
  await load();
  pre.scrollTop = pre.scrollHeight;
  poll(() => { if (auto.checked) load(); }, 4000);
}

async function tabEnv(r, body) {
  const vars = await api('GET', `/api/resources/${r.uuid}/env`);
  const list = h('div');
  const addRow = (v) => {
    const key = h('input', { value: v.key || '', placeholder: 'KEY', class: 'mono' });
    const val = h('input', { value: v.value || '', placeholder: 'value', type: v.is_secret !== false && v.key ? 'password' : 'text', class: 'mono' });
    val.addEventListener('focus', () => { val.type = 'text'; });
    const build = h('input', { type: 'checkbox', checked: v.is_build });
    const secret = h('input', { type: 'checkbox', checked: v.is_secret !== false });
    const row = h('div', { class: 'env-row' }, key, val,
      r.kind === 'application' ? h('label', { class: 'check', title: 'Also pass as a build argument' }, build, 'Build') : h('span'),
      h('label', { class: 'check', title: 'Mask in deployment logs' }, secret, 'Secret'),
      h('button', { class: 'small icon-btn', title: 'Remove', onclick: () => row.remove() }, '✕'));
    row.read = () => ({ key: key.value.trim(), value: val.value, is_build: build.checked, is_secret: secret.checked });
    list.append(row);
  };
  vars.forEach(addRow);
  if (!vars.length) addRow({});
  const bulk = h('textarea', { placeholder: 'KEY=value\nOTHER_KEY=value', class: 'hidden', rows: 10 });
  const toggle = h('button', null, 'Paste .env');
  toggle.addEventListener('click', () => {
    if (bulk.classList.contains('hidden')) {
      bulk.value = [...list.children].map((x) => x.read()).filter((x) => x.key).map((x) => `${x.key}=${x.value}`).join('\n');
      bulk.classList.remove('hidden'); list.classList.add('hidden'); toggle.textContent = 'Back to editor';
    } else {
      list.replaceChildren();
      bulk.value.split('\n').forEach((line) => {
        const m = line.match(/^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$/);
        if (m) addRow({ key: m[1], value: m[2].replace(/^(['"])(.*)\1$/, '$2') });
      });
      bulk.classList.add('hidden'); list.classList.remove('hidden'); toggle.textContent = 'Paste .env';
    }
  });
  const save = h('button', { class: 'primary' }, 'Save variables');
  save.addEventListener('click', busy(save, async () => {
    if (!bulk.classList.contains('hidden')) toggle.click();
    const data = [...list.children].map((x) => x.read()).filter((x) => x.key);
    await api('PUT', `/api/resources/${r.uuid}/env`, data);
    toast('Saved — redeploy to apply');
  }));
  body.append(h('div', { class: 'card' },
    h('p', { class: 'muted' }, r.kind === 'service'
      ? 'Variables are available to the compose file as ${NAME}. GH_PASSWORD_* / GH_SECRET_* values were generated for you.'
      : 'Runtime environment variables. Tick Build to also pass one as a Docker build argument. PORT defaults to the app port.'),
    list, bulk, h('div', { class: 'row', style: 'margin-top:12px' }, h('button', { onclick: () => addRow({ is_secret: true }) }, '+ Add variable'), toggle, h('span', { class: 'grow' }), save)));
}

function tabWebhooks(r, body) {
  const w = r.webhooks || {};
  const secret = r.config.webhook_secret;
  body.append(h('div', { class: 'card stack' },
    h('div', null, h('h3', null, 'GitHub'), h('p', { class: 'muted' }, 'Repository → Settings → Webhooks → Add webhook. Content type: application/json. Events: just the push event.'),
      field('Payload URL', copyField(w.github)), field('Secret', copyField(secret, true))),
    h('div', null, h('h3', null, 'GitLab'), h('p', { class: 'muted' }, 'Settings → Webhooks, trigger: Push events. Use the secret as Secret token.'), field('URL', copyField(w.gitlab))),
    h('div', null, h('h3', null, 'Any CI or script'), h('p', { class: 'muted' }, 'POST to this URL to deploy the latest commit (append &commit=<sha> for a specific one).'), field('URL', copyField(w.generic, true))),
    h('p', { class: 'muted small' }, 'Pushes only deploy when Auto deploy is on (Configuration tab) and the branch matches "' + r.config.branch + '". The URL must be reachable from GitHub/GitLab — set an instance domain in Settings.')));
}

function tabDanger(r, body) {
  const vols = h('input', { type: 'checkbox' });
  body.append(h('div', { class: 'card', style: 'border-color:var(--danger)' },
    h('h2', null, 'Delete ' + r.name),
    h('p', { class: 'muted' }, 'Stops and removes the containers and images of this resource.'),
    h('label', { class: 'check', style: 'margin:12px 0' }, vols, 'Also delete volumes and backups (permanent data loss)'),
    h('button', { class: 'danger', onclick: busy(null, async () => {
      if (!(await confirmDialog('Delete resource', `Delete "${r.name}"${vols.checked ? ' and all of its data' : ''}? This cannot be undone.`, 'Delete', true))) return;
      try {
        await api('DELETE', `/api/resources/${r.uuid}?volumes=${vols.checked ? 1 : 0}`);
      } catch (e) {
        if (!(await confirmDialog('Cleanup failed', e.message + ' Delete the record anyway?', 'Force delete', true))) return;
        await api('DELETE', `/api/resources/${r.uuid}?volumes=${vols.checked ? 1 : 0}&force=1`);
      }
      toast('Deleted');
      location.hash = '#/env/' + r.environment_uuid;
    }) }, 'Delete resource')));
}

async function tabBackups(r, body) {
  const list = await api('GET', `/api/resources/${r.uuid}/backups`);
  const run = h('button', { class: 'primary' }, 'Back up now');
  run.addEventListener('click', busy(run, async () => { await api('POST', `/api/resources/${r.uuid}/backups`); toast('Backup finished'); route(); }));
  body.append(h('div', { class: 'row', style: 'margin-bottom:12px' },
    h('span', { class: 'muted grow' }, 'Schedule: ', h('b', null, r.config.backup_schedule), ', keeping the last ', r.config.backup_retention, '. Stored on the server under backups/', r.uuid, '.'), run));
  if (!list.length) { body.append(h('div', { class: 'empty' }, 'No backups yet.')); return; }
  body.append(h('div', { class: 'card flush' }, h('table', null,
    h('thead', null, h('tr', null, h('th', null, 'File'), h('th', null, 'Status'), h('th', null, 'Size'), h('th', null, 'When'), h('th', null, ''))),
    h('tbody', null, list.map((b) => h('tr', null,
      h('td', { class: 'mono' }, b.filename, b.message ? h('div', { class: 'muted small' }, b.message.slice(0, 200)) : null),
      h('td', null, badge(b.status)),
      h('td', null, bytes(b.size)),
      h('td', { class: 'muted small' }, ago(b.created_at)),
      h('td', { class: 'right' }, h('div', { class: 'row', style: 'justify-content:flex-end' },
        b.status === 'success' ? h('a', { class: 'btn small', href: `/api/backups/${b.uuid}/download` }, 'Download') : null,
        b.status === 'success' && !['redis', 'valkey'].includes(r.config.engine) ? h('button', { class: 'small', onclick: busy(null, async () => {
          if (!(await confirmDialog('Restore backup', `Restore ${b.filename} into ${r.name}? Existing data in the database will be overwritten.`, 'Restore', true))) return;
          await api('POST', `/api/backups/${b.uuid}/restore`); toast('Restored');
        }) }, 'Restore') : null,
        h('button', { class: 'small danger', onclick: busy(null, async () => {
          if (!(await confirmDialog('Delete backup', 'Delete ' + b.filename + '?', 'Delete', true))) return;
          await api('DELETE', `/api/backups/${b.uuid}`); route();
        }) }, 'Delete')))))))));
}

// configuration forms per kind
function tabConfig(r, body) {
  const c = r.config;
  const name = h('input', { value: r.name });
  const desc = h('input', { value: r.description });
  const save = h('button', { class: 'primary' }, 'Save');
  let collect;
  const card = h('div', { class: 'card' }, h('div', { class: 'fields' }, field('Name', name), field('Description', desc)));

  if (r.kind === 'application') {
    const i = (v, attrs) => h('input', Object.assign({ value: v === undefined || v === null ? '' : v }, attrs || {}));
    const f = {
      git_url: i(c.git_url), branch: i(c.branch), base_dir: i(c.base_dir), image: i(c.image),
      build_pack: h('select', null, ['auto', 'dockerfile', 'nixpacks', 'static', 'compose'].map((v) => h('option', { value: v, selected: c.build_pack === v }, v))),
      dockerfile_path: i(c.dockerfile_path), compose_path: i(c.compose_path), compose_service: i(c.compose_service),
      install_command: i(c.install_command), build_command: i(c.build_command), start_command: i(c.start_command), publish_dir: i(c.publish_dir),
      port: i(c.port, { type: 'number' }), health_path: i(c.health_path, { placeholder: '/health' }),
      memory_limit: i(c.memory_limit, { placeholder: '512m' }), cpu_limit: i(c.cpu_limit, { placeholder: '1.5' }),
      platform: h('select', null, [['', 'Native (arm64 on Apple silicon)'], ['linux/amd64', 'linux/amd64 (emulated on Mac)'], ['linux/arm64', 'linux/arm64']].map(([v, l]) => h('option', { value: v, selected: (c.platform || '') === v }, l))),
      keep_images: i(c.keep_images, { type: 'number' }),
      domains: h('textarea', { rows: 3 }, (c.domains || []).join('\n')),
      port_mappings: h('textarea', { rows: 2, placeholder: '8080:80' }, (c.port_mappings || []).join('\n')),
      volumes: h('textarea', { rows: 2, placeholder: 'data:/app/data\n/Users/me/files:/files' }, (c.volumes || []).join('\n')),
      auto_deploy: h('input', { type: 'checkbox', checked: c.auto_deploy }),
    };
    const git = c.source === 'git';
    card.append(
      h('h3', { style: 'margin-top:8px' }, 'Source'),
      git ? h('div', { class: 'fields' }, field('Repository URL', f.git_url), field('Branch', f.branch), field('Base directory', f.base_dir), field('Build pack', f.build_pack))
        : field('Image', f.image),
      git ? h('div', { class: 'fields' }, field('Dockerfile path', f.dockerfile_path), field('Compose file', f.compose_path), field('Compose service', f.compose_service)) : null,
      git ? h('div', { class: 'fields' }, field('Install command', f.install_command, 'Nixpacks/Node/static builds.'), field('Build command', f.build_command), field('Start command', f.start_command), field('Publish directory', f.publish_dir, 'Static sites: build output folder.')) : null,
      h('h3', { style: 'margin-top:8px' }, 'Networking'),
      field('Domains', f.domains, 'One URL per line. https:// gets a Let’s Encrypt certificate; a path (https://example.com/api) is routed and stripped.'),
      h('div', { class: 'fields' }, field('Port', f.port), field('Health check path', f.health_path, 'Optional. Must return 2xx before traffic switches over.')),
      field('Host port mappings', f.port_mappings, 'Optional, one per line (host:container). Causes brief downtime on deploy.'),
      h('h3', { style: 'margin-top:8px' }, 'Runtime'),
      field('Volumes', f.volumes, 'name:/path for a named volume, or an absolute host path.'),
      h('div', { class: 'fields' }, field('Memory limit', f.memory_limit), field('CPU limit', f.cpu_limit), field('Platform', f.platform), field('Images kept for rollback', f.keep_images)),
      git ? h('label', { class: 'check', style: 'margin-bottom:14px' }, f.auto_deploy, 'Auto deploy on push (webhooks)') : null);
    collect = () => Object.assign({}, c, {
      git_url: f.git_url.value.trim(), branch: f.branch.value.trim(), base_dir: f.base_dir.value.trim(), image: f.image.value.trim(),
      build_pack: git ? f.build_pack.value : 'image', dockerfile_path: f.dockerfile_path.value.trim(), compose_path: f.compose_path.value.trim(), compose_service: f.compose_service.value.trim(),
      install_command: f.install_command.value, build_command: f.build_command.value, start_command: f.start_command.value, publish_dir: f.publish_dir.value.trim(),
      port: +f.port.value, health_path: f.health_path.value.trim(), memory_limit: f.memory_limit.value.trim(), cpu_limit: f.cpu_limit.value.trim(), platform: f.platform.value,
      keep_images: +f.keep_images.value || 3, domains: lines(f.domains.value), port_mappings: lines(f.port_mappings.value), volumes: lines(f.volumes.value),
      auto_deploy: f.auto_deploy.checked,
    });
  } else if (r.kind === 'database') {
    const f = {
      image: h('input', { value: c.image }), db_name: h('input', { value: c.db_name }), user: h('input', { value: c.user }),
      password: h('input', { value: c.password, type: 'password' }), public_port: h('input', { type: 'number', value: c.public_port || '' }),
      memory_limit: h('input', { value: c.memory_limit || '', placeholder: '1g' }),
      backup_schedule: h('select', null, ['off', 'hourly', 'daily', 'weekly'].map((v) => h('option', { value: v, selected: c.backup_schedule === v }, v))),
      backup_retention: h('input', { type: 'number', value: c.backup_retention }),
    };
    f.password.addEventListener('focus', () => { f.password.type = 'text'; });
    card.append(h('div', { class: 'fields' }, field('Image', f.image), field('Database', f.db_name), field('User', f.user), field('Password', f.password),
      field('Public port', f.public_port, 'Empty = only reachable inside the Docker network.'), field('Memory limit', f.memory_limit),
      field('Backup schedule', f.backup_schedule), field('Backups kept', f.backup_retention)),
    h('div', { class: 'notice warn', style: 'margin-bottom:14px' }, 'Database name, user and password are applied when the data volume is first created. Changing them later does not alter an existing database.'));
    collect = () => Object.assign({}, c, { image: f.image.value.trim(), db_name: f.db_name.value.trim(), user: f.user.value.trim(), password: f.password.value,
      public_port: +f.public_port.value || 0, memory_limit: f.memory_limit.value.trim(), backup_schedule: f.backup_schedule.value, backup_retention: +f.backup_retention.value || 7 });
  } else {
    const compose = h('textarea', { rows: 18 }, c.compose);
    const domains = h('textarea', { rows: 2 }, (c.domains || []).join('\n'));
    const svc = h('input', { value: c.main_service });
    const port = h('input', { type: 'number', value: c.port });
    card.append(field('Domains', domains, 'One URL per line, routed to the service below.'),
      h('div', { class: 'fields' }, field('Exposed service', svc), field('Port', port)),
      field('docker-compose.yml', compose, 'Use ${GH_URL}, ${GH_HOST}, ${GH_PASSWORD_NAME}, ${GH_USER_NAME}, ${GH_SECRET_NAME} placeholders.'));
    collect = () => Object.assign({}, c, { compose: compose.value, domains: lines(domains.value), main_service: svc.value.trim(), port: +port.value });
  }
  save.addEventListener('click', busy(save, async () => {
    await api('PUT', '/api/resources/' + r.uuid, { name: name.value, description: desc.value, config: collect() });
    toast('Saved — deploy to apply changes');
  }));
  card.append(save);
  body.append(card);
}

// ---------------------------------------------------------------- deployment view

async function deploymentPage(uuid) {
  let d = await api('GET', '/api/deployments/' + uuid);
  const r = await api('GET', '/api/resources/' + (await resourceUUIDFor(d))).catch(() => null);
  const st = badge(d.status);
  const pre = h('pre', { class: 'log', style: 'max-height:70vh' });
  colorLog(pre, d.logs);
  let offset = d.logs.length;
  const cancel = h('button', { class: 'danger' + (['queued', 'running'].includes(d.status) ? '' : ' hidden'), onclick: busy(null, async () => { await api('POST', `/api/deployments/${uuid}/cancel`); toast('Cancelling…'); }) }, 'Cancel');
  const meta = h('div', { class: 'muted small' });
  const setMeta = () => meta.replaceChildren(d.trigger, d.commit_sha ? ' · ' + d.commit_sha.slice(0, 7) + ' ' + (d.commit_message || '') : '', d.started_at ? ' · ' + duration(d) : '');
  setMeta();
  layout('projects',
    pageHead(h('span', { class: 'row' }, 'Deployment', st), meta, [cancel, r ? h('a', { class: 'btn', href: '#/r/' + r.uuid }, 'Back to ' + r.name) : null],
      r ? [h('a', { href: '#/env/' + r.environment_uuid }, r.project_name), ' / ', h('a', { href: '#/r/' + r.uuid }, r.name)] : null),
    pre);
  pre.scrollTop = pre.scrollHeight;
  if (!['queued', 'running'].includes(d.status)) return;
  poll(async () => {
    if (location.hash !== '#/d/' + uuid) return;
    const x = await api('GET', `/api/deployments/${uuid}?offset=${offset}`).catch(() => null);
    if (!x) return;
    const atBottom = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 40;
    if (x.logs) { colorLog(pre, x.logs.replace(/\n$/, '')); offset += x.logs.length; }
    if (atBottom) pre.scrollTop = pre.scrollHeight;
    d = Object.assign(d, x);
    setMeta();
    if (x.status !== st.textContent) {
      st.className = 'badge s-' + x.status; st.textContent = x.status;
      if (!['queued', 'running'].includes(x.status)) { cancel.classList.add('hidden'); toast('Deployment ' + x.status, x.status !== 'success'); }
    }
  }, 1200);
}

const resourceIdCache = {};
async function resourceUUIDFor(d) {
  if (resourceIdCache[d.resource_id]) return resourceIdCache[d.resource_id];
  const all = await api('GET', '/api/resources');
  all.forEach((x) => { resourceIdCache[x.id] = x.uuid; });
  return resourceIdCache[d.resource_id];
}

// ---------------------------------------------------------------- servers

async function serversPage() {
  const main = layout('servers', pageHead('Servers', 'Machines GET.host deploys to: this Mac (or Linux box) plus any Linux server reachable over SSH.',
    h('button', { class: 'primary', onclick: guard(() => serverForm()) }, 'Add server')));
  const servers = await api('GET', '/api/servers');
  main.append(h('div', { class: 'card flush' }, h('table', null,
    h('thead', null, h('tr', null, h('th', null, 'Name'), h('th', null, 'Address'), h('th', null, 'Status'), h('th', null, 'Docker'), h('th', null, 'Proxy'))),
    h('tbody', null, servers.map((s) => h('tr', { class: 'click', onclick: () => { location.hash = '#/servers/' + s.uuid; } },
      h('td', null, h('b', null, s.name)),
      h('td', { class: 'mono' }, s.is_local ? 'local' : `${s.user}@${s.host}:${s.port}`),
      h('td', null, badge(s.status)),
      h('td', { class: 'muted' }, s.docker_version || '—'),
      h('td', null, badge(s.proxy_status === 'running' ? 'running' : 'stopped'))))))));
}

async function serverForm(existing, keyUUID) {
  const keys = await api('GET', '/api/keys');
  const name = h('input', { value: existing ? existing.name : '' , placeholder: 'hetzner-1' });
  const host = h('input', { value: existing ? existing.host : '', placeholder: '203.0.113.10' });
  const port = h('input', { type: 'number', value: existing ? existing.port : 22 });
  const user = h('input', { value: existing ? existing.user : 'root' });
  const key = h('select', null, keys.map((k) => h('option', { value: k.uuid, selected: k.uuid === keyUUID }, k.name)));
  const local = existing && existing.is_local;
  const body = h('div', null,
    field('Name', name),
    field(local ? 'Address shown in URLs' : 'Host / IP', host, local ? 'Set this Mac’s LAN IP (e.g. 192.168.1.20) so generated sslip.io domains and database URLs work from other devices.' : null),
    local ? null : h('div', { class: 'fields' }, field('SSH port', port), field('SSH user', user)),
    local ? null : (keys.length ? field('SSH key', key, 'Add the key’s public part to ~/.ssh/authorized_keys on the server.') :
      h('div', { class: 'notice warn' }, 'Create or import an SSH key on the Keys page first.')));
  modal(existing ? 'Edit server' : 'Add server', body, {
    buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
      const payload = { name: name.value, host: host.value, port: +port.value, user: user.value, key_uuid: key.value };
      const s = existing ? await api('PUT', '/api/servers/' + existing.uuid, payload) : await api('POST', '/api/servers', payload);
      close();
      location.hash = '#/servers/' + s.uuid;
      route();
    }) }, 'Save')],
  });
}

async function serverPage(uuid) {
  const { server: s, resources, key_uuid } = await api('GET', '/api/servers/' + uuid);
  const out = h('pre', { class: 'log hidden', style: 'min-height:120px;margin-top:14px' });
  const checks = h('div');
  const showOut = (t) => { out.classList.remove('hidden'); out.textContent += t; out.scrollTop = out.scrollHeight; };
  const validate = h('button', null, 'Validate');
  validate.addEventListener('click', busy(validate, async () => {
    const c = await api('POST', `/api/servers/${uuid}/validate`);
    const row = (ok, label, detail) => h('div', { class: 'row', style: 'margin:4px 0' }, badge(ok ? 'ready' : 'failed'), h('b', null, label), h('span', { class: 'muted' }, detail || ''));
    checks.replaceChildren(h('div', { class: 'card', style: 'margin-top:14px' }, h('h3', null, 'Checks'),
      row(c.reachable, 'Reachable', c.os ? `${c.os} ${c.arch}` : c.error),
      row(!!c.docker_version, 'Docker', c.docker_version || c.error),
      row(!!c.compose, 'Docker Compose', c.compose),
      row(c.git, 'git', c.git ? '' : 'needed for Git deployments'),
      row(c.nixpacks, 'nixpacks', c.nixpacks ? '' : 'optional — brew install nixpacks'),
      row(c.proxy_running, 'Proxy', c.proxy_running ? 'running' : 'not running')));
  }));
  const main = layout('servers',
    pageHead(h('span', { class: 'row' }, s.name, badge(s.status)), s.is_local ? 'This machine · Docker ' + (s.docker_version || 'not detected') : `${s.user}@${s.host}:${s.port} · Docker ${s.docker_version || 'not detected'}`, [
      validate,
      h('button', { onclick: guard(() => serverForm(s, key_uuid)) }, 'Edit'),
      s.is_local ? null : h('button', { class: 'danger', onclick: busy(null, async () => {
        if (!(await confirmDialog('Remove server', `Remove ${s.name} from GET.host? Containers on it keep running.`, 'Remove', true))) return;
        await api('DELETE', '/api/servers/' + uuid); location.hash = '#/servers';
      }) }, 'Remove'),
    ], [h('a', { href: '#/servers' }, 'Servers'), ' / ', s.name]),
    h('div', { class: 'grid cols-2' },
      h('div', { class: 'card' }, h('h2', null, 'Reverse proxy'),
        h('p', { class: 'muted' }, 'Traefik routes your domains to containers and issues Let’s Encrypt certificates. It listens on ports 80 and 443.'),
        h('div', { class: 'row' }, badge(s.proxy_status === 'running' ? 'running' : 'stopped'), h('span', { class: 'grow' }),
          h('button', { onclick: busy(null, async () => { await api('POST', `/api/servers/${uuid}/proxy/stop`); toast('Proxy stopped'); route(); }) }, 'Stop'),
          h('button', { class: 'primary', onclick: busy(null, async () => { await api('POST', `/api/servers/${uuid}/proxy/start`); toast('Proxy started'); route(); }) }, s.proxy_status === 'running' ? 'Restart proxy' : 'Start proxy'))),
      h('div', { class: 'card' }, h('h2', null, 'Maintenance'),
        h('p', { class: 'muted' }, s.is_local ? 'Docker on macOS comes from OrbStack, Docker Desktop or Colima.' : 'Install Docker on a fresh Ubuntu/Debian server, or free disk space.'),
        h('div', { class: 'row' },
          h('button', { onclick: guard(async () => { out.textContent = ''; await streamText(`/api/servers/${uuid}/install-docker`, showOut); }) }, s.is_local ? 'Docker setup help' : 'Install Docker'),
          h('button', { onclick: guard(async () => { out.textContent = ''; await streamText(`/api/servers/${uuid}/cleanup`, showOut); }) }, 'Clean up images & cache')))),
    checks, out);

  const metrics = h('div', { class: 'card flush', style: 'margin-top:16px' }, h('div', { style: 'padding:16px' }, h('span', { class: 'muted' }, 'Loading usage…')));
  main.append(h('h2', { style: 'margin:24px 0 10px' }, 'Resources'),
    resources.length ? h('div', { class: 'grid cols-3' }, resources.map((r) => h('a', { class: 'tile', href: '#/r/' + r.uuid }, h('div', { class: 'title' }, h('span', { class: 'grow' }, r.name), badge(r.status)), h('div', { class: 'meta' }, r.kind))))
      : h('div', { class: 'empty' }, 'No resources on this server yet.'),
    h('h2', { style: 'margin:24px 0 0' }, 'Usage'), metrics);
  const loadMetrics = async () => {
    try {
      const m = await api('GET', `/api/servers/${uuid}/metrics`);
      metrics.replaceChildren(
        h('div', { style: 'padding:14px 16px', class: 'muted small' }, h('div', null, m.memory), h('div', null, m.load), h('div', { class: 'mono' }, m.disk)),
        m.containers.length ? h('table', null, h('thead', null, h('tr', null, h('th', null, 'Container'), h('th', null, 'CPU'), h('th', null, 'Memory'), h('th', null, 'Net I/O'))),
          h('tbody', null, m.containers.map((c) => h('tr', null, h('td', { class: 'mono' }, c.name), h('td', null, c.cpu), h('td', null, c.mem, ' ', h('span', { class: 'muted' }, c.mem_pct)), h('td', { class: 'muted' }, c.net))))) : null);
    } catch (e) {
      metrics.replaceChildren(h('div', { style: 'padding:16px', class: 'muted' }, 'Could not read usage: ' + e.message));
    }
  };
  loadMetrics();
  poll(() => { if (location.hash === '#/servers/' + uuid) loadMetrics(); }, 15000);
}

// ---------------------------------------------------------------- keys

async function keysPage() {
  const main = layout('keys', pageHead('Keys', 'SSH keys for remote servers and private Git repositories (deploy keys).',
    h('button', { class: 'primary', onclick: guard(keyForm) }, 'Add key')));
  const keys = await api('GET', '/api/keys');
  if (!keys.length) { main.append(h('div', { class: 'empty' }, h('p', null, 'No keys yet.'), h('button', { class: 'primary', onclick: guard(keyForm) }, 'Generate a key'))); return; }
  main.append(h('div', { class: 'stack' }, keys.map((k) => h('div', { class: 'card' },
    h('div', { class: 'row', style: 'margin-bottom:10px' }, h('b', { class: 'grow' }, k.name),
      h('button', { class: 'small danger', onclick: busy(null, async () => {
        if (!(await confirmDialog('Delete key', `Delete key "${k.name}"? Servers and apps using it will stop working.`, 'Delete', true))) return;
        await api('DELETE', '/api/keys/' + k.uuid); route();
      }) }, 'Delete')),
    field('Public key', copyField(k.public_key), 'Add to ~/.ssh/authorized_keys on a server, or as a read-only deploy key on GitHub/GitLab.')))));
}

function keyForm() {
  const name = h('input', { placeholder: 'my-key' });
  const priv = h('textarea', { rows: 6, placeholder: 'Leave empty to generate a new ed25519 key, or paste an existing private key (no passphrase).' });
  modal('Add SSH key', h('div', null, field('Name', name), field('Private key (optional)', priv)), {
    buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
      await api('POST', '/api/keys', { name: name.value, private_key: priv.value }); close(); route();
    }) }, priv.value ? 'Import' : 'Save')],
  });
}

// ---------------------------------------------------------------- settings

async function settingsPage() {
  const [s, tokens, users] = await Promise.all([api('GET', '/api/settings'), api('GET', '/api/tokens'), ME.is_admin ? api('GET', '/api/users') : []]);
  const inp = (k, ph) => h('input', { value: s[k] || '', placeholder: ph || '' });
  const chk = (k, def) => h('input', { type: 'checkbox', checked: (s[k] || def) === '1' });
  const f = {
    instance_name: inp('instance_name', 'GET.host'), instance_domain: inp('instance_domain', 'https://deploy.example.com'),
    wildcard_domain: inp('wildcard_domain', 'apps.example.com'), acme_email: inp('acme_email', 'you@example.com'),
    proxy_http_port: inp('proxy_http_port', '80'), proxy_https_port: inp('proxy_https_port', '443'),
    notify_webhook_url: inp('notify_webhook_url', 'https://hooks.slack.com/… or https://ntfy.sh/my-topic'),
    notify_deployment_failed: chk('notify_deployment_failed', '1'), notify_deployment_success: chk('notify_deployment_success', '0'),
    notify_backup_failed: chk('notify_backup_failed', '1'), notify_resource_down: chk('notify_resource_down', '1'), notify_server_unreachable: chk('notify_server_unreachable', '1'),
  };
  const save = h('button', { class: 'primary' }, 'Save settings');
  save.addEventListener('click', busy(save, async () => {
    const out = {};
    for (const [k, el] of Object.entries(f)) out[k] = el.type === 'checkbox' ? (el.checked ? '1' : '0') : el.value;
    await api('PUT', '/api/settings', out);
    toast('Settings saved');
  }));
  const main = layout('settings', pageHead('Settings', 'Instance version ' + (STATE.version || 'dev')));
  main.append(h('div', { class: 'stack' },
    h('div', { class: 'card' }, h('h2', null, 'Instance'),
      h('div', { class: 'fields' },
        field('Dashboard domain', f.instance_domain, 'Serve this dashboard through the proxy, e.g. https://deploy.example.com. Restart the proxy after changing.'),
        field('Wildcard domain', f.wildcard_domain, 'Point *.apps.example.com to this server and new apps get name.apps.example.com.'),
        field('Let’s Encrypt email', f.acme_email),
        field('Proxy HTTP port', f.proxy_http_port), field('Proxy HTTPS port', f.proxy_https_port)),
      h('h2', { style: 'margin-top:8px' }, 'Notifications'),
      field('Webhook URL', f.notify_webhook_url, 'Slack and Discord incoming webhooks, ntfy topics, or any JSON endpoint.'),
      h('div', { class: 'row', style: 'gap:18px;margin-bottom:14px' },
        h('label', { class: 'check' }, f.notify_deployment_failed, 'Deployment failed'),
        h('label', { class: 'check' }, f.notify_deployment_success, 'Deployment succeeded'),
        h('label', { class: 'check' }, f.notify_backup_failed, 'Backup failed'),
        h('label', { class: 'check' }, f.notify_resource_down, 'Resource stopped'),
        h('label', { class: 'check' }, f.notify_server_unreachable, 'Server unreachable')),
      h('div', { class: 'row' }, save, h('button', { onclick: busy(null, async () => { await api('POST', '/api/settings/test-notification'); toast('Test sent'); }) }, 'Send test'))),

    h('div', { class: 'card' }, h('h2', null, 'API tokens'),
      h('p', { class: 'muted' }, 'Use with Authorization: Bearer <token> against /api/*. For example: curl -X POST -H "Authorization: Bearer $TOKEN" ' + location.origin + '/api/resources/<uuid>/deploy'),
      tokens.length ? h('table', { style: 'margin-bottom:12px' }, h('tbody', null, tokens.map((t) => h('tr', null, h('td', null, t.name), h('td', { class: 'muted small' }, 'created ' + ago(t.created_at)), h('td', { class: 'muted small' }, t.last_used_at ? 'used ' + ago(t.last_used_at) : 'never used'),
        h('td', { class: 'right' }, h('button', { class: 'small danger', onclick: busy(null, async () => { await api('DELETE', '/api/tokens/' + t.id); route(); }) }, 'Revoke')))))) : null,
      h('button', { onclick: guard(async () => {
        const name = await promptDialog('New API token', 'Name', 'ci');
        if (!name) return;
        const { token } = await api('POST', '/api/tokens', { name });
        modal('Token created', h('div', null, h('p', null, 'Copy it now — it will not be shown again.'), copyField(token)), { buttons: (close) => [h('button', { class: 'primary', onclick: () => { close(); route(); } }, 'Done')] });
      }) }, 'Create token')),

    ME.is_admin ? h('div', { class: 'card' }, h('h2', null, 'Users'),
      h('table', { style: 'margin-bottom:12px' }, h('tbody', null, users.map((u) => h('tr', null, h('td', null, u.email), h('td', null, u.is_admin ? h('span', { class: 'badge plain' }, 'admin') : ''),
        h('td', { class: 'right' }, u.id === ME.id ? null : h('button', { class: 'small danger', onclick: busy(null, async () => {
          if (!(await confirmDialog('Remove user', 'Remove ' + u.email + '?', 'Remove', true))) return;
          await api('DELETE', '/api/users/' + u.id); route();
        }) }, 'Remove')))))),
      h('button', { onclick: guard(() => {
        const email = h('input', { type: 'email' }); const pw = h('input', { type: 'password' }); const adm = h('input', { type: 'checkbox' });
        modal('Add user', h('div', null, field('Email', email), field('Password', pw), h('label', { class: 'check' }, adm, 'Administrator')), {
          buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
            await api('POST', '/api/users', { email: email.value, password: pw.value, is_admin: adm.checked }); close(); route();
          }) }, 'Add')],
        });
      }) }, 'Add user')) : null,

    h('div', { class: 'card' }, h('h2', null, 'Your password'), (() => {
      const cur = h('input', { type: 'password', autocomplete: 'current-password' }); const nw = h('input', { type: 'password', autocomplete: 'new-password' });
      const b = h('button', null, 'Change password');
      b.addEventListener('click', busy(b, async () => { await api('POST', '/api/me/password', { current: cur.value, new: nw.value }); cur.value = nw.value = ''; toast('Password changed'); }));
      return h('div', null, h('div', { class: 'fields' }, field('Current password', cur), field('New password', nw)), b);
    })()),

    h('div', { class: 'card' }, h('h2', null, 'Activity'), h('div', { id: 'audit', class: 'muted' }, 'Loading…'))));
  const audit = await api('GET', '/api/audit');
  document.getElementById('audit').replaceChildren(audit.length ? h('table', null, h('tbody', null, audit.slice(0, 50).map((a) =>
    h('tr', null, h('td', { class: 'small' }, a.user_email), h('td', null, a.action), h('td', { class: 'muted' }, a.target), h('td', { class: 'muted small right' }, ago(a.created_at)))))) : 'Nothing yet.');
}

// ---------------------------------------------------------------- router

async function route() {
  pollers.forEach(clearInterval);
  pollers = [];
  document.querySelectorAll('.modal-bg').forEach((m) => m.remove());
  const hash = location.hash.replace(/^#/, '') || '/';
  if (!ME) {
    try {
      STATE = await api('GET', '/api/auth/state');
      ME = STATE.user || null;
    } catch (e) { /* offline */ }
  }
  if (!ME) return authPage(STATE.needs_setup);
  if (hash === '/login') { location.hash = '#/'; return; }
  const parts = hash.split('/').filter(Boolean);
  try {
    switch (parts[0]) {
      case undefined: return await dashboardPage();
      case 'projects': return await projectsPage();
      case 'env': return await environmentPage(parts[1]);
      case 'new': return await newResourcePage(parts[1]);
      case 'r': return await resourcePage(parts[1], parts[2]);
      case 'd': return await deploymentPage(parts[1]);
      case 'servers': return parts[1] ? await serverPage(parts[1]) : await serversPage();
      case 'keys': return await keysPage();
      case 'settings': return await settingsPage();
      default: location.hash = '#/';
    }
  } catch (e) {
    layout('', h('div', { class: 'empty' }, h('p', null, e.message), h('a', { class: 'btn', href: '#/' }, 'Back to dashboard')));
  }
}

window.addEventListener('hashchange', route);
route();
