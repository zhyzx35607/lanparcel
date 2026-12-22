(() => {
  const $ = (selector) => document.querySelector(selector);
  const token = new URLSearchParams(location.search).get('token');
  let currentPath = cleanPath(new URLSearchParams(location.search).get('path') || '');
  let entries = [];
  let searchTimer;
  let requestsLoading = false;
  let requestPickerPath = '';
  let requestPickerReturnFocus = null;
  const selected = new Map();
  const uploadJobs = new Map();
  const shareResults = new Map();
  let recentTransfers = [];
  let folderFiles = [];
  let folderDestination = '';
  let folderResults = [];
  let folderShare = null;
  let folderProgress = 0;
  let folderUploading = false;
  let archiveDownloading = false;
  let receiveAddressURL = '';

  function apiURL(path, params = {}) {
    const query = new URLSearchParams(params);
    if (token) query.set('token', token);
    return `${path}${query.size ? `?${query}` : ''}`;
  }

  async function readError(response) {
    const body = await response.text();
    if (!body) return `请求失败（HTTP ${response.status}）`;
    try {
      const parsed = JSON.parse(body);
      return parsed.error || parsed.message || body;
    } catch (_) { return body; }
  }

  async function requestJSON(url, options) {
    const response = await fetch(url, { credentials: 'same-origin', ...options });
    if (!response.ok) throw new Error(await readError(response));
    return response.json();
  }

  async function loadReceiveAddress() {
    const content = $('#receive-address-content');
    const status = $('#receive-address-status');
    const qr = $('#receive-address-qr');
    content.hidden = true;
    qr.hidden = true;
    status.hidden = false;
    status.classList.remove('is-error');
    status.textContent = '正在获取接收地址…';

    try {
      const data = await requestJSON(apiURL('/api/receive-address'));
      if (typeof data?.url !== 'string' || !data.url.trim() || typeof data?.qrURL !== 'string' || !data.qrURL.trim()) {
        throw new Error('接收地址数据无效');
      }

      receiveAddressURL = new URL(data.url, location.origin).href;
      $('#receive-address-url').value = receiveAddressURL;
      qr.src = new URL(data.qrURL, location.origin).href;
      content.hidden = false;
      qr.hidden = false;
      status.hidden = true;
    } catch (_) {
      receiveAddressURL = '';
      status.textContent = '接收地址暂不可用，请稍后刷新页面重试。';
      status.classList.add('is-error');
    }
  }

  function normalizeEntry(item) {
    return {
      name: item.name || item.Name || '',
      path: item.path || item.Path || item.name || item.Name || '',
      isDir: Boolean(item.isDir ?? item.is_dir ?? item.directory),
      size: Number(item.size ?? item.Size ?? 0),
      modTime: item.modTime || item.mod_time || item.modified || item.ModTime || '',
      expiresAt: item.expiresAt || item.expires_at || '',
      shareId: item.shareId || item.share_id || '',
      shareURL: item.shareURL || item.shareUrl || item.share_url || '',
      shortURL: item.shortURL || item.shortUrl || item.short_url || '',
      qrURL: item.qrURL || item.qrUrl || item.qr_url || '',
    };
  }

  function shareURL(value) {
    const raw = value.url || value.shareURL || value.shareUrl || value.share_url || value.shortURL || value.shortUrl || value.short_url;
    return raw ? new URL(raw, location.origin).href : '';
  }

  function shareQRCodeURL(value) {
    const raw = value.qrURL || value.qrUrl || value.qr_url;
    return raw ? new URL(raw, location.origin).href : '';
  }

  async function copyShareAddress(value, field) {
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(value);
        return 'copied';
      }
    } catch (_) {}

    let fallback;
    try {
      fallback = document.createElement('textarea');
      fallback.value = value;
      fallback.readOnly = true;
      fallback.className = 'share-copy-fallback';
      document.body.append(fallback);
      fallback.focus();
      fallback.select();
      if (document.execCommand('copy')) return 'copied';
    } catch (_) {
    } finally {
      fallback?.remove();
    }

    try {
      field.focus();
      field.select();
      return 'selected';
    } catch (_) {
      return 'failed';
    }
  }

  function setShareCopyStatus(status, button, message) {
    const originalLabel = button.dataset.originalLabel || button.textContent;
    button.dataset.originalLabel = originalLabel;
    const messages = {
      copied: '已复制到剪贴板。',
      selected: '链接已选中，请使用设备的复制操作。',
      failed: '复制失败，请手动复制上方链接。',
    };
    const labels = { copied: '已复制', selected: '链接已选中', failed: '复制失败' };
    message.textContent = messages[status];
    message.classList.toggle('is-error', status === 'failed');
    button.textContent = labels[status];
    window.clearTimeout(Number(button.dataset.copyStatusTimer));
    button.dataset.copyStatusTimer = window.setTimeout(() => {
      button.textContent = originalLabel;
      message.textContent = '';
      message.classList.remove('is-error');
    }, 2400);
  }

  function readShareExpiry(prefix) {
    return { shareExpiresIn: $(`#${prefix}-share-expiry`).value };
  }

  function readSharePassword() {
    return $('#share-password').value;
  }

  function appendShareDetails(container, value, expiresAt = '') {
    const url = shareURL(value);
    const qr = shareQRCodeURL(value);
    if (!url) return false;

    const panel = document.createElement('div');
    panel.className = 'share-result-card';
    let preview;
    if (qr) {
      preview = document.createElement('img');
      preview.className = 'share-qr-preview';
      preview.alt = '文件下载页面二维码';
      preview.loading = 'lazy';
    }

    const details = document.createElement('div');
    details.className = 'share-result-details';
    const hint = document.createElement('span');
    hint.className = 'share-mobile-hint';
    hint.textContent = '手机扫码即可打开文件下载页面';
    const linkRow = document.createElement('div');
    linkRow.className = 'share-link-row';
    const field = document.createElement('input');
    field.className = 'share-link-input';
    field.type = 'url';
    field.readOnly = true;
    field.value = url;
    field.setAttribute('aria-label', '文件接收地址');
    const link = document.createElement('a');
    link.className = 'share-short-link';
    link.href = url;
    link.textContent = value.shortURL || value.shortUrl || value.short_url || url;
    link.target = '_blank';
    link.rel = 'noreferrer';
    const actions = document.createElement('div');
    actions.className = 'share-result-actions';
    const copy = document.createElement('button');
    copy.type = 'button';
    copy.className = 'text-button share-copy';
    copy.textContent = '复制接收地址';
    const copyStatus = document.createElement('small');
    copyStatus.className = 'share-copy-status';
    copyStatus.setAttribute('role', 'status');
    copyStatus.setAttribute('aria-live', 'polite');
    copy.addEventListener('click', async () => {
      const status = await copyShareAddress(url, field);
      setShareCopyStatus(status, copy, copyStatus);
    });
    const open = document.createElement('a');
    open.className = 'text-button share-open-link';
    open.href = url;
    open.target = '_blank';
    open.rel = 'noreferrer';
    open.textContent = '打开文件下载页面';
    actions.append(copy, open);
    if (qr) {
      const download = document.createElement('a');
      download.className = 'text-button share-qr-download';
      download.href = qr;
      download.download = 'lanparcel-分享二维码.png';
      download.textContent = '下载二维码';
      actions.append(download);
    }
    linkRow.append(field);
    details.append(hint, linkRow, link, actions, copyStatus);
    let qrStatus;
    if (qr) {
      const download = actions.querySelector('.share-qr-download');
      preview.addEventListener('error', () => {
        preview.hidden = true;
        download.hidden = true;
        qrStatus.textContent = '二维码加载失败，请使用上方接收地址复制或打开文件下载页面。';
        qrStatus.hidden = false;
      });
      qrStatus = document.createElement('small');
      qrStatus.className = 'share-qr-status';
      qrStatus.setAttribute('role', 'status');
      qrStatus.setAttribute('aria-live', 'polite');
      qrStatus.hidden = true;
      preview.src = qr;
    } else {
      qrStatus = document.createElement('small');
      qrStatus.className = 'share-qr-status';
      qrStatus.setAttribute('role', 'status');
      qrStatus.setAttribute('aria-live', 'polite');
      qrStatus.textContent = '二维码暂不可用，请使用上方接收地址复制或打开文件下载页面。';
    }
    details.append(qrStatus);
    if (expiresAt || value.expiresAt || value.expires_at) {
      const expiry = document.createElement('small');
      expiry.className = 'share-result-expiration';
      expiry.dataset.expiresAt = expiresAt || value.expiresAt || value.expires_at;
      expiry.textContent = expirationText(expiry.dataset.expiresAt);
      details.append(expiry);
    } else {
      const unlimited = document.createElement('small');
      unlimited.className = 'share-result-expiration';
      unlimited.textContent = '有效期：不限期';
      details.append(unlimited);
    }
    if (preview) panel.append(preview);
    panel.append(details);
    container.append(panel);
    return true;
  }

  function formatSize(bytes) {
    if (!Number.isFinite(Number(bytes)) || Number(bytes) < 0) return '—';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let value = Number(bytes);
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1; }
    return `${unit ? value.toFixed(value >= 10 ? 1 : 2) : value} ${units[unit]}`;
  }

  function formatDate(value) {
    if (!value) return '—';
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? value : new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }).format(date);
  }

  function formatRemaining(value) {
    const remaining = new Date(value).getTime() - Date.now();
    if (!Number.isFinite(remaining) || remaining <= 0) return '已到期';
    const minutes = Math.ceil(remaining / 60000);
    if (minutes < 60) return `剩余 ${minutes} 分钟`;
    const hours = Math.floor(minutes / 60);
    if (hours < 24) return `剩余 ${hours} 小时`;
    const days = Math.floor(hours / 24);
    const extraHours = hours % 24;
    return `剩余 ${days} 天${extraHours ? ` ${extraHours} 小时` : ''}`;
  }

  function expirationText(value) {
    return `到期 ${formatDate(value)} · ${formatRemaining(value)}`;
  }

  function normalizeRecentTransfer(item) {
    return {
      id: item.id,
      name: item.name,
      size: item.size,
      isDir: item.isDir,
      sharedAt: item.sharedAt,
      exists: item.exists,
    };
  }

  function renderRecentTransfers() {
    const list = $('#recent-transfer-list');
    const empty = $('#recent-transfers-empty');
    const clear = $('#clear-recent-transfers');
    list.replaceChildren();
    empty.hidden = recentTransfers.length !== 0;
    clear.disabled = recentTransfers.length === 0;

    for (const item of recentTransfers) {
      const card = document.createElement('article');
      card.className = 'recent-transfer-card';
      card.dataset.recentId = item.id;

      const info = document.createElement('div');
      info.className = 'recent-transfer-info';
      const name = document.createElement('strong');
      name.className = 'recent-transfer-name';
      name.textContent = item.name;
      name.title = item.name;
      const meta = document.createElement('small');
      meta.className = 'recent-transfer-meta';
      meta.textContent = `${item.isDir ? '文件夹' : '文件'} · ${formatSize(item.size)} · 上次分享 ${formatDate(item.sharedAt)}`;
      const status = document.createElement('span');
      status.className = `recent-transfer-status ${item.exists ? 'is-available' : 'is-missing'}`;
      status.setAttribute('role', 'status');
      status.textContent = item.exists ? '源文件仍存在，可以再次分享' : '源文件已移动或删除，无法再次分享';
      info.append(name, meta, status);

      const actions = document.createElement('div');
      actions.className = 'recent-transfer-actions';
      const share = document.createElement('button');
      share.type = 'button';
      share.className = 'button button-primary recent-transfer-share';
      share.dataset.recentId = item.id;
      share.dataset.recentAction = 'share';
      share.textContent = '再次分享';
      share.setAttribute('aria-label', `再次分享 ${item.name}`);
      share.disabled = !item.exists;
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'text-button recent-transfer-delete';
      remove.dataset.recentId = item.id;
      remove.dataset.recentAction = 'delete';
      remove.textContent = '删除记录';
      remove.setAttribute('aria-label', `删除 ${item.name} 的记录`);
      actions.append(share, remove);
      card.append(info, actions);
      list.append(card);
    }
  }

  async function loadRecentTransfers() {
    const error = $('#recent-transfers-error');
    try {
      const response = await requestJSON(apiURL('/api/recent-transfers'));
      recentTransfers = response.items.map(normalizeRecentTransfer);
      renderRecentTransfers();
      error.hidden = true;
    } catch (failure) {
      error.textContent = `读取最近分享记录失败：${failure.message}`;
      error.hidden = false;
    }
  }

  async function deleteRecentTransfer(id) {
    await requestJSON(apiURL(`/api/recent-transfers/${encodeURIComponent(id)}`), { method: 'DELETE' });
    await loadRecentTransfers();
  }

  async function createRecentTransferShare(item, password) {
    const body = readShareExpiry('manual');
    if (password) body.password = password;
    const response = await requestJSON(apiURL(`/api/recent-transfers/${encodeURIComponent(item.id)}/share`), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    const share = addShareResult(`recent-${item.id}-${Date.now()}`, response, item.name);
    if (!share.url) throw new Error('服务器未返回分享短链接');
    $('#share-error').hidden = true;
    await loadRecentTransfers();
    return share;
  }

  async function clearRecentTransfers() {
    const button = $('#clear-recent-transfers');
    button.disabled = true;
    try {
      await requestJSON(apiURL('/api/recent-transfers'), { method: 'DELETE' });
      await loadRecentTransfers();
    } catch (failure) {
      const error = $('#recent-transfers-error');
      error.textContent = `清空最近分享记录失败：${failure.message}`;
      error.hidden = false;
      button.disabled = false;
    }
  }

  function normalizeShare(share = {}, fallbackName = '分享文件') {
    const id = share.id || share.shareId || share.share_id || '';
    const url = share.url || share.shareURL || share.shareUrl || share.share_url || (id ? `/s/${encodeURIComponent(id)}` : '');
    const qrURL = share.qrURL || share.qrUrl || share.qr_url || (id ? `/s/${encodeURIComponent(id)}/qr.png` : '');
    return {
      id,
      name: share.name || fallbackName,
      url: url ? new URL(url, location.origin).href : '',
      qrURL: qrURL ? new URL(qrURL, location.origin).href : '',
      createdAt: share.createdAt || share.created_at || share.CreatedAt || '',
      expiresAt: share.shareExpiresAt || share.share_expires_at || share.expiresAt || share.expires_at || '',
      closed: Boolean(share.closed || share.Closed),
      ownerToken: share.ownerToken || share.owner_token || '',
      itemCount: Number(share.itemCount ?? share.item_count ?? share.files?.length ?? 1),
    };
  }

  function shareManagementStatus(share) {
    if (share.closed) return '已提前结束，访问者无法再下载。';
    if (share.expiresAt && new Date(share.expiresAt).getTime() <= Date.now()) return '分享链接已失效。';
    return '分享链接可正常访问。';
  }

  function shareIsAvailable(share) {
    return !share.closed && (!share.expiresAt || new Date(share.expiresAt).getTime() > Date.now());
  }

  function renderShareResults() {
    const section = $('#share-results');
    const list = $('#share-result-list');
    list.replaceChildren();
    for (const [key, share] of shareResults) {
      if (!share?.url) continue;
      const card = document.createElement('article');
      card.className = 'share-result-card';
      card.dataset.shareKey = key;

      const details = document.createElement('div');
      details.className = 'share-result-details';
      const title = document.createElement('strong');
      title.className = 'share-result-title';
      title.textContent = share.name;
      const mobileHint = document.createElement('span');
      mobileHint.className = 'share-mobile-hint';
      mobileHint.textContent = '用手机扫码即可打开文件下载页面';
      const expiry = document.createElement('small');
      expiry.className = 'share-expiration';
      expiry.textContent = share.expiresAt ? expirationText(share.expiresAt) : '不限期';
      details.append(title, mobileHint, expiry);
      if (share.createdAt) {
        const created = document.createElement('small');
        created.className = 'share-expiration share-created';
        created.textContent = `创建于 ${formatDate(share.createdAt)}`;
        details.append(created);
      }

      const linkRow = document.createElement('div');
      linkRow.className = 'share-link-row';
      const input = document.createElement('input');
      input.className = 'share-link-input';
      input.type = 'url';
      input.readOnly = true;
      input.value = share.url;
      input.setAttribute('aria-label', '文件接收地址');
      const copy = document.createElement('button');
      copy.type = 'button';
      copy.className = 'button button-primary share-copy';
      copy.dataset.url = share.url;
      copy.textContent = '复制接收地址';
      const copyStatus = document.createElement('small');
      copyStatus.className = 'share-copy-status';
      copyStatus.setAttribute('role', 'status');
      copyStatus.setAttribute('aria-live', 'polite');
      linkRow.append(input, copy);

      const qrActions = document.createElement('div');
      qrActions.className = 'share-qr-actions';
      const qrURL = shareIsAvailable(share) ? share.qrURL : '';
      const qrStatus = document.createElement('small');
      qrStatus.className = 'share-qr-status';
      qrStatus.setAttribute('role', 'status');
      qrStatus.setAttribute('aria-live', 'polite');
      const qrUnavailable = !share.qrURL;
      card.dataset.qrUnavailable = String(qrUnavailable);
      if (qrUnavailable) {
        qrStatus.textContent = '二维码暂不可用，请使用上方接收地址复制或打开文件下载页面。';
      } else {
        qrStatus.hidden = true;
      }
      const qrLink = document.createElement('a');
      qrLink.className = 'share-qr-link';
      qrLink.href = qrURL || '#';
      qrLink.download = 'lanparcel-二维码.png';
      qrLink.hidden = !qrURL;
      const qr = document.createElement('img');
      qr.className = 'share-qr-image';
      qr.alt = '文件下载页面二维码';
      qr.addEventListener('error', () => {
        card.dataset.qrUnavailable = 'true';
        qrLink.hidden = true;
        qrDownload.hidden = true;
        qrLink.removeAttribute('href');
        qrDownload.removeAttribute('href');
        qrStatus.textContent = '二维码加载失败，请使用上方接收地址复制或打开文件下载页面。';
        qrStatus.hidden = false;
      });
      if (qrURL) qr.src = qrURL;
      qrLink.append(qr);
      const qrDownload = document.createElement('a');
      qrDownload.className = 'text-button share-qr-download';
      qrDownload.href = qrURL || '#';
      qrDownload.download = 'lanparcel-二维码.png';
      qrDownload.textContent = '下载二维码图片';
      qrDownload.hidden = !qrURL;
      const open = document.createElement('a');
      open.className = 'text-button share-open-link';
      open.href = share.url;
      open.target = '_blank';
      open.rel = 'noreferrer';
      open.textContent = '打开文件下载页面';
      qrActions.append(qrLink, qrDownload, open, qrStatus);

      const managementStatus = document.createElement('small');
      managementStatus.className = 'share-management-status';
      managementStatus.setAttribute('role', 'status');
      managementStatus.textContent = shareManagementStatus(share);
      const extend = document.createElement('button');
      extend.type = 'button';
      extend.className = 'text-button share-manage-extend';
      extend.textContent = '延长 24 小时';
      extend.disabled = !share.ownerToken || share.closed || !share.expiresAt || new Date(share.expiresAt).getTime() <= Date.now();
      const close = document.createElement('button');
      close.type = 'button';
      close.className = 'text-button share-manage-close';
      close.textContent = '立即结束分享';
      close.disabled = !share.ownerToken || share.closed;
      qrActions.append(extend, close);

      card.append(details, linkRow, copyStatus, qrActions);
      card.append(managementStatus);
      list.append(card);
    }
    section.hidden = list.childElementCount === 0;
    refreshExpirationLabels();
  }

  function addShareResult(key, data, fallbackName) {
    const share = normalizeShare(data, fallbackName);
    shareResults.set(key, share);
    renderShareResults();
    return share;
  }

  async function createShare(paths, fallbackName, { key = `manual-${Date.now()}-${Math.random().toString(36).slice(2)}`, shareExpiry = readShareExpiry('manual'), password } = {}) {
    const body = { paths, ...shareExpiry };
    if (password) body.password = password;
    const response = await requestJSON(apiURL('/api/share-links'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    const share = addShareResult(key, response, fallbackName);
    if (!share.url) throw new Error('服务器未返回分享短链接');
    $('#share-error').hidden = true;
    await loadRecentTransfers();
    return share;
  }

  async function copyShareLink(button) {
    const card = button.closest('.share-result-card');
    const input = card.querySelector('.share-link-input');
    const status = await copyShareAddress(input.value, input);
    setShareCopyStatus(status, button, card.querySelector('.share-copy-status'));
  }

  function refreshExpirationLabels() {
    document.querySelectorAll('[data-expires-at]').forEach((element) => {
      element.textContent = expirationText(element.dataset.expiresAt);
    });
    for (const card of document.querySelectorAll('.share-result-card[data-share-key]')) {
      const share = shareResults.get(card.dataset.shareKey);
      if (!share) continue;
      card.querySelector('.share-management-status').textContent = shareManagementStatus(share);
      const available = shareIsAvailable(share);
      const expired = share.expiresAt && !available;
      card.querySelector('.share-manage-extend').disabled = !share.ownerToken || share.closed || !share.expiresAt || expired;
      card.querySelector('.share-manage-close').disabled = !share.ownerToken || share.closed;
      const qrUnavailable = card.dataset.qrUnavailable === 'true';
      for (const qrLink of card.querySelectorAll('.share-qr-link, .share-qr-download')) {
        qrLink.hidden = !available || !share.qrURL || qrUnavailable;
        if (available && share.qrURL && !qrUnavailable) qrLink.href = share.qrURL;
        else qrLink.removeAttribute('href');
      }
      if (!available) card.querySelector('.share-qr-image').removeAttribute('src');
    }
  }

  async function manageShare(button) {
    const card = button.closest('.share-result-card');
    const key = card?.dataset.shareKey;
    const share = key ? shareResults.get(key) : null;
    if (!share?.id || !share.ownerToken) return;

    const extending = button.classList.contains('share-manage-extend');
    const buttons = card.querySelectorAll('.share-manage-extend, .share-manage-close');
    const status = card.querySelector('.share-management-status');
    buttons.forEach((item) => { item.disabled = true; });
    status.textContent = extending ? '正在延长分享有效期…' : '正在结束分享…';
    try {
      const response = await requestJSON(apiURL(`/api/share-links/${encodeURIComponent(share.id)}`), {
        method: extending ? 'PATCH' : 'DELETE',
        headers: {
          Authorization: `Bearer ${share.ownerToken}`,
          ...(extending ? { 'Content-Type': 'application/json' } : {}),
        },
        ...(extending ? { body: JSON.stringify({ extendBy: '24h' }) } : {}),
      });
      shareResults.set(key, normalizeShare({ ...share, ...response, ownerToken: share.ownerToken }, share.name));
      renderShareResults();
    } catch (error) {
      status.textContent = `操作失败：${error.message}`;
      refreshExpirationLabels();
    }
  }

  function renderTextNotes(notes) {
    const list = $('#text-note-list');
    list.replaceChildren();
    if (!notes.length) {
      const empty = document.createElement('p');
      empty.className = 'text-notes-empty';
      empty.textContent = '还没有便签，发送后会显示在这里。';
      list.append(empty);
      return;
    }

    for (const note of notes) {
      const card = document.createElement('article');
      card.className = 'text-note-card';
      card.dataset.noteId = note.id;

      const heading = document.createElement('div');
      heading.className = 'text-note-card-heading';
      const source = document.createElement('div');
      source.className = 'text-note-source';
      const device = document.createElement('strong');
      device.textContent = note.deviceName;
      const created = document.createElement('time');
      created.dateTime = note.createdAt;
      created.textContent = formatDate(note.createdAt);
      source.append(device, created);

      const actions = document.createElement('div');
      actions.className = 'text-note-actions';
      if (note.text.length > 500) {
        const expand = document.createElement('button');
        expand.type = 'button';
        expand.className = 'text-button note-expand';
        expand.textContent = '展开';
        actions.append(expand);
      }
      const copy = document.createElement('button');
      copy.type = 'button';
      copy.className = 'text-button note-copy';
      copy.textContent = '复制';
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'text-button note-delete';
      remove.textContent = '删除';
      actions.append(copy, remove);
      heading.append(source, actions);

      const content = document.createElement('pre');
      content.className = `text-note-content${note.text.length > 500 ? ' collapsed' : ''}`;
      content.textContent = note.text;
      const manualCopy = document.createElement('textarea');
      manualCopy.className = 'text-note-manual-copy';
      manualCopy.readOnly = true;
      manualCopy.value = note.text;
      manualCopy.setAttribute('aria-label', '选择文字后手动复制');
      manualCopy.hidden = true;
      const manualCopyHint = document.createElement('p');
      manualCopyHint.className = 'text-note-copy-hint';
      manualCopyHint.textContent = '文字已选中，请使用设备的复制操作。';
      manualCopyHint.hidden = true;
      manualCopyHint.setAttribute('role', 'status');
      card.append(heading, content, manualCopy, manualCopyHint);
      list.append(card);
    }
  }

  async function loadTextNotes() {
    const error = $('#text-note-status');
    error.hidden = true;
    try {
      const data = await requestJSON(apiURL('/api/text-transfer'));
      renderTextNotes(data.notes || []);
    } catch (failure) {
      error.textContent = `读取便签失败：${failure.message}`;
      error.hidden = false;
    }
  }

  async function copyTextNote(button) {
    const card = button.closest('.text-note-card');
    const text = card.querySelector('.text-note-content').textContent;
    const manualCopy = card.querySelector('.text-note-manual-copy');
    try {
      if (!navigator.clipboard?.writeText) throw new Error('当前浏览器不支持直接复制');
      await navigator.clipboard.writeText(text);
      button.textContent = '已复制';
      window.setTimeout(() => { button.textContent = '复制'; }, 1600);
    } catch (_) {
      manualCopy.hidden = false;
      manualCopy.focus();
      manualCopy.select();
      card.querySelector('.text-note-copy-hint').hidden = false;
      button.textContent = '已选中';
    }
  }

  function requestVisitorURL(item) {
    const supplied = item.visitorURL || item.visitorUrl || item.visitor_url;
    if (supplied) return new URL(supplied, location.origin).href;
    return new URL(`/request/${encodeURIComponent(item.id || item.ID)}`, location.origin).href;
  }

  function requestDirectoryURL(path) {
    const url = new URL('/', location.origin);
    if (token) url.searchParams.set('token', token);
    if (path) url.searchParams.set('path', path);
    return url.href;
  }

  function requestFileURL(requestID, file, inline = false) {
    const name = file.name || file.Name || '';
    return apiURL(`/api/request-file/${encodeURIComponent(requestID)}`, { name, ...(inline ? { inline: '1' } : {}) });
  }

  function requestIsOpen(item) {
    if (item.closed || item.isClosed || item.is_closed || item.status === 'closed') return false;
    const expiresAt = item.expiresAt || item.expires_at;
    return !expiresAt || new Date(expiresAt).getTime() > Date.now();
  }

  function renderRequestFiles(request, container) {
    const files = request.files || [];
    if (!files.length) {
      const empty = document.createElement('p');
      empty.className = 'request-files-empty';
      empty.textContent = '还没有收到文件';
      container.append(empty);
      return;
    }
    const list = document.createElement('div');
    list.className = 'request-file-list';
    files.forEach((file) => {
      const name = file.name || file.Name || '';
      const row = document.createElement('div');
      row.className = 'request-file-row';
      const info = document.createElement('div');
      info.className = 'request-file-info';
      const label = document.createElement('strong');
      label.textContent = name;
      label.title = name;
      const meta = document.createElement('span');
      meta.textContent = `${formatSize(Number(file.size ?? file.Size ?? 0))} · ${formatDate(file.uploadedAt || file.uploaded_at || file.uploadTime || file.upload_time || file.createdAt || file.created_at)}`;
      info.append(label, meta);
      const actions = document.createElement('div');
      actions.className = 'request-file-actions';
      const open = document.createElement('a');
      open.href = requestFileURL(request.id || request.ID, file, true);
      open.target = '_blank';
      open.rel = 'noreferrer';
      open.textContent = '打开';
      const download = document.createElement('a');
      download.href = requestFileURL(request.id || request.ID, file);
      download.download = name;
      download.textContent = '下载';
      actions.append(open, download);
      row.append(info, actions);
      list.append(row);
    });
    container.append(list);
  }

  function renderRequests(items) {
    const list = $('#request-list');
    list.replaceChildren();
    if (!items.length) {
      const empty = document.createElement('div');
      empty.className = 'requests-empty';
      empty.textContent = '还没有上传请求。设置有效期和接收目录后即可创建。';
      list.append(empty);
      return;
    }
    items.forEach((request) => {
      const id = request.id || request.ID || '';
      request.id = id;
      const card = document.createElement('article');
      card.className = 'request-card';
      const heading = document.createElement('div');
      heading.className = 'request-card-heading';
      const title = document.createElement('div');
      const name = document.createElement('h3');
      name.textContent = `上传请求 ${id}`;
      const state = document.createElement('span');
      const open = requestIsOpen(request);
      state.className = `request-state${open ? '' : ' closed'}`;
      state.textContent = open ? `有效至 ${formatDate(request.expiresAt || request.expires_at)}` : '已关闭或已过期';
      title.append(name, state);
      const close = document.createElement('button');
      close.type = 'button';
      close.className = 'text-button request-close';
      close.dataset.requestId = id;
      close.textContent = '关闭请求';
      close.disabled = !open;
      heading.append(title, close);

      const share = document.createElement('div');
      share.className = 'request-share';
      const link = document.createElement('a');
      link.href = requestVisitorURL(request);
      link.textContent = link.href;
      link.target = '_blank';
      link.rel = 'noreferrer';
      link.className = 'request-link';
      const copy = document.createElement('button');
      copy.type = 'button';
      copy.className = 'button button-dark request-copy';
      copy.dataset.url = link.href;
      copy.textContent = '复制链接';
      share.append(link, copy);

      const meta = document.createElement('p');
      meta.className = 'request-meta';
      meta.textContent = `接收目录：${request.dir || request.directory || '分享目录根目录'} · ${request.files?.length || 0} 个文件`;
      const destination = document.createElement('a');
      destination.className = 'text-button request-open-directory';
      destination.href = requestDirectoryURL(request.dir || request.directory || '');
      destination.textContent = '打开接收目录';
      const files = document.createElement('div');
      files.className = 'request-files';
      renderRequestFiles(request, files);
      const refresh = document.createElement('button');
      refresh.type = 'button';
      refresh.className = 'text-button request-refresh-files';
      refresh.dataset.requestId = id;
      refresh.textContent = '刷新文件';
      const filesHead = document.createElement('div');
      filesHead.className = 'request-files-heading';
      const filesTitle = document.createElement('strong');
      filesTitle.textContent = '收到的文件';
      filesHead.append(filesTitle, refresh);
      card.append(heading, share, meta, destination, filesHead, files);
      list.append(card);
    });
  }

  async function loadRequests() {
    if (requestsLoading) return;
    requestsLoading = true;
    const error = $('#request-error');
    error.hidden = true;
    try {
      const data = await requestJSON(apiURL('/api/requests'));
      const items = Array.isArray(data) ? data : (data.requests || data.items || []);
      renderRequests(items);
    } catch (failure) {
      error.textContent = `无法读取上传请求：${failure.message}`;
      error.hidden = false;
    } finally {
      requestsLoading = false;
    }
  }

  async function refreshRequestFiles(id, button) {
    button.disabled = true;
    try {
      const item = await requestJSON(apiURL(`/api/requests/${encodeURIComponent(id)}`));
      const request = item.request || item;
      request.id = request.id || request.ID || id;
      const files = button.closest('.request-card').querySelector('.request-files');
      files.replaceChildren();
      renderRequestFiles(request, files);
      const count = button.closest('.request-card').querySelector('.request-meta');
      count.textContent = `接收目录：${request.dir || request.directory || '分享目录根目录'} · ${request.files?.length || 0} 个文件`;
    } catch (failure) {
      $('#request-error').textContent = `无法读取请求文件：${failure.message}`;
      $('#request-error').hidden = false;
    } finally {
      button.disabled = false;
    }
  }

  function renderRequestPickerBreadcrumbs() {
    const nav = $('#request-dir-breadcrumbs');
    nav.replaceChildren();
    const appendCrumb = (label, path, current) => {
      if (nav.childElementCount) {
        const separator = document.createElement('span');
        separator.className = 'crumb-sep';
        separator.textContent = '/';
        nav.append(separator);
      }
      const crumb = document.createElement('button');
      crumb.type = 'button';
      crumb.className = `crumb${current ? ' current' : ''}`;
      crumb.textContent = label;
      crumb.disabled = current;
      crumb.addEventListener('click', () => loadRequestPicker(path));
      nav.append(crumb);
    };
    appendCrumb('分享目录', '', !requestPickerPath);
    let built = '';
    const segments = requestPickerPath.split('/').filter(Boolean);
    segments.forEach((segment, index) => {
      built = built ? `${built}/${segment}` : segment;
      appendCrumb(segment, built, index === segments.length - 1);
    });
    $('#request-dir-current').textContent = requestPickerPath || '当前：分享目录根目录';
  }

  async function loadRequestPicker(path) {
    requestPickerPath = cleanPath(path);
    renderRequestPickerBreadcrumbs();
    const list = $('#request-dir-list');
    const error = $('#request-dir-picker-error');
    error.hidden = true;
    list.textContent = '正在读取目录…';
    try {
      const data = await requestJSON(apiURL('/api/list', { path: requestPickerPath }));
      const directories = (data.entries || data.items || []).map(normalizeEntry).filter((item) => item.isDir);
      list.replaceChildren();
      if (!directories.length) {
        const empty = document.createElement('p');
        empty.className = 'request-dir-empty';
        empty.textContent = '此目录下没有子目录。';
        list.append(empty);
        return;
      }
      directories.forEach((directory) => {
        const button = document.createElement('button');
        button.type = 'button';
        button.className = 'request-dir-entry';
        button.dataset.path = directory.path || (requestPickerPath ? `${requestPickerPath}/${directory.name}` : directory.name);
        const icon = document.createElement('span');
        icon.className = 'request-dir-icon';
        icon.setAttribute('aria-hidden', 'true');
        icon.textContent = '▰';
        const name = document.createElement('span');
        name.textContent = directory.name;
        const action = document.createElement('span');
        action.className = 'request-dir-entry-action';
        action.textContent = '打开 ›';
        button.append(icon, name, action);
        list.append(button);
      });
    } catch (failure) {
      list.replaceChildren();
      error.textContent = `无法读取目录：${failure.message}`;
      error.hidden = false;
    }
  }

  function closeRequestPicker() {
    $('#request-dir-picker').hidden = true;
    if (requestPickerReturnFocus) requestPickerReturnFocus.focus();
    requestPickerReturnFocus = null;
  }

  function openRequestPicker() {
    requestPickerReturnFocus = document.activeElement;
    $('#request-dir-picker').hidden = false;
    loadRequestPicker($('#request-dir').value.trim());
    $('#request-dir-picker-select').focus();
  }

  function cleanPath(path) {
    return path.split('/').filter(Boolean).join('/');
  }

  function renderBreadcrumbs() {
    const root = document.createElement('button');
    root.className = `crumb${currentPath ? '' : ' current'}`;
    root.type = 'button';
    root.textContent = '全部文件';
    root.addEventListener('click', () => navigate(''));
    const nav = $('#breadcrumbs');
    nav.replaceChildren(root);
    let built = '';
    const segments = currentPath.split('/').filter(Boolean);
    segments.forEach((segment, index) => {
      const sep = document.createElement('span');
      sep.className = 'crumb-sep';
      sep.textContent = '/';
      nav.append(sep);
      built = built ? `${built}/${segment}` : segment;
      const crumb = document.createElement('button');
      crumb.type = 'button';
      crumb.className = `crumb${index === segments.length - 1 ? ' current' : ''}`;
      crumb.textContent = segment;
      const destination = built;
      crumb.addEventListener('click', () => navigate(destination));
      nav.append(crumb);
    });
  }

  function downloadURL(path) {
    return apiURL('/api/download', { path });
  }

  function updateSelection() {
    const visible = entries.filter((item) => !item.isDir);
    const count = selected.size;
    $('#selection-bar').hidden = count === 0;
    $('#selection-empty-hint').hidden = count > 0;
    $('#selected-count').textContent = count;
    const selectedItems = Array.from(selected.values());
    const totalSize = selectedItems.reduce((total, item) => total + item.size, 0);
    $('#selected-size').textContent = totalSize ? formatSize(totalSize) : '0 B';
    const list = $('#selected-files');
    list.replaceChildren();
    for (const item of selectedItems) {
      const row = document.createElement('div');
      row.className = 'selection-file';
      const name = document.createElement('span');
      name.className = 'selection-file-name';
      name.textContent = item.path;
      name.title = item.path;
      const size = document.createElement('small');
      size.textContent = formatSize(item.size);
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'selection-remove';
      remove.setAttribute('aria-label', `从队列移除 ${item.path}`);
      remove.textContent = '移除';
      remove.disabled = archiveDownloading;
      remove.addEventListener('click', () => {
        if (archiveDownloading) return;
        selected.delete(item.path);
        updateSelection();
      });
      row.append(name, size, remove);
      list.append(row);
    }
    $('#download-zip').disabled = count < 2 || archiveDownloading;
    $('#download-zip').title = count < 2 ? '请选择至少两个文件' : '';
    $('#create-share').disabled = count === 0 || archiveDownloading;
    $('#clear-selection').disabled = archiveDownloading;
    $('#zip-hint').hidden = count >= 2;
    for (const checkbox of document.querySelectorAll('#file-rows input[data-path]')) {
      checkbox.checked = selected.has(checkbox.dataset.path);
      checkbox.disabled = archiveDownloading;
    }
    const all = $('#select-all');
    if (all) {
      all.checked = visible.length > 0 && visible.every((item) => selected.has(item.path));
      all.indeterminate = !all.checked && visible.some((item) => selected.has(item.path));
      all.disabled = visible.length === 0 || archiveDownloading;
    }
  }

  async function downloadArchive() {
    const paths = Array.from(selected.keys());
    if (paths.length < 2 || archiveDownloading) return;

    const button = $('#download-zip');
    let archiveName = $('#archive-name').value.trim() || 'lanparcel-文件包.zip';
    if (!archiveName.toLowerCase().endsWith('.zip')) archiveName += '.zip';
    const form = new URLSearchParams();
    paths.forEach((path) => form.append('path', path));
    form.set('name', archiveName);
    const progress = $('#archive-progress');
    const progressLabel = $('#archive-progress-label');
    const progressBar = $('#archive-progress-bar');
    const selectedCount = paths.length;

    archiveDownloading = true;
    $('#archive-error').hidden = true;
    progress.hidden = false;
    progressBar.classList.add('indeterminate');
    progressBar.style.width = '';
    progressLabel.textContent = `正在打包 ${selectedCount} 个文件…`;
    button.textContent = '正在打包…';
    updateSelection();

    try {
      const response = await fetch(apiURL('/api/zip'), {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded;charset=UTF-8' },
        body: form.toString(),
      });
      if (!response.ok) throw new Error(await readError(response));

      const expectedSize = Number(response.headers.get('Content-Length')) || 0;
      const chunks = [];
      let receivedSize = 0;
      const updateProgress = () => {
        progressBar.classList.toggle('indeterminate', expectedSize === 0);
        if (expectedSize > 0) {
          const percent = Math.min(100, Math.round((receivedSize / expectedSize) * 100));
          progressBar.style.width = `${percent}%`;
          progressLabel.textContent = `正在接收压缩包：${formatSize(receivedSize)} / ${formatSize(expectedSize)} · ${selectedCount} 个文件`;
        } else {
          progressLabel.textContent = `正在接收压缩包：已接收 ${formatSize(receivedSize)} · ${selectedCount} 个文件`;
        }
      };

      if (response.body?.getReader) {
        const reader = response.body.getReader();
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          chunks.push(value);
          receivedSize += value.byteLength;
          updateProgress();
        }
      } else {
        const data = await response.arrayBuffer();
        chunks.push(data);
        receivedSize = data.byteLength;
        updateProgress();
      }

      const archive = new Blob(chunks, { type: 'application/zip' });
      const objectURL = URL.createObjectURL(archive);
      const link = document.createElement('a');
      link.href = objectURL;
      link.download = archiveName;
      link.hidden = true;
      document.body.append(link);
      link.click();
      link.remove();
      window.setTimeout(() => URL.revokeObjectURL(objectURL), 1000);

      progressBar.classList.remove('indeterminate');
      progressBar.style.width = '100%';
      progressLabel.textContent = `压缩包已就绪：${selectedCount} 个文件 · ${formatSize(archive.size)}`;
    } catch (error) {
      progress.hidden = true;
      $('#archive-error').textContent = `打包下载失败：${error.message}`;
      $('#archive-error').hidden = false;
    } finally {
      archiveDownloading = false;
      button.textContent = '打包下载';
      updateSelection();
    }
  }

  function renderRows() {
    const body = $('#file-rows');
    body.replaceChildren();
    entries.forEach((item) => {
      const row = document.createElement('tr');
      const checkCell = document.createElement('td');
      if (!item.isDir) {
        const checkbox = document.createElement('input');
        checkbox.type = 'checkbox';
        checkbox.setAttribute('aria-label', `选择 ${item.name}`);
        checkbox.dataset.path = item.path;
        checkbox.checked = selected.has(item.path);
        checkbox.disabled = archiveDownloading;
        checkbox.addEventListener('change', () => {
          if (checkbox.checked) selected.set(item.path, item); else selected.delete(item.path);
          updateSelection();
        });
        checkCell.append(checkbox);
      }
      const nameCell = document.createElement('td');
      const nameWrap = document.createElement('div');
      nameWrap.className = 'file-name';
      const icon = document.createElement('span');
      icon.className = `file-icon${item.isDir ? ' folder' : ''}`;
      icon.textContent = item.isDir ? '▰' : '▤';
      icon.setAttribute('aria-hidden', 'true');
      const name = document.createElement('button');
      name.className = 'entry-name';
      name.type = 'button';
      name.textContent = item.name;
      if (item.isDir) name.addEventListener('click', () => navigate(item.path));
      else name.addEventListener('click', () => { location.href = downloadURL(item.path); });
      const nameInfo = document.createElement('div');
      nameInfo.className = 'file-name-info';
      nameInfo.append(name);
      if (!item.isDir && item.expiresAt) {
        const expires = document.createElement('small');
        expires.className = 'file-expiration';
        expires.dataset.expiresAt = item.expiresAt;
        expires.textContent = expirationText(item.expiresAt);
        nameInfo.append(expires);
      }
      nameWrap.append(icon, nameInfo);
      nameCell.append(nameWrap);
      const sizeCell = document.createElement('td');
      sizeCell.className = 'size-col';
      sizeCell.textContent = item.isDir ? '文件夹' : formatSize(item.size);
      const dateCell = document.createElement('td');
      dateCell.className = 'date-col';
      dateCell.textContent = formatDate(item.modTime);
      const actionCell = document.createElement('td');
      actionCell.className = 'action-col';
      const actions = document.createElement('div');
      actions.className = 'file-actions';
      const shareButton = document.createElement('button');
      shareButton.type = 'button';
      shareButton.className = 'row-share';
      shareButton.dataset.path = item.path;
      shareButton.dataset.name = item.name;
      shareButton.textContent = '分享';
      shareButton.setAttribute('aria-label', `创建 ${item.name} 的分享链接`);
      actions.append(shareButton);
      if (!item.isDir) {
        const link = document.createElement('a');
        link.className = 'row-download';
        link.href = downloadURL(item.path);
        link.textContent = '下载 ↓';
        link.setAttribute('aria-label', `下载 ${item.name}`);
        actions.append(link);
      }
      actionCell.append(actions);
      row.append(checkCell, nameCell, sizeCell, dateCell, actionCell);
      body.append(row);
    });
    $('#file-table').hidden = entries.length === 0;
    $('#empty').hidden = entries.length !== 0;
    $('#file-count').textContent = `${entries.length} 个项目`;
    $('#empty-title').textContent = $('#search').value ? '没有找到匹配的文件' : (currentPath ? '这个文件夹是空的' : '这里还没有文件');
    $('#empty-description').textContent = $('#search').value ? '试试其他关键词。' : '上传一些文件，它们就会显示在这里。';
    updateSelection();
  }

  async function loadFiles() {
    $('#load-error').hidden = true;
    $('#file-count').textContent = '正在读取文件…';
    try {
      const data = await requestJSON(apiURL('/api/list', { path: currentPath, q: $('#search').value.trim() }));
      entries = (data.entries || data.items || data.files || []).map(normalizeEntry);
      for (const item of entries) if (selected.has(item.path)) selected.set(item.path, item);
      renderBreadcrumbs();
      renderRows();
    } catch (error) {
      entries = [];
      renderBreadcrumbs();
      renderRows();
      $('#load-error').textContent = `无法读取文件：${error.message}`;
      $('#load-error').hidden = false;
      $('#file-count').textContent = '读取失败';
    }
  }

  function navigate(path) {
    currentPath = cleanPath(path);
    if (!folderUploading) folderDestination = currentPath;
    if (folderFiles.length) updateFolderSelection();
    loadFiles();
  }

  function updateUploadView() {
    const list = $('#upload-list');
    list.replaceChildren();
    for (const job of uploadJobs.values()) {
      const files = Array.isArray(job.files) && job.files.length
        ? job.files
        : (job.file ? [job.file] : []);
      const fileNames = files.map((file) => file.name).filter(Boolean);
      const displayName = fileNames.join('、') || '文件';
      const item = document.createElement('div');
      item.className = `upload-item ${job.state}`;
      const name = document.createElement('span');
      name.className = 'upload-name';
      name.textContent = displayName;
      name.title = displayName;
      name.setAttribute('aria-label', displayName);
      const status = document.createElement('span');
      status.className = 'upload-status';
      status.textContent = job.state === 'uploading' ? `上传中 ${job.progress}%` : job.state === 'success' ? (job.shareError ? `已完成 · 分享链接生成失败：${job.shareError}` : job.shareStatus === 'creating' ? '已完成 · 正在生成分享链接…' : '已完成') : `上传失败：${job.error}`;
      if (job.state === 'success' && job.expiresAt) {
        const expires = document.createElement('small');
        expires.className = 'upload-expiration';
        expires.dataset.expiresAt = job.expiresAt;
        expires.textContent = expirationText(job.expiresAt);
        status.append(expires);
      }
      if (job.state === 'failed') {
        const retry = document.createElement('button');
        retry.className = 'retry-button';
        retry.type = 'button';
        retry.textContent = '重试';
        retry.addEventListener('click', () => uploadFile(job));
        status.append(retry);
      }
      const track = document.createElement('div');
      track.className = 'progress-track';
      const bar = document.createElement('div');
      bar.className = 'progress-bar';
      bar.style.width = `${job.state === 'success' ? 100 : job.progress}%`;
      track.append(bar);
      item.append(name, status, track);
      if (job.state === 'success' && job.share) appendShareDetails(item, job.share, job.shareExpiresAt);
      list.append(item);
    }
    $('#uploads').hidden = uploadJobs.size === 0;
  }

  function uploadFile(job) {
    job.state = 'uploading';
    job.progress = 0;
    job.error = '';
    job.shareError = '';
    job.share = null;
    job.shareStatus = '';
    job.expiresAt = '';
    job.shareExpiresAt = '';
    updateUploadView();
    const xhr = new XMLHttpRequest();
    job.xhr = xhr;
    const params = { path: job.path, ...job.shareExpiry };
    if (job.expiresIn !== 'never') params.expiresIn = job.expiresIn;
    xhr.open('POST', apiURL('/api/upload', params));
    xhr.withCredentials = true;
    xhr.upload.addEventListener('progress', (event) => {
      if (event.lengthComputable) {
        job.progress = Math.min(99, Math.round((event.loaded / event.total) * 100));
        updateUploadView();
      }
    });
    xhr.addEventListener('load', () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        let response = {};
        try {
          response = JSON.parse(xhr.responseText);
        } catch (_) {
          job.state = 'failed';
          job.error = '服务器返回了无法读取的结果';
          updateUploadView();
          return;
        }
        const uploaded = Array.isArray(response.files) ? response.files : [];
        const firstUploaded = uploaded[0] || {};
        job.expiresAt = response.expiresAt || response.expires_at || firstUploaded.expiresAt || firstUploaded.expires_at || '';
        job.shareExpiresAt = response.shareExpiresAt || response.share_expires_at || firstUploaded.shareExpiresAt || firstUploaded.share_expires_at || '';
        job.state = 'success';
        job.progress = 100;
        job.shareStatus = 'creating';
        updateUploadView();
        publishUploadShare(job, response).then((share) => {
          job.share = share;
          job.shareStatus = 'ready';
          updateUploadView();
        }).catch((error) => {
          job.shareError = error.message;
          updateUploadView();
        });
        loadFiles();
      } else {
        let message = xhr.responseText || `HTTP ${xhr.status}`;
        try { message = JSON.parse(message).error || JSON.parse(message).message || message; } catch (_) {}
        job.state = 'failed';
        job.error = message;
        updateUploadView();
      }
    });
    xhr.addEventListener('error', () => { job.state = 'failed'; job.error = '网络连接中断'; updateUploadView(); });
    xhr.addEventListener('abort', () => { job.state = 'failed'; job.error = '传输已取消'; updateUploadView(); });
    const form = new FormData();
    if (job.password) form.append('password', job.password);
    const files = Array.isArray(job.files) && job.files.length
      ? job.files
      : (job.file ? [job.file] : []);
    for (const file of files) form.append('files', file, file.name);
    xhr.send(form);
  }

  async function publishUploadShare(job, response) {
    const uploaded = Array.isArray(response.files) ? response.files : [];
    const files = Array.isArray(job.files) && job.files.length
      ? job.files
      : (job.file ? [job.file] : []);
    const names = uploaded.map((file) => file.name).filter(Boolean);
    if (!names.length) names.push(...files.map((file) => file.name).filter(Boolean));
    const fallbackName = names.length === 1 ? names[0] : `${names.length || files.length} 个文件`;
    const firstUploaded = uploaded[0] || {};
    const directData = {
      ...response,
      ...(response.shareURL || response.shortURL || response.qrURL || response.url ? {} : firstUploaded),
      expiresAt: job.shareExpiresAt,
    };
    const direct = normalizeShare(directData, fallbackName);
    if (direct.url) {
      const share = addShareResult(`upload-${job.id}`, directData, fallbackName);
      await loadRecentTransfers();
      return share;
    }
    const paths = uploaded
      .map((file) => file.path || cleanPath([job.path, file.name].filter(Boolean).join('/')))
      .map(cleanPath)
      .filter(Boolean);
    if (!paths.length) {
      paths.push(...files.map((file) => cleanPath([job.path, file.name].filter(Boolean).join('/'))).filter(Boolean));
    }
    return createShare(paths, fallbackName, { key: `upload-${job.id}`, shareExpiry: job.shareExpiry, password: job.password });
  }

  function enqueueFiles(fileList) {
    if (!fileList.length) return;
    const files = Array.from(fileList);
    let shareExpiry;
    try {
      shareExpiry = readShareExpiry('upload');
    } catch (error) {
      $('#share-error').textContent = error.message;
      $('#share-error').hidden = false;
      return;
    }
    const password = readSharePassword();
    $('#share-error').hidden = true;
    const id = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
    const job = {
      id,
      files,
      file: files[0],
      path: currentPath,
      expiresIn: $('#file-expiry').value,
      shareExpiry,
      password,
      state: 'queued',
      progress: 0,
      error: '',
    };
    uploadJobs.set(id, job);
    uploadFile(job);
    updateUploadView();
    $('#file-input').value = '';
  }

  function folderFilePath(file) {
    return file.webkitRelativePath || file.name;
  }

  function createFolderTree(files) {
    const root = { children: new Map() };
    for (const file of files) {
      const parts = folderFilePath(file).split('/').filter(Boolean);
      let current = root;
      parts.forEach((part, index) => {
        if (!current.children.has(part)) current.children.set(part, { children: new Map(), file: null });
        current = current.children.get(part);
        if (index === parts.length - 1) current.file = file;
      });
    }
    return root;
  }

  function sortedFolderEntries(node) {
    return [...node.children.entries()].sort(([leftName, left], [rightName, right]) => {
      if (Boolean(left.file) !== Boolean(right.file)) return left.file ? 1 : -1;
      return leftName.localeCompare(rightName, 'zh-CN');
    });
  }

  function renderFolderTreeNode(parent, node, name) {
    const item = document.createElement('li');
    if (node.file) {
      item.className = 'folder-tree-file';
      const label = document.createElement('span');
      label.textContent = `▧ ${name}`;
      const size = document.createElement('small');
      size.textContent = formatSize(node.file.size) === '—' ? '0 B' : formatSize(node.file.size);
      item.append(label, size);
      parent.append(item);
      return;
    }

    item.className = 'folder-tree-directory';
    const details = document.createElement('details');
    details.open = true;
    const summary = document.createElement('summary');
    summary.textContent = `▰ ${name}`;
    const children = document.createElement('ul');
    for (const [childName, child] of sortedFolderEntries(node)) renderFolderTreeNode(children, child, childName);
    details.append(summary, children);
    item.append(details);
    parent.append(item);
  }

  function selectedConflictMode() {
    return document.querySelector('input[name="folder-conflict"]:checked')?.value || '';
  }

  function updateFolderSelection() {
    const section = $('#folder-selection');
    section.hidden = folderFiles.length === 0;
    if (!folderFiles.length) return;

    const totalSize = folderFiles.reduce((sum, file) => sum + file.size, 0);
    const displaySize = totalSize === 0 ? '0 B' : formatSize(totalSize);
    $('#folder-summary').textContent = `${folderFiles.length} 个文件 · ${displaySize}`;
    $('#folder-destination').textContent = `接收位置：${folderDestination || '分享目录根目录'}`;

    const tree = $('#folder-tree');
    tree.replaceChildren();
    const root = createFolderTree(folderFiles);
    const list = document.createElement('ul');
    for (const [name, node] of sortedFolderEntries(root)) renderFolderTreeNode(list, node, name);
    tree.append(list);

    const conflictInputs = [...document.querySelectorAll('input[name="folder-conflict"]')];
    for (const input of conflictInputs) input.disabled = folderUploading;
    $('#folder-upload').disabled = folderUploading || !selectedConflictMode();
    $('#folder-upload').textContent = folderUploading ? '正在上传…' : '上传文件夹';
    $('#folder-input').disabled = folderUploading;
    $('#clear-folder').disabled = folderUploading;

    const progress = $('#folder-progress');
    progress.hidden = folderUploading === false && folderResults.length === 0;
    $('#folder-progress-bar').style.width = `${folderProgress}%`;
    if (folderUploading) {
      $('#folder-progress-label').textContent = `整体上传进度 ${folderProgress}%`;
    } else if (folderResults.length) {
      const uploaded = folderResults.filter((result) => result.status === 'uploaded').length;
      const skipped = folderResults.filter((result) => result.status === 'skipped').length;
      const failed = folderResults.filter((result) => result.status === 'error').length;
      $('#folder-progress-label').textContent = `处理完成：成功 ${uploaded} 个，跳过 ${skipped} 个，失败 ${failed} 个`;
    }

    const results = $('#folder-results');
    results.replaceChildren();
    results.hidden = folderResults.length === 0;
    for (const result of folderResults) {
      const row = document.createElement('div');
      row.className = `folder-result ${result.status}`;
      const path = document.createElement('span');
      path.className = 'folder-result-path';
      path.textContent = result.name && result.name !== result.relativePath
        ? `${result.relativePath} → ${result.name}`
        : result.relativePath;
      const status = document.createElement('small');
      status.textContent = result.status === 'uploaded'
        ? '已上传'
        : result.status === 'skipped'
          ? '已跳过（目标已有同名文件）'
          : `失败：${result.error || '上传未完成'}`;
      row.append(path, status);
      if (result.expiresAt && result.status === 'uploaded') {
        const expires = document.createElement('small');
        expires.className = 'folder-result-expiration';
        expires.dataset.expiresAt = result.expiresAt;
        expires.textContent = expirationText(result.expiresAt);
        row.append(expires);
      }
      results.append(row);
    }
    if (folderShare) {
      const heading = document.createElement('div');
      heading.className = 'folder-share-heading';
      heading.textContent = '文件夹分享';
      results.prepend(heading);
      appendShareDetails(results, folderShare, folderShare.expiresAt || folderShare.expires_at);
    }
  }

  function folderUploadFailure(message, responseReceived = false) {
    folderUploading = false;
    if (responseReceived) folderProgress = 100;
    folderResults = folderFiles.map((file) => ({
      relativePath: folderFilePath(file),
      status: 'error',
      error: message,
    }));
    updateFolderSelection();
  }

  function uploadFolder() {
    const conflict = selectedConflictMode();
    if (!folderFiles.length || !conflict || folderUploading) return;

    let shareExpiry;
    try {
      shareExpiry = readShareExpiry('folder');
    } catch (error) {
      $('#folder-error').textContent = error.message;
      $('#folder-error').hidden = false;
      return;
    }
    const password = readSharePassword();
    $('#folder-error').hidden = true;

    folderUploading = true;
    folderProgress = 0;
    folderResults = [];
    folderShare = null;
    updateFolderSelection();

    const form = new FormData();
    if (password) form.append('password', password);
    for (const file of folderFiles) {
      form.append('paths', folderFilePath(file));
      form.append('files', file, file.name);
    }

    const xhr = new XMLHttpRequest();
    const params = { path: folderDestination, conflict, ...shareExpiry };
    const expiresIn = $('#file-expiry').value;
    if (expiresIn !== 'never') params.expiresIn = expiresIn;
    xhr.open('POST', apiURL('/api/folder-upload', params));
    xhr.withCredentials = true;
    xhr.upload.addEventListener('progress', (event) => {
      if (!event.lengthComputable) return;
      folderProgress = Math.min(99, Math.round((event.loaded / event.total) * 100));
      $('#folder-progress-bar').style.width = `${folderProgress}%`;
      $('#folder-progress-label').textContent = `整体上传进度 ${folderProgress}%`;
    });
    xhr.addEventListener('load', () => {
      if (xhr.status < 200 || xhr.status >= 300) {
        let message = xhr.responseText || `HTTP ${xhr.status}`;
        try {
          const response = JSON.parse(message);
          message = response.error || response.message || message;
        } catch (_) {}
        folderUploadFailure(message, true);
        return;
      }
      let response;
      try {
        response = JSON.parse(xhr.responseText);
      } catch (_) {
        folderUploadFailure('服务器返回了无法读取的结果', true);
        return;
      }
      const results = Array.isArray(response.files) ? response.files : [];
      folderShare = response.shareURL || response.shortURL || response.qrURL ? response : null;
      const resultsByPath = new Map();
      for (const result of results) {
        const path = result.relativePath || '';
        if (!resultsByPath.has(path)) resultsByPath.set(path, []);
        resultsByPath.get(path).push(result);
      }
      folderResults = folderFiles.map((file) => {
        const path = folderFilePath(file);
        const matchingResults = resultsByPath.get(path);
        const result = matchingResults?.shift() || {};
        return {
          relativePath: result.relativePath || path,
          name: result.name || '',
          status: ['uploaded', 'skipped', 'error'].includes(result.status) ? result.status : 'error',
          error: result.error || (result.status ? '' : '服务器未返回此文件的处理结果'),
          expiresAt: result.expiresAt || result.expires_at || response.expiresAt || response.expires_at || '',
        };
      });
      folderUploading = false;
      folderProgress = 100;
      updateFolderSelection();
      const uploadedResults = folderResults.filter((result) => result.status === 'uploaded');
      if (uploadedResults.length) {
        loadFiles();
        const share = normalizeShare(response, folderFiles[0]?.webkitRelativePath?.split('/')[0] || '文件夹分享');
        const publish = share.url
          ? Promise.resolve(addShareResult(`folder-${Date.now()}`, response, share.name))
          : createShare(uploadedResults.map((result) => {
            const relative = result.relativePath || '';
            const pieces = relative.split('/');
            if (result.name) pieces[pieces.length - 1] = result.name;
            return cleanPath([folderDestination, pieces.filter(Boolean).join('/')].filter(Boolean).join('/'));
          }), folderFiles[0]?.webkitRelativePath?.split('/')[0] || '文件夹分享', { shareExpiry, password });
        publish.then(() => {
          $('#folder-error').hidden = true;
          $('#share-error').hidden = true;
          loadRecentTransfers();
          $('#share-results').scrollIntoView({ behavior: 'smooth', block: 'start' });
        }).catch((error) => {
          $('#folder-error').textContent = `文件夹已上传，但分享链接生成失败：${error.message}`;
          $('#folder-error').hidden = false;
        });
      }
    });
    xhr.addEventListener('error', () => folderUploadFailure('网络连接中断'));
    xhr.addEventListener('abort', () => folderUploadFailure('传输已取消'));
    xhr.send(form);
  }

  const folderInput = $('#folder-input');
  const supportsFolderPicker = 'webkitdirectory' in folderInput;
  if (!supportsFolderPicker) {
    $('#folder-choose').hidden = true;
    $('#upload-help').textContent = '此浏览器不支持选择文件夹，可使用“选择文件”一次多选文件。';
  } else {
    $('#upload-help').textContent = '手机或电脑都可一次多选文件，也可选择文件夹保留目录结构。';
  }
  folderInput.addEventListener('change', (event) => {
    const files = [...event.target.files];
    if (files.some((file) => !file.webkitRelativePath)) {
      $('#folder-error').textContent = '浏览器没有提供文件的相对路径，无法保留目录结构。';
      $('#folder-error').hidden = false;
      event.target.value = '';
      return;
    }
    $('#folder-error').hidden = true;
    folderFiles = files;
    folderDestination = currentPath;
    folderResults = [];
    folderProgress = 0;
    document.querySelectorAll('input[name="folder-conflict"]').forEach((input) => { input.checked = false; });
    updateFolderSelection();
    event.target.value = '';
  });
  document.querySelectorAll('input[name="folder-conflict"]').forEach((input) => {
    input.addEventListener('change', updateFolderSelection);
  });
  $('#folder-upload').addEventListener('click', uploadFolder);
  $('#clear-folder').addEventListener('click', () => {
    if (folderUploading) return;
    folderFiles = [];
    folderDestination = '';
    folderResults = [];
    folderProgress = 0;
    document.querySelectorAll('input[name="folder-conflict"]').forEach((input) => { input.checked = false; });
    updateFolderSelection();
  });

  $('#file-input').addEventListener('change', (event) => enqueueFiles(event.target.files));
  $('#refresh').addEventListener('click', () => { loadFiles(); loadTextNotes(); });
  $('#text-note-refresh').addEventListener('click', loadTextNotes);
  $('#text-note-form').addEventListener('submit', async (event) => {
    event.preventDefault();
    const submit = $('#send-text-note');
    const error = $('#text-note-status');
    const text = $('#text-body').value;
    const deviceName = $('#text-device').value.trim();
    if (!text.trim() || !deviceName) return;
    submit.disabled = true;
    error.hidden = true;
    try {
      await requestJSON(apiURL('/api/text-transfer'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ text, deviceName }),
      });
      $('#text-body').value = '';
      try { localStorage.setItem('lanparcel-device-name', deviceName); } catch (_) {}
      await loadTextNotes();
    } catch (failure) {
      error.textContent = `发送便签失败：${failure.message}`;
      error.hidden = false;
    } finally {
      submit.disabled = false;
    }
  });
  $('#text-note-list').addEventListener('click', async (event) => {
    const expand = event.target.closest('.note-expand');
    if (expand) {
      const content = expand.closest('.text-note-card').querySelector('.text-note-content');
      const expanded = content.classList.toggle('expanded');
      expand.textContent = expanded ? '收起' : '展开';
      return;
    }
    const copy = event.target.closest('.note-copy');
    if (copy) {
      await copyTextNote(copy);
      return;
    }
    const remove = event.target.closest('.note-delete');
    if (!remove) return;
    const card = remove.closest('.text-note-card');
    remove.disabled = true;
    $('#text-note-status').hidden = true;
    try {
      const response = await fetch(apiURL(`/api/text-transfer/${encodeURIComponent(card.dataset.noteId)}`), {
        method: 'DELETE',
        credentials: 'same-origin',
      });
      if (!response.ok) throw new Error(await readError(response));
      await loadTextNotes();
    } catch (failure) {
      $('#text-note-status').textContent = `删除便签失败：${failure.message}`;
      $('#text-note-status').hidden = false;
      remove.disabled = false;
    }
  });
  $('#search').addEventListener('input', () => {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(loadFiles, 180);
  });
  $('#search').addEventListener('keydown', (event) => { if (event.key === 'Escape') { event.target.value = ''; loadFiles(); } });
  document.addEventListener('keydown', (event) => {
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') { event.preventDefault(); $('#search').focus(); }
  });
  const dropzone = $('#dropzone');
  dropzone.addEventListener('dragover', (event) => { event.preventDefault(); dropzone.classList.add('dragging'); });
  dropzone.addEventListener('dragleave', (event) => { if (!dropzone.contains(event.relatedTarget)) dropzone.classList.remove('dragging'); });
  dropzone.addEventListener('drop', (event) => { event.preventDefault(); dropzone.classList.remove('dragging'); enqueueFiles(event.dataTransfer.files); });
  $('#clear-uploads').addEventListener('click', () => {
    for (const [id, job] of uploadJobs) if (job.state === 'success') uploadJobs.delete(id);
    updateUploadView();
  });
  $('#clear-selection').addEventListener('click', () => {
    if (archiveDownloading) return;
    selected.clear();
    updateSelection();
  });
  $('#select-all').addEventListener('change', (event) => {
    if (archiveDownloading) return;
    for (const item of entries) {
      if (item.isDir) continue;
      if (event.currentTarget.checked) selected.set(item.path, item);
      else selected.delete(item.path);
    }
    updateSelection();
  });
  $('#share-result-list').addEventListener('click', async (event) => {
    const button = event.target.closest('.share-copy');
    if (button) await copyShareLink(button);
    const manageButton = event.target.closest('.share-manage-extend, .share-manage-close');
    if (manageButton) await manageShare(manageButton);
  });
  $('#recent-transfer-list').addEventListener('click', async (event) => {
    const shareButton = event.target.closest('.recent-transfer-share');
    if (shareButton) {
      const item = recentTransfers.find((entry) => entry.id === shareButton.dataset.recentId);
      if (!item || !item.exists) return;
      shareButton.disabled = true;
      shareButton.textContent = '正在生成…';
      $('#share-error').hidden = true;
      try {
        await createRecentTransferShare(item, readSharePassword());
        $('#share-results').scrollIntoView({ behavior: 'smooth', block: 'start' });
      } catch (failure) {
        $('#share-error').textContent = `再次分享失败：${failure.message}`;
        $('#share-error').hidden = false;
        await loadRecentTransfers();
      } finally {
        if (shareButton.isConnected) {
          shareButton.disabled = !item.exists;
          shareButton.textContent = '再次分享';
        }
      }
      return;
    }

    const removeButton = event.target.closest('.recent-transfer-delete');
    if (!removeButton) return;
    removeButton.disabled = true;
    try {
      await deleteRecentTransfer(removeButton.dataset.recentId);
    } catch (failure) {
      const error = $('#recent-transfers-error');
      error.textContent = `删除最近分享记录失败：${failure.message}`;
      error.hidden = false;
      if (removeButton.isConnected) removeButton.disabled = false;
    }
  });
  $('#refresh-recent-transfers').addEventListener('click', loadRecentTransfers);
  $('#clear-recent-transfers').addEventListener('click', clearRecentTransfers);
  $('#create-share').addEventListener('click', async (event) => {
    const button = event.currentTarget;
    if (!selected.size) return;
    const paths = [...selected.keys()];
    button.disabled = true;
    button.textContent = '正在生成…';
    $('#share-error').hidden = true;
    try {
      await createShare(paths, paths.length === 1 ? paths[0].split('/').pop() : `${paths.length} 个文件`, {
        shareExpiry: readShareExpiry('manual'),
        password: readSharePassword(),
      });
      $('#share-results').scrollIntoView({ behavior: 'smooth', block: 'start' });
    } catch (error) {
      $('#share-error').textContent = `创建分享链接失败：${error.message}`;
      $('#share-error').hidden = false;
    } finally {
      button.disabled = false;
      button.textContent = '创建分享链接';
    }
  });
  $('#file-rows').addEventListener('click', async (event) => {
    const button = event.target.closest('.row-share');
    if (!button) return;
    button.disabled = true;
    const original = button.textContent;
    button.textContent = '生成中…';
    $('#share-error').hidden = true;
    try {
      await createShare([button.dataset.path], button.dataset.name, {
        shareExpiry: readShareExpiry('manual'),
        password: readSharePassword(),
      });
      $('#share-results').scrollIntoView({ behavior: 'smooth', block: 'start' });
    } catch (error) {
      $('#share-error').textContent = `创建分享链接失败：${error.message}`;
      $('#share-error').hidden = false;
    } finally {
      button.disabled = false;
      button.textContent = original;
    }
  });
  $('#download-zip').addEventListener('click', downloadArchive);
  $('#archive-name').addEventListener('input', () => { $('#archive-error').hidden = true; });
  $('#request-form').addEventListener('submit', async (event) => {
    event.preventDefault();
    const submit = event.currentTarget.querySelector('[type="submit"]');
    const error = $('#request-error');
    submit.disabled = true;
    error.hidden = true;
    try {
      await requestJSON(apiURL('/api/requests'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          expiresIn: $('#request-expiry').value,
          dir: $('#request-dir').value.trim(),
        }),
      });
      $('#request-dir').value = '';
      await loadRequests();
    } catch (failure) {
      error.textContent = `创建上传请求失败：${failure.message}`;
      error.hidden = false;
    } finally {
      submit.disabled = false;
    }
  });
  $('#refresh-requests').addEventListener('click', loadRequests);
  $('#request-dir-browse').addEventListener('click', openRequestPicker);
  $('#request-dir-picker-close').addEventListener('click', closeRequestPicker);
  $('#request-dir-picker-cancel').addEventListener('click', closeRequestPicker);
  $('#request-dir-picker-select').addEventListener('click', () => {
    $('#request-dir').value = requestPickerPath;
    closeRequestPicker();
  });
  $('#request-dir-list').addEventListener('click', (event) => {
    const entry = event.target.closest('.request-dir-entry');
    if (entry) loadRequestPicker(entry.dataset.path);
  });
  $('#request-dir-picker').addEventListener('click', (event) => {
    if (event.target === event.currentTarget) closeRequestPicker();
  });
  document.addEventListener('keydown', (event) => {
    const picker = $('#request-dir-picker');
    if (picker.hidden) return;
    if (event.key === 'Escape') {
      closeRequestPicker();
      return;
    }
    if (event.key !== 'Tab') return;
    const dialog = picker.querySelector('.request-dir-dialog');
    const focusable = [...dialog.querySelectorAll('button:not([disabled]), a[href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])')]
      .filter((element) => element.getClientRects().length);
    if (!focusable.length) {
      event.preventDefault();
      dialog.focus();
      return;
    }
    const first = focusable[0];
    const last = focusable[focusable.length - 1];
    if (event.shiftKey && (document.activeElement === first || !dialog.contains(document.activeElement))) {
      event.preventDefault();
      last.focus();
    } else if (!event.shiftKey && (document.activeElement === last || !dialog.contains(document.activeElement))) {
      event.preventDefault();
      first.focus();
    }
  });
  $('#request-list').addEventListener('click', async (event) => {
    const copy = event.target.closest('.request-copy');
    if (copy) {
      const url = copy.dataset.url;
      try {
        if (navigator.clipboard?.writeText) await navigator.clipboard.writeText(url);
        else {
          const input = document.createElement('textarea');
          input.value = url;
          input.style.position = 'fixed';
          input.style.opacity = '0';
          document.body.append(input);
          input.select();
          document.execCommand('copy');
          input.remove();
        }
        copy.textContent = '已复制';
        window.setTimeout(() => { copy.textContent = '复制链接'; }, 1600);
      } catch (_) {
        $('#request-error').textContent = '复制失败，请手动选择链接复制。';
        $('#request-error').hidden = false;
      }
      return;
    }
    const refresh = event.target.closest('.request-refresh-files');
    if (refresh) {
      await refreshRequestFiles(refresh.dataset.requestId, refresh);
      return;
    }
    const close = event.target.closest('.request-close');
    if (!close) return;
    close.disabled = true;
    $('#request-error').hidden = true;
    try {
      const response = await fetch(apiURL(`/api/requests/${encodeURIComponent(close.dataset.requestId)}`), {
        method: 'DELETE',
        credentials: 'same-origin',
      });
      if (!response.ok) throw new Error(await readError(response));
      await loadRequests();
    } catch (failure) {
      $('#request-error').textContent = `关闭上传请求失败：${failure.message}`;
      $('#request-error').hidden = false;
      close.disabled = false;
    }
  });
  window.setInterval(() => {
    if (!document.hidden) loadRequests();
  }, 10000);
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) {
      loadRequests();
      loadRecentTransfers();
      refreshExpirationLabels();
    }
  });
  $('#receive-address-copy').addEventListener('click', async (event) => {
    const button = event.currentTarget;
    const status = $('#receive-address-status');
    status.classList.remove('is-error');
    try {
      if (!navigator.clipboard?.writeText) throw new Error('Clipboard API unavailable');
      await navigator.clipboard.writeText(receiveAddressURL);
      button.textContent = '已复制';
      status.textContent = '接收地址已复制。';
    } catch (_) {
      const input = $('#receive-address-url');
      input.focus();
      input.select();
      status.textContent = '无法自动复制，请手动复制已选中的地址。';
    }
    status.hidden = false;
    window.setTimeout(() => { button.textContent = '复制地址'; }, 1800);
  });
  $('#receive-address-qr').addEventListener('error', () => {
    if (!receiveAddressURL) return;
    const status = $('#receive-address-status');
    status.hidden = false;
    status.classList.remove('is-error');
    status.textContent = '二维码暂不可用，请复制地址到手机浏览器。';
    $('#receive-address-qr').hidden = true;
  });
  refreshExpirationLabels();
  window.setInterval(refreshExpirationLabels, 60000);
  try { $('#text-device').value = localStorage.getItem('lanparcel-device-name') || ''; } catch (_) {}
  $('#text-device').addEventListener('change', (event) => {
    try { localStorage.setItem('lanparcel-device-name', event.target.value.trim()); } catch (_) {}
  });
  loadFiles();
  loadRequests();
  loadRecentTransfers();
  loadReceiveAddress();
})();
