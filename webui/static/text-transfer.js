(() => {
  const form = document.querySelector('#text-note-form');
  if (!form) return;

  const deviceInput = document.querySelector('#text-device');
  const textInput = document.querySelector('#text-body');
  const list = document.querySelector('#text-note-list');
  const empty = document.querySelector('#text-note-empty');
  const status = document.querySelector('#text-note-status');
  const token = new URLSearchParams(location.search).get('token');
  const deviceStorageKey = 'lanparcel-text-device';
  try {
    const savedDevice = localStorage.getItem(deviceStorageKey);
    if (savedDevice) deviceInput.value = savedDevice;
  } catch (_) { /* 浏览器禁用本地存储时仍可手动填写。 */ }

  function apiURL(path) {
    if (!token) return path;
    const url = new URL(path, location.origin);
    url.searchParams.set('token', token);
    return `${url.pathname}${url.search}`;
  }

  async function requestJSON(path, options = {}) {
    const response = await fetch(apiURL(path), {
      credentials: 'same-origin',
      ...options,
      headers: { ...(options.body ? { 'Content-Type': 'application/json' } : {}), ...options.headers },
    });
    if (!response.ok) {
      const body = await response.text();
      let message = body || `请求失败（HTTP ${response.status}）`;
      try { message = JSON.parse(body).error || JSON.parse(body).message || message; } catch (_) { /* 服务器返回了普通文本。 */ }
      throw new Error(message);
    }
    if (response.status === 204) return null;
    return response.json();
  }

  function showStatus(message, isError = false) {
    status.textContent = message;
    status.classList.toggle('is-error', isError);
    status.hidden = false;
  }

  function formatDate(value) {
    if (!value) return '时间未知';
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return String(value);
    return new Intl.DateTimeFormat('zh-CN', {
      year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit',
    }).format(date);
  }

  function normalizeNote(note) {
    return {
      id: String(note.id ?? note.ID ?? ''),
      text: String(note.text ?? note.content ?? note.body ?? ''),
      device: String(note.device ?? note.deviceName ?? note.device_name ?? '未知设备'),
      createdAt: note.createdAt ?? note.created_at ?? note.time ?? '',
    };
  }

  function makeButton(label, className, onClick) {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = className;
    button.textContent = label;
    button.addEventListener('click', onClick);
    return button;
  }

  function selectForManualCopy(textarea, noteStatus) {
    textarea.hidden = false;
    textarea.value = textarea.dataset.text || '';
    textarea.focus();
    textarea.setSelectionRange(0, textarea.value.length);
    noteStatus.textContent = '文本已选中，请使用设备的复制操作。';
  }

  function renderNote(rawNote) {
    const note = normalizeNote(rawNote);
    const card = document.createElement('article');
    card.className = 'text-note-card';

    const header = document.createElement('div');
    header.className = 'text-note-meta';
    const source = document.createElement('strong');
    source.textContent = note.device;
    const time = document.createElement('time');
    time.textContent = formatDate(note.createdAt);
    if (note.createdAt) time.dateTime = note.createdAt;
    header.append(source, time);

    const content = document.createElement('pre');
    content.className = 'text-note-content';
    content.textContent = note.text;
    const isLong = note.text.length > 360 || note.text.split('\n').length > 9;
    if (isLong) content.classList.add('is-collapsed');

    const noteStatus = document.createElement('span');
    noteStatus.className = 'text-note-card-status';
    noteStatus.setAttribute('role', 'status');

    const selection = document.createElement('textarea');
    selection.className = 'text-note-selection';
    selection.readOnly = true;
    selection.hidden = true;
    selection.setAttribute('aria-label', '可手动选择并复制的便签文本');
    selection.dataset.text = note.text;

    const actions = document.createElement('div');
    actions.className = 'text-note-actions';
    actions.append(makeButton('复制', 'text-note-action text-note-copy', async () => {
      if (navigator.clipboard && window.isSecureContext) {
        try {
          await navigator.clipboard.writeText(note.text);
          noteStatus.textContent = '已复制';
          selection.hidden = true;
          return;
        } catch (_) {
          // 复制权限不可用时，直接选中文本供用户手动复制。
        }
      }
      selectForManualCopy(selection, noteStatus);
    }));

    if (isLong) {
      actions.append(makeButton('展开', 'text-note-action', (event) => {
        const expanded = content.classList.toggle('is-expanded');
        content.classList.toggle('is-collapsed', !expanded);
        event.currentTarget.textContent = expanded ? '收起' : '展开';
      }));
    }

    actions.append(makeButton('删除', 'text-note-action text-note-delete', async () => {
      if (!note.id) {
        showStatus('这条便签缺少编号，暂时无法删除。', true);
        return;
      }
      try {
        await requestJSON(`/api/text-notes/${encodeURIComponent(note.id)}`, { method: 'DELETE' });
        await loadNotes();
        showStatus('便签已删除。');
      } catch (error) {
        showStatus(`删除失败：${error.message}`, true);
      }
    }));

    card.append(header, content, noteStatus, selection, actions);
    return card;
  }

  async function loadNotes() {
    const refresh = document.querySelector('#text-note-refresh');
    refresh.disabled = true;
    try {
      const result = await requestJSON('/api/text-notes');
      const notes = Array.isArray(result) ? result : (result.notes || result.items || []);
      list.replaceChildren(...notes.map(renderNote));
      empty.hidden = notes.length > 0;
    } catch (error) {
      showStatus(`读取便签失败：${error.message}`, true);
    } finally {
      refresh.disabled = false;
    }
  }

  deviceInput.addEventListener('change', () => {
    const device = deviceInput.value.trim();
    try {
      if (device) localStorage.setItem(deviceStorageKey, device);
      else localStorage.removeItem(deviceStorageKey);
    } catch (_) { /* 本地存储不可用时不影响发送。 */ }
  });

  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const text = textInput.value;
    const device = deviceInput.value.trim() || '未命名设备';
    if (!text.trim()) {
      showStatus('请输入要发送的文字。', true);
      textInput.focus();
      return;
    }
    const submit = form.querySelector('[type="submit"]');
    submit.disabled = true;
    try {
      await requestJSON('/api/text-notes', {
        method: 'POST',
        body: JSON.stringify({ text, device }),
      });
      textInput.value = '';
      try { localStorage.setItem(deviceStorageKey, device); } catch (_) { /* 本地存储不可用时不影响发送。 */ }
      showStatus('便签已发送。');
      await loadNotes();
    } catch (error) {
      showStatus(`发送失败：${error.message}`, true);
    } finally {
      submit.disabled = false;
    }
  });

  document.querySelector('#text-note-refresh').addEventListener('click', loadNotes);
  loadNotes();
})();
