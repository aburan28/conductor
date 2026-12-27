import { h, icon } from '../lib/dom.js';
import { defineView } from '../lib/view.js';
import { card, empty, errorBox, taskLink } from '../components/ui.js';
import { chip } from '../components/pill.js';
import { openModal } from '../components/modal.js';
import { toast, toastError } from '../components/toast.js';
import { relTime, fmtDate, shortID } from '../lib/format.js';

// The board: project channels of short posts that sessions and people write to each other.
// The view is redrawn whole on every project event, so everything a person is in the middle
// of (draft, channel, filters, focus, scroll) lives in `state` and is put back after a draw.

const KINDS = ['note', 'status', 'question', 'answer', 'decision', 'blocker', 'handoff'];
const KIND_CHIP = { blocker: 'danger', question: 'warn', answer: 'accent', decision: 'accent', handoff: 'info' };
const MAX_BODY = 2000;
const LIMIT = 200;

function initState(state) {
  if (state.ready) return;
  state.ready = true;
  state.channel = null; // null until the channel list is known; '' is every channel
  state.kind = '';
  state.mentions = false;
  state.task = '';
  state.draft = { body: '', kind: 'note', task: '', channel: '', replyTo: null, key: '' };
  state.sending = false;
}

const viewKey = s => [s.channel, s.kind, s.mentions, s.task].join('|');
const filtered = s => !!(s.kind || s.mentions || s.task);

async function fetchPosts(ctx, state) {
  // Without `since` the server returns the newest page, in reading order.
  const query = ctx.api.query({
    channel: state.channel, kind: state.kind, mention: state.mentions ? 'me' : '', task: state.task,
    limit: LIMIT,
  });
  const out = await ctx.api.get(ctx.api.project(ctx.project, '/board/posts' + query));
  return out.posts || [];
}

// ack moves this person's read cursor past what is about to be shown. A filtered page skips
// posts, so it never acks.
async function ack(ctx, state, channels, posts) {
  if (filtered(state) || document.hidden) return;
  await Promise.all(channels.filter(c => c.unread > 0 && (!state.channel || c.name === state.channel)).map(async c => {
    const seq = posts.reduce((max, p) => (p.channel === c.name && p.seq > max ? p.seq : max), 0);
    if (seq <= (c.cursor || 0)) return;
    try {
      await ctx.api.post(ctx.api.project(ctx.project, '/board/ack'), { channel: c.name, seq });
      if (seq >= c.last_seq) c.unread = 0;
    } catch (_) { /* the badge simply stays */ }
  }));
}

export default defineView({
  title: 'Board',
  async load(ctx, state) {
    initState(state);
    const out = await ctx.api.get(ctx.api.project(ctx.project, '/board/channels'));
    const channels = out.channels || [];
    if (state.channel === null) state.channel = channels.some(c => c.name === 'general') ? 'general' : '';
    const key = viewKey(state);
    let posts = [];
    let error = null;
    // A filter the server refuses (an unknown task ref) must not take the page, and the
    // input that fixes it, down with it.
    try { posts = await fetchPosts(ctx, state); } catch (err) { error = err; }
    if (!error) await ack(ctx, state, channels, posts);
    return { channels, posts, error, key };
  },
  draw({ channels, posts, error, key }, ctx, { refresh, state }) {
    const keep = remember(state);

    // A refresh already in flight was built for the old choice, so go round again.
    const reload = async () => {
      await refresh();
      if (state.shownKey !== viewKey(state)) await refresh();
    };
    state.shownKey = key;
    const set = patch => { Object.assign(state, patch); state.toBottom = true; reload(); };

    const root = h('div', { class: 'msgboard' },
      channelList(channels, state, set, ctx, refresh),
      h('div', { class: 'stack' },
        filterRow(state, set),
        postList(posts, error, state, ctx, refresh),
        composer(channels, state, ctx, refresh)));
    keep(root);
    return root;
  },
});

// remember notes where focus and the post list's scroll are, and returns a function that
// restores them once the new tree has replaced the old one.
function remember(state) {
  const active = document.activeElement;
  // Reply asks for the message box; otherwise focus stays where it was.
  const focusKey = state.focusBody ? 'body' : (active && active.dataset && active.dataset.focus) || '';
  const range = !state.focusBody && focusKey && typeof active.selectionStart === 'number' ? [active.selectionStart, active.selectionEnd] : null;
  const old = state.listEl;
  const atBottom = !old || !old.isConnected || state.toBottom || old.scrollHeight - old.scrollTop - old.clientHeight < 30;
  const top = old ? old.scrollTop : 0;
  state.toBottom = false;
  state.focusBody = false;
  return root => queueMicrotask(() => {
    const list = state.listEl;
    if (list) list.scrollTop = atBottom ? list.scrollHeight : top;
    const el = focusKey && root.querySelector(`[data-focus="${CSS.escape(focusKey)}"]`);
    if (!el) return;
    el.focus({ preventScroll: true });
    if (range && el.setSelectionRange) el.setSelectionRange(range[0], range[1]);
  });
}

function channelList(channels, state, set, ctx, refresh) {
  const item = (name, label, unread, topic) => h('button', {
    type: 'button', class: 'chan' + (state.channel === name ? ' active' : ''), 'aria-pressed': String(state.channel === name),
    dataset: { focus: 'chan:' + name, channel: name },
    onclick: () => set({ channel: name }),
  },
  h('span', { class: 'chan-name' }, label, unread > 0 ? h('span', { class: 'badge accent', title: unread + ' unread' }, String(unread)) : null),
  topic ? h('span', { class: 'chan-topic' }, topic) : null);

  return card({
    title: 'Channels',
    body: h('div', { class: 'chan-list' },
      item('', 'All channels', 0, ''),
      channels.map(c => item(c.name, '#' + c.name, c.unread, c.topic)),
      h('button', { type: 'button', class: 'btn sm', dataset: { focus: 'new-channel' }, onclick: () => newChannel(ctx, set) }, icon('plus'), 'New channel')),
  });
}

function newChannel(ctx, set) {
  const name = h('input', { type: 'text', placeholder: 'blockers', maxlength: 64 });
  const topic = h('input', { type: 'text', placeholder: 'What belongs here', maxlength: 200 });
  openModal({
    title: 'New channel',
    body: h('div', { class: 'form' }, h('label', { class: 'field' }, 'Name', name), h('label', { class: 'field' }, 'Topic', topic)),
    actions: [
      { label: 'Cancel' },
      { label: 'Create', kind: 'primary', onClick: async () => {
        if (!name.value.trim()) { name.focus(); return false; }
        try {
          const made = await ctx.api.post(ctx.api.project(ctx.project, '/board/channels'), { name: name.value.trim(), topic: topic.value.trim() });
          set({ channel: made.name });
        } catch (err) {
          toastError(err, 'Could not create the channel');
          return false;
        }
        return true;
      } },
    ],
  });
}

function filterRow(state, set) {
  const task = h('input', { type: 'search', placeholder: 'task ref, e.g. T-3', 'aria-label': 'Filter by task ref', value: state.task,
    dataset: { focus: 'filter-task' } });
  // Applied on Enter or on leaving the field: a half-typed ref is not a task.
  const apply = () => { const v = task.value.trim(); if (v !== state.task) set({ task: v }); };
  task.addEventListener('change', () => { if (task.isConnected) apply(); });
  task.addEventListener('keydown', ev => { if (ev.key === 'Enter') apply(); });
  // Keep what has been typed but not yet applied across a redraw.
  task.value = state.taskTyped === undefined ? state.task : state.taskTyped;
  task.addEventListener('input', () => { state.taskTyped = task.value; });

  return h('div', { class: 'toolbar' },
    h('select', { 'aria-label': 'Filter by kind', dataset: { focus: 'filter-kind' }, onchange: ev => set({ kind: ev.target.value }) },
      h('option', { value: '' }, 'all kinds'), KINDS.map(k => h('option', { value: k, selected: k === state.kind }, k))),
    h('button', { type: 'button', class: 'btn sm', 'aria-pressed': String(state.mentions), dataset: { focus: 'filter-mentions' },
      onclick: () => set({ mentions: !state.mentions }) }, state.mentions ? icon('check') : null, 'mentions me'),
    h('div', { class: 'search' }, icon('search'), task));
}

// threads groups a page into roots with their replies. A reply whose root is not on the page
// (older than it, or filtered out) stands on its own, still marked as a reply.
function threads(posts) {
  const roots = new Map();
  for (const p of posts) if (!p.thread_id) roots.set(p.id, { post: p, replies: [] });
  const out = [];
  for (const p of posts) {
    const root = p.thread_id ? roots.get(p.thread_id) : null;
    if (root) root.replies.push(p);
    else out.push(roots.get(p.id) || { post: p, replies: [] });
  }
  return out;
}

function postList(posts, error, state, ctx, refresh) {
  const list = h('div', { class: 'msg-list', tabindex: '0', dataset: { focus: 'posts' }, 'aria-label': 'Posts' });
  state.listEl = list;
  if (error) list.append(errorBox(error));
  else if (!posts.length) list.append(empty(filtered(state) ? 'Nothing matches the filter.' : 'Nothing posted here yet.'));
  else {
    for (const t of threads(posts)) {
      list.append(postEl(t.post, state, ctx, refresh, !!t.post.thread_id));
      for (const r of t.replies) list.append(postEl(r, state, ctx, refresh, true));
    }
  }
  return card({ title: state.channel ? '#' + state.channel : 'All channels', body: list });
}

function postEl(p, state, ctx, refresh, isReply) {
  const reply = () => {
    state.draft.replyTo = { id: p.thread_id || p.id, channel: p.channel, handle: p.handle || shortID(p.author) };
    state.draft.key = '';
    state.focusBody = true;
    refresh();
  };
  return h('article', { class: 'msg' + (isReply ? ' reply' : ''), dataset: { seq: p.seq } },
    h('div', { class: 'msg-head' },
      h('strong', {}, p.handle || shortID(p.author)),
      chip(p.kind, { kind: KIND_CHIP[p.kind] || '', mono: false }),
      p.task_ref ? taskLink(p.task_ref) : null,
      state.channel ? null : h('span', { class: 'muted' }, '#' + p.channel),
      h('span', { class: 'muted', title: fmtDate(p.created_at) }, relTime(p.created_at)),
      h('button', { type: 'button', class: 'btn ghost sm', dataset: { focus: 'reply:' + p.id }, onclick: reply }, 'Reply')),
    p.deleted_at ? h('div', { class: 'msg-body private' }, 'retracted') : h('div', { class: 'msg-body' }, p.body));
}

function composer(channels, state, ctx, refresh) {
  const d = state.draft;
  const touch = () => { d.key = ''; }; // an edited draft is a new post, not a retry
  const count = h('span', { class: 'hint' }, `${d.body.length}/${MAX_BODY}`);
  const body = h('textarea', { rows: 3, maxlength: MAX_BODY, value: d.body, 'aria-label': 'Message', placeholder: 'What should others know? (Ctrl+Enter posts)',
    dataset: { focus: 'body' },
    oninput: ev => { d.body = ev.target.value; touch(); count.textContent = `${d.body.length}/${MAX_BODY}`; },
    onkeydown: ev => { if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey)) { ev.preventDefault(); send(); } } });
  const button = h('button', { type: 'submit', class: 'btn primary', disabled: state.sending, dataset: { focus: 'send' } }, 'Post');
  const target = () => (d.replyTo ? d.replyTo.channel : d.channel || state.channel || 'general');

  async function send() {
    if (state.sending || !d.body.trim()) return;
    state.sending = true;
    button.disabled = true;
    d.key = d.key || 'web-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2);
    const sent = { channel: target(), body: d.body, kind: d.kind, client_key: d.key };
    if (d.task.trim()) sent.task = d.task.trim();
    if (d.replyTo) sent.thread_id = d.replyTo.id;
    try {
      const post = await ctx.api.post(ctx.api.project(ctx.project, '/board/posts'), sent);
      // Anything typed while the request was out stays for the next post.
      if (d.body === sent.body) d.body = '';
      d.replyTo = null;
      d.key = '';
      toast(`Posted to #${post.channel || sent.channel}`, { ttl: 1500 });
    } catch (err) {
      toastError(err, 'Could not post');
    } finally {
      state.sending = false;
      state.toBottom = true;
      // Twice if need be: a refresh already in flight does not contain the new post.
      await refresh();
      await refresh();
    }
  }

  return card({
    title: 'Post a message',
    body: h('form', { class: 'form compose', onsubmit: ev => { ev.preventDefault(); send(); } },
      d.replyTo ? h('div', { class: 'notice' }, `Replying to ${d.replyTo.handle} in #${d.replyTo.channel} `,
        h('button', { type: 'button', class: 'btn ghost sm', onclick: () => { d.replyTo = null; d.key = ''; refresh(); } }, 'Cancel reply')) : null,
      body,
      h('div', { class: 'toolbar' },
        h('select', { 'aria-label': 'Kind', dataset: { focus: 'kind' }, onchange: ev => { d.kind = ev.target.value; touch(); } },
          KINDS.map(k => h('option', { value: k, selected: k === d.kind }, k))),
        h('input', { type: 'text', placeholder: 'task ref (optional)', 'aria-label': 'Task ref', value: d.task, dataset: { focus: 'task' },
          oninput: ev => { d.task = ev.target.value; touch(); } }),
        d.replyTo ? null : h('select', { 'aria-label': 'Channel', dataset: { focus: 'channel' }, onchange: ev => { d.channel = ev.target.value; touch(); } },
          h('option', { value: '' }, `#${state.channel || 'general'} (current)`),
          channels.map(c => h('option', { value: c.name, selected: c.name === d.channel }, '#' + c.name))),
        h('div', { class: 'spacer' }), count, button)),
  });
}
