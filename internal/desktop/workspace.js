function initWorkspace() {
  const review = byId('review'), follow = byId('follow'), drafts = byId('drafts');
  const access = byId('access'), steps = byId('steps'), install = byId('install');
  const stamp = seconds => new Date(seconds * 1000).toLocaleString();
  const names = new Map([...client.options].map(o => [o.value, o.textContent]));
  let profile, reviewID, initial = true, stopped = false, lastCheck = 0;

  async function call(action, args = {}) {
    const res = await fetch(`workspace/${action}`, {
      method: 'POST', cache: 'no-store', signal: AbortSignal.timeout(95000),
      headers: {'X-Desktop-Key': key, 'Content-Type': 'application/json'},
      body: JSON.stringify(args)
    });
    if (!res.ok) throw new Error((await res.text()).trim());
    return res.json();
  }
  function el(tag, text, cls) {
    const node = document.createElement(tag);
    if (text != null) node.textContent = text;
    if (cls) node.className = cls;
    return node;
  }
  function bind(button, run) {
    button.onclick = async () => {
      const error = el('p', '', 'workspace-error');
      error.setAttribute('role', 'alert');
      button.parentNode.querySelector('.workspace-error')?.remove();
      button.after(error);
      button.disabled = true;
      try {
        await run();
        error.remove();
      } catch (e) {
        error.textContent = e.message;
      } finally {
        button.disabled = false;
      }
    };
  }
  function button(text, run, cls) {
    const b = el('button', text, cls);
    bind(b, run);
    return b;
  }
  async function load(section, run) {
    const error = section.querySelector('.load-error') || el('p', '', 'workspace-error load-error');
    error.setAttribute('role', 'alert');
    error.remove();
    try {
      await run();
    } catch (e) {
      error.textContent = e.message;
      section.querySelector('summary').after(error);
    }
  }

  // A search changes the visible page, never the saved selection.
  async function picker(host, selected, save, single = false) {
    const choices = new Set(selected), known = new Map();
    const search = el('input'), list = el('div', null, 'choices'), actions = el('div', null, 'actions');
    const chosen = el('p');
    search.type = 'search';
    search.placeholder = 'Search chats by name or number';
    search.setAttribute('aria-label', search.placeholder);
    let page = 0, revision = 0;
    const back = button('Back', () => show(page - 1));
    const more = button('Next', () => show(page + 1));
    const apply = button('', () => save([...choices]), 'primary');
    function count() {
      apply.textContent = `Save ${choices.size} ${choices.size === 1 ? 'chat' : 'chats'}`;
      apply.disabled = !choices.size;
      chosen.textContent = choices.size ? `Selected: ${[...choices].map(id => known.get(id) || id).join(', ')}` : 'No chats selected.';
    }
    async function show(n) {
      const seq = ++revision;
      const rows = await call('chats', {page: n, query: search.value});
      if (seq !== revision || !host.contains(list)) return;
      page = n;
      list.replaceChildren();
      for (const chat of rows) {
        known.set(chat.jid, chat.name);
        if (single) {
          const btn = button(chat.name, () => save(chat), 'link');
          btn.append(el('small', chat.jid));
          const line = el('div');
          line.append(btn);
          list.append(line);
          continue;
        }
        const label = el('label'), name = el('span', chat.name), check = el('input');
        name.append(el('small', chat.jid));
        check.type = 'checkbox';
        check.checked = choices.has(chat.jid);
        check.onchange = () => {
          if (check.checked) choices.add(chat.jid); else choices.delete(chat.jid);
          count();
        };
        label.append(name, check);
        list.append(label);
      }
      if (!single) count();
      if (!rows.length) list.append(el('p', 'No chats here. Try another search or wait for sync.'));
      list.scrollTop = 0;
      back.hidden = !page;
      more.hidden = rows.length < 50;
    }
    actions.append(back, more);
    if (!single) {
      actions.append(button('Clear selection', () => {
        choices.clear();
        list.querySelectorAll('input').forEach(box => box.checked = false);
        if (host.id === 'clientPicker') access.onchange();
        count();
      }), apply);
      count();
    }
    let wait;
    search.oninput = () => {
      clearTimeout(wait);
      wait = setTimeout(() => load(host.closest('details'), () => show(0)), 220);
    };
    host.replaceChildren(search, list, chosen, actions);
    host.hidden = false;
    await show(0);
  }

  function reminderForm(item) {
    const form = el('div', null, 'source');
    const when = el('input'), note = el('input');
    when.type = 'datetime-local';
    const next = new Date(Date.now() + 3600000);
    when.value = new Date(next.getTime() - next.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
    note.type = 'text';
    note.maxLength = 240;
    const label = el('label', 'Remind me at'), description = el('label', 'Private note (optional)');
    label.append(when);
    description.append(note);
    const ref = {chat_jid: item.chat_jid, message_id: item.message_id};
    const actions = el('div', null, 'actions');
    actions.append(button('Set reminder', async () => {
      const due = Math.floor(when.valueAsNumber ? new Date(when.value).getTime() / 1000 : 0);
      if (due <= Date.now() / 1000) throw new Error('Choose a time in the future.');
      await call('remind', {...ref, due, note: note.value});
      form.replaceChildren(el('p', `Reminder set for ${stamp(due)}.`));
      if (follow.open) await load(follow, showFollowUps);
    }, 'primary'));
    form.append(label, description, actions);
    return form;
  }
  function message(item, allowReminder = true) {
    const box = el('article');
    if (item.suggestion) box.append(el('div', item.suggestion, 'signal'));
    box.append(el('small', `${item.is_from_me ? 'You' : item.sender} · ${new Date(item.timestamp).toLocaleString()}${item.edited ? ' · Edited' : ''}`));
    box.append(el('div', item.content || `[${item.kind}]`, 'message'));
    const source = el('div', null, 'source');
    source.hidden = true;
    const open = button('View source', async () => {
      if (!source.hidden) {
        source.hidden = true;
        open.textContent = 'View source';
        return;
      }
      const full = await call('source', {chat_jid: item.chat_jid, message_id: item.message_id});
      source.replaceChildren(el('strong', full.chat_name), el('small', `${full.chat_jid} · ${full.message_id}`),
        el('div', full.content || `[${full.kind}]`, 'message'));
      if (allowReminder) source.append(reminderForm(full));
      source.hidden = false;
      open.textContent = 'Close source';
    }, 'link');
    box.append(open, source);
    return box;
  }

  async function showReview() {
    const chats = await call('selection');
    byId('caughtUp').hidden = true;
    byId('updates').replaceChildren();
    byId('reviewInfo').textContent = chats.length ? 'Looking for updates…' : 'Choose the chats you want to review.';
    if (!chats.length) return chooseReview(chats);
    const data = await call('review');
    reviewID = data.id;
    const groups = data.review.conversations;
    const signals = groups.flatMap(group => group.items).filter(item => item.suggestion).length;
    byId('reviewInfo').textContent = groups.length
      ? `${groups.length} ${groups.length === 1 ? 'chat' : 'chats'} · ${signals} flagged for review.${data.review.more ? ' More updates follow this page.' : ''}`
      : 'No new messages in the selected chats.';
    groups.sort((a,b) => Number(b.items.some(m => m.suggestion)) - Number(a.items.some(m => m.suggestion)));
    for (const group of groups) {
      const heading = el('h2', group.name);
      byId('updates').append(heading);
      for (const item of group.items) byId('updates').append(message(item));
    }
    byId('caughtUp').hidden = !groups.length;
  }
  function chooseReview(chats) {
    return picker(byId('reviewPicker'), chats, async selection => {
      await call('select', {chats: selection});
      byId('reviewPicker').hidden = true;
      await showReview();
    });
  }
  bind(byId('pickReview'), async () => chooseReview(await call('selection')));
  bind(byId('refreshReview'), showReview);
  bind(byId('caughtUp'), async () => {
    await call('caught-up', {id: reviewID});
    await showReview();
  });
  async function showFollowUps() {
    const list = byId('reminders'), rows = await call('follow-ups');
    list.replaceChildren();
    if (!rows.length) list.append(el('p', 'No reminders yet.'));
    for (const f of rows) {
      const box = el('article'), actions = el('div', null, 'actions');
      box.append(el('strong', `${f.due <= Date.now() / 1000 ? 'Due · ' : ''}${stamp(f.due)}`));
      if (f.note) box.append(el('div', f.note, 'message'));
      if (f.unavailable) box.append(el('p', 'Original message unavailable.'));
      else {
        box.append(el('h2', f.original.chat_name), message(f.original, false));
        if (f.updates.length) {
          const updates = el('details');
          updates.append(el('summary', 'Replies and recent changes'));
          updates.open = true;
          for (const item of f.updates) updates.append(message(item, false));
          box.append(updates);
        }
        for (const [label, seconds] of [['Snooze 1 hour', 3600], ['Snooze 1 day', 86400]]) {
          actions.append(button(label, async () => {
            await call('snooze', {id: f.id, due: Math.max(f.due, Math.floor(Date.now()/1000)) + seconds});
            await showFollowUps();
          }));
        }
      }
      actions.append(button('Done', async () => {
        await call('done', {id: f.id});
        await showFollowUps();
      }));
      box.append(actions);
      list.append(box);
    }
  }
  bind(byId('refreshFollow'), showFollowUps);
  bind(byId('findSource'), () => picker(byId('sourcePicker'), [], async chat => {
    byId('sourcePicker').hidden = true;
    const host = byId('sourceMessages'), query = el('input'), rows = el('div');
    query.type = 'search';
    query.placeholder = 'Find a message in this chat';
    query.setAttribute('aria-label', query.placeholder);
    async function find(page) {
      const hits = await call('messages', {chat_jid: chat.jid, query: query.value, page});
      rows.replaceChildren();
      for (const m of hits) {
        if (m.kind !== 'view_once' && m.kind !== 'deleted') rows.append(message({...m, message_id: m.id, sender: m.sender_name}));
      }
      if (!rows.childElementCount) rows.append(el('p', 'No available messages.'));
      if (hits.length === 20) rows.append(button('Older messages', () => find(page + 1)));
    }
    host.replaceChildren(el('h2', chat.name), query, button('Search', () => find(0)), button('Close', () => host.replaceChildren()), rows);
    await find(0);
  }, true));

  async function showDrafts() {
    const host = byId('outgoing'), rows = await call('drafts');
    host.replaceChildren();
    if (!rows.length) host.append(el('p', 'No drafts to review.'));
    for (const d of rows) {
      const box = el('article'), actions = el('div', null, 'actions');
      box.append(el('small', `${names.get(d.client)} · ${stamp(d.created)} · ${d.state}`),
        el('h2', `To: ${d.name}`), el('small', d.chat_jid), el('div', d.message, 'message'));
      if (d.media_path) box.append(el('strong', d.media_path), el('small', `${size(d.bytes)} · SHA-256 ${d.sha256}`));
      if (d.result) box.append(el('p', d.result));
      const changes = el('div');
      let check;
      function renderChanges(rows) {
        for (const item of rows.slice(0, 10)) changes.append(message(item, false));
        if (rows.length > 10 && d.state === 'pending') {
          check.disabled = true;
          const more = button('Review earlier changes', async () => {
            const earlier = await call('draft-updates', {id: d.id, sequence: rows[9].sequence});
            more.remove();
            renderChanges(earlier);
          });
          changes.append(more);
        } else if (check) check.disabled = false;
      }
      if (d.since !== d.current) {
        box.append(el('strong', 'This chat changed after drafting. Review the latest updates before sending.'));
        box.append(changes);
      }
      if (d.state === 'pending') {
        const approve = button('Approve and send', async () => {
          approve.hidden = true;
          try {
            const result = await call('approve', {id: d.id, sequence: d.current});
            byId('decision').textContent = result.warning || `WhatsApp accepted the message to ${d.name}.`;
          } catch (e) {
            byId('decision').textContent = `${e.message} Refresh to check the latest state.`;
          }
          await load(drafts, showDrafts);
        }, 'primary');
        if (d.since !== d.current) {
          const label = el('label', 'I reviewed the changes');
          check = el('input');
          check.type = 'checkbox';
          approve.disabled = true;
          check.onchange = () => approve.disabled = !check.checked;
          label.append(check);
          box.append(label);
        }
        actions.append(approve);
      }
      if (d.since !== d.current) renderChanges(d.updates || []);
      if (d.message) actions.append(button('Copy text', () => navigator.clipboard.writeText(d.message)));
      if (d.state !== 'sending') actions.append(button(d.state === 'pending' ? 'Reject' : 'Dismiss', async () => {
        await call('dismiss', {id: d.id});
        await showDrafts();
      }));
      box.append(actions);
      host.append(box);
    }
  }
  bind(byId('refreshDrafts'), showDrafts);

  function accessInfo() {
    byId('accessInfo').textContent = {
      read: 'The client can read the selected chats. It cannot queue or send messages.',
      draft: 'The client can read these chats and leave private drafts. You can copy them, but not send them here.',
      approve: 'The client can read these chats and request a send. You must approve each message in Review drafts.'
    }[access.value];
  }
  function usage(p) {
    const node = byId('usage');
    const status = !p ? 'No access saved.' : [
      p.connected ? 'Connected' : p.lastContact ? `Last connected ${stamp(p.lastContact)}` : 'Not connected yet',
      p.lastUse ? `Last used ${stamp(p.lastUse)}` : 'No tool calls yet',
      `${p.chats.length} ${p.chats.length === 1 ? 'chat' : 'chats'} saved`
    ].join(' · ');
    if (node.textContent !== status) node.textContent = status;
  }
  async function showSetup() {
    const id = client.value;
    profile = null;
    steps.hidden = byId('revoke').hidden = true;
    byId('clientPicker').replaceChildren();
    config.textContent = '';
    setupNotice.textContent = '';
    const profiles = await call('profiles');
    if (id !== client.value) return;
    profile = profiles.find(p => p.client === id);
    access.value = profile?.mode || 'read';
    accessInfo();
    usage(profile);
    byId('revoke').hidden = !profile;
    const saved = profile;
    await picker(byId('clientPicker'), profile?.chats || [], async chats => {
      if (id !== client.value) return;
      const next = await call('access', {client: id, mode: access.value, chats});
      if (client.value !== id) return;
      profile = next;
      usage(profile);
      byId('revoke').hidden = false;
      setupNotice.textContent = next.lastContact
        ? 'Access saved. Restart the client. Changes cancel pending drafts for this client.'
        : 'Access saved. Add the configuration below, then reopen your client.';
      const snippet = await call('snippet', {id: next.id});
      if (client.value === id && next === profile) renderSetup(snippet);
    });
    if (saved && profile === saved) {
      const snippet = await call('snippet', {id: saved.id});
      if (client.value === id && profile === saved) renderSetup(snippet);
    }
  }
  access.onchange = () => {accessInfo(); steps.hidden = true; setupNotice.textContent = 'Save the selection to apply changes.';};
  byId('clientPicker').addEventListener('change', event => {
    if (event.target.type === 'checkbox') access.onchange();
  });
  bind(install, async () => {
    const p = profile;
    if (!p) return;
    await call('install', {id: p.id});
    if (profile === p) {
      install.hidden = true;
      setupNotice.textContent = 'Settings saved. Reopen the client and try the status prompt below.';
    }
  });
  bind(byId('revoke'), async () => {
    if (!profile) return;
    await call('revoke', {id: profile.id});
    await showSetup();
    setupNotice.textContent = 'Access revoked. Remove the whatsapp entry from the client settings.';
  });
  client.onchange = () => load(setup, showSetup);
  for (const [section, run] of [[review, showReview], [follow, showFollowUps], [drafts, showDrafts], [setup, showSetup]]) {
    section.ontoggle = () => {if (section.open) load(section, run);};
  }
  return {
    stop() {
      stopped = true;
      for (const id of ['updates','outgoing','sourceMessages','reminders','clientPicker','sourcePicker','reviewPicker','config']) byId(id).replaceChildren();
    },
    update(s) {
      if (stopped) return;
      byId('due').textContent = s.due ? `${s.due} due` : '';
      byId('pendingCount').textContent = s.drafts ? `${s.drafts} waiting` : '';
      access.querySelector('[value="approve"]').disabled = s.readOnly;
      if (initial && ['review','follow','drafts'].includes(trayView)) byId(trayView).open = true;
      initial = false;
      if (setup.open && profile && Date.now() - lastCheck > 5000) {
        lastCheck = Date.now();
        const current = profile;
        load(setup, async () => {
          const profiles = await call('profiles');
          if (current !== profile) return;
          const latest = profiles.find(p => p.id === current.id);
          if (latest?.version !== current.version) await showSetup();
          else usage(latest);
        });
      }
    }
  };
}
