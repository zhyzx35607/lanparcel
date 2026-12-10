(() => {
  const $ = (selector) => document.querySelector(selector);
  const shareID = decodeURIComponent(location.pathname.replace(/\/$/, '').split('/').pop() || '');
  const pageError = $('#share-page-error');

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
      hour: '2-digit', minute: '2-digit',
    }).format(date);
  }

  async function errorMessage(response) {
    const body = await response.text();
    if (!body) return `请求失败（HTTP ${response.status}）`;
    try {
      const payload = JSON.parse(body);
      return payload.error || payload.message || body;
    } catch (_) { return body; }
  }

  function renderFiles(files) {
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
      empty.textContent = '此分享中没有可下载的文件。';
      list.append(empty);
    }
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
    if (!response.ok) throw new Error(await errorMessage(response));
    const share = await response.json();
    const shortURL = absoluteURL(share.url || share.shareURL || share.share_url, `/s/${encodeURIComponent(shareID)}`);
    const qrURL = absoluteURL(share.qrURL || share.qr_url, `/s/${encodeURIComponent(shareID)}/qr.png`);
    const zipURL = absoluteURL(share.zipURL || share.zip_url, `/s/${encodeURIComponent(shareID)}/zip`);
    const files = Array.isArray(share.files) ? share.files : [];

    document.title = `${share.name || '文件分享'} · Lanparcel`;
    $('#share-title').textContent = share.name || '文件分享';
    const count = Number(share.itemCount ?? share.item_count ?? files.length);
    $('#share-summary').textContent = `共 ${count} 项 · 可用手机扫码打开，也可点击下方链接下载`;
    $('#public-share-url').value = shortURL;
    $('#share-expiry').textContent = share.expiresAt || share.expires_at
      ? `有效期至 ${formatDate(share.expiresAt || share.expires_at)}`
      : '此分享不限期';

    const qrLink = $('#public-share-qr-link');
    const qrImage = $('#public-share-qr');
    qrLink.href = qrURL;
    qrImage.src = qrURL;
    $('#download-qr').href = qrURL;
    const downloadAll = $('#download-all');
    downloadAll.href = zipURL;
    downloadAll.hidden = files.length < 2;
    renderFiles(files);
    $('#public-share').hidden = false;
  }

  $('#copy-public-share').addEventListener('click', copyLink);
  loadShare().catch((error) => {
    $('#share-title').textContent = '无法打开此分享';
    $('#share-summary').textContent = '';
    pageError.textContent = error.message || '读取分享信息失败，请确认链接仍在有效期内。';
    pageError.hidden = false;
  });
})();
