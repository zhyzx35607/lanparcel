(() => {
  const form = document.querySelector('#text-share-form');
  if (!form) return;

  const typeInput = document.querySelector('#text-share-type');
  const contentInput = document.querySelector('#text-share-content');
  const expiryInput = document.querySelector('#text-share-expiry');
  const customExpiryWrap = document.querySelector('#text-share-expiry-at-wrap');
  const customExpiryInput = document.querySelector('#text-share-expiry-at');
  const result = document.querySelector('#text-share-result');
  const status = document.querySelector('#text-share-status');
  const recent = document.querySelector('#recent-text-shares');
  const noteContentInput = document.querySelector('#text-body');
  const noteExpiryInput = document.querySelector('#text-note-share-expiry');
  const noteShareButton = document.querySelector('#create-note-text-share');

  function absoluteURL(value, fallback = '') {
    try { return new URL(value || fallback, location.origin).href; }
    catch (_) { return ''; }
  }

  async function requestJSON(path, options = {}) {
    const response = await fetch(path, {
      credentials: 'same-origin',
      ...options,
      headers: { ...(options.body ? { 'Content-Type': 'application/json' } : {}), ...options.headers },
    });
    if (!response.ok) {
      const body = await response.text();
      let message = body || `请求失败（HTTP ${response.status}）`;
      try {
        const payload = JSON.parse(body);
        message = payload.error || payload.message || message;
      } catch (_) { /* 服务端返回普通错误文本。 */ }
      throw new Error(message);
    }
    return response.json();
  }

  function showStatus(message, isError = false) {
    status.textContent = message;
    status.classList.toggle('is-error', isError);
    status.hidden = false;
  }

  function dateText(value) {
    if (!value) return '不限期';
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return '到期时间未知';
    return new Intl.DateTimeFormat('zh-CN', {
      year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
    }).format(date);
  }

  function kindText(kind) {
    return ({ text: '普通文本', link: '网址链接', code: '代码片段' })[kind] || '文字分享';
  }

  async function copyText(text, input, button) {
    try {
      if (navigator.clipboard?.writeText && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
      } else {
        throw new Error('无法使用剪贴板 API');
      }
      button.textContent = '已复制';
    } catch (_) {
      input.focus();
      input.select();
      if (document.execCommand('copy')) {
        button.textContent = '已复制';
      } else {
        button.textContent = '链接已选中';
        showStatus('链接已选中，请使用设备的复制操作。');
      }
    }
    window.setTimeout(() => { button.textContent = '复制链接'; }, 1800);
  }

  function renderResult(share) {
    const id = String(share.id || share.shareId || share.shareID || '');
    const url = absoluteURL(share.url || share.shareURL || share.shortURL, `/s/${encodeURIComponent(id)}`);
    const qrURL = absoluteURL(share.qrURL || share.qr_url, `/api/share/${encodeURIComponent(id)}/qr.png`);
    document.querySelector('#text-share-url').value = url;
    document.querySelector('#text-share-expires').textContent = share.expiresAt
      ? `有效至 ${dateText(share.expiresAt)}`
      : '不限期';
    const qrLink = document.querySelector('#text-share-qr-link');
    qrLink.href = qrURL;
    const qr = document.querySelector('#text-share-qr');
    qr.src = qrURL;
    qrLink.setAttribute('aria-label', '打开文字分享二维码');
    result.hidden = false;
  }

  function renderRecentShare(share) {
    const id = String(share.id || share.shareId || share.shareID || '');
    const url = absoluteURL(share.url || share.shareURL || share.shortURL, `/s/${encodeURIComponent(id)}`);
    const item = document.createElement('article');
    item.className = 'text-share-recent-item';
    const info = document.createElement('div');
    info.className = 'text-share-recent-info';
    const kind = document.createElement('span');
    kind.className = 'text-share-kind';
    kind.textContent = kindText(share.type || share.kind);
    const title = document.createElement('strong');
    title.textContent = share.name || kindText(share.type || share.kind);
    const expiry = document.createElement('small');
    expiry.textContent = share.expiresAt ? `有效至 ${dateText(share.expiresAt)}` : '不限期';
    info.append(kind, title, expiry);
    const open = document.createElement('a');
    open.className = 'button button-secondary text-share-recent-link';
    open.href = url;
    open.target = '_blank';
    open.rel = 'noreferrer';
    open.textContent = '打开分享';
    item.append(info, open);
    return item;
  }

  async function createTextShare(text, kind, shareExpiration, submit, clearInput) {
    if (!text.trim()) {
      showStatus('请输入要分享的内容。', true);
      return;
    }

    submit.disabled = true;
    try {
      const share = await requestJSON('/api/text-shares', {
        method: 'POST',
        body: JSON.stringify({ text, kind, ...shareExpiration }),
      });
      renderResult(share);
      if (clearInput) clearInput.value = '';
      showStatus('文字分享已创建，可以复制地址或扫码打开。');
      await loadRecent();
    } catch (error) {
      showStatus(`创建失败：${error.message}`, true);
    } finally {
      submit.disabled = false;
    }
  }

  async function loadRecent() {
    const refresh = document.querySelector('#refresh-text-shares');
    refresh.disabled = true;
    try {
      const payload = await requestJSON('/api/text-shares');
      const shares = Array.isArray(payload) ? payload : (payload.shares || payload.items || []);
      recent.replaceChildren(...shares.map(renderRecentShare));
      if (!shares.length) {
        const empty = document.createElement('p');
        empty.className = 'text-share-recent-empty';
        empty.textContent = '还没有文字分享。';
        recent.append(empty);
      }
    } catch (error) {
      recent.replaceChildren();
      const failed = document.createElement('p');
      failed.className = 'text-share-recent-empty is-error';
      failed.textContent = `读取最近分享失败：${error.message}`;
      recent.append(failed);
    } finally {
      refresh.disabled = false;
    }
  }

  expiryInput.addEventListener('change', () => {
    const custom = expiryInput.value === 'custom';
    customExpiryWrap.hidden = !custom;
    customExpiryInput.required = custom;
  });

  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    let shareExpiration = { shareExpiresIn: expiryInput.value };
    if (expiryInput.value === 'custom') {
      if (!customExpiryInput.value) {
        showStatus('请选择自定义失效时间。', true);
        customExpiryInput.focus();
        return;
      }
      shareExpiration = { shareExpiresAt: new Date(customExpiryInput.value).toISOString() };
    }
    await createTextShare(
      contentInput.value,
      typeInput.value,
      shareExpiration,
      form.querySelector('[type="submit"]'),
      contentInput,
    );
  });

  noteShareButton.addEventListener('click', () => {
    void createTextShare(
      noteContentInput.value,
      'text',
      { shareExpiresIn: noteExpiryInput.value },
      noteShareButton,
    );
  });

  document.querySelector('#copy-text-share-url').addEventListener('click', (event) => {
    copyText(document.querySelector('#text-share-url').value, document.querySelector('#text-share-url'), event.currentTarget);
  });
  document.querySelector('#refresh-text-shares').addEventListener('click', loadRecent);
  loadRecent();
})();
