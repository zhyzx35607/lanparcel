(() => {
  const $ = (selector) => document.querySelector(selector);
  const shareID = location.pathname.split('/').filter(Boolean).at(-1) || '';
  const loading = $('#share-loading');
  const content = $('#share-content');
  const errorBox = $('#share-error');
  const tools = $('.share-tools');
  const qr = $('#share-qr');
  const copyButton = $('#share-copy');
  let shortURL = '';

  function formatSize(bytes) {
    const size = Number(bytes) || 0;
    if (size < 1024) return `${size} B`;
    const units = ['KB', 'MB', 'GB', 'TB'];
    let value = size;
    let unit = -1;
    do { value /= 1024; unit += 1; } while (value >= 1024 && unit < units.length - 1);
    return `${value.toFixed(value >= 10 ? 1 : 2)} ${units[unit]}`;
  }

  function formatDate(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return '时间未知';
    return new Intl.DateTimeFormat('zh-CN', {
      year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit',
    }).format(date);
  }

  function setFailure(message) {
    loading.hidden = true;
    content.hidden = true;
    tools.hidden = true;
    errorBox.textContent = message;
    errorBox.hidden = false;
  }

  function renderFiles(files) {
    const list = $('#share-files');
    list.replaceChildren();
    for (const file of files) {
      const row = document.createElement('article');
      row.className = 'share-file-row';
      const info = document.createElement('div');
      info.className = 'share-file-info';
      const name = document.createElement('strong');
      name.textContent = file.name || file.path || '未命名文件';
      name.title = name.textContent;
      const metadata = document.createElement('span');
      metadata.textContent = formatSize(file.size);
      if (file.expiresAt) metadata.textContent += ` · ${formatDate(file.expiresAt)} 到期`;
      info.append(name, metadata);

      const download = document.createElement('a');
      download.className = 'button button-secondary share-file-download';
      download.href = new URL(file.downloadURL || '#', location.origin).href;
      download.textContent = '下载';
      download.setAttribute('aria-label', `下载 ${name.textContent}`);
      row.append(info, download);
      list.append(row);
    }
  }

  function showCopyStatus(message) {
    const status = $('#share-copy-status');
    status.textContent = message;
    status.hidden = false;
    window.clearTimeout(showCopyStatus.timer);
    showCopyStatus.timer = window.setTimeout(() => { status.hidden = true; }, 2600);
  }

  async function copyLink() {
    try {
      if (!navigator.clipboard?.writeText) throw new Error('当前浏览器不支持直接复制');
      await navigator.clipboard.writeText(shortURL);
      showCopyStatus('短链接已复制');
    } catch (_) {
      const field = document.createElement('textarea');
      field.className = 'share-copy-fallback';
      field.value = shortURL;
      field.readOnly = true;
      field.setAttribute('aria-label', '可复制的分享短链接');
      document.body.append(field);
      field.focus();
      field.select();
      showCopyStatus('链接已选中，请使用设备的复制操作');
      window.setTimeout(() => field.remove(), 5000);
    }
  }

  async function loadShare() {
    if (!shareID) {
      setFailure('分享链接无效或已失效。');
      return;
    }
    try {
      const response = await fetch(`/api/share/${encodeURIComponent(shareID)}`, { credentials: 'same-origin' });
      if (!response.ok) {
        let message = '读取分享内容失败，请检查链接是否有效。';
        try {
          const body = await response.json();
          if (body.error || body.message) message = body.error || body.message;
        } catch (_) {}
        throw new Error(message);
      }
      const data = await response.json();
      const files = Array.isArray(data.files) ? data.files : [];
      if (!files.length) throw new Error('此分享中没有可下载的文件。');

      const rawURL = data.shortURL || data.shareURL || `/s/${encodeURIComponent(shareID)}`;
      shortURL = new URL(rawURL, location.origin).href;
      const link = $('#share-short-link');
      link.href = shortURL;
      link.textContent = shortURL;
      link.title = shortURL;
      link.target = '_blank';
      link.rel = 'noreferrer';

      const qrURL = new URL(data.qrURL || `/api/share/${encodeURIComponent(shareID)}/qr.png`, location.origin).href;
      qr.src = qrURL;
      $('#share-qr-download').href = qrURL;
      $('#share-download-all').href = `/share-download/${encodeURIComponent(shareID)}`;
      $('#share-file-count').textContent = `${files.length} 个文件`;
      $('#share-expiration').textContent = data.expiresAt
        ? `有效期至 ${formatDate(data.expiresAt)}`
        : '有效期：不限期';
      renderFiles(files);
      loading.hidden = true;
      content.hidden = false;
      tools.hidden = false;
    } catch (failure) {
      setFailure(failure.message || '读取分享内容失败，请稍后重试。');
    }
  }

  copyButton.addEventListener('click', copyLink);
  qr.addEventListener('error', () => {
    qr.alt = '二维码暂时无法加载，请刷新页面重试';
    showCopyStatus('二维码暂时无法加载，请刷新页面重试');
  });
  loadShare();
})();
