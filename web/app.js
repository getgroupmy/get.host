/* GET.host dashboard — dependency-free single page app. */
'use strict';

// ---------------------------------------------------------------- helpers

const $app = document.getElementById('app');
let ME = null;
let STATE = { needs_setup: false, version: '', instance_name: '' };
let NAV = 0; // every navigation gets a number; work started by an earlier one must not touch the page
let pollers = [];
let UPDATE_AVAILABLE = false; // shown as a dot next to Changelog
let updatesAsked = false;

const ACTIVE = ['queued', 'running']; // deployment states that are still going on
const UP = ['running', 'degraded', 'restarting', 'unhealthy']; // resource states with containers running
const TROUBLE = ['exited', 'degraded', 'restarting', 'unhealthy'];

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
  attach(el, children);
  return el;
}

// nodes turns what may stand where children go (elements, text, numbers, lists of those, and
// null/undefined/false for "nothing here") into DOM nodes.
function nodes(children) {
  return children.flat(Infinity).filter((c) => c !== null && c !== undefined && c !== false)
    .map((c) => (c instanceof Node ? c : document.createTextNode(String(c))));
}

// attach appends children to an element, put replaces what the element holds. They are used instead of
// el.append and el.replaceChildren, which would show a missing child as the word "null".
function attach(el, ...children) { el.append(...nodes(children)); return el; }
function put(el, ...children) { el.replaceChildren(...nodes(children)); return el; }

// Signing in sets a cookie and returns a key, and GET.host takes the two only together. The browser
// sends the cookie to everything under this host name, whatever the port: also to an application
// that was given the same name. The key stays in storage that only pages of the dashboard's own
// address can read, and travels in a header that only they can send.
const KEY_STORE = 'gethost.session_key';
let keyInMemory = ''; // where the browser offers no storage: until the page is closed

function sessionKey() {
  let k = keyInMemory;
  try { k = localStorage.getItem(KEY_STORE) || k; } catch (e) { /* no storage */ }
  return /^[0-9a-f]{64}$/.test(k) ? k : '';
}

function rememberKey(k) {
  keyInMemory = k || '';
  try {
    if (k) localStorage.setItem(KEY_STORE, k); else localStorage.removeItem(KEY_STORE);
  } catch (e) { /* no storage */ }
}

async function request(method, path, body) {
  // without a session the header still says that the request comes from the dashboard's own page
  const init = { method, headers: { 'X-GetHost': sessionKey() || '1' }, credentials: 'same-origin' };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, init);
  } catch (e) {
    const err = new Error('GET.host cannot be reached — is it still running?');
    err.cutOff = true;
    throw err;
  }
  if (res.status === 401 && !path.startsWith('/api/auth')) {
    ME = null;
    if (location.hash === '#/login') route(); else location.hash = '#/login';
    throw new Error('Please sign in');
  }
  return res;
}

// failure turns an error response into an Error that carries the status and the decoded body.
async function failure(res) {
  const text = await res.text().catch(() => '');
  let data = {};
  try { data = JSON.parse(text) || {}; } catch (e) { /* not JSON */ }
  // GET.host answers errors in JSON. A web page instead comes from something between the browser
  // and GET.host — Cloudflare, a tunnel, the proxy — that could not reach it: it is not shown.
  const page = !data.error && (/^\s*</.test(text) || /html/i.test(res.headers.get('Content-Type') || ''));
  const err = new Error(page
    ? `GET.host did not answer: what stands between this browser and GET.host (a proxy, a tunnel, Cloudflare) answered HTTP ${res.status} in its place.`
    : data.error || text.trim() || res.statusText || 'HTTP ' + res.status);
  err.status = res.status;
  err.data = data;
  err.cutOff = page;
  return err;
}

async function api(method, path, body, opts = {}) {
  const res = await request(method, path, body);
  if (!res.ok) throw await failure(res);
  if (opts.text) return res.text();
  return res.json().catch(() => ({}));
}

// Streams a plain-text response into a callback (used for install / cleanup output).
async function streamText(path, onChunk) {
  const res = await request('POST', path);
  if (!res.ok) throw await failure(res);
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
  setTimeout(() => t.remove(), isError ? 9000 : 3500);
}

function guard(fn) {
  return async (...args) => {
    try { await fn(...args); } catch (e) { if (!(e instanceof Stale)) toast(e.message, true); }
  };
}

function busy(btn, fn) {
  return guard(async (ev) => {
    const b = btn || (ev && ev.currentTarget);
    if (b && b.disabled) return; // already under way: a second Enter while the first request is out
    if (b) b.disabled = true;
    try { await fn(ev); } finally { if (b) b.disabled = false; }
  });
}

// modal shows a dialog. Escape and a click next to it dismiss it, which calls opts.onDismiss.
function modal(title, body, opts = {}) {
  const bg = h('div', { class: 'modal-bg' });
  const close = () => { document.removeEventListener('keydown', onKey); bg.remove(); };
  const dismiss = () => { close(); if (opts.onDismiss) opts.onDismiss(); };
  const onKey = (e) => {
    if (e.key === 'Escape' && document.querySelector('.modal-bg:last-of-type') === bg) dismiss();
  };
  const box = h('div', { class: 'modal' + (opts.wide ? ' wide' : ''), role: 'dialog', 'aria-modal': 'true' }, h('h2', null, title), body);
  const row = h('div', { class: 'actions' });
  (opts.buttons ? opts.buttons(close) : [h('button', { onclick: close }, 'Close')]).forEach((b) => attach(row, b));
  attach(box, row);
  attach(bg, box);
  bg.addEventListener('mousedown', (e) => { if (e.target === bg) dismiss(); });
  bg.closeModal = close;
  document.addEventListener('keydown', onKey);
  attach(document.body, bg);
  // forms start in their first field; a question starts on its answer — the safe one if the other destroys something
  const first = box.querySelector('input, textarea, select') || row.querySelector('button.primary') || row.querySelector('button');
  if (first) first.focus();
  return close;
}

function confirmDialog(title, text, okLabel, danger, extra) {
  return new Promise((resolve) => {
    modal(title, h('div', null, h('p', null, text), extra || null), {
      onDismiss: () => resolve(false),
      buttons: (close) => [
        h('button', { onclick: () => { close(); resolve(false); } }, 'Cancel'),
        h('button', { class: danger ? 'danger-fill' : 'primary', onclick: () => { close(); resolve(true); } }, okLabel),
      ],
    });
  });
}

function promptDialog(title, label, placeholder, okLabel) {
  return new Promise((resolve) => {
    const input = h('input', { placeholder: placeholder || '' });
    let closeFn = () => {};
    const submit = () => { closeFn(); resolve(input.value.trim()); };
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') submit(); });
    closeFn = modal(title, h('div', { class: 'field' }, h('label', null, label), input), {
      onDismiss: () => resolve(null),
      buttons: (close) => [
        h('button', { onclick: () => { close(); resolve(null); } }, 'Cancel'),
        h('button', { class: 'primary', onclick: submit }, okLabel || 'Create'),
      ],
    });
  });
}

function badge(status) {
  return h('span', { class: 'badge s-' + (status || 'unknown') }, status || 'unknown');
}

function setBadge(el, status) {
  el.className = 'badge s-' + (status || 'unknown');
  el.textContent = status || 'unknown';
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
  const s = Math.max(0, Math.round((end - new Date(d.started_at)) / 1000));
  return s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's';
}

function bytes(n) {
  if (!n) return '0 B';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return n.toFixed(i ? 1 : 0) + ' ' + u[i];
}

// copyText also works where the Clipboard API does not: on plain-http addresses in the local network.
async function copyText(text) {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch (e) { /* try the old way */ }
  const ta = h('textarea', { style: 'position:fixed;top:0;left:0;width:1px;height:1px;opacity:0', readonly: true });
  ta.value = text;
  attach(document.body, ta);
  ta.select();
  let done = false;
  try { done = document.execCommand('copy'); } catch (e) { done = false; }
  ta.remove();
  return done;
}

function copyField(value, secret) {
  value = value === null || value === undefined ? '' : String(value);
  const dots = () => '•'.repeat(Math.min(32, Math.max(8, value.length)));
  const code = h('code', null, secret ? dots() : value);
  let shown = !secret;
  return h('div', { class: 'copy' }, code,
    secret ? h('button', { class: 'small', type: 'button', onclick: (e) => { shown = !shown; code.textContent = shown ? value : dots(); e.currentTarget.textContent = shown ? 'Hide' : 'Show'; } }, 'Show') : null,
    h('button', { class: 'small', type: 'button', onclick: async () => {
      if (await copyText(value)) toast('Copied');
      else { shown = true; code.textContent = value; toast('Could not copy — select the text and copy it yourself', true); }
    } }, 'Copy'));
}

function field(label, input, hint) {
  return h('div', { class: 'field' }, h('label', null, label), input, hint ? h('div', { class: 'hint' }, hint) : null);
}

function lines(text) { return (text || '').split('\n').map((s) => s.trim()).filter(Boolean); }

function colorLog(pre, text) {
  if (!text) return;
  for (const line of text.replace(/\n$/, '').split('\n')) {
    let cls = null;
    if (line.startsWith('$ ')) cls = 'cmd';
    else if (/ERROR|failed|error:/i.test(line)) cls = 'err';
    else if (/successfully|Live at|passed/.test(line)) cls = 'ok';
    attach(pre, cls ? h('span', { class: cls }, line + '\n') : document.createTextNode(line + '\n'));
  }
}

// masks an input or textarea like a password field while it is not being edited — without being
// one, so that password managers leave it alone.
function maskable(el, isSecret) {
  const apply = () => el.classList.toggle('masked', isSecret() && !!el.value && document.activeElement !== el);
  el.addEventListener('focus', () => el.classList.remove('masked'));
  el.addEventListener('blur', apply);
  apply();
  return apply;
}

const ICONS = {
  dash: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="3" y="3" width="7" height="9" rx="1"/><rect x="14" y="3" width="7" height="5" rx="1"/><rect x="14" y="12" width="7" height="9" rx="1"/><rect x="3" y="16" width="7" height="5" rx="1"/></svg>',
  proj: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
  server: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="3" y="4" width="18" height="7" rx="1.5"/><rect x="3" y="13" width="18" height="7" rx="1.5"/><path d="M7 7.5h.01M7 16.5h.01"/></svg>',
  key: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="8" cy="15" r="4"/><path d="m11 12 9-9M17 6l3 3"/></svg>',
  log: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M14 3H6a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V9z"/><path d="M14 3v6h6M8 13h8M8 17h5"/></svg>',
  gear: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3h0a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8v0a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/></svg>',
};

// ---------------------------------------------------------------- layout & navigation

function layout(active, ...content) {
  const link = (href, icon, label, key, dot) => h('a', { href, class: active === key ? 'active' : '' }, h('span', { html: ICONS[icon] }), label,
    dot ? h('span', { class: 'nav-dot', id: 'update-dot', hidden: !UPDATE_AVAILABLE, title: 'An update is available' }) : null);
  const main = h('main', { class: 'main' }, content);
  const signOut = guard(async () => { await api('POST', '/api/auth/logout'); rememberKey(''); ME = null; if (location.hash === '#/login') route(); else location.hash = '#/login'; });
  put($app, h('div', { class: 'shell' },
    h('aside', { class: 'sidebar' },
      h('a', { class: 'brand', href: '#/' }, h('img', { src: '/logo.svg', alt: '' }), h('span', null, 'GET', h('b', null, '.'), 'host')),
      h('nav', { class: 'nav' },
        link('#/', 'dash', 'Dashboard', 'dash'),
        link('#/projects', 'proj', 'Projects', 'projects'),
        ME && ME.is_admin ? link('#/servers', 'server', 'Servers', 'servers') : null,
        link('#/keys', 'key', 'Keys', 'keys'),
        link('#/changelog', 'log', 'Changelog', 'changelog', true),
        link('#/settings', 'gear', 'Settings', 'settings')),
      h('div', { class: 'spacer' }),
      h('div', { class: 'me' }, h('span', { title: ME ? ME.email : '' }, ME ? ME.email : ''),
        h('button', { class: 'small', onclick: signOut }, 'Sign out'))),
    main));
  return main;
}

function pageHead(title, sub, actions, crumbs) {
  return h('div', { class: 'page-head' },
    h('div', null, crumbs ? h('div', { class: 'crumbs' }, crumbs) : null, h('h1', null, title), sub ? h('div', { class: 'sub' }, sub) : null),
    actions ? h('div', { class: 'row' }, actions) : null);
}

// Stale is thrown when a page that is no longer the current one tries to draw itself.
class Stale extends Error {}

// A navigation context: layout() and poll() that only work while this navigation is the current one.
function newNav() {
  const my = ++NAV;
  const alive = () => my === NAV;
  return {
    alive,
    layout: (...args) => { if (!alive()) throw new Stale(); return layout(...args); },
    check: () => { if (!alive()) throw new Stale(); },
    // poll calls fn every ms while the page is visible; one call at a time, errors are ignored.
    // The returned function stops it.
    poll: (fn, ms) => {
      let running = false;
      const id = setInterval(async () => {
        if (!alive()) { clearInterval(id); return; }
        if (running || document.visibilityState !== 'visible') return;
        running = true;
        try { await fn(); } catch (e) { /* the next round tries again */ } finally { running = false; }
      }, ms);
      pollers.push(id);
      return () => clearInterval(id);
    },
  };
}

// ---------------------------------------------------------------- auth pages

function authPage(setup) {
  const email = h('input', { type: 'email', autocomplete: 'username', placeholder: 'you@example.com', required: true });
  const pw = h('input', { type: 'password', autocomplete: setup ? 'new-password' : 'current-password', placeholder: setup ? '8 to 72 characters' : '', required: true });
  const btn = h('button', { class: 'primary', type: 'submit', style: 'width:100%;justify-content:center' }, setup ? 'Create admin account' : 'Sign in');
  const form = h('form', null, field('Email', email), field('Password', pw), btn);
  form.addEventListener('submit', (e) => {
    e.preventDefault();
    busy(btn, async () => {
      const session = await api('POST', setup ? '/api/auth/setup' : '/api/auth/login', { email: email.value, password: pw.value });
      rememberKey(session.session_key);
      document.getElementById('toasts').replaceChildren(); // "invalid email or password" is over now
      // route() asks the server who is signed in now
      if (location.hash === '#/login' || location.hash === '') location.hash = '#/';
      else route();
    })();
  });
  put($app, h('div', { class: 'auth' }, h('div', { class: 'card' },
    brandLink(),
    h('p', { class: 'lead' }, setup ? 'Welcome! Create the first admin account for this instance.' : 'Sign in to deploy and manage your apps.'),
    form,
    !setup && STATE.signup_open ? h('p', { class: 'auth-alt' }, 'New here? ', h('a', { href: '#/signup' }, 'Create an account')) : null)));
  email.focus();
}

function brandLink() {
  return h('a', { class: 'brand', href: '#/' }, h('img', { src: '/logo.svg', alt: '' }), h('span', null, 'GET', h('b', null, '.'), 'host'));
}

// signedOutPage is what a visitor without a session sees: with sign-up open, a landing page that
// says what this instance offers, the sign-up form and the link from the confirmation email;
// otherwise the sign-in form, as for a private instance.
function signedOutPage(hash) {
  const [page, arg] = hash.split('/').filter(Boolean);
  if (STATE.needs_setup) return authPage(true);
  if (page === 'verify' && arg) return verifyPage(arg);
  if (!STATE.signup_open || page === 'login') return authPage(false);
  if (page === 'signup') return signupPage();
  return landingPage();
}

function landingPage() {
  const apps = STATE.apps_domain || 'example.com';
  const name = STATE.instance_name || 'GET.host';
  const feature = (icon, title, text) => h('div', { class: 'tile' }, h('div', { class: 'title' }, h('span', { class: 'feature-icon', html: ICONS[icon] }), title), h('div', { class: 'meta' }, text));
  put($app, h('div', { class: 'landing' },
    h('header', { class: 'landing-top' }, brandLink(),
      h('nav', null, h('a', { href: '#/login' }, 'Sign in'), h('a', { class: 'btn primary', href: '#/signup' }, 'Get started'))),
    h('section', { class: 'hero' },
      h('h1', null, 'Deploy from Git to your own address in minutes'),
      h('p', { class: 'lead' }, `Connect a repository and ${name} builds it, runs it and serves it at your-app.${apps} with HTTPS. Every push deploys; every pull request gets a preview.`),
      h('div', { class: 'row', style: 'justify-content:center;gap:10px' },
        h('a', { class: 'btn primary big', href: '#/signup' }, 'Create a free account'),
        h('a', { class: 'btn big', href: '#/login' }, 'Sign in'))),
    h('section', { class: 'grid cols-3 features' },
      feature('proj', 'Push to deploy', 'GitHub, GitLab, Bitbucket or Codeberg. Dockerfile, Node, static sites or Nixpacks: detected for you.'),
      feature('log', 'Preview every pull request', `Each pull request gets its own address, pr-12-your-app.${apps}, and a link on GitHub.`),
      feature('dash', 'Databases with backups', 'PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey, backed up daily and restored in a click.'),
      feature('gear', 'One-click services', 'Uptime Kuma, n8n, Umami, Ghost, WordPress, Grafana and more, ready in a minute.'),
      feature('key', 'Your apps, your address', `Every app answers at a name of your choosing under ${apps}, with HTTPS.`),
      feature('server', 'Logs and rollbacks', 'Live build and app logs, environment variables, and a way back to any earlier version.')),
    h('section', { class: 'steps' },
      h('h2', null, 'How it works'),
      h('ol', null,
        h('li', null, h('b', null, 'Sign up'), ' with your email address and confirm it.'),
        h('li', null, h('b', null, 'Connect a repository'), ' and choose an address for your app.'),
        h('li', null, h('b', null, 'Push'), ': your app builds and goes live; the next push replaces it without downtime.'))),
    h('footer', { class: 'landing-foot muted small' }, STATE.instance_name ? STATE.instance_name + ' · runs on ' : 'Runs on ',
      h('a', { href: 'https://github.com/getgroupmy/get.host', target: '_blank', rel: 'noopener' }, 'GET.host'))));
}

let turnstileLoading = null;
// turnstileWidget shows Cloudflare's check against automated sign-ups and returns a function that
// gives the token it produced ('' before it has one).
function turnstileWidget(box) {
  if (!STATE.turnstile_site_key) return () => '';
  let token = '';
  turnstileLoading = turnstileLoading || new Promise((resolve, reject) => {
    const s = document.createElement('script');
    s.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';
    s.async = true;
    s.onload = resolve;
    s.onerror = () => { turnstileLoading = null; reject(new Error('the check against automated sign-ups could not be loaded')); };
    document.head.appendChild(s);
  });
  turnstileLoading.then(() => window.turnstile.render(box, {
    sitekey: STATE.turnstile_site_key,
    callback: (t) => { token = t; },
    'expired-callback': () => { token = ''; },
  }), (e) => toast(e.message, true));
  return () => token;
}

function signupPage() {
  const email = h('input', { type: 'email', autocomplete: 'username', placeholder: 'you@example.com', required: true });
  const pw = h('input', { type: 'password', autocomplete: 'new-password', placeholder: '8 to 72 characters', required: true });
  const check = h('div', { class: 'turnstile' });
  const token = turnstileWidget(check);
  const btn = h('button', { class: 'primary', type: 'submit', style: 'width:100%;justify-content:center' }, 'Create account');
  const form = h('form', null, field('Email', email), field('Password', pw), check, btn);
  const card = h('div', { class: 'card' }, brandLink(),
    h('p', { class: 'lead' }, 'Create your account. You confirm your email address, then you can deploy.'),
    form,
    h('p', { class: 'auth-alt' }, 'Already have an account? ', h('a', { href: '#/login' }, 'Sign in')));
  form.addEventListener('submit', (e) => {
    e.preventDefault();
    busy(btn, async () => {
      if (STATE.turnstile_site_key && !token()) throw new Error('wait for the check below the password to finish');
      const r = await api('POST', '/api/auth/signup', { email: email.value, password: pw.value, turnstile: token() });
      put(card, brandLink(), h('div', { class: 'sent' },
        h('h2', null, 'Check your email'),
        h('p', null, r.message.replace(/^Check your email: /, ''), ' It went to ', h('b', null, email.value), '.'),
        h('p', { class: 'muted small' }, 'Nothing arrived? Look in the spam folder. Signing in sends a new link.')),
        h('p', { class: 'auth-alt' }, h('a', { href: '#/login' }, 'Sign in')));
    })();
  });
  put($app, h('div', { class: 'auth' }, card));
  email.focus();
}

async function verifyPage(token) {
  const card = h('div', { class: 'card' }, brandLink(), h('p', { class: 'lead' }, 'Confirming your email address…'));
  put($app, h('div', { class: 'auth' }, card));
  try {
    const session = await api('POST', '/api/auth/verify', { token });
    rememberKey(session.session_key);
    ME = null; // route() asks who is signed in now
    location.hash = '#/projects';
  } catch (e) {
    put(card, brandLink(), h('p', { class: 'lead' }, e.message), h('p', { class: 'auth-alt' }, h('a', { href: '#/login' }, 'Sign in')));
  }
}

// ---------------------------------------------------------------- dashboard

async function dashboardPage(nav) {
  const box = h('div');
  nav.layout('dash', pageHead('Dashboard', 'Everything running on your servers.'), box);
  const render = (data) => {
    const sc = data.status_counts || {};
    const recent = data.recent_deployments || [];
    const trouble = TROUBLE.reduce((n, s) => n + (sc[s] || 0), 0);
    const admin = ME && ME.is_admin; // members are not shown servers, only what they run
    put(box,
      admin && data.servers.some((s) => s.proxy_status !== 'running') ? h('div', { class: 'notice', style: 'margin-bottom:16px' },
        'The reverse proxy is not running on every server. Domains only work once it is started — open the server and click ', h('b', null, 'Start proxy'), '.') : null,
      h('div', { class: 'grid cols-4', style: 'margin-bottom:20px' },
        stat(data.projects, 'Projects', '#/projects'),
        stat(data.resources, 'Resources'),
        stat(sc.running || 0, 'Running'),
        stat(trouble, 'Need attention')),
      h('div', { class: admin ? 'grid cols-2' : 'grid' },
        !admin ? null : h('div', { class: 'card flush' },
          h('div', { style: 'padding:16px 16px 4px' }, h('h2', null, 'Servers')),
          h('table', null, h('tbody', null, data.servers.map((s) =>
            h('tr', { class: 'click', onclick: rowOpen('#/servers/' + s.uuid) },
              h('td', null, h('a', { class: 'rowlink', href: '#/servers/' + s.uuid }, h('b', null, s.name)), h('div', { class: 'muted small' }, s.is_local ? 'This machine' : s.user + '@' + s.host)),
              h('td', null, badge(s.status)),
              h('td', { class: 'muted small' }, 'proxy ', s.proxy_status)))))),
        h('div', { class: 'card flush' },
          h('div', { style: 'padding:16px 16px 4px' }, h('h2', null, 'Recent deployments')),
          recent.length === 0 ? h('div', { class: 'empty', style: 'margin:0 16px 16px' }, h('p', null, 'No deployments yet.'), h('a', { class: 'btn', href: '#/projects' }, 'Go to projects')) :
            h('table', null, h('tbody', null, recent.map((d) =>
              h('tr', { class: 'click', onclick: rowOpen('#/d/' + d.uuid) },
                h('td', null, h('a', { class: 'rowlink', href: '#/d/' + d.uuid }, h('b', null, d.resource_name || 'deleted')), h('div', { class: 'muted small' }, (d.commit_message || d.trigger || '').slice(0, 80))),
                h('td', null, badge(d.status)),
                h('td', { class: 'muted small right' }, ago(d.created_at)))))))));
  };
  render(await api('GET', '/api/overview'));
  nav.poll(async () => render(await api('GET', '/api/overview')), 10000);
}

// A table row that opens a page. The link inside the row is what the keyboard, the context menu and
// "open in a new tab" use; a click anywhere else on the row leads to the same page.
function rowOpen(hash) {
  return (e) => { if (!e.target.closest('a, button')) location.hash = hash; };
}

function stat(n, label, href) {
  const inner = [h('div', { class: 'n' }, n), h('div', { class: 'l' }, label)];
  return href ? h('a', { class: 'tile stat', href }, inner) : h('div', { class: 'tile stat' }, inner);
}

// ---------------------------------------------------------------- projects

async function projectsPage(nav) {
  const main = nav.layout('projects', pageHead('Projects', 'Group related apps, databases and services. Each project has environments such as production and staging.',
    h('button', { class: 'primary', onclick: () => projectDialog() }, 'New project')));
  const projects = await api('GET', '/api/projects');
  if (!projects.length) {
    attach(main, h('div', { class: 'empty' }, h('p', null, 'No projects yet. A project holds your apps, databases and services.'),
      h('button', { class: 'primary', onclick: () => projectDialog() }, 'Create your first project')));
    return;
  }
  attach(main, h('div', { class: 'grid cols-3' }, projects.map((p) =>
    h('a', { class: 'tile', href: p.environments && p.environments.length ? '#/env/' + p.environments[0].uuid : '#/projects' },
      h('div', { class: 'title' }, p.name),
      h('div', { class: 'meta' }, p.description || 'No description'),
      h('div', { class: 'meta' }, p.resource_count + ' resource' + (p.resource_count === 1 ? '' : 's') + ' · ' + (p.environments || []).map((e) => e.name).join(', ')),
      // an administrator sees everybody's projects: whose is whose
      ME.is_admin && p.owner_email && p.owner_email !== ME.email ? h('div', { class: 'meta' }, 'Owner: ' + p.owner_email) : null))));
}

// projectDialog creates a project or, given one, edits its name and description.
function projectDialog(existing) {
  const name = h('input', { value: existing ? existing.name : '', placeholder: 'my-startup', maxlength: 100 });
  const desc = h('input', { value: existing ? existing.description : '', placeholder: 'Optional', maxlength: 500 });
  const save = h('button', { class: 'primary' }, existing ? 'Save' : 'Create');
  const close = modal(existing ? 'Edit project' : 'New project', h('div', null, field('Name', name), field('Description', desc)), {
    buttons: (closeFn) => [h('button', { onclick: closeFn }, 'Cancel'), save],
  });
  const submit = busy(save, async () => {
    const body = { name: name.value, description: desc.value };
    if (existing) {
      await api('PUT', '/api/projects/' + existing.uuid, body);
      close();
      route();
    } else {
      const p = await api('POST', '/api/projects', body);
      close();
      location.hash = '#/env/' + p.environments[0].uuid;
    }
  });
  save.addEventListener('click', submit);
  [name, desc].forEach((el) => el.addEventListener('keydown', (e) => { if (e.key === 'Enter') submit(); }));
}

async function environmentPage(nav, uuid) {
  const data = await api('GET', '/api/environments/' + uuid);
  const p = data.project;
  const envs = p.environments || [];
  const lastEnv = envs.length <= 1;
  const envTabs = h('div', { class: 'tabs' }, envs.map((e) =>
    h('a', { href: '#/env/' + e.uuid, class: e.uuid === uuid ? 'active' : '' }, e.name)),
    h('a', { href: '#/env/' + uuid, onclick: guard(async (ev) => {
      ev.preventDefault();
      const name = await promptDialog('New environment', 'Name', 'staging');
      if (!name) return;
      const e = await api('POST', '/api/projects/' + p.uuid + '/environments', { name });
      location.hash = '#/env/' + e.uuid;
    }) }, '+ Environment'));
  const main = nav.layout('projects',
    pageHead(p.name, p.description || null, [
      h('button', { class: 'danger', onclick: busy(null, async () => {
        const what = lastEnv ? `project "${p.name}"` : `the "${data.environment.name}" environment`;
        if (!(await confirmDialog('Delete', `Delete ${what}? It has to be empty: delete its resources first.`, 'Delete', true))) return;
        if (lastEnv) await api('DELETE', '/api/projects/' + p.uuid);
        else await api('DELETE', '/api/environments/' + uuid);
        location.hash = lastEnv ? '#/projects' : '#/env/' + envs.find((e) => e.uuid !== uuid).uuid;
      }) }, lastEnv ? 'Delete project' : 'Delete environment'),
      h('button', { onclick: () => projectDialog(p) }, 'Edit project'),
      h('a', { class: 'btn primary', href: '#/new/' + uuid }, '+ New resource'),
    ], [h('a', { href: '#/projects' }, 'Projects'), ' / ', p.name]),
    envTabs);
  const grid = h('div', { class: 'grid cols-3' });
  const empty = h('div', { class: 'empty' }, h('p', null, 'Nothing here yet. Deploy an app from Git, a Docker image, a database or a one-click service.'),
    h('a', { class: 'btn primary', href: '#/new/' + uuid }, 'Add a resource'));
  const render = (resources) => {
    put(grid, ...resources.map(resourceTile));
    grid.classList.toggle('hidden', !resources.length);
    empty.classList.toggle('hidden', !!resources.length);
  };
  attach(main, grid, empty);
  render(data.resources);
  nav.poll(async () => render((await api('GET', '/api/environments/' + uuid)).resources), 6000);
}

function kindLabel(r) {
  const c = r.config || {};
  if (r.kind === 'database') return c.engine || 'database';
  if (r.kind === 'service') return 'service · ' + (c.template || 'compose');
  if (r.pr_number) return 'preview · PR #' + r.pr_number;
  return 'app · ' + (c.source === 'image' ? 'image' : (c.build_pack || 'git'));
}

function resourceTile(r) {
  return h('a', { class: 'tile', href: '#/r/' + r.uuid },
    h('div', { class: 'title' }, h('span', { class: 'grow' }, r.name), badge(r.status)),
    h('div', { class: 'meta' }, kindLabel(r), ' · ', r.server_name),
    r.urls && r.urls.length ? h('div', { class: 'meta mono' }, r.urls[0].replace(/^https?:\/\//, '')) : null);
}

// ---------------------------------------------------------------- new resource wizard

const DOMAIN_HINT = 'A name like app.example.com gets HTTPS with a Let’s Encrypt certificate (it has to point to this server). Start with http:// for plain HTTP. Leave empty to get a generated address.';

async function newResourcePage(nav, envUUID) {
  const [envData, servers, templates, engines, keys] = await Promise.all([
    api('GET', '/api/environments/' + envUUID), api('GET', '/api/servers'), api('GET', '/api/templates'), api('GET', '/api/engines'), api('GET', '/api/keys'),
  ]);
  const p = envData.project;
  const main = nav.layout('projects', pageHead('New resource', 'In ' + p.name + ' / ' + envData.environment.name, null,
    [h('a', { href: '#/projects' }, 'Projects'), ' / ', h('a', { href: '#/env/' + envUUID }, p.name), ' / new']));

  const serverSel = h('select', null, servers.map((s) => h('option', { value: s.uuid }, s.name + (s.is_local ? ' (this machine)' : ''))));
  const form = h('div', { class: 'card hidden', style: 'margin-top:16px' });
  const kinds = [
    ['git', 'Git repository', 'Build from GitHub, GitLab or any Git URL. Dockerfile, Nixpacks, Node or static.'],
    ['image', 'Docker image', 'Run any image, e.g. ghcr.io/org/app:latest.'],
    ['compose', 'Docker Compose', 'Deploy a docker-compose.yml from a Git repository.'],
    ['database', 'Database', 'PostgreSQL, MySQL, MariaDB, MongoDB, Redis or Valkey with backups.'],
    ['service', 'One-click service', 'Uptime Kuma, n8n, Open WebUI, Gitea, Ghost and more — or your own compose file.'],
  ];
  const tiles = h('div', { class: 'choices' });
  const pick = (k) => {
    tiles.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.k === k));
    form.classList.remove('hidden');
    renderForm(k);
  };
  kinds.forEach(([k, t, d]) => attach(tiles, h('button', { class: 'choice', 'data-k': k, onclick: () => pick(k) }, h('b', null, t), h('small', null, d))));
  attach(main, h('div', { class: 'card' }, h('h2', null, '1. What do you want to deploy?'), tiles,
    servers.length > 1 ? h('div', { class: 'field', style: 'margin:16px 0 0;max-width:340px' }, h('label', null, 'Server'), serverSel) : null), form);

  const create = async (body) => {
    body.server_uuid = serverSel.value;
    const r = await api('POST', '/api/environments/' + envUUID + '/resources', body);
    toast(body.deploy ? 'Created — deployment queued' : 'Created');
    location.hash = '#/r/' + r.uuid;
  };

  function renderForm(k) {
    form.replaceChildren();
    if (k === 'git' || k === 'compose') {
      const url = h('input', { placeholder: 'https://github.com/user/repo.git or git@github.com:user/repo.git', spellcheck: 'false' });
      const branch = h('input', { value: 'main', spellcheck: 'false' });
      const base = h('input', { value: '/', spellcheck: 'false' });
      const pack = h('select', null, [['auto', 'Auto-detect'], ['dockerfile', 'Dockerfile'], ['nixpacks', 'Nixpacks'], ['static', 'Static site (nginx)']].map(([v, l]) => h('option', { value: v }, l)));
      const port = h('input', { type: 'number', value: k === 'compose' ? '80' : '3000', min: 1, max: 65535 });
      const svc = h('input', { placeholder: 'web', spellcheck: 'false' });
      const composePath = h('input', { value: 'docker-compose.yml', spellcheck: 'false' });
      const key = h('select', null, h('option', { value: '' }, 'None (public repository, or token in the URL)'), keys.map((x) => h('option', { value: x.id }, x.name)));
      const domain = h('input', { placeholder: 'app.example.com — leave empty to generate one', spellcheck: 'false' });
      const btn = h('button', { class: 'primary' }, 'Create & deploy');
      btn.addEventListener('click', busy(btn, () => {
        const cfg = { source: 'git', git_url: url.value.trim(), branch: branch.value.trim(), base_dir: base.value.trim(), port: +port.value, domains: lines(domain.value),
          git_key_id: key.value ? +key.value : null };
        if (k === 'compose') Object.assign(cfg, { build_pack: 'compose', compose_path: composePath.value.trim(), compose_service: svc.value.trim() });
        else cfg.build_pack = pack.value;
        return create({ kind: 'application', config: cfg, generate_domain: true, deploy: true });
      }));
      attach(form, h('h2', null, '2. Repository'),
        field('Repository URL', url, 'Private repositories: use an SSH URL with a deploy key (Keys page), or an HTTPS URL that contains an access token (https://TOKEN@github.com/user/repo.git).'),
        h('div', { class: 'fields' }, field('Branch or tag', branch), field('Base directory', base, 'Subfolder for monorepos.'),
          k === 'compose' ? field('Compose file', composePath) : field('Build pack', pack, 'Auto: Dockerfile → Nixpacks → Node → static.'),
          k === 'compose' ? field('Service to expose', svc, 'The compose service that receives the domain. Without it no address is generated.') : null,
          field('Port', port, k === 'compose' ? 'The port that service listens on.' : 'The port your app listens on inside the container.'),
          field('Deploy key', key)),
        field('Domain', domain, DOMAIN_HINT),
        btn);
    } else if (k === 'image') {
      const image = h('input', { placeholder: 'nginx:alpine', spellcheck: 'false' });
      const port = h('input', { type: 'number', value: '80', min: 1, max: 65535 });
      const domain = h('input', { placeholder: 'app.example.com — leave empty to generate one', spellcheck: 'false' });
      const btn = h('button', { class: 'primary' }, 'Create & deploy');
      btn.addEventListener('click', busy(btn, () => create({ kind: 'application', generate_domain: true, deploy: true,
        config: { source: 'image', image: image.value.trim(), port: +port.value, domains: lines(domain.value) } })));
      attach(form, h('h2', null, '2. Image'), h('div', { class: 'fields' }, field('Image', image), field('Port', port, 'Container port to route traffic to.')), field('Domain', domain, DOMAIN_HINT), btn);
    } else if (k === 'database') {
      let engine = engines[0].id;
      const et = h('div', { class: 'choices' });
      const image = h('input', { placeholder: engines[0].default_image, spellcheck: 'false' });
      engines.forEach((e) => attach(et, h('button', { class: 'choice' + (e.id === engine ? ' on' : ''), 'data-e': e.id, onclick: () => {
        engine = e.id; et.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.e === engine)); image.placeholder = e.default_image;
      } }, h('b', null, e.name), h('small', null, e.default_image))));
      const name = h('input', { placeholder: 'main-db', maxlength: 100 });
      const pub = h('input', { type: 'number', placeholder: 'Not published', min: 1, max: 65535 });
      const btn = h('button', { class: 'primary' }, 'Create & start');
      btn.addEventListener('click', busy(btn, () => create({ kind: 'database', name: name.value.trim(), deploy: true,
        config: { engine, image: image.value.trim(), public_port: pub.value ? +pub.value : 0 } })));
      attach(form, h('h2', null, '2. Database'), et, h('div', { class: 'fields', style: 'margin-top:16px' }, field('Name', name), field('Image (optional)', image, 'Override the version, e.g. postgres:16-alpine.'),
        field('Public port (optional)', pub, 'Publish on the host, e.g. 5432, to connect from your laptop. Anyone who can reach that port can try to log in.')),
      h('p', { class: 'hint' }, 'Credentials are generated automatically. Daily backups are enabled by default.'), btn);
    } else if (k === 'service') {
      const OWN = ':own'; // not a template: a compose file typed or pasted here
      let tpl = null;
      const grid = h('div', { class: 'choices' });
      const domain = h('input', { placeholder: 'status.example.com — leave empty to generate one', spellcheck: 'false' });
      const btn = h('button', { class: 'primary', disabled: true }, 'Create & deploy');
      const name = h('input', { placeholder: 'my-stack', maxlength: 100 });
      const compose = h('textarea', { rows: 14, spellcheck: 'false', placeholder: 'services:\n  web:\n    image: nginx:alpine\n' });
      const svc = h('input', { placeholder: 'web', spellcheck: 'false' });
      const port = h('input', { type: 'number', min: 1, max: 65535, placeholder: '80' });
      const own = h('div', { class: 'hidden', style: 'margin-top:16px' },
        field('Name', name),
        field('docker-compose.yml', compose, 'Placeholders: ${GH_URL}, ${GH_HOST}, ${GH_PASSWORD_NAME}, ${GH_USER_NAME}, ${GH_SECRET_NAME}. Whatever a compose file can do on the server, this one can.'),
        h('div', { class: 'fields' },
          field('Exposed service', svc, 'The service that gets the domain. Leave empty if nothing is reached from outside.'),
          field('Port', port, 'The port that service listens on inside its container.')));
      const choose = (id) => {
        tpl = id; btn.disabled = false;
        grid.querySelectorAll('.choice').forEach((c) => c.classList.toggle('on', c.dataset.t === tpl));
        own.classList.toggle('hidden', id !== OWN);
        if (id === OWN) name.focus();
      };
      templates.forEach((t) => attach(grid, h('button', { class: 'choice', 'data-t': t.id, onclick: () => choose(t.id) },
        h('span', { class: 'cat' }, t.category), h('b', null, t.name), h('small', null, t.description))));
      attach(grid, h('button', { class: 'choice', 'data-t': OWN, onclick: () => choose(OWN) },
        h('span', { class: 'cat' }, 'Custom'), h('b', null, 'Your own compose file'), h('small', null, 'Paste a docker-compose.yml and deploy it.')));
      btn.addEventListener('click', busy(btn, () => create(tpl === OWN
        ? { kind: 'service', name: name.value.trim(), generate_domain: true, deploy: true,
          config: { compose: compose.value, main_service: svc.value.trim(), port: +port.value || 0, domains: lines(domain.value) } }
        : { kind: 'service', template: tpl, generate_domain: true, deploy: true, config: { domains: lines(domain.value) } })));
      attach(form, h('h2', null, '2. Pick a service'), grid, own, h('div', { style: 'margin-top:16px' }, field('Domain', domain, DOMAIN_HINT)), btn);
    }
  }
}

// ---------------------------------------------------------------- resource detail

async function resourcePage(nav, uuid, tab) {
  tab = tab || 'overview';
  const r = await api('GET', '/api/resources/' + uuid);
  const tabs = [['overview', 'Overview'], ['config', 'Configuration']];
  if (r.kind !== 'database') tabs.push(['env', 'Variables']);
  tabs.push(['deployments', r.kind === 'database' ? 'History' : 'Deployments'], ['logs', 'Logs']);
  if (r.kind === 'database') tabs.push(['backups', 'Backups']);
  if (r.kind === 'application' && r.config.source === 'git' && !r.pr_number) tabs.push(['webhooks', 'Webhooks']);
  tabs.push(['danger', 'Danger zone']);
  if (!tabs.some(([k]) => k === tab)) tab = 'overview';

  const statusBadge = badge(r.status);
  const actionBox = h('div', { class: 'row' });
  const deployLabel = r.kind === 'database' ? 'Recreate' : 'Deploy';
  const refresh = async () => { setStatus((await api('GET', '/api/resources/' + uuid)).status); };
  const act = (action, done) => busy(null, async () => {
    const res = await api('POST', `/api/resources/${uuid}/${action}`);
    if (res.uuid) { location.hash = '#/d/' + res.uuid; return; } // nothing was deployed yet: a deployment started instead
    toast(done);
    await refresh();
  });
  const renderActions = () => {
    if (r.status === 'deploying') {
      put(actionBox, h('button', { onclick: busy(null, async () => {
        const deps = await api('GET', `/api/resources/${uuid}/deployments`);
        if (deps.length) location.hash = '#/d/' + deps[0].uuid;
      }) }, 'View the running deployment'));
      return;
    }
    put(actionBox,
      h('button', { onclick: act('restart', 'Restarted') }, 'Restart'),
      UP.includes(r.status) ? h('button', { onclick: act('stop', 'Stopped') }, 'Stop') : h('button', { onclick: act('start', 'Started') }, 'Start'),
      h('button', { class: 'primary', onclick: busy(null, async () => { const d = await api('POST', `/api/resources/${uuid}/deploy`, {}); location.hash = '#/d/' + d.uuid; }) }, deployLabel));
  };
  const setStatus = (s) => {
    if (s === r.status) return;
    r.status = s;
    setBadge(statusBadge, s);
    renderActions();
  };
  renderActions();

  const main = nav.layout('projects',
    pageHead(h('span', { class: 'row' }, r.name, statusBadge), kindLabel(r) + ' on ' + r.server_name, actionBox,
      [h('a', { href: '#/projects' }, 'Projects'), ' / ', h('a', { href: '#/env/' + r.environment_uuid }, r.project_name + ' · ' + r.environment_name),
        r.parent_uuid ? [' / ', h('a', { href: '#/r/' + r.parent_uuid }, r.parent_name)] : null]),
    h('div', { class: 'tabs' }, tabs.map(([k, l]) => h('a', { href: `#/r/${uuid}/${k}`, class: k === tab ? 'active' : '' }, l))));
  const body = h('div');
  attach(main, body);
  nav.poll(refresh, 5000);
  const renderers = { overview: tabOverview, config: tabConfig, env: tabEnv, deployments: tabDeployments, logs: tabLogs, backups: tabBackups, webhooks: tabWebhooks, danger: tabDanger };
  await renderers[tab](r, body, nav);
}

async function tabOverview(r, body, nav) {
  const deps = await api('GET', `/api/resources/${r.uuid}/deployments`);
  nav.check();
  const c = r.config;
  const dl = h('dl', { class: 'kv' });
  const add = (k, v) => attach(dl, h('dt', null, k), h('dd', null, v));
  if (r.pr_number) attach(body, previewNotice(r));
  if (r.urls.length) add('URLs', h('div', null, r.urls.map((u) => h('div', null, h('a', { href: u, target: '_blank', rel: 'noopener noreferrer' }, u)))));
  if (r.kind === 'application') {
    if (c.source === 'git') { add('Repository', h('span', { class: 'mono' }, c.git_url)); add('Branch', c.branch); add('Build pack', c.build_pack); }
    else add('Image', h('span', { class: 'mono' }, c.image));
    if (c.build_pack !== 'compose' || c.compose_service) add('Port', String(c.port));
  }
  if (r.kind === 'database') {
    add('Engine', c.engine + ' (' + c.image + ')');
    add('Internal URL', copyField(r.internal_url, true));
    if (r.public_url) add('Public URL', copyField(r.public_url, true));
    if (c.root_password) add('Root password', copyField(c.root_password, true));
    add('Backups', c.backup_schedule === 'off' ? 'off' : c.backup_schedule + ', keeping the last ' + c.backup_retention);
  }
  if (r.kind === 'service') add('Template', c.template || 'custom compose');
  if (r.kind === 'application' && c.build_pack !== 'compose') {
    add('Internal address', copyField('http://' + r.container_name + ':' + c.port));
  } else if (r.kind !== 'database') {
    add('Compose project', h('span', { class: 'mono' }, r.container_name));
  }
  add('Server', ME.is_admin ? h('a', { href: '#/servers/' + r.server_uuid }, r.server_name) : r.server_name);
  add('Created', new Date(r.created_at).toLocaleString());
  attach(body, h('div', { class: 'card' }, dl));
  if (r.urls.some((u) => /^https?:\/\/[^/]*\.localhost(:\d+)?(\/|$)/.test(u))) {
    attach(body, h('p', { class: 'hint', style: 'margin-top:12px' }, 'Addresses ending in .localhost only open in a browser on the server itself (and not in Safari before macOS 26). For addresses that work from other devices, set a wildcard domain in Settings.'));
  }
  if (r.kind === 'database') {
    attach(body, h('p', { class: 'hint', style: 'margin-top:12px' }, 'Apps on the same server reach this database at the internal URL (Docker network "gethost").'));
  } else if (r.kind === 'application' && c.build_pack !== 'compose') {
    attach(body, h('p', { class: 'hint', style: 'margin-top:12px' }, 'Other apps on the same server reach this one at the internal address (Docker network "gethost").'));
  }
  if (c.previews || (r.previews || []).length) attach(body, previewList(r));
  if (deps.length) {
    attach(body, h('h2', { style: 'margin:22px 0 10px' }, r.kind === 'database' ? 'History' : 'Latest deployments'), deploymentTable(r, deps.slice(0, 5)));
  }
}

// previewNotice says on the pages of a preview what it is and where its settings come from.
function previewNotice(r) {
  const pr = r.pr_url ? h('a', { href: r.pr_url, target: '_blank', rel: 'noopener noreferrer' }, 'pull request #' + r.pr_number) : 'pull request #' + r.pr_number;
  return h('div', { class: 'notice', style: 'margin-bottom:14px' }, 'Preview of ', h('a', { href: '#/r/' + r.parent_uuid }, r.parent_name || 'its application'), ' for ', pr,
    '. Each new commit on the branch deploys it again with the settings and variables of ', r.parent_name || 'the application', ' (changes made here are replaced then), and closing the pull request removes it.');
}

// previewList shows the previews of an application, one per open pull request.
function previewList(r) {
  const list = r.previews || [];
  return h('div', null, h('h2', { style: 'margin:22px 0 10px' }, 'Pull request previews'),
    list.length ? h('div', { class: 'card flush' }, h('table', null,
      h('thead', null, h('tr', null, h('th', null, 'Status'), h('th', null, 'Pull request'), h('th', null, 'Branch'), h('th', null, 'Address'))),
      h('tbody', null, list.map((p) => h('tr', { class: 'click', onclick: rowOpen('#/r/' + p.uuid) },
        h('td', null, h('a', { class: 'rowlink', href: '#/r/' + p.uuid, title: 'Open this preview' }, badge(p.status))),
        h('td', null, p.pr_url ? h('a', { href: p.pr_url, target: '_blank', rel: 'noopener noreferrer', onclick: (e) => e.stopPropagation() }, '#' + p.pr_number) : '#' + p.pr_number),
        h('td', { class: 'mono small' }, p.branch),
        h('td', { class: 'small' }, p.urls.length ? h('a', { href: p.urls[0], target: '_blank', rel: 'noopener noreferrer', onclick: (e) => e.stopPropagation() }, p.urls[0].replace(/^https?:\/\//, '')) : '—')))))) :
      h('div', { class: 'empty' }, r.config.previews ? 'No open pull requests from branches of the repository. Opening one deploys a preview (the webhook has to send pull request events, see Webhooks).' : 'Previews are switched off: these are removed as their pull requests close.'));
}

function deploymentTable(r, deps, withRollback) {
  const compose = r.kind === 'application' && r.config.build_pack === 'compose';
  // what is built on the server from a repository can be built again once its build is gone
  const built = r.kind === 'application' && r.config.source === 'git' && !compose;
  const again = (d) => (e) => {
    e.stopPropagation();
    busy(e.currentTarget, async () => {
      const short = d.commit_sha.slice(0, 7);
      if (!(await confirmDialog('Build again', `The build of commit ${short} is no longer kept on the server. Build that commit again and deploy it?`, 'Build and deploy'))) return;
      const nd = await api('POST', `/api/resources/${r.uuid}/deploy`, { commit: d.commit_sha });
      location.hash = '#/d/' + nd.uuid;
    })();
  };
  return h('div', { class: 'card flush' }, h('table', null,
    h('thead', null, h('tr', null, h('th', null, 'Status'), h('th', null, 'Version'), h('th', null, 'Trigger'), h('th', null, 'Duration'), h('th', null, 'When'), withRollback ? h('th', null, '') : null)),
    h('tbody', null, deps.map((d) => h('tr', { class: 'click', onclick: rowOpen('#/d/' + d.uuid) },
      h('td', null, h('a', { class: 'rowlink', href: '#/d/' + d.uuid, title: 'Open the log of this deployment' }, badge(d.status))),
      h('td', null, h('span', { class: 'mono' }, (d.commit_sha || '').slice(0, 7) || '—'), ' ', h('span', { class: 'muted' }, (d.commit_message || '').slice(0, 60))),
      h('td', { class: 'muted small' }, d.trigger),
      h('td', { class: 'muted small' }, duration(d)),
      h('td', { class: 'muted small' }, ago(d.created_at)),
      withRollback ? h('td', { class: 'right' }, d.can_roll_back ? h('button', { class: 'small', onclick: (e) => {
        e.stopPropagation();
        const btn = e.currentTarget;
        busy(btn, async () => {
          const what = compose ? 'commit ' + d.commit_sha.slice(0, 7) : 'image ' + d.image;
          if (!(await confirmDialog('Roll back', `Deploy ${what} again?`, 'Roll back'))) return;
          const nd = await api('POST', `/api/deployments/${d.uuid}/rollback`);
          location.hash = '#/d/' + nd.uuid;
        })();
      } }, 'Roll back') : (built && d.status === 'success' && isCommit(d.commit_sha)
        ? h('button', { class: 'small', title: 'Its build is no longer kept: build the commit again', onclick: again(d) }, 'Build again') : null)) : null)))));
}

// A deployment that was built from a repository records the whole hash of its commit. (One that ran
// an image from a registry has the start of the image's digest in that place.)
function isCommit(sha) { return /^([0-9a-f]{40}|[0-9a-f]{64})$/.test(sha || ''); }

async function tabDeployments(r, body, nav) {
  const table = h('div');
  attach(body, table);
  const built = r.kind === 'application' && r.config.source === 'git' && r.config.build_pack !== 'compose';
  const render = (deps) => {
    // builds are kept for the newest deployments only: say so where older ones have the other button
    const notKept = built && deps.some((d) => d.status === 'success' && isCommit(d.commit_sha) && !d.can_roll_back);
    put(table, deps.length ? deploymentTable(r, deps, r.kind === 'application') : h('div', { class: 'empty' }, 'No deployments yet.'),
      notKept ? h('p', { class: 'hint', style: 'margin-top:10px' }, `“Roll back” puts a build back as it was. The server keeps the builds of the last ${r.config.keep_images || 3} versions for that (“Images kept for rollback” in the settings of this application); an older version is built again from its commit.`) : null);
  };
  const load = async () => render(await api('GET', `/api/resources/${r.uuid}/deployments`));
  await load();
  nav.poll(load, 6000);
}

async function tabLogs(r, body, nav) {
  const pre = h('pre', { class: 'log' }, 'Loading…');
  const tail = h('select', { style: 'width:auto' }, [100, 300, 1000, 3000].map((n) => h('option', { value: n, selected: n === 300 }, n + ' lines')));
  const auto = h('input', { type: 'checkbox' });
  const load = async () => {
    const t = await api('GET', `/api/resources/${r.uuid}/logs?tail=${tail.value}`, undefined, { text: true }).catch((e) => '[' + e.message + ']');
    const atBottom = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 30;
    pre.textContent = t || '(no output)';
    if (atBottom) pre.scrollTop = pre.scrollHeight;
  };
  tail.addEventListener('change', load);
  attach(body, h('div', { class: 'row', style: 'margin-bottom:10px' }, h('button', { onclick: busy(null, load) }, 'Refresh'), tail,
    h('label', { class: 'check', style: 'margin:0' }, auto, 'Auto-refresh')), pre);
  await load();
  pre.scrollTop = pre.scrollHeight;
  nav.poll(async () => { if (auto.checked) await load(); }, 4000);
}

// ---- environment variables

// parseDotenv reads KEY=value lines and returns { vars, skipped }. A value may be quoted —
// 'literally' or "with \n escapes" — and a quoted value may span several lines. An unquoted value
// ends where a comment starts (white space, then #). skipped holds the lines that are neither
// assignments nor comments, so that nothing is dropped without a word.
function parseDotenv(text) {
  const src = text.replace(/\r\n?/g, '\n');
  const vars = [];
  const skipped = [];
  let i = 0;
  while (i < src.length) {
    let lineEnd = src.indexOf('\n', i);
    if (lineEnd === -1) lineEnd = src.length;
    const line = src.slice(i, lineEnd);
    const m = line.match(/^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=[ \t]*/);
    if (!m) {
      if (line.trim() && !/^\s*#/.test(line)) skipped.push(line.trim());
      i = lineEnd + 1;
      continue;
    }
    const start = i + m[0].length;
    const quote = src[start];
    if (quote === '"' || quote === "'") {
      let value = '';
      let j = start + 1;
      let closed = false;
      while (j < src.length) {
        const ch = src[j];
        if (quote === '"' && ch === '\\' && j + 1 < src.length) {
          const next = src[j + 1];
          // an escape that is none (\d, C:\data) keeps its backslash
          value += next === 'n' ? '\n' : next === 'r' ? '\r' : next === 't' ? '\t' : next === '"' || next === '\\' ? next : ch + next;
          j += 2;
          continue;
        }
        if (ch === quote) { closed = true; j++; break; }
        value += ch;
        j++;
      }
      if (closed) {
        vars.push({ key: m[1], value });
        const e = src.indexOf('\n', j);
        i = e === -1 ? src.length : e + 1;
        continue;
      }
      // no closing quote: the rest of the line is the value, quote included
    }
    vars.push({ key: m[1], value: src.slice(start, lineEnd).replace(/\s+#.*$/, '').trim() });
    i = lineEnd + 1;
  }
  return { vars, skipped };
}

function formatDotenv(vars) {
  return vars.map((v) => {
    const val = v.value || '';
    // quoted whenever reading it back plainly would give something else
    const plain = !/[\n\r]/.test(val) && val === val.trim() && !/^["']/.test(val) && !/\s#/.test(val);
    if (plain) return v.key + '=' + val;
    return v.key + '="' + val.replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/\n/g, '\\n').replace(/\r/g, '\\r') + '"';
  }).join('\n');
}

// valueEditor is a one-line input that turns into a text area for values with several lines
// (certificates, keys), which an input would silently squash into one line.
function valueEditor(value, isSecret) {
  const wrap = h('div', { class: 'env-val' });
  const ed = { el: wrap, get: () => '', remask: () => {} };
  const build = (multi, text, focus) => {
    const el = multi
      ? h('textarea', { class: 'mono', placeholder: 'value', spellcheck: 'false', autocomplete: 'off', rows: Math.min(10, text.split('\n').length + 1) })
      : h('input', { class: 'mono', placeholder: 'value', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off' });
    el.value = text;
    if (!multi) {
      el.addEventListener('paste', (e) => {
        const pasted = ((e.clipboardData || window.clipboardData).getData('text') || '').replace(/\r\n?/g, '\n');
        if (!pasted.trim().includes('\n')) return;
        e.preventDefault();
        build(true, el.value.slice(0, el.selectionStart) + pasted + el.value.slice(el.selectionEnd), true);
      });
    }
    ed.get = () => el.value;
    ed.remask = maskable(el, isSecret);
    put(wrap, el);
    if (focus) el.focus();
  };
  build(/\n/.test(value), value, false);
  return ed;
}

// looksSecret guesses from a variable's name whether its value should be hidden. Names that
// frameworks copy into the pages they serve (NEXT_PUBLIC_…, VITE_…) are public by definition.
function looksSecret(name) {
  if (/^(NEXT_PUBLIC_|VITE_|PUBLIC_|REACT_APP_|NUXT_PUBLIC_|EXPO_PUBLIC_)/i.test(name)) return false;
  return /SECRET|TOKEN|PASSWORD|PASSWD|PASSPHRASE|PWD|KEY|CREDENTIAL|PRIVATE|AUTH|DSN|SALT|CERT|SIGNATURE|COOKIE|SESSION/i.test(name)
    || /(DATABASE|DB|REDIS|MONGO|POSTGRES|PG|MYSQL|MARIADB|AMQP|RABBIT|BROKER|CACHE|SMTP|MAIL|CONNECTION)\w*_(URL|URI|STRING)$/i.test(name)
    || /^(DATABASE_URL|CONNECTION_STRING)$/i.test(name);
}

async function tabEnv(r, body, nav) {
  const vars = await api('GET', `/api/resources/${r.uuid}/env`);
  nav.check();
  const list = h('div');
  const rows = () => [...list.children].map((x) => x.read());
  const addRow = (v, focus) => {
    const key = h('input', { value: v.key || '', placeholder: 'KEY', class: 'mono', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off' });
    const build = h('input', { type: 'checkbox', checked: v.is_build });
    // a new variable is hidden or shown by its name, until the box is ticked by hand
    let chosen = v.is_secret !== undefined;
    const secret = h('input', { type: 'checkbox', checked: chosen ? v.is_secret : looksSecret(v.key || '') });
    const val = valueEditor(v.value || '', () => secret.checked);
    secret.addEventListener('change', () => { chosen = true; val.remask(); });
    key.addEventListener('input', () => {
      if (chosen) return;
      secret.checked = looksSecret(key.value);
      val.remask();
    });
    const row = h('div', { class: 'env-row' }, key, val.el,
      r.kind === 'application' ? h('label', { class: 'check', title: 'Also available while the image is built (Docker build argument)' }, build, 'Build') : h('span'),
      h('label', { class: 'check', title: 'Hide the value here and in deployment logs' }, secret, 'Secret'),
      h('button', { class: 'small icon-btn', title: 'Remove', onclick: () => row.remove() }, '✕'));
    row.read = () => ({ key: key.value.trim(), value: val.get(), is_build: build.checked, is_secret: secret.checked });
    attach(list, row);
    if (focus) key.focus();
  };
  vars.forEach((v) => addRow(v));
  if (!vars.length) addRow({});
  const bulk = h('textarea', { placeholder: 'KEY=value\nOTHER_KEY="a value\\nwith two lines"', class: 'hidden mono', rows: 12, spellcheck: 'false' });
  const toggle = h('button', null, 'Edit as .env');
  let before = {};
  // toRows turns the text into rows — unless a line of it is not understood: then it says which.
  const toRows = () => {
    const parsed = parseDotenv(bulk.value);
    if (parsed.skipped.length) {
      const more = parsed.skipped.length > 1 ? ` (and ${parsed.skipped.length - 1} more)` : '';
      toast(`Not a NAME=value line: “${parsed.skipped[0].slice(0, 60)}”${more}. Names consist of letters, digits and _ and do not start with a digit; comments start with #.`, true);
      return false;
    }
    list.replaceChildren();
    const seen = {};
    parsed.vars.forEach((v) => { seen[v.key] = v.value; }); // as in a shell, the last assignment wins
    Object.entries(seen).forEach(([k, value]) => {
      const old = before[k];
      addRow({ key: k, value, is_build: old ? old.is_build : false, is_secret: old ? old.is_secret : looksSecret(k) });
    });
    if (!list.children.length) addRow({});
    return true;
  };
  const showList = () => {
    if (!toRows()) return false;
    bulk.classList.add('hidden'); list.classList.remove('hidden'); add.classList.remove('hidden'); toggle.textContent = 'Edit as .env';
    return true;
  };
  toggle.addEventListener('click', () => {
    if (bulk.classList.contains('hidden')) {
      const current = rows().filter((x) => x.key);
      before = {};
      current.forEach((x) => { before[x.key] = x; });
      bulk.value = formatDotenv(current);
      bulk.classList.remove('hidden'); list.classList.add('hidden'); add.classList.add('hidden'); toggle.textContent = 'Back to the list';
    } else {
      showList();
    }
  });
  const add = h('button', { onclick: () => addRow({}, true) }, '+ Add variable');
  const save = h('button', { class: 'primary' }, 'Save variables');
  save.addEventListener('click', busy(save, async () => {
    if (!bulk.classList.contains('hidden') && !showList()) return;
    await api('PUT', `/api/resources/${r.uuid}/env`, rows().filter((x) => x.key));
    toast('Saved — deploy to apply');
  }));
  attach(body, h('div', { class: 'card' },
    h('p', { class: 'muted' }, r.kind === 'service'
      ? 'Variables are available to the compose file as ${NAME}. GH_PASSWORD_* / GH_SECRET_* values were generated for you.'
      : (r.config.build_pack === 'compose'
        ? 'Variables are available to the compose file as ${NAME} and are set in the exposed service.'
        : 'Environment variables of the app. Tick Build to make one available while the image is built as well. PORT defaults to the app port.')),
    list, bulk, h('div', { class: 'row', style: 'margin-top:12px' }, add, toggle, h('span', { class: 'grow' }), save)));
}

function tabWebhooks(r, body) {
  const w = r.webhooks || {};
  const secret = r.config.webhook_secret;
  const events = r.config.previews
    ? 'Events: “Let me select individual events”, then Pushes and Pull requests (pull requests deploy previews).'
    : 'Events: just the push event.';
  attach(body,
    r.config.auto_deploy ? null : h('div', { class: 'notice warn', style: 'margin-bottom:14px' }, 'Automatic deployment is switched off (Configuration tab): pushes are ignored. The URL for CI jobs below still deploys.'),
    h('div', { class: 'card stack' },
      h('div', null, h('h3', null, 'GitHub, Gitea, Forgejo'), h('p', { class: 'muted' }, 'Repository → Settings → Webhooks → Add webhook. Content type: application/json. ' + events),
        field('Payload URL', copyField(w.github)), field('Secret', copyField(secret, true))),
      h('div', null, h('h3', null, 'GitLab'), h('p', { class: 'muted' }, 'Settings → Webhooks. Trigger: Push events. Secret token: the secret above.'), field('URL', copyField(w.gitlab))),
      h('div', null, h('h3', null, 'Any CI job, script or other git host'), h('p', { class: 'muted' }, 'A POST to this URL deploys the latest commit (add &commit=<sha> for a specific one). The secret is part of the URL: treat it like a password.'), field('URL', copyField(w.generic, true))),
      h('p', { class: 'muted small' }, 'A push deploys when it is to "' + r.config.branch + '". The git host must be able to reach these URLs: set a dashboard domain in Settings if the address above is not reachable from the internet.')));
}

function tabDanger(r, body) {
  const vols = h('input', { type: 'checkbox' });
  const kept = r.kind === 'database' ? 'The data volume and the backups stay on the server.' : 'Volumes and files it wrote stay on the server.';
  attach(body, h('div', { class: 'card', style: 'border-color:var(--danger)' },
    h('h2', null, 'Delete ' + r.name),
    h('p', { class: 'muted' }, 'Stops and removes the containers and images of this resource. ' + kept),
    h('label', { class: 'check', style: 'margin:12px 0' }, vols, r.kind === 'database' ? 'Also delete the data volume and all backups (permanent data loss)' : 'Also delete its volumes and files (permanent data loss)'),
    h('button', { class: 'danger', onclick: busy(null, async () => {
      const all = vols.checked;
      if (!(await confirmDialog('Delete resource', `Delete "${r.name}"${all ? ' and all of its data' : ''}? This cannot be undone.`, 'Delete', true))) return;
      const path = `/api/resources/${r.uuid}?volumes=${all ? 1 : 0}`;
      try {
        await api('DELETE', path);
      } catch (e) {
        if (!(e.data && e.data.can_force)) throw e;
        if (!(await confirmDialog('Clean-up failed', e.message, 'Remove from GET.host anyway', true))) return;
        await api('DELETE', path + '&force=1');
      }
      toast('Deleted');
      location.hash = '#/env/' + r.environment_uuid;
    }) }, 'Delete resource')));
}

async function tabBackups(r, body, nav) {
  // what a restore does to data that is newer than the backup differs by engine
  const restoreNote = {
    postgresql: 'The database is emptied and loaded from the backup in one step: afterwards it holds what the backup holds and nothing else. A restore that cannot finish changes nothing.',
    mongodb: 'Every collection that is in the backup is put back as it was; collections created after it stay. A restore that is interrupted has to be run again.',
    mysql: 'The database is dropped and created again from the backup. A restore that is interrupted has to be run again.',
    mariadb: 'The database is dropped and created again from the backup. A restore that is interrupted has to be run again.',
    redis: 'All keys are replaced by those of the backup. The database is stopped and started for this.',
    valkey: 'All keys are replaced by those of the backup. The database is stopped and started for this.',
  }[r.config.engine] || 'What the database holds now is replaced.';
  const table = h('div');
  const run = h('button', { class: 'primary' }, 'Back up now');
  let stop = null;
  const render = (list) => {
    if (!list.length) { put(table, h('div', { class: 'empty' }, 'No backups yet.')); return; }
    put(table, h('div', { class: 'card flush' }, h('table', null,
      h('thead', null, h('tr', null, h('th', null, 'File'), h('th', null, 'Status'), h('th', null, 'Size'), h('th', null, 'When'), h('th', null, ''))),
      h('tbody', null, list.map((b) => h('tr', null,
        h('td', { class: 'mono' }, b.filename, b.message ? h('div', { class: 'muted small' }, b.message.slice(0, 300)) : null),
        h('td', null, badge(b.status)),
        h('td', null, b.status === 'success' ? bytes(b.size) : '—'),
        h('td', { class: 'muted small' }, ago(b.created_at)),
        h('td', { class: 'right' }, h('div', { class: 'row', style: 'justify-content:flex-end' },
          b.status === 'success' ? h('button', { class: 'small', onclick: busy(null, async () => {
            // the browser fetches the file by itself and cannot send the session key along:
            // a ticket opens this one download
            const ticket = await api('POST', `/api/backups/${b.uuid}/download-ticket`);
            location.assign(ticket.url);
          }) }, 'Download') : null,
          b.status === 'success' ? h('button', { class: 'small', onclick: busy(null, async () => {
            if (!(await confirmDialog('Restore backup', `Restore ${b.filename} into ${r.name}? ${restoreNote}`, 'Restore', true))) return;
            toast('Restoring…');
            await api('POST', `/api/backups/${b.uuid}/restore`);
            toast('Restored');
          }) }, 'Restore') : null,
          b.status !== 'running' ? h('button', { class: 'small danger', onclick: busy(null, async () => {
            if (!(await confirmDialog('Delete backup', 'Delete ' + b.filename + '?', 'Delete', true))) return;
            await api('DELETE', `/api/backups/${b.uuid}`);
            await load();
          }) }, 'Delete') : null))))))));
  };
  const load = async () => {
    const list = await api('GET', `/api/resources/${r.uuid}/backups`);
    render(list);
    const running = list.some((b) => b.status === 'running');
    run.disabled = running;
    // while a backup runs, look again every few seconds
    if (running && !stop) stop = nav.poll(load, 3000);
    if (!running && stop) { stop(); stop = null; }
  };
  run.addEventListener('click', guard(async () => {
    run.disabled = true;
    try {
      await api('POST', `/api/resources/${r.uuid}/backups`);
      toast('Backup started');
    } finally {
      await load().catch(() => { run.disabled = false; });
    }
  }));
  attach(body, h('div', { class: 'row', style: 'margin-bottom:12px' },
    h('span', { class: 'muted grow' }, 'Schedule: ', h('b', null, r.config.backup_schedule), r.config.backup_schedule === 'off' ? '' : ', keeping the last ' + r.config.backup_retention,
      '. Stored on the server under backups/', r.uuid, ' in the GET.host data directory.'), run), table);
  await load();
}

// ---- configuration forms per kind

async function tabConfig(r, body, nav) {
  const c = r.config;
  const [keys, engines] = await Promise.all([
    r.kind === 'application' && c.source === 'git' ? api('GET', '/api/keys') : [],
    r.kind === 'database' ? api('GET', '/api/engines') : [],
  ]);
  nav.check();
  const name = h('input', { value: r.name, maxlength: 100 });
  const desc = h('input', { value: r.description, maxlength: 500 });
  const save = h('button', { class: 'primary' }, 'Save');
  let collect;
  const card = h('div', { class: 'card' }, h('div', { class: 'fields' }, field('Name', name), field('Description', desc)));
  const i = (v, attrs) => h('input', Object.assign({ value: v === undefined || v === null ? '' : v, spellcheck: 'false' }, attrs || {}));

  if (r.kind === 'application') {
    const git = c.source === 'git';
    const f = {
      git_url: i(c.git_url), branch: i(c.branch), base_dir: i(c.base_dir), image: i(c.image),
      build_pack: h('select', null, ['auto', 'dockerfile', 'nixpacks', 'static', 'compose'].map((v) => h('option', { value: v, selected: c.build_pack === v }, v))),
      git_key_id: h('select', null, h('option', { value: '' }, 'None'), keys.map((k) => h('option', { value: k.id, selected: c.git_key_id === k.id }, k.name))),
      dockerfile_path: i(c.dockerfile_path), compose_path: i(c.compose_path), compose_service: i(c.compose_service),
      install_command: i(c.install_command), build_command: i(c.build_command), start_command: i(c.start_command), publish_dir: i(c.publish_dir),
      port: i(c.port, { type: 'number', min: 1, max: 65535 }), health_path: i(c.health_path, { placeholder: '/health' }),
      memory_limit: i(c.memory_limit, { placeholder: '512m' }), cpu_limit: i(c.cpu_limit, { placeholder: '1.5' }),
      platform: h('select', null, [['', 'Server default (arm64 on a Mac)'], ['linux/amd64', 'linux/amd64 (emulated on a Mac)'], ['linux/arm64', 'linux/arm64']].map(([v, l]) => h('option', { value: v, selected: (c.platform || '') === v }, l))),
      keep_images: i(c.keep_images, { type: 'number', min: 1, max: 20 }),
      rollout: h('select', null, [['', 'Automatic'], ['rolling', 'Always start the new version first'], ['stop-first', 'Always stop the old version first']].map(([v, l]) => h('option', { value: v, selected: (c.rollout || '') === v }, l))),
      domains: h('textarea', { rows: 3, spellcheck: 'false' }, (c.domains || []).join('\n')),
      port_mappings: h('textarea', { rows: 2, placeholder: '8080:80', spellcheck: 'false' }, (c.port_mappings || []).join('\n')),
      volumes: h('textarea', { rows: 2, placeholder: 'data:/app/data\n/Users/me/files:/files', spellcheck: 'false' }, (c.volumes || []).join('\n')),
      auto_deploy: h('input', { type: 'checkbox', checked: c.auto_deploy }),
      previews: h('input', { type: 'checkbox', checked: !!c.previews }),
    };
    if (r.pr_number) attach(card, previewNotice(r));
    attach(card,
      h('h3', { style: 'margin-top:8px' }, 'Source'),
      git ? field('Repository URL', f.git_url, 'An access token in the URL is stored, but shown as ********. Leave the stars in place to keep it.') : field('Image', f.image),
      git ? h('div', { class: 'fields' }, field('Branch or tag', f.branch), field('Base directory', f.base_dir), field('Build pack', f.build_pack), field('Deploy key', f.git_key_id, 'For SSH repository URLs.')) : null,
      git ? h('div', { class: 'fields' }, field('Dockerfile path', f.dockerfile_path), field('Compose file', f.compose_path), field('Compose service', f.compose_service, 'Compose build pack: the service that receives the domains.')) : null,
      git ? h('div', { class: 'fields' }, field('Install command', f.install_command, 'Nixpacks, Node and static builds. One line; join steps with &&.'), field('Build command', f.build_command), field('Start command', f.start_command), field('Publish directory', f.publish_dir, 'Static sites: the folder the build writes to.')) : null,
      h('h3', { style: 'margin-top:8px' }, 'Networking'),
      field('Domains', f.domains, 'One per line. app.example.com gets HTTPS with a Let’s Encrypt certificate; write http://… for plain HTTP. A path (example.com/api) is routed to the app and removed from the request. Leave empty for an app that serves no requests (a worker, a bot).'),
      h('div', { class: 'fields' }, field('Port', f.port, 'The port the app listens on inside its container, on all interfaces (0.0.0.0). With a domain, a new version takes over from a running one once this port accepts connections.'), field('Health check path', f.health_path, 'Optional. Has to answer with a success status before the new version takes over.')),
      field('Host port mappings', f.port_mappings, 'Optional, one per line (host:container). The old version is stopped before the new one starts, so each deploy has a short gap.'),
      h('h3', { style: 'margin-top:8px' }, 'Runtime'),
      field('Volumes', f.volumes, 'name:/path for a named volume, or an absolute path on the server.'),
      h('div', { class: 'fields' }, field('Memory limit', f.memory_limit), field('CPU limit', f.cpu_limit), field('Platform', f.platform), field('Images kept for rollback', f.keep_images),
        field('Rollout', f.rollout, 'Automatic: the new version starts next to the old one and takes over once it is up. With volumes the old version stops first, so two copies never write the same files. Host ports and a changed port always make the old version stop first.')),
      git ? h('label', { class: 'check', style: 'margin-bottom:14px' }, f.auto_deploy, 'Deploy automatically on push (see Webhooks)') : null,
      git && !r.pr_number ? h('div', { style: 'margin-bottom:14px' }, h('label', { class: 'check' }, f.previews, 'Preview deployments for pull requests'),
        h('p', { class: 'hint' }, 'A pull request from a branch of this repository is deployed as a copy of this app, with its variables (secrets included), at an address of its own; closing it removes the copy. Pull requests from forks are never built. Needs a wildcard domain in Settings, or a generated sslip.io address, and pull request events in the webhook. Not for compose projects; at most 10 at once.')) : null);
    collect = () => Object.assign({}, c, {
      git_url: f.git_url.value.trim(), branch: f.branch.value.trim(), base_dir: f.base_dir.value.trim(), image: f.image.value.trim(),
      build_pack: git ? f.build_pack.value : 'image', git_key_id: f.git_key_id.value ? +f.git_key_id.value : null,
      dockerfile_path: f.dockerfile_path.value.trim(), compose_path: f.compose_path.value.trim(), compose_service: f.compose_service.value.trim(),
      install_command: f.install_command.value, build_command: f.build_command.value, start_command: f.start_command.value, publish_dir: f.publish_dir.value.trim(),
      port: +f.port.value, health_path: f.health_path.value.trim(), memory_limit: f.memory_limit.value.trim(), cpu_limit: f.cpu_limit.value.trim(), platform: f.platform.value,
      keep_images: +f.keep_images.value || 3, rollout: f.rollout.value, domains: lines(f.domains.value), port_mappings: lines(f.port_mappings.value), volumes: lines(f.volumes.value),
      auto_deploy: f.auto_deploy.checked, previews: f.previews.checked,
    });
  } else if (r.kind === 'database') {
    const engine = engines.find((e) => e.id === c.engine) || { has_users: true, has_root: false };
    const cache = ['redis', 'valkey'].includes(c.engine);
    const f = {
      image: i(c.image), password: i(c.password, { autocomplete: 'off' }), root_password: i(c.root_password, { autocomplete: 'off' }),
      public_port: i(c.public_port || '', { type: 'number', min: 1, max: 65535, placeholder: 'Not published' }),
      memory_limit: i(c.memory_limit || '', { placeholder: '1g' }),
      backup_schedule: h('select', null, ['off', 'hourly', 'daily', 'weekly'].map((v) => h('option', { value: v, selected: c.backup_schedule === v }, v))),
      backup_retention: i(c.backup_retention, { type: 'number', min: 1, max: 365 }),
    };
    maskable(f.password, () => true);
    maskable(f.root_password, () => true);
    attach(card, h('div', { class: 'fields' },
      field('Image', f.image, 'Moving to a newer major version of a database usually needs a dump and restore, not just a new image.'),
      engine.has_users ? field('Database', i(c.db_name, { disabled: true })) : null,
      engine.has_users ? field('User', i(c.user, { disabled: true })) : null,
      field('Password', f.password),
      engine.has_root ? field('Root password', f.root_password) : null,
      field('Public port', f.public_port, 'Empty: only reachable from containers on the same server.'), field('Memory limit', f.memory_limit),
      field('Backup schedule', f.backup_schedule), field('Backups kept', f.backup_retention)),
    h('div', { class: 'notice warn', style: 'margin-bottom:14px' }, cache
      ? 'A new password takes effect with the next deploy (Recreate).'
      : 'Database name, user and passwords are set when the data volume is first created. Changing a password here does not change it inside the database: change it there first, then enter it here, so that connection URLs and backups keep working.'));
    collect = () => Object.assign({}, c, { image: f.image.value.trim(), password: f.password.value, root_password: f.root_password.value,
      public_port: +f.public_port.value || 0, memory_limit: f.memory_limit.value.trim(), backup_schedule: f.backup_schedule.value, backup_retention: +f.backup_retention.value || 7 });
  } else {
    const compose = h('textarea', { rows: 18, spellcheck: 'false' }, c.compose);
    const domains = h('textarea', { rows: 2, spellcheck: 'false' }, (c.domains || []).join('\n'));
    const svc = i(c.main_service);
    const port = i(c.port, { type: 'number', min: 1, max: 65535 });
    attach(card, field('Domains', domains, 'One per line, routed to the service below.'),
      h('div', { class: 'fields' }, field('Exposed service', svc), field('Port', port)),
      field('docker-compose.yml', compose, 'Placeholders: ${GH_URL}, ${GH_HOST}, ${GH_PASSWORD_NAME}, ${GH_USER_NAME}, ${GH_SECRET_NAME}.'));
    collect = () => Object.assign({}, c, { compose: compose.value, domains: lines(domains.value), main_service: svc.value.trim(), port: +port.value });
  }
  save.addEventListener('click', busy(save, async () => {
    await api('PUT', '/api/resources/' + r.uuid, { name: name.value, description: desc.value, config: collect() });
    toast('Saved — deploy to apply the changes');
    route(); // show what was stored (addresses are normalised, defaults filled in)
  }));
  attach(card, save);
  attach(body, card);
}

// ---------------------------------------------------------------- deployment view

async function deploymentPage(nav, uuid) {
  let d = await api('GET', '/api/deployments/' + uuid);
  let cursor = d.log_cursor || 0;
  const st = badge(d.status);
  const pre = h('pre', { class: 'log', style: 'max-height:70vh' });
  colorLog(pre, d.logs);
  const cancel = h('button', { class: 'danger' + (ACTIVE.includes(d.status) ? '' : ' hidden'), onclick: busy(null, async () => { await api('POST', `/api/deployments/${uuid}/cancel`); toast('Cancelling…'); }) }, 'Cancel');
  const meta = h('div', { class: 'muted small' });
  const setMeta = () => put(meta, d.trigger, d.commit_sha ? ' · ' + d.commit_sha.slice(0, 7) + ' ' + (d.commit_message || '').slice(0, 100) : '', d.started_at ? ' · ' + duration(d) : '');
  setMeta();
  const back = d.resource_uuid ? '#/r/' + d.resource_uuid : null;
  nav.layout('projects',
    pageHead(h('span', { class: 'row' }, 'Deployment', st), meta, [cancel, back ? h('a', { class: 'btn', href: back }, 'Back to ' + d.resource_name) : null],
      back ? [h('a', { href: '#/projects' }, 'Projects'), ' / ', h('a', { href: back }, d.resource_name)] : null),
    pre);
  pre.scrollTop = pre.scrollHeight;
  if (!ACTIVE.includes(d.status)) return;
  const stop = nav.poll(async () => {
    const x = await api('GET', `/api/deployments/${uuid}?after=${cursor}`);
    const atBottom = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 40;
    colorLog(pre, x.logs);
    cursor = x.log_cursor || cursor;
    if (atBottom) pre.scrollTop = pre.scrollHeight;
    const was = d.status;
    d = Object.assign(d, x);
    setMeta();
    if (d.status !== was) setBadge(st, d.status);
    if (!ACTIVE.includes(d.status)) {
      stop();
      cancel.classList.add('hidden');
      toast('Deployment ' + d.status, d.status === 'failed');
    }
  }, 1200);
}

// ---------------------------------------------------------------- servers

async function serversPage(nav) {
  const main = nav.layout('servers', pageHead('Servers', 'Machines GET.host deploys to: this one, plus any Linux server reachable over SSH.',
    h('button', { class: 'primary', onclick: guard(() => serverForm()) }, 'Add server')));
  const table = h('div', { class: 'card flush' });
  attach(main, table);
  const render = (servers) => put(table, h('table', null,
    h('thead', null, h('tr', null, h('th', null, 'Name'), h('th', null, 'Address'), h('th', null, 'Status'), h('th', null, 'Docker'), h('th', null, 'Proxy'))),
    h('tbody', null, servers.map((s) => h('tr', { class: 'click', onclick: rowOpen('#/servers/' + s.uuid) },
      h('td', null, h('a', { class: 'rowlink', href: '#/servers/' + s.uuid }, h('b', null, s.name)), s.description ? h('div', { class: 'muted small' }, s.description) : null),
      h('td', { class: 'mono' }, s.is_local ? 'this machine' : `${s.user}@${s.host}:${s.port}`),
      h('td', null, badge(s.status)),
      h('td', { class: 'muted' }, s.docker_version || '—'),
      h('td', null, badge(s.proxy_status === 'running' ? 'running' : 'stopped')))))));
  render(await api('GET', '/api/servers'));
  nav.poll(async () => render(await api('GET', '/api/servers')), 8000);
}

async function serverForm(existing, keyUUID) {
  const local = !!(existing && existing.is_local);
  const keys = local ? [] : await api('GET', '/api/keys');
  const name = h('input', { value: existing ? existing.name : '', placeholder: 'hetzner-1', maxlength: 100 });
  const desc = h('input', { value: existing ? existing.description : '', placeholder: 'Optional', maxlength: 500 });
  const host = h('input', { value: existing ? existing.host : '', placeholder: '203.0.113.10', spellcheck: 'false' });
  const port = h('input', { type: 'number', value: existing ? existing.port : 22, min: 1, max: 65535 });
  const user = h('input', { value: existing ? existing.user : 'root', spellcheck: 'false' });
  const key = h('select', null, keys.map((k) => h('option', { value: k.uuid, selected: k.uuid === keyUUID }, k.name)));
  const body = h('div', null,
    field('Name', name), field('Description', desc),
    local ? null : field('Host / IP', host),
    local ? null : h('div', { class: 'fields' }, field('SSH port', port), field('SSH user', user, 'root, or a user that may run docker.')),
    local ? null : (keys.length ? field('SSH key', key, 'Add the key’s public part (Keys page) to ~/.ssh/authorized_keys on the server.') :
      h('div', { class: 'notice warn' }, 'Create or import an SSH key on the Keys page first.')));
  modal(existing ? 'Edit server' : 'Add server', body, {
    buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
      const payload = { name: name.value, description: desc.value, host: host.value, port: +port.value, user: user.value.trim(), key_uuid: key.value };
      const s = existing ? await api('PUT', '/api/servers/' + existing.uuid, payload) : await api('POST', '/api/servers', payload);
      close();
      if (location.hash === '#/servers/' + s.uuid) route(); else location.hash = '#/servers/' + s.uuid;
    }) }, 'Save')],
  });
}

// hostOf gives the host name of an address as written in the settings ("https://deploy.example.com:8443/x").
function hostOf(addr) {
  return String(addr).trim().toLowerCase().replace(/^[a-z]+:\/\//, '').replace(/[/:].*$/, '');
}

// proxyBack waits for a proxy that this page reaches GET.host through to answer again, and tells
// whether it runs.
async function proxyBack(uuid) {
  for (let i = 0; i < 45; i++) {
    await new Promise((r) => setTimeout(r, 2000));
    try {
      const { server } = await api('GET', '/api/servers/' + uuid);
      return server.proxy_status === 'running';
    } catch (e) { /* not yet */ }
  }
  return false;
}

async function serverPage(nav, uuid) {
  const [{ server: s, resources, key_uuid, host_key_fingerprint }, settings] = await Promise.all([api('GET', '/api/servers/' + uuid), api('GET', '/api/settings')]);
  const out = h('pre', { class: 'log hidden', style: 'min-height:120px;margin-top:14px' });
  const checks = h('div');
  const showOut = (t) => { out.classList.remove('hidden'); out.textContent += t; out.scrollTop = out.scrollHeight; };
  const stream = (path) => busy(null, async () => { out.textContent = ''; out.classList.remove('hidden'); await streamText(path, showOut); });
  const validate = h('button', null, 'Validate');
  validate.addEventListener('click', busy(validate, async () => {
    const c = await api('POST', `/api/servers/${uuid}/validate`);
    const row = (good, label, detail, optional) => h('div', { class: 'row', style: 'margin:4px 0' }, good ? badge('ready') : optional ? h('span', { class: 'badge' }, 'not installed') : badge('failed'), h('b', null, label), h('span', { class: 'muted' }, detail || ''));
    put(checks, h('div', { class: 'card', style: 'margin-top:14px' }, h('h3', null, 'Checks'),
      row(c.reachable, 'Reachable', c.os ? `${c.os} ${c.arch}` : c.error),
      row(!!c.docker_version, 'Docker', c.docker_version || (c.reachable ? c.error : '')),
      row(!!c.compose_version, 'Docker Compose', c.compose_version || 'needed for compose projects and one-click services'),
      row(!!c.buildx_version, 'Docker Buildx', c.buildx_version || 'missing — Docker falls back to its old builder, which cannot build Dockerfiles that use newer features (RUN --mount, heredocs)'),
      row(c.git, 'git', c.git ? '' : 'needed for Git deployments'),
      row(c.nixpacks, 'nixpacks', c.nixpacks ? '' : 'optional: builds Python, Go, Ruby, PHP and other apps that have no Dockerfile. Node apps and static sites build without it.', true),
      row(c.proxy_running, 'Proxy', c.proxy_running ? 'running' : 'not running')));
    setBadge(statusBadge, c.reachable ? (c.docker_version ? 'ready' : 'no-docker') : 'unreachable');
  }));
  const statusBadge = badge(s.status);
  // the dashboard address is served by this machine's proxy: a page opened there goes through it
  const viaProxy = s.is_local && !!settings.instance_domain && hostOf(settings.instance_domain) === location.hostname.toLowerCase();
  const proxyBadge = badge(s.proxy_status === 'running' ? 'running' : 'stopped');
  const ports = `${settings.proxy_http_port || 80} and ${settings.proxy_https_port || 443}`;
  const main = nav.layout('servers',
    pageHead(h('span', { class: 'row' }, s.name, statusBadge), s.is_local ? 'This machine · Docker ' + (s.docker_version || 'not detected') : `${s.user}@${s.host}:${s.port} · Docker ${s.docker_version || 'not detected'}`, [
      validate,
      h('button', { onclick: guard(() => serverForm(s, key_uuid)) }, 'Edit'),
      s.is_local ? null : h('button', { class: 'danger', onclick: busy(null, async () => {
        if (!(await confirmDialog('Remove server', `Remove ${s.name} from GET.host? Its resources have to be deleted first.`, 'Remove', true))) return;
        await api('DELETE', '/api/servers/' + uuid); location.hash = '#/servers';
      }) }, 'Remove'),
    ], [h('a', { href: '#/servers' }, 'Servers'), ' / ', s.name]),
    h('div', { class: 'grid cols-2' },
      h('div', { class: 'card' }, h('h2', null, 'Reverse proxy'),
        h('p', { class: 'muted' }, `Traefik routes your domains to the containers and gets Let’s Encrypt certificates. It listens on ports ${ports}.`),
        h('div', { class: 'row' }, proxyBadge, h('span', { class: 'grow' }),
          h('button', { onclick: busy(null, async () => {
            if (viaProxy && !(await confirmDialog('Stop the proxy', `This dashboard comes to you through the proxy, at ${location.hostname}. Stopping the proxy takes this page away. To start it again, open GET.host at this machine's own address${settings.lan_ip ? ` (http://${settings.lan_ip}:8000 in your network)` : ' (port 8000)'}.`, 'Stop proxy', true))) return;
            await api('POST', `/api/servers/${uuid}/proxy/stop`); toast('Proxy stopped'); route();
          }) }, 'Stop'),
          h('button', { class: 'primary', onclick: busy(null, async () => {
            try {
              await api('POST', `/api/servers/${uuid}/proxy/start`);
            } catch (e) {
              // The answer travels through the proxy that is being replaced and is cut off with it.
              if (!viaProxy || !e.cutOff) throw e;
              toast('The proxy is starting again. This page comes through it, so it waits for it…');
              const back = await proxyBack(uuid);
              if (!back) throw new Error('The proxy has not come back. Open GET.host at this machine\'s own address' + (settings.lan_ip ? ` (http://${settings.lan_ip}:8000)` : '') + ' and start it from there.');
            }
            toast('Proxy started'); route();
          }) }, s.proxy_status === 'running' ? 'Restart proxy' : 'Start proxy'))),
      h('div', { class: 'card' }, h('h2', null, 'Maintenance'),
        h('p', { class: 'muted' }, s.is_local ? 'Docker on macOS comes from OrbStack, Docker Desktop or Colima.' : 'Install Docker on a fresh Ubuntu/Debian server, or free disk space.'),
        h('div', { class: 'row' },
          h('button', { onclick: stream(`/api/servers/${uuid}/install-docker`) }, s.is_local ? 'Docker setup help' : 'Install Docker'),
          h('button', { onclick: stream(`/api/servers/${uuid}/cleanup`) }, 'Clean up images & cache')),
        s.is_local ? null : h('div', { style: 'margin-top:14px' },
          h('div', { class: 'muted small' }, 'SSH host key: ', h('span', { class: 'mono' }, host_key_fingerprint || 'not known yet — it is remembered at the first connection')),
          host_key_fingerprint ? h('button', { class: 'small', style: 'margin-top:8px', onclick: busy(null, async () => {
            if (!(await confirmDialog('Forget host key', `GET.host will accept whatever key ${s.host} presents next and remember that one. Do this after reinstalling the server — not if you do not know why the key changed.`, 'Forget', true))) return;
            await api('POST', `/api/servers/${uuid}/forget-host-key`); toast('Host key forgotten'); route();
          }) }, 'Forget host key') : null))),
    checks, out);

  const metrics = h('div', { class: 'card flush', style: 'margin-top:16px' }, h('div', { style: 'padding:16px' }, h('span', { class: 'muted' }, 'Loading usage…')));
  attach(main, h('h2', { style: 'margin:24px 0 10px' }, 'Resources'),
    resources.length ? h('div', { class: 'grid cols-3' }, resources.map(resourceTile))
      : h('div', { class: 'empty' }, 'No resources on this server yet.'),
    h('h2', { style: 'margin:24px 0 0' }, 'Usage'), metrics);
  const loadMetrics = async () => {
    try {
      const m = await api('GET', `/api/servers/${uuid}/metrics`);
      put(metrics,
        h('div', { style: 'padding:14px 16px', class: 'muted small' }, h('div', null, m.memory), h('div', null, m.load), h('div', { class: 'mono' }, m.disk)),
        m.containers.length ? h('table', null, h('thead', null, h('tr', null, h('th', null, 'Container'), h('th', null, 'CPU'), h('th', null, 'Memory'), h('th', null, 'Net I/O'))),
          h('tbody', null, m.containers.map((c) => h('tr', null, h('td', { class: 'mono' }, c.name), h('td', null, c.cpu), h('td', null, c.mem, ' ', h('span', { class: 'muted' }, c.mem_pct)), h('td', { class: 'muted' }, c.net))))) : null);
    } catch (e) {
      if (e instanceof Stale) return;
      put(metrics, h('div', { style: 'padding:16px', class: 'muted' }, 'Could not read usage: ' + e.message));
    }
  };
  loadMetrics();
  nav.poll(loadMetrics, 15000);
  nav.poll(async () => {
    const x = (await api('GET', '/api/servers/' + uuid)).server;
    setBadge(statusBadge, x.status);
    setBadge(proxyBadge, x.proxy_status === 'running' ? 'running' : 'stopped');
  }, 8000);
}

// ---------------------------------------------------------------- keys

async function keysPage(nav) {
  const main = nav.layout('keys', pageHead('Keys', 'SSH keys for remote servers and private Git repositories (deploy keys).',
    h('button', { class: 'primary', onclick: guard(keyForm) }, 'Add key')));
  const keys = await api('GET', '/api/keys');
  if (!keys.length) { attach(main, h('div', { class: 'empty' }, h('p', null, 'No keys yet.'), h('button', { class: 'primary', onclick: guard(keyForm) }, 'Generate a key'))); return; }
  attach(main, h('div', { class: 'stack' }, keys.map((k) => h('div', { class: 'card' },
    h('div', { class: 'row', style: 'margin-bottom:10px' }, h('b', { class: 'grow' }, k.name),
      h('button', { class: 'small danger', onclick: busy(null, async () => {
        if (!(await confirmDialog('Delete key', `Delete key "${k.name}"? A key that a server or an app still uses cannot be deleted.`, 'Delete', true))) return;
        await api('DELETE', '/api/keys/' + k.uuid); route();
      }) }, 'Delete')),
    field('Public key', copyField(k.public_key), 'Add it to ~/.ssh/authorized_keys on a server, or as a read-only deploy key on GitHub/GitLab.')))));
}

function keyForm() {
  const name = h('input', { placeholder: 'my-key', maxlength: 100 });
  const priv = h('textarea', { rows: 6, spellcheck: 'false', placeholder: 'Leave empty to generate a new ed25519 key, or paste an existing private key (without a passphrase).' });
  modal('Add SSH key', h('div', null, field('Name', name), field('Private key (optional)', priv)), {
    buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
      await api('POST', '/api/keys', { name: name.value, private_key: priv.value }); close(); route();
    }) }, 'Save')],
  });
}

// ---------------------------------------------------------------- settings

// githubCard keeps the token GET.host reports deployments to GitHub with. The token is sent once
// and never shown again: the page only learns whose it is.
function githubCard(state) {
  const box = h('div', { class: 'card' });
  const render = (st) => {
    const token = h('input', { type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: st.configured ? 'Paste a new token to replace it' : 'github_pat_…' });
    const save = h('button', { class: 'primary' }, st.configured ? 'Replace token' : 'Save token');
    save.addEventListener('click', busy(save, async () => {
      if (!token.value.trim()) { toast('Paste a token first', 'error'); return; }
      render(await api('PUT', '/api/github', { token: token.value }));
      toast('GitHub token saved');
    }));
    const remove = st.configured ? h('button', { class: 'danger', onclick: busy(null, async () => {
      if (!(await confirmDialog('Remove GitHub token', 'Deployments are no longer reported to GitHub. Remove the token?', 'Remove', true))) return;
      render(await api('PUT', '/api/github', { token: '' }));
      toast('GitHub token removed');
    }) }, 'Remove') : null;
    put(box, h('h2', null, 'GitHub'),
      h('p', { class: 'muted' }, 'With a token, each deployment of an app from a GitHub repository shows on its commit and pull request: pending while it runs, then a tick or a cross that links to the app or to the deployment’s log.'),
      st.configured ? h('div', { class: 'notice', style: 'margin-bottom:14px' }, 'Connected as ', h('strong', null, st.login || 'an unknown account'), '.') : null,
      field('Token', token, 'A fine-grained personal access token (GitHub → Settings → Developer settings) for the repositories you deploy, with the permission “Commit statuses: Read and write”. It is checked with GitHub, then stored on this machine and never shown again.'),
      h('div', { class: 'row' }, save, remove));
  };
  render(state || { configured: false });
  return box;
}

async function settingsPage(nav) {
  const admin = ME.is_admin;
  const [s, tokens, users, gh] = await Promise.all([api('GET', '/api/settings'), api('GET', '/api/tokens'), admin ? api('GET', '/api/users') : [], admin ? api('GET', '/api/github') : null]);
  const inp = (k, ph) => h('input', { value: s[k] || '', placeholder: ph || '', disabled: !admin, spellcheck: 'false' });
  const chk = (k) => h('input', { type: 'checkbox', checked: s[k] === '1', disabled: !admin });
  const f = {
    instance_name: inp('instance_name', 'GET.host'), instance_domain: inp('instance_domain', 'deploy.example.com'),
    wildcard_domain: inp('wildcard_domain', 'apps.example.com'), acme_email: inp('acme_email', 'you@example.com'),
    proxy_http_port: inp('proxy_http_port', '80'), proxy_https_port: inp('proxy_https_port', '443'),
    notify_webhook_url: inp('notify_webhook_url', admin ? 'https://hooks.slack.com/… or https://ntfy.sh/my-topic' : 'Only administrators see this'),
    notify_deployment_failed: chk('notify_deployment_failed'), notify_deployment_success: chk('notify_deployment_success'),
    notify_backup_failed: chk('notify_backup_failed'), notify_backup_success: chk('notify_backup_success'),
    notify_resource_down: chk('notify_resource_down'), notify_server_unreachable: chk('notify_server_unreachable'),
    notify_update: chk('notify_update'),
    member_memory_limit: inp('member_memory_limit', '512m'), member_cpu_limit: inp('member_cpu_limit', '1'),
    member_max_resources: inp('member_max_resources', '5'),
    signup_mode: h('select', { disabled: !admin }, [['off', 'Off: only administrators make accounts'], ['open', 'Open: anyone can sign up']].map(([v, l]) => h('option', { value: v, selected: s.signup_mode === v }, l))),
    smtp_host: inp('smtp_host', 'smtp.resend.com'), smtp_port: inp('smtp_port', '587'), smtp_user: inp('smtp_user', 'resend'),
    smtp_password: Object.assign(inp('smtp_password', 'API key or password'), { type: 'password', autocomplete: 'new-password' }),
    smtp_from: inp('smtp_from', 'GET.host <noreply@example.com>'),
    turnstile_site_key: inp('turnstile_site_key', '0x4AAAAAAA…'),
    turnstile_secret: Object.assign(inp('turnstile_secret', 'Secret key'), { type: 'password', autocomplete: 'new-password' }),
  };
  const save = h('button', { class: 'primary' }, 'Save settings');
  save.addEventListener('click', busy(save, async () => {
    const out = {};
    for (const [k, el] of Object.entries(f)) out[k] = el.type === 'checkbox' ? (el.checked ? '1' : '0') : el.value;
    const stored = await api('PUT', '/api/settings', out);
    for (const [k, el] of Object.entries(f)) if (el.type !== 'checkbox') el.value = stored[k] || '';
    STATE.instance_name = stored.instance_name || '';
    setTitle();
    toast('Settings saved');
  }));
  const lan = s.lan_ip ? `On your network this machine is ${s.lan_ip}: with http://${s.lan_ip}.sslip.io here, generated addresses work from every device on the network without any DNS setup. ` : '';
  const main = nav.layout('settings', pageHead('Settings', 'GET.host ' + (STATE.version || 'dev')));
  attach(main, h('div', { class: 'stack' },
    h('div', { class: 'card' }, h('h2', null, 'Instance'),
      admin ? null : h('div', { class: 'notice', style: 'margin-bottom:14px' }, 'Only administrators can change these settings.'),
      h('div', { class: 'fields' },
        field('Instance name', f.instance_name, 'Shown in the browser tab.'),
        field('Dashboard domain', f.instance_domain, 'Serves this dashboard through the proxy of this machine, with HTTPS (start with http:// for a name that only exists on your network). The domain has to point here and the proxy has to run.'),
        field('Wildcard domain', f.wildcard_domain, lan + 'With apps.example.com (and *.apps.example.com pointing to the server), new apps get name.apps.example.com.'),
        field('Let’s Encrypt email', f.acme_email, 'Optional: where Let’s Encrypt sends expiry warnings.'),
        field('Proxy HTTP port', f.proxy_http_port), field('Proxy HTTPS port', f.proxy_https_port, 'Certificates need the default ports 80 and 443 to be reachable from the internet. With other ports, http:// addresses carry the HTTP port (name:8080), while https:// addresses are expected to arrive through a router or tunnel that forwards 443 — write the port into a domain if it is opened directly. Restart the proxy on each server after changing a port.')),
      !admin ? null : h('div', null,
        h('h2', { style: 'margin-top:8px' }, 'Members and sign-up'),
        h('p', { class: 'muted' }, 'Accounts that are not administrators see only their own projects and deploy only to this machine: no ports or folders of the server, no compose files of their own, repositories from GitHub, GitLab, Bitbucket or Codeberg, addresses under the wildcard domain, and networks of their own. On Linux, also run scripts/member-firewall.sh install as root: without it their containers can connect to your local network. Open sign-up on a server that has nothing else on its network.'),
        h('div', { class: 'fields' },
          field('Sign-up', f.signup_mode, 'Open: the sign-in page becomes a landing page with “Get started”. Needs the mail server below, a dashboard domain and a wildcard domain.'),
          field('Resources per member', f.member_max_resources, 'Apps, databases and services; previews of pull requests do not count.'),
          field('Memory per container', f.member_memory_limit, 'Such as 512m or 2g. Also what a container gets when its owner asks for nothing.'),
          field('CPUs per container', f.member_cpu_limit, 'Such as 0.5 or 2.')),
        h('h3', null, 'Email'),
        h('p', { class: 'muted' }, 'Sends the link that confirms the address of a new account. Any SMTP service: Resend, Postmark, Amazon SES, Mailgun or your mail provider. Encrypted: port 465, or 587 with STARTTLS.'),
        h('div', { class: 'fields' },
          field('Mail server', f.smtp_host), field('Port', f.smtp_port), field('User name', f.smtp_user), field('Password', f.smtp_password),
          field('Sender', f.smtp_from, 'An address of a domain the service may send for.')),
        h('h3', null, 'Cloudflare Turnstile'),
        h('p', { class: 'muted' }, 'Optional, recommended with open sign-up: keeps scripts from making accounts. Create a widget for the dashboard’s domain at dash.cloudflare.com → Turnstile.'),
        h('div', { class: 'fields' }, field('Site key', f.turnstile_site_key), field('Secret key', f.turnstile_secret))),
      h('h2', { style: 'margin-top:8px' }, 'Notifications'),
      field('Webhook URL', f.notify_webhook_url, 'Slack and Discord incoming webhooks, ntfy topics, or any endpoint that accepts JSON.'),
      h('div', { class: 'row', style: 'gap:18px;margin-bottom:14px' },
        h('label', { class: 'check' }, f.notify_deployment_failed, 'Deployment failed'),
        h('label', { class: 'check' }, f.notify_deployment_success, 'Deployment succeeded'),
        h('label', { class: 'check' }, f.notify_backup_failed, 'Backup failed'),
        h('label', { class: 'check' }, f.notify_backup_success, 'Backup finished'),
        h('label', { class: 'check' }, f.notify_resource_down, 'Resource stopped'),
        h('label', { class: 'check' }, f.notify_server_unreachable, 'Server unreachable / back'),
        h('label', { class: 'check' }, f.notify_update, 'GET.host update')),
      admin ? h('div', { class: 'row' }, save, h('button', { onclick: busy(null, async () => {
        await api('POST', '/api/settings/test-notification', { url: f.notify_webhook_url.value.trim() });
        toast('Test sent');
      }) }, 'Send test')) : null),

    admin ? githubCard(gh) : null,

    h('div', { class: 'card' }, h('h2', null, 'API tokens'),
      h('p', { class: 'muted' }, 'Use with Authorization: Bearer <token> against /api/*. For example: curl -X POST -H "Authorization: Bearer $TOKEN" ' + location.origin + '/api/resources/<uuid>/deploy'),
      tokens.length ? h('table', { style: 'margin-bottom:12px' }, h('tbody', null, tokens.map((t) => h('tr', null, h('td', null, t.name), h('td', { class: 'muted small' }, 'created ' + ago(t.created_at)), h('td', { class: 'muted small' }, t.last_used_at ? 'used ' + ago(t.last_used_at) : 'never used'),
        h('td', { class: 'right' }, h('button', { class: 'small danger', onclick: busy(null, async () => {
          if (!(await confirmDialog('Revoke token', `Revoke "${t.name}"? Whatever uses it stops working.`, 'Revoke', true))) return;
          await api('DELETE', '/api/tokens/' + t.id); route();
        }) }, 'Revoke')))))) : null,
      h('button', { onclick: guard(async () => {
        const name = await promptDialog('New API token', 'Name', 'ci');
        if (!name) return;
        const { token } = await api('POST', '/api/tokens', { name });
        modal('Token created', h('div', null, h('p', null, 'Copy it now — it will not be shown again.'), copyField(token)), {
          onDismiss: () => route(),
          buttons: (close) => [h('button', { class: 'primary', onclick: () => { close(); route(); } }, 'Done')],
        });
      }) }, 'Create token')),

    admin ? h('div', { class: 'card' }, h('h2', null, 'Users'),
      h('p', { class: 'muted' }, 'Administrators see and manage everything. Members see only their own projects. A suspended account cannot sign in, and its apps are stopped.'),
      h('table', { style: 'margin-bottom:12px' }, h('tbody', null, users.map((u) => h('tr', null, h('td', null, u.email),
        h('td', null, u.is_admin ? h('span', { class: 'badge plain' }, 'admin') : u.suspended ? h('span', { class: 'badge s-failed' }, 'suspended') : !u.verified ? h('span', { class: 'badge plain' }, 'unconfirmed') : ''),
        h('td', { class: 'right' }, u.id === ME.id ? null : h('div', { class: 'row', style: 'justify-content:flex-end;gap:6px' },
          u.is_admin ? null : h('button', { class: 'small', onclick: busy(null, async () => {
            if (!u.suspended && !(await confirmDialog('Suspend user', 'Sign ' + u.email + ' out, keep them out and stop their apps?', 'Suspend', true))) return;
            await api('PUT', '/api/users/' + u.id + '/suspended', { suspended: !u.suspended }); route();
          }) }, u.suspended ? 'Let in again' : 'Suspend'),
          h('button', { class: 'small danger', onclick: busy(null, async () => {
            if (!(await confirmDialog('Remove user', 'Remove ' + u.email + '?', 'Remove', true))) return;
            await api('DELETE', '/api/users/' + u.id); route();
          }) }, 'Remove'))))))),
      h('button', { onclick: () => {
        const email = h('input', { type: 'email', autocomplete: 'off' });
        const pw = h('input', { type: 'password', autocomplete: 'new-password', placeholder: '8 to 72 characters' });
        const adm = h('input', { type: 'checkbox' });
        modal('Add user', h('div', null, field('Email', email), field('Password', pw), h('label', { class: 'check' }, adm, 'Administrator')), {
          buttons: (close) => [h('button', { onclick: close }, 'Cancel'), h('button', { class: 'primary', onclick: busy(null, async () => {
            await api('POST', '/api/users', { email: email.value, password: pw.value, is_admin: adm.checked }); close(); route();
          }) }, 'Add')],
        });
      } }, 'Add user')) : null,

    h('div', { class: 'card' }, h('h2', null, 'Your password'), (() => {
      const cur = h('input', { type: 'password', autocomplete: 'current-password' });
      const nw = h('input', { type: 'password', autocomplete: 'new-password', placeholder: '8 to 72 characters' });
      const b = h('button', null, 'Change password');
      b.addEventListener('click', busy(b, async () => { await api('POST', '/api/me/password', { current: cur.value, new: nw.value }); cur.value = nw.value = ''; toast('Password changed — other sessions were signed out'); }));
      return h('div', null, h('div', { class: 'fields' }, field('Current password', cur), field('New password', nw)), b);
    })()),

    h('div', { class: 'card' }, h('h2', null, 'Activity'), h('div', { id: 'audit', class: 'muted' }, 'Loading…'))));
  const audit = await api('GET', '/api/audit');
  nav.check();
  document.getElementById('audit').replaceChildren(audit.length ? h('table', null, h('tbody', null, audit.slice(0, 50).map((a) =>
    h('tr', null, h('td', { class: 'small' }, a.user_email), h('td', null, a.action), h('td', { class: 'muted' }, a.target), h('td', { class: 'muted small right' }, ago(a.created_at)))))) : 'Nothing yet.');
}

// ---------------------------------------------------------------- changelog & updates

function showUpdateDot(u) {
  UPDATE_AVAILABLE = !!(u && u.available);
  const dot = document.getElementById('update-dot');
  if (dot) dot.hidden = !UPDATE_AVAILABLE;
}

// releaseOf turns a version as GET.host reports it ("v0.2.0", "v0.2.0-3-gabc1234") into the
// changelog's form ("0.2.0"); a build that is no release gives ''.
function releaseOf(v) {
  const m = /^v?(\d+\.\d+\.\d+)/.exec(v || '');
  return m ? m[1] : '';
}

// markdown draws the little Markdown the changelog uses — ### headings, - lists, **bold**,
// `code` and links — as elements and text nodes, never as HTML.
function markdown(text) {
  const out = h('div', { class: 'md' });
  let list = null;
  let para = null;
  const inline = (s) => {
    const parts = [];
    const re = /(\*\*([^*]+)\*\*|`([^`]+)`|\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)|https?:\/\/[^\s)<>]+)/g;
    let last = 0;
    let m;
    while ((m = re.exec(s))) {
      if (m.index > last) parts.push(s.slice(last, m.index));
      if (m[2]) parts.push(h('strong', null, m[2]));
      else if (m[3]) parts.push(h('code', null, m[3]));
      else if (m[4]) parts.push(h('a', { href: m[5], target: '_blank', rel: 'noopener noreferrer' }, m[4]));
      else parts.push(h('a', { href: m[0], target: '_blank', rel: 'noopener noreferrer' }, m[0]));
      last = re.lastIndex;
    }
    if (last < s.length) parts.push(s.slice(last));
    return parts;
  };
  for (const raw of (text || '').split('\n')) {
    const line = raw.trimEnd();
    const item = /^\s*[-*] (.*)$/.exec(line);
    const head = /^#{3,6} (.*)$/.exec(line);
    if (item) {
      para = null;
      if (!list) { list = h('ul'); attach(out, list); }
      attach(list, h('li', null, inline(item[1])));
    } else if (list && /^\s{2,}\S/.test(line)) {
      attach(list.lastChild, ' ', inline(line.trim())); // a list item that goes on in the next line
    } else if (head) {
      list = null; para = null;
      attach(out, h('h3', null, inline(head[1])));
    } else if (!line.trim()) {
      list = null; para = null;
    } else {
      list = null;
      if (para) attach(para, ' ', inline(line.trim()));
      else { para = h('p', null, inline(line.trim())); attach(out, para); }
    }
  }
  return out;
}

const HOURS = Array.from({ length: 24 }, (_, i) => i);

async function changelogPage(nav) {
  const admin = ME.is_admin;
  const [u, entries] = await Promise.all([api('GET', '/api/updates'), api('GET', '/api/changelog')]);
  showUpdateDot(u);
  const main = nav.layout('changelog', pageHead('Changelog', 'What changed in each version of GET.host, and how it updates itself.'));
  const box = h('div', { class: 'card' });
  const draw = (u) => {
    showUpdateDot(u);
    const latest = u.latest;
    const status = [];
    if (u.installing) status.push(h('span', { class: 'badge s-deploying' }, 'Installing…'));
    else if (u.available && latest) status.push(h('span', { class: 'badge s-success' }, 'GET.host ' + latest.version + ' is available'));
    else if (latest) status.push(h('span', { class: 'badge plain' }, 'Up to date'));
    const checked = u.checked_at ? 'Last asked GitHub ' + ago(u.checked_at) + '.' : 'GitHub has not been asked yet.';

    const check = h('button', null, 'Check now');
    check.addEventListener('click', busy(check, async () => {
      const fresh = await api('POST', '/api/updates/check');
      draw(fresh);
      toast(fresh.check_error ? 'GitHub could not be asked: ' + fresh.check_error : fresh.available ? 'GET.host ' + fresh.latest.version + ' is available' : 'GET.host is up to date', !!fresh.check_error);
    }));
    let install = null;
    if (admin && u.available && latest && !u.reason) {
      install = h('button', { class: 'primary' }, 'Update to ' + latest.version);
      install.addEventListener('click', busy(install, async () => {
        if (!(await confirmDialog('Update GET.host', `Install GET.host ${latest.version} and restart? The dashboard is gone for a few seconds; applications, databases and the proxy keep running.`, 'Update'))) return;
        const { version } = await api('POST', '/api/updates/install');
        put(box, h('h2', null, 'Updates'), h('p', null, `GET.host ${version} is installed and starting…`), h('p', { class: 'muted small' }, 'This page reloads once it answers.'));
        await waitForVersion(version);
      }));
    }

    const mode = h('select', { disabled: !admin },
      h('option', { value: 'off' }, 'Do not look for updates'),
      h('option', { value: 'notify' }, 'Tell me about new versions'),
      h('option', { value: 'auto' }, 'Install new versions automatically'));
    mode.value = u.mode;
    const hour = h('select', { disabled: !admin }, HOURS.map((i) => h('option', { value: String(i) }, String(i).padStart(2, '0') + ':00')));
    hour.value = String(u.hour);
    const hourField = field('At', hour, 'Local time of this machine, and only while no deployment, backup or other job runs.');
    const showHour = () => { hourField.hidden = mode.value !== 'auto'; };
    showHour();
    const saveMode = busy(null, async () => {
      showHour();
      const stored = await api('PUT', '/api/settings', { updates: mode.value, update_hour: hour.value });
      mode.value = stored.updates; hour.value = stored.update_hour;
      toast('Saved');
    });
    mode.addEventListener('change', saveMode);
    hour.addEventListener('change', saveMode);

    put(box,
      h('h2', null, 'Updates'),
      h('div', { class: 'row', style: 'margin-bottom:10px' }, h('span', null, 'This is GET.host ', h('strong', null, u.current || STATE.version || 'dev'), '.'), status),
      h('p', { class: 'muted small' }, checked, ' ', latest && latest.url ? h('a', { href: latest.url, target: '_blank', rel: 'noopener noreferrer' }, 'Release on GitHub') : null),
      u.check_error ? h('div', { class: 'notice warn', style: 'margin-bottom:12px' }, 'GitHub could not be asked: ' + u.check_error) : null,
      u.install_error ? h('div', { class: 'notice warn', style: 'margin-bottom:12px' }, 'The last update failed: ' + u.install_error) : null,
      u.reason ? h('div', { class: 'notice', style: 'margin-bottom:12px' }, u.reason) : null,
      !u.release_build && !u.reason ? h('div', { class: 'notice', style: 'margin-bottom:12px' }, 'This build of GET.host is no release, so it is never updated automatically. You can still install the newest release here.') : null,
      h('div', { class: 'row', style: 'margin-bottom:16px' }, check, install),
      h('div', { class: 'fields' }, field('New versions', mode, admin ? 'GET.host asks GitHub every few hours. It sends nothing about this machine.' : 'Only administrators can change this.'), hourField),
      u.available && latest && latest.notes ? h('div', { class: 'release-next' }, h('h3', null, 'New in ' + latest.version), markdown(latest.notes)) : null);
  };
  draw(u);

  const running = releaseOf(u.current || STATE.version);
  const list = entries.length ? entries.map((e) => h('div', { class: 'card release' },
    h('div', { class: 'release-head' }, h('h2', null, e.version), e.date ? h('span', { class: 'muted small' }, e.date) : null, e.version === running ? h('span', { class: 'badge s-success' }, 'installed') : null),
    markdown(e.notes))) : h('div', { class: 'empty' }, h('p', null, 'No release has been written down yet.'));
  attach(main, h('div', { class: 'stack' }, box, list));
}

// waitForVersion asks until GET.host answers with the new version, then loads the page anew.
async function waitForVersion(version) {
  const want = releaseOf(version);
  for (let i = 0; i < 120; i++) {
    await new Promise((r) => setTimeout(r, 2000));
    try {
      const st = await api('GET', '/api/auth/state');
      if (releaseOf(st.version) === want) { location.reload(); return; }
    } catch (e) { /* still restarting */ }
  }
  toast('GET.host has not come back with ' + version + ' yet. Reload the page in a while, and look at its log if it stays away.', true);
}

// ---------------------------------------------------------------- router

function setTitle() {
  document.title = STATE.instance_name || 'GET.host';
}

async function route() {
  pollers.forEach(clearInterval);
  pollers = [];
  const nav = newNav();
  document.querySelectorAll('.modal-bg').forEach((m) => (m.closeModal ? m.closeModal() : m.remove()));
  const hash = location.hash.replace(/^#/, '') || '/';
  if (!ME) {
    try {
      const loadedWith = STATE.version;
      STATE = await api('GET', '/api/auth/state');
      // GET.host was upgraded while this page was open: what runs here is the script of the version
      // before. The page is loaded anew, once — the page that comes up knows the new version only.
      if (loadedWith && STATE.version && STATE.version !== loadedWith) { location.reload(); return; }
      ME = STATE.user || null;
      setTitle();
    } catch (e) { /* offline: the sign-in form says so when used */ }
    if (!nav.alive()) return;
  }
  if (!ME) return signedOutPage(hash);
  if (hash === '/login' || hash === '/signup' || hash.startsWith('/verify/')) { location.hash = '#/'; return; }
  if (!updatesAsked) {
    updatesAsked = true;
    api('GET', '/api/updates').then(showUpdateDot, () => { /* no dot then */ });
  }
  const parts = hash.split('/').filter(Boolean);
  try {
    switch (parts[0]) {
      case undefined: return await dashboardPage(nav);
      case 'projects': return await projectsPage(nav);
      case 'env': return await environmentPage(nav, parts[1]);
      case 'new': return await newResourcePage(nav, parts[1]);
      case 'r': return await resourcePage(nav, parts[1], parts[2]);
      case 'd': return await deploymentPage(nav, parts[1]);
      case 'servers':
        if (!ME.is_admin) { location.hash = '#/'; return; } // servers are for administrators
        return parts[1] ? await serverPage(nav, parts[1]) : await serversPage(nav);
      case 'keys': return await keysPage(nav);
      case 'settings': return await settingsPage(nav);
      case 'changelog': return await changelogPage(nav);
      default: location.hash = '#/';
    }
  } catch (e) {
    if (e instanceof Stale || !nav.alive() || !ME) return; // another page took over
    layout('', h('div', { class: 'empty' }, h('p', null, e.message), h('a', { class: 'btn', href: '#/' }, 'Back to dashboard')));
  }
}

window.addEventListener('hashchange', route);
route();
