(() => {
  const $ = (selector) => document.querySelector(selector);
  const shareID = decodeURIComponent(location.pathname.replace(/\/$/, '').split('/').pop() || '');
  const pageError = $('#share-page-error');
  let expiryTimer = 0;
  let shareFiles = [];
  let selectedFileIndexes = new Set();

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

  function formatTotalSize(bytes) {
    return bytes ? formatSize(bytes) : '0 B';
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

  function setPrintCard(title, address, qrURL) {
    $('#print-card-title').textContent = title || '文件分享';
    $('#print-card-address').textContent = address || '';
    const qr = $('#print-card-qr');
    qr.src = qrURL || '';
    qr.alt = `${title || '文件分享'}二维码`;
    $('#print-card-panel').hidden = !qrURL || !address;
    $('#print-card-status').textContent = '';
  }

  function wrapCanvasText(context, text, maxWidth) {
    const lines = [];
    let line = '';
    for (const character of String(text || '')) {
      const next = line + character;
      if (line && context.measureText(next).width > maxWidth) {
        lines.push(line);
        line = character;
      } else {
        line = next;
      }
    }
    if (line || !lines.length) lines.push(line);
    return lines;
  }

  function drawCanvasText(context, text, x, y, maxWidth, lineHeight, maxLines) {
    const lines = wrapCanvasText(context, text, maxWidth);
    const visible = lines.slice(0, maxLines);
    if (lines.length > maxLines && visible.length) {
      let last = visible[visible.length - 1];
      while (last && context.measureText(`${last}…`).width > maxWidth) last = last.slice(0, -1);
      visible[visible.length - 1] = `${last}…`;
    }
    visible.forEach((line, index) => context.fillText(line, x, y + index * lineHeight));
  }

  function downloadPrintCard() {
    const image = $('#print-card-qr');
    const status = $('#print-card-status');
    if (!image.complete || !image.naturalWidth) {
      status.textContent = '二维码还在加载，请稍后再试。';
      return;
    }
    const title = $('#print-card-title').textContent || '文件分享';
    const address = $('#print-card-address').textContent || '';
    const canvas = document.createElement('canvas');
    canvas.width = 1400;
    canvas.height = 820;
    const context = canvas.getContext('2d');
    context.fillStyle = '#f5f8f6';
    context.fillRect(0, 0, canvas.width, canvas.height);
    context.fillStyle = '#ffffff';
    context.strokeStyle = '#dce8df';
    context.lineWidth = 3;
    context.beginPath();
    if (typeof context.roundRect === 'function') {
      context.roundRect(24, 24, canvas.width - 48, canvas.height - 48, 26);
    } else {
      context.rect(24, 24, canvas.width - 48, canvas.height - 48);
    }
    context.fill();
    context.stroke();

    const qrSize = 520;
    context.drawImage(image, 90, 150, qrSize, qrSize);
    context.fillStyle = '#39815d';
    context.font = '600 28px sans-serif';
    context.fillText('LANPARCEL 文件分享', 700, 150);
    context.fillStyle = '#20392a';
    context.font = '700 54px sans-serif';
    drawCanvasText(context, title, 700, 240, 590, 70, 2);
    context.fillStyle = '#748279';
    context.font = '400 26px sans-serif';
    context.fillText('接收地址', 700, 405);
    context.fillStyle = '#293b30';
    context.font = '400 30px sans-serif';
    drawCanvasText(context, address, 700, 460, 590, 44, 4);
    context.fillStyle = '#748279';
    context.font = '400 23px sans-serif';
    drawCanvasText(context, '使用手机扫码，或在局域网设备的浏览器中打开上方地址。', 700, 670, 590, 36, 2);

    canvas.toBlob((blob) => {
      if (!blob) {
        status.textContent = '生成 PNG 失败，请重试。';
        return;
      }
      const link = document.createElement('a');
      const href = URL.createObjectURL(blob);
      link.href = href;
      link.download = 'lanparcel-分享卡片.png';
      link.click();
      window.setTimeout(() => URL.revokeObjectURL(href), 1000);
      status.textContent = '分享卡片已下载';
      window.setTimeout(() => { status.textContent = ''; }, 2400);
    }, 'image/png');
  }

  function printCard() {
    window.print();
  }

  function showExpiredState(expiry, closed = false) {
    window.clearInterval(expiryTimer);
    expiryTimer = 0;
    const status = closed ? '分享已结束' : '分享已到期';
    $('#share-title').textContent = status;
    $('#share-summary').textContent = closed
      ? '创建者已提前结束此分享，当前无法获取内容。'
      : '此分享已到期，当前无法获取内容。';
    pageError.textContent = '请联系分享创建者获取新的分享链接。';
    pageError.hidden = false;
    pageError.classList.remove('notice-info');
    pageError.classList.add('notice-error');

    const shareCard = $('#public-share');
    if (shareCard.hidden) return;

    $('#share-expiry').textContent = closed
      ? '此分享已被创建者提前结束'
      : expiry
        ? `分享已到期 · 到期时间：${formatDate(expiry)}（本地时间）`
        : '此分享已到期';
    $('#share-countdown').textContent = closed ? '分享状态：已结束' : '剩余有效时间：已到期';
    $('#download-all').hidden = true;
    $('#share-selection-toolbar').hidden = true;
    $('#print-card-panel').hidden = true;
    $('#public-share-text').textContent = '';
    $('#public-share-text').hidden = true;
    renderFiles([], closed ? '分享已结束，下载入口已关闭。' : '分享已到期，下载入口已关闭。');
    disableLink($('#public-share-qr-link'));
    $('#public-share-qr').removeAttribute('src');
    $('#public-share-qr').alt = `${status}，二维码不可用`;
    disableLink($('#download-qr'));
    $('#download-qr').textContent = `${status}，二维码不可下载`;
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
    shareFiles = files;
    selectedFileIndexes = new Set();
    list.replaceChildren();
    files.forEach((file, index) => {
      const row = document.createElement('article');
      row.className = 'public-share-file';
      const selectLabel = document.createElement('label');
      selectLabel.className = 'public-share-file-select';
      const checkbox = document.createElement('input');
      checkbox.type = 'checkbox';
      checkbox.className = 'public-share-file-checkbox';
      checkbox.value = String(index);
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
      checkbox.setAttribute('aria-label', `选择 ${name.textContent}`);
      checkbox.addEventListener('change', () => {
        if (checkbox.checked) selectedFileIndexes.add(index);
        else selectedFileIndexes.delete(index);
        updateSelectionSummary();
      });
      selectLabel.append(checkbox);
      row.append(selectLabel, info, download);
      list.append(row);
    });
    $('#share-selection-toolbar').hidden = files.length === 0;
    updateSelectionSummary();
    if (!files.length && emptyMessage) {
      const empty = document.createElement('p');
      empty.className = 'public-share-empty';
      empty.textContent = emptyMessage;
      list.append(empty);
    }
  }

  function updateSelectionSummary() {
    const selected = Array.from(selectedFileIndexes).filter((index) => index >= 0 && index < shareFiles.length);
    const selectedSize = selected.reduce((total, index) => {
      const size = Number(shareFiles[index]?.size || 0);
      return total + (Number.isFinite(size) && size > 0 ? size : 0);
    }, 0);
    $('#selected-files-summary').textContent = `已选择 ${selected.length} 项 · ${formatTotalSize(selectedSize)}`;
    const selectAll = $('#select-all-files');
    selectAll.checked = shareFiles.length > 0 && selected.length === shareFiles.length;
    selectAll.indeterminate = selected.length > 0 && selected.length < shareFiles.length;
  }

  function showDownloadError(message) {
    pageError.textContent = message;
    pageError.hidden = false;
    pageError.classList.remove('notice-info');
    pageError.classList.add('notice-error');
  }

  async function downloadSelectedFiles() {
    const indices = Array.from(selectedFileIndexes).sort((left, right) => left - right);
    if (!indices.length) {
      window.alert('请至少选择一个文件再打包下载。');
      return;
    }

    const button = $('#download-selected');
    button.disabled = true;
    button.textContent = '正在打包…';
    try {
      const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}/zip`, {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ files: indices }),
      });
      if (response.status === 410) {
        showExpiredState();
        return;
      }
      if (!response.ok) throw new Error(await errorMessage(response));

      const archive = await response.blob();
      const url = URL.createObjectURL(archive);
      const link = document.createElement('a');
      link.href = url;
      link.download = 'lanparcel-所选文件.zip';
      document.body.append(link);
      link.click();
      link.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      pageError.hidden = true;
    } catch (error) {
      showDownloadError(error.message || '打包下载失败，请稍后重试。');
    } finally {
      button.disabled = false;
      button.textContent = '打包下载所选文件';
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
    const isTextShare = share.type === 'text';
    $('#share-summary').textContent = isTextShare
      ? '文字分享 · 可用手机扫码打开并查看内容'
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
    const textContent = $('#public-share-text');
    textContent.textContent = isTextShare ? (share.text || '') : '';
    textContent.hidden = !isTextShare;
    if (isTextShare) renderFiles([], null);
    else renderFiles(files);
    $('#public-share').hidden = false;
    setPrintCard(share.name || (textShare ? '文字分享' : '文件分享'), shortURL, qrURL);

    const reachedExpiry = expiry && !Number.isNaN(expiry.getTime()) && expiry.getTime() <= Date.now();
    if (share.expired || share.closed) {
      showExpiredState(reachedExpiry ? expiry : null, share.closed && !reachedExpiry);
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
  $('#select-all-files').addEventListener('change', (event) => {
    const checked = event.currentTarget.checked;
    selectedFileIndexes = new Set(checked ? shareFiles.map((_, index) => index) : []);
    $('#public-share-files').querySelectorAll('.public-share-file-checkbox').forEach((checkbox) => {
      checkbox.checked = checked;
    });
    updateSelectionSummary();
  });
  $('#download-selected').addEventListener('click', downloadSelectedFiles);
  const copySharedTextButton = $('#copy-shared-text');
  if (copySharedTextButton) copySharedTextButton.addEventListener('click', copySharedText);
  $('#print-share-card').addEventListener('click', printCard);
  $('#download-share-card').addEventListener('click', downloadPrintCard);
  loadShare().catch((error) => {
    $('#share-title').textContent = '无法打开此分享';
    $('#share-summary').textContent = '';
    pageError.textContent = error.message || '读取分享信息失败，请确认链接仍在有效期内。';
    pageError.hidden = false;
  });
})();
