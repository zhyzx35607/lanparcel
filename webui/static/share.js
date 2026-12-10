(() => {
  const $ = (selector) => document.querySelector(selector);
  const shareID = decodeURIComponent(location.pathname.replace(/\/$/, '').split('/').pop() || '');
  const pageError = $('#share-page-error');
  let expiryTimer = 0;

  function absoluteURL(value, fallback = '') {
    try { return new URL(value || fallback, location.origin).href; }
    catch (_) { return ''; }
  }

  function formatSize(bytes) {
    if (!bytes) return '—';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let value = Number(bytes);
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1; }
    return `${unit ? value.toFixed(value >= 10 ? 1 : 2) : value} ${units[unit]}`;
  }

  function formatDate(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return value || '';
    return new Intl.DateTimeFormat('zh-CN', {
      year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
    }).format(date);
  }

  function formatRemaining(milliseconds) {
    const seconds = Math.max(0, Math.ceil(milliseconds / 1000));
    const days = Math.floor(seconds / 86400);
    const hours = Math.floor((seconds % 86400) / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);
    const rest = seconds % 60;
    const parts = [];
    if (days) parts.push(`${days} 天`);
    if (hours || days) parts.push(`${hours} 小时`);
    if (minutes || hours || days) parts.push(`${minutes} 分钟`);
    parts.push(`${rest} 秒`);
    return parts.join(' ');
  }

  function disableLink(link) {
    link.removeAttribute('href');
    link.setAttribute('aria-disabled', 'true');
    link.setAttribute('tabindex', '-1');
  }

  function showExpiredState(expiry, closed = false) {
    window.clearInterval(expiryTimer);
    expiryTimer = 0;
    $('#share-title').textContent = '分享已失效';
    $('#share-summary').textContent = closed
      ? '创建者已提前结束此分享，当前无法查看内容。'
      : '此分享已到期，当前无法查看内容。';
    pageError.textContent = '请联系分享创建者获取新的分享链接。';
    pageError.hidden = false;
    pageError.classList.remove('notice-info');
    pageError.classList.add('notice-error');

    const shareCard = $('#public-share');
    if (shareCard.hidden) return;

    $('#share-expiry').textContent = expiry
      ? `${closed ? '此分享已结束' : '此分享已失效'} · 到期时间：${formatDate(expiry)}（本地时间）`
      : closed ? '此分享已被创建者提前结束' : '此分享已失效';
    $('#share-countdown').textContent = '剩余有效时间：已结束';
    $('#public-share-text-panel').hidden = true;
    $('#public-share-text').textContent = '';
    $('#copy-shared-text').disabled = true;
    $('#download-all').hidden = true;
    renderFiles([], '分享已失效，下载入口已关闭。');
    disableLink($('#public-share-qr-link'));
    $('#public-share-qr').removeAttribute('src');
    $('#public-share-qr').alt = '分享已失效，二维码不可用';
    disableLink($('#download-qr'));
    $('#download-qr').textContent = '分享失效，二维码不可下载';
  }

  async function errorMessage(response) {
    const body = await response.text();
    if (!body) return `请求失败（HTTP ${response.status}）`;
    try {
      const payload = JSON.parse(body);
      return payload.error || payload.message || body;
    } catch (_) { return body; }
  }

  function renderFiles(files, emptyMessage = '此分享中没有可下载的文件。') {
    const list = $('#public-share-files');
    list.replaceChildren();
    for (const file of files) {
      const row = document.createElement('article');
      row.className = 'public-share-file';
      const info = document.createElement('div');
      info.className = 'public-share-file-info';
      const name = document.createElement('strong');
      name.textContent = file.name || '未命名文件';
      name.title = name.textContent;
      const size = document.createElement('span');
      size.textContent = formatSize(Number(file.size || 0));
      info.append(name, size);
      const download = document.createElement('a');
      download.className = 'button button-secondary';
      download.href = absoluteURL(file.downloadURL || file.downloadUrl || file.download_url);
      download.textContent = '下载';
      download.setAttribute('aria-label', `下载 ${name.textContent}`);
      row.append(info, download);
      list.append(row);
    }
    if (!files.length) {
      const empty = document.createElement('p');
      empty.className = 'public-share-empty';
      empty.textContent = emptyMessage;
      list.append(empty);
    }
  }

  function getTextShare(share) {
    if (!['text', 'link', 'code'].includes(share.type) || typeof share.content !== 'string') return null;
    return {
      content: share.content,
      isCode: share.type === 'code',
      kind: share.type === 'code' ? '代码片段' : share.type === 'link' ? '网址' : '文字',
    };
  }

  async function copySharedText() {
    const button = $('#copy-shared-text');
    const status = $('#copy-shared-text-status');
    const content = $('#public-share-text').textContent;
    try {
      if (!navigator.clipboard?.writeText) throw new Error('当前浏览器不支持直接复制');
      await navigator.clipboard.writeText(content);
      status.textContent = '已复制到剪贴板';
    } catch (_) {
      const selection = document.createElement('textarea');
      selection.value = content;
      selection.setAttribute('readonly', '');
      selection.className = 'clipboard-fallback';
      document.body.append(selection);
      selection.select();
      let copied = false;
      try { copied = document.execCommand('copy'); } catch (_) { copied = false; }
      selection.remove();
      if (copied) {
        status.textContent = '已复制到剪贴板';
      } else {
        const range = document.createRange();
        range.selectNodeContents($('#public-share-text'));
        const selectedText = window.getSelection();
        selectedText.removeAllRanges();
        selectedText.addRange(range);
        status.textContent = '内容已选中，请使用设备的复制操作';
      }
    }
    button.textContent = status.textContent === '已复制到剪贴板' ? '已复制' : '复制内容';
    window.setTimeout(() => { button.textContent = '复制内容'; }, 1800);
  }

  async function copyLink() {
    const input = $('#public-share-url');
    const button = $('#copy-public-share');
    try {
      if (!navigator.clipboard?.writeText) throw new Error('当前浏览器不支持直接复制');
      await navigator.clipboard.writeText(input.value);
      button.textContent = '已复制';
    } catch (_) {
      input.focus();
      input.select();
      button.textContent = '链接已选中';
      pageError.textContent = '链接已选中，请使用设备的复制操作。';
      pageError.hidden = false;
      pageError.classList.remove('notice-error');
      pageError.classList.add('notice-info');
    }
    window.setTimeout(() => { button.textContent = '复制链接'; }, 1800);
  }

  async function loadShare() {
    if (!shareID) throw new Error('分享链接无效');
    const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}`, { credentials: 'same-origin' });
    if (response.status === 410) {
      showExpiredState();
      return;
    }
    if (!response.ok) throw new Error(await errorMessage(response));
    const share = await response.json();
    const shortURL = absoluteURL(share.url || share.shareURL || share.share_url, `/s/${encodeURIComponent(shareID)}`);
    const qrURL = absoluteURL(share.qrURL || share.qr_url, `/s/${encodeURIComponent(shareID)}/qr.png`);
    const zipURL = absoluteURL(share.zipURL || share.zip_url, `/s/${encodeURIComponent(shareID)}/zip`);
    const files = Array.isArray(share.files) ? share.files : [];
    const textShare = getTextShare(share);

    document.title = `${share.name || (textShare ? '文字分享' : '文件分享')} · Lanparcel`;
    $('#share-title').textContent = share.name || (textShare ? '文字分享' : '文件分享');
    const count = Number(share.itemCount ?? share.item_count ?? files.length);
    $('#share-summary').textContent = textShare
      ? '可直接阅读或复制这段内容，也可以用手机扫码打开'
      : `共 ${count} 项 · 可用手机扫码打开，也可点击下方链接下载`;
    $('#public-share-url').value = shortURL;
    const expiresAt = share.expiresAt || share.expires_at;
    const expiry = expiresAt ? new Date(expiresAt) : null;
    if (expiry) {
      $('#share-expiry').textContent = Number.isNaN(expiry.getTime())
        ? '到期时间暂时无法读取'
        : `到期时间：${formatDate(expiry)}（本地时间）`;
    } else {
      $('#share-expiry').textContent = '此分享不限期';
    }

    const qrLink = $('#public-share-qr-link');
    const qrImage = $('#public-share-qr');
    qrLink.href = qrURL;
    qrImage.src = qrURL;
    $('#download-qr').href = qrURL;
    const downloadAll = $('#download-all');
    downloadAll.href = zipURL;
    downloadAll.hidden = files.length < 2;
    renderFiles(files);
    const textPanel = $('#public-share-text-panel');
    const filesList = $('#public-share-files');
    if (textShare) {
      const text = $('#public-share-text');
      text.textContent = textShare.content;
      text.classList.toggle('is-code', textShare.isCode);
      $('#public-share-text-kind').textContent = textShare.kind;
      $('#public-share-content-heading').textContent = textShare.isCode ? '代码片段' : '分享文字';
      textPanel.hidden = false;
      filesList.hidden = true;
      $('#download-all').hidden = true;
    } else {
      textPanel.hidden = true;
      filesList.hidden = false;
      $('#public-share-content-heading').textContent = '分享文件';
    }
    $('#public-share').hidden = false;

    if (share.closed) {
      showExpiredState(expiry && !Number.isNaN(expiry.getTime()) ? expiry : null, true);
      return;
    }

    const countdown = $('#share-countdown');
    if (!expiry) {
      countdown.textContent = '';
      return;
    }
    if (Number.isNaN(expiry.getTime()) || expiry.getTime() <= Date.now()) {
      showExpiredState(Number.isNaN(expiry.getTime()) ? null : expiry);
      return;
    }
    const updateCountdown = () => {
      const remaining = expiry.getTime() - Date.now();
      if (remaining <= 0) {
        showExpiredState(expiry);
        return;
      }
      countdown.textContent = `剩余有效时间：${formatRemaining(remaining)}`;
    };
    updateCountdown();
    expiryTimer = window.setInterval(updateCountdown, 1000);
  }

  $('#copy-public-share').addEventListener('click', copyLink);
  $('#copy-shared-text').addEventListener('click', copySharedText);
  loadShare().catch((error) => {
    $('#share-title').textContent = '无法打开此分享';
    $('#share-summary').textContent = '';
    pageError.textContent = error.message || '读取分享信息失败，请确认链接仍在有效期内。';
    pageError.hidden = false;
  });
})();
