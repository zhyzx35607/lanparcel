(() => {
  const $ = (selector) => document.querySelector(selector);
  const shareID = decodeURIComponent(location.pathname.replace(/\/$/, '').split('/').pop() || '');
  const pageError = $('#share-page-error');
  let expiryTimer = 0;
  let shareFiles = [];
  let shareFileFilter = '';
  let activeFileTextPreview = null;
  let fileTextPreviewRequest = 0;
  let shareNoLongerAvailable = false;
  let imageGalleryEntries = [];
  let imageGalleryPosition = -1;
  let imageGalleryOpener = null;
  let imageGalleryRequest = 0;
  const queuedIndices = new Set();
  const resumableDownloads = new Map();
  let resumableRestoreGeneration = 0;

  function absoluteURL(value, fallback = '') {
    try { return new URL(value || fallback, location.origin).href; }
    catch (_) { return ''; }
  }

  function formatSize(bytes) {
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let value = Number(bytes);
    if (!Number.isFinite(value) || value < 0) return '—';
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1; }
    return `${unit ? value.toFixed(value >= 10 ? 1 : 2) : value} ${units[unit]}`;
  }

  function fileName(file) {
    return file.name || '未命名文件';
  }

  function fileSize(file) {
    const size = Number(file.size);
    return Number.isFinite(size) && size > 0 ? size : 0;
  }

  function fileURL(file) {
    const value = file.downloadURL || file.downloadUrl || file.download_url;
    return value ? absoluteURL(value) : '';
  }

  function resumableTransferID(index) {
    return `public-share:${shareID}:${index}`;
  }

  function resumableFileSize(file) {
    const size = Number(file.size);
    return Number.isSafeInteger(size) && size >= 0 ? size : null;
  }

  function resumableState(index, file) {
    let state = resumableDownloads.get(index);
    if (!state) {
      state = { status: 'idle', offset: 0, size: resumableFileSize(file) || 0, message: '', controller: null };
      resumableDownloads.set(index, state);
    }
    return state;
  }

  function updateResumableControls(index) {
    const row = document.querySelector(`[data-share-file-row="${index}"]`);
    const file = shareFiles[index];
    if (!row || !file) return;
    const previous = row.querySelector('.share-file-resumable');
    if (previous) previous.replaceWith(createResumableControls(index, file));
  }

  function createResumableControls(index, file) {
    const state = resumableState(index, file);
    const controls = document.createElement('div');
    controls.className = 'share-file-resumable';

    const status = document.createElement('p');
    status.className = 'share-file-resumable-status';
    status.setAttribute('role', 'status');
    status.setAttribute('aria-live', 'polite');
    status.classList.toggle('is-error', state.status === 'error');
    status.textContent = state.message || '支持暂停后继续，进度保存在本机。';
    controls.append(status);

    if (state.status !== 'idle') {
      const size = resumableFileSize(file) || 0;
      const offset = Math.min(size, Math.max(0, Number(state.offset) || 0));
      const progress = document.createElement('progress');
      progress.className = 'share-file-resumable-progress';
      progress.max = 100;
      progress.value = size === 0 ? 100 : Math.floor((offset / size) * 100);
      progress.setAttribute('aria-label', `下载进度 ${fileName(file)}`);
      controls.append(progress);
    }

    const actions = document.createElement('div');
    actions.className = 'share-file-resumable-actions';
    if (state.status === 'downloading') {
      const pause = document.createElement('button');
      pause.className = 'button button-secondary';
      pause.type = 'button';
      pause.dataset.downloadAction = 'pause';
      const isPausing = Boolean(state.controller?.signal.aborted);
      pause.textContent = isPausing ? '正在暂停…' : '暂停';
      pause.disabled = isPausing;
      pause.addEventListener('click', () => pauseResumableDownload(index));
      actions.append(pause);
    } else if (state.status === 'clearing') {
      const clearing = document.createElement('button');
      clearing.className = 'button button-secondary';
      clearing.type = 'button';
      clearing.textContent = '正在清除…';
      clearing.disabled = true;
      actions.append(clearing);
    } else {
      const start = document.createElement('button');
      start.className = 'button button-secondary';
      start.type = 'button';
      start.dataset.downloadAction = 'start';
      start.textContent = state.status === 'complete'
        ? '再次保存'
        : state.offset > 0 ? '继续下载' : '分片下载';
      start.addEventListener('click', () => startResumableDownload(index, file));
      actions.append(start);
    }

    if (state.status !== 'idle' && state.status !== 'downloading') {
      const clear = document.createElement('button');
      clear.className = 'text-button';
      clear.type = 'button';
      clear.dataset.downloadAction = 'clear';
      clear.textContent = '清除进度';
      clear.addEventListener('click', () => clearResumableDownload(index, file));
      actions.append(clear);
    }
    controls.append(actions);
    return controls;
  }

  async function startResumableDownload(index, file) {
    const state = resumableState(index, file);
    if (state.status === 'downloading' || state.status === 'clearing') return;
    const url = fileURL(file);
    const size = resumableFileSize(file);
    const helper = window.LanparcelResumableDownload;
    if (!url || size === null || !helper?.run) {
      state.status = 'error';
      state.message = '分片下载暂不可用，请使用“下载”链接。';
      updateResumableControls(index);
      return;
    }

    const controller = new AbortController();
    state.status = 'downloading';
    state.controller = controller;
    state.size = size;
    state.message = '正在检查本地下载进度…';
    updateResumableControls(index);
    try {
      const blob = await helper.run({
        id: resumableTransferID(index),
        url,
        name: fileName(file),
        size,
        signal: controller.signal,
        onProgress(offset, total) {
          state.offset = offset;
          state.size = total;
          state.message = `${formatSize(offset)} / ${formatSize(total)}`;
          updateResumableControls(index);
        },
      });
      state.status = 'complete';
      state.controller = null;
      state.offset = size;
      state.message = `下载完成 · ${formatSize(size)}`;
      saveBlob(blob, fileName(file));
    } catch (error) {
      state.offset = 0;
      try {
        const progress = await helper.getProgress({ id: resumableTransferID(index), url, name: fileName(file), size });
        state.offset = progress?.offset || 0;
      } catch (_) {}
      state.controller = null;
      if (error.name === 'AbortError' && controller.signal.aborted) {
        state.status = 'paused';
        state.message = `已暂停 · ${formatSize(state.offset)} / ${formatSize(state.size)}`;
      } else {
        state.status = 'error';
        if (error.name === 'QuotaExceededError') {
          state.message = '本机存储空间不足，请释放空间后重试。';
        } else if (error instanceof TypeError) {
          state.message = state.offset > 0
            ? `网络连接中断 · 已保存 ${formatSize(state.offset)} / ${formatSize(state.size)}，恢复网络后可继续下载。`
            : '网络连接中断，请恢复网络后重试。';
        } else {
          state.message = error.message || '分片下载失败，可继续重试。';
        }
      }
      updateResumableControls(index);
      if (error.status === 410) showExpiredState();
      return;
    }
    updateResumableControls(index);
  }

  function pauseResumableDownload(index) {
    const state = resumableDownloads.get(index);
    if (state?.status !== 'downloading' || !state.controller) return;
    state.controller.abort();
    updateResumableControls(index);
  }

  async function clearResumableDownload(index, file) {
    const state = resumableState(index, file);
    const helper = window.LanparcelResumableDownload;
    if (state.status === 'downloading' || state.status === 'clearing' || !helper?.clear) return;
    state.status = 'clearing';
    state.message = '正在清除本地进度…';
    updateResumableControls(index);
    try {
      await helper.clear(resumableTransferID(index));
      resumableDownloads.delete(index);
    } catch (error) {
      state.status = 'error';
      state.message = error.message || '清除本地进度失败。';
    }
    updateResumableControls(index);
  }

  function normalizeFileFilter(value) {
    return String(value || '').replace(/\s+/g, '').toLowerCase();
  }

  function fileFilterTerms(value) {
    return String(value || '')
      .trim()
      .split(/\s+/)
      .map(normalizeFileFilter)
      .filter(Boolean);
  }

  function visibleFileIndices() {
    const queryTerms = fileFilterTerms(shareFileFilter);
    if (!queryTerms.length) return shareFiles.map((_, index) => index);
    return shareFiles.reduce((indices, file, index) => {
      const searchableValues = [fileName(file), file.path, file.relativePath, file.relative_path];
      if (queryTerms.every((term) => searchableValues.some((value) => normalizeFileFilter(value).includes(term)))) {
        indices.push(index);
      }
      return indices;
    }, []);
  }

  function updateFileFilterControls() {
    const controls = $('#share-file-filter-controls');
    const input = $('#share-file-filter');
    const clear = $('#clear-share-file-filter');
    const select = $('#select-share-filtered');
    const summary = $('#share-file-filter-summary');
    const hasFiles = shareFiles.length > 0;
    const query = normalizeFileFilter(shareFileFilter);
    const visible = visibleFileIndices();
    const selectedCount = [...queuedIndices].filter((index) => shareFiles[index]).length;
    const selectedVisibleCount = visible.filter((index) => queuedIndices.has(index)).length;
    const hiddenSelectedCount = selectedCount - selectedVisibleCount;
    const hasFilter = Boolean(query);

    controls.hidden = !hasFiles;
    input.value = shareFileFilter;
    clear.disabled = !hasFilter;
    select.disabled = visible.length === 0 || selectedVisibleCount === visible.length;
    if (!hasFiles) {
      summary.textContent = '';
    } else {
      const count = hasFilter ? `匹配 ${visible.length} / ${shareFiles.length} 个文件` : `共 ${shareFiles.length} 个文件`;
      const noMatch = hasFilter && !visible.length ? ' · 没有匹配的文件' : '';
      summary.textContent = `${count} · 已选 ${selectedCount} 个（其中 ${hiddenSelectedCount} 个被筛选隐藏）${noMatch}`;
    }
  }

  function updateQueue() {
    const queue = $('#share-download-queue');
    queue.hidden = !shareFiles.length;
    const selected = [...queuedIndices].filter((index) => shareFiles[index]);
    const totalSize = selected.reduce((total, index) => total + fileSize(shareFiles[index]), 0);
    $('#share-queue-summary').textContent = `${selected.length} 个文件 · ${formatSize(totalSize)}`;
    $('#share-queue-empty').hidden = selected.length > 0;
    $('#share-archive-name-wrap').hidden = selected.length < 2;

    const selectAll = $('#share-select-all');
    selectAll.disabled = shareFiles.length === 0;
    selectAll.checked = shareFiles.length > 0 && selected.length === shareFiles.length;
    selectAll.indeterminate = selected.length > 0 && selected.length < shareFiles.length;
    $('#clear-share-queue').disabled = selected.length === 0;
    const download = $('#download-share-queue');
    download.disabled = selected.length === 0 || download.dataset.busy === 'true';
    const downloadLabel = selected.length > 1 ? '打包下载所选文件' : '下载所选文件';
    download.textContent = `${downloadLabel}（${selected.length}）`;
    const checksums = $('#download-share-checksums');
    checksums.disabled = selected.length === 0 || checksums.dataset.busy === 'true';
    checksums.textContent = checksums.dataset.busy === 'true' ? '正在生成清单…' : '下载校验清单';
    $('#share-checksum-selection-hint').textContent = selected.length
      ? `校验清单将包含当前选中的 ${selected.length} 个文件。`
      : '请先勾选至少一个文件，再下载校验清单。';

    const list = $('#share-queue-list');
    list.replaceChildren();
    for (const index of selected) {
      const file = shareFiles[index];
      const row = document.createElement('div');
      row.className = 'share-queue-item';
      const info = document.createElement('div');
      info.className = 'share-queue-item-info';
      const name = document.createElement('strong');
      name.textContent = fileName(file);
      name.title = name.textContent;
      const size = document.createElement('span');
      size.textContent = formatSize(fileSize(file));
      info.append(name, size);
      const remove = document.createElement('button');
      remove.className = 'text-button';
      remove.type = 'button';
      remove.textContent = '移除';
      remove.setAttribute('aria-label', `从队列移除 ${name.textContent}`);
      remove.addEventListener('click', () => setQueued(index, false));
      row.append(info, remove);
      list.append(row);
    }
    updateFileFilterControls();
  }

  function setQueued(index, queued) {
    if (queued) queuedIndices.add(index);
    else queuedIndices.delete(index);
    const checkbox = document.querySelector(`input[data-share-file-index="${index}"]`);
    if (checkbox) checkbox.checked = queued;
    updateQueue();
  }

  function setQueueStatus(message, isError = false) {
    const status = $('#share-queue-status');
    status.textContent = message;
    status.classList.toggle('is-error', isError);
  }

  function responseFileName(response, fallback) {
    const disposition = response.headers.get('Content-Disposition') || '';
    const encoded = disposition.match(/filename\*=UTF-8''([^;]+)/i);
    if (encoded) {
      try { return decodeURIComponent(encoded[1].replace(/^"|"$/g, '')); } catch (_) { /* use fallback */ }
    }
    const plain = disposition.match(/filename="?([^";]+)"?/i);
    return plain ? plain[1] : fallback;
  }

  function saveBlob(blob, name) {
    const href = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = href;
    link.download = name;
    document.body.append(link);
    link.click();
    link.remove();
    window.setTimeout(() => URL.revokeObjectURL(href), 1000);
  }

  async function downloadQueuedFiles() {
    const indices = [...queuedIndices].filter((index) => shareFiles[index]).sort((a, b) => a - b);
    if (!indices.length) return;
    const button = $('#download-share-queue');
    button.dataset.busy = 'true';
    updateQueue();
    setQueueStatus(indices.length === 1 ? '正在准备下载…' : '正在生成压缩包…');
    try {
      if (indices.length === 1) {
        const url = fileURL(shareFiles[indices[0]]);
        if (!url) throw new Error('此文件暂时没有可用的下载地址');
        const link = document.createElement('a');
        link.href = url;
        link.download = fileName(shareFiles[indices[0]]);
        document.body.append(link);
        link.click();
        link.remove();
      } else {
        const requestedName = $('#share-archive-name').value.trim() || '局域网分享文件包';
        const archiveName = /\.zip$/i.test(requestedName) ? requestedName : `${requestedName}.zip`;
        const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}/zip`, {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ indices, name: requestedName }),
        });
        if (response.status === 410) {
          showExpiredState();
          return;
        }
        if (!response.ok) throw new Error(await errorMessage(response));
        saveBlob(await response.blob(), responseFileName(response, archiveName));
      }
      setQueueStatus(indices.length === 1 ? '已开始下载' : '压缩包已生成并开始下载');
    } catch (error) {
      setQueueStatus(error.message || '下载失败，请稍后重试。', true);
    } finally {
      button.dataset.busy = 'false';
      updateQueue();
    }
  }

  async function downloadQueuedChecksums() {
    const indices = [...queuedIndices].filter((index) => shareFiles[index]).sort((a, b) => a - b);
    if (!indices.length) {
      setQueueStatus('请先勾选至少一个文件，再下载校验清单。', true);
      return;
    }
    const button = $('#download-share-checksums');
    if (button.dataset.busy === 'true') return;
    button.dataset.busy = 'true';
    updateQueue();
    setQueueStatus('正在生成 SHA256SUMS 校验清单…');
    try {
      const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}/checksums`, {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ indices }),
      });
      if (response.status === 410) {
        showExpiredState();
        return;
      }
      if (!response.ok) throw new Error(await errorMessage(response));
      saveBlob(await response.blob(), responseFileName(response, 'SHA256SUMS'));
      setQueueStatus('SHA256SUMS 校验清单已下载。');
    } catch (error) {
      setQueueStatus(`下载校验清单失败：${error.message || '请检查网络后重试。'}`, true);
    } finally {
      button.dataset.busy = 'false';
      updateQueue();
    }
  }

  async function copyChecksumCommand() {
    const command = $('#share-checksum-command').textContent;
    const button = $('#copy-share-checksum-command');
    const status = $('#share-checksum-copy-status');
    let copied = false;
    try {
      if (!navigator.clipboard?.writeText) throw new Error('无法直接复制');
      await navigator.clipboard.writeText(command);
      copied = true;
    } catch (_) {
      const selection = document.createElement('textarea');
      selection.value = command;
      selection.setAttribute('readonly', '');
      selection.className = 'clipboard-fallback';
      document.body.append(selection);
      selection.select();
      try { copied = document.execCommand('copy'); } catch (_) { copied = false; }
      selection.remove();
    }
    if (copied) {
      status.textContent = '命令已复制到剪贴板';
      button.textContent = '已复制';
    } else {
      const range = document.createRange();
      range.selectNodeContents($('#share-checksum-command'));
      const selectedText = window.getSelection();
      selectedText.removeAllRanges();
      selectedText.addRange(range);
      status.textContent = '无法自动复制，命令已选中，请手动复制。';
      button.textContent = '复制命令';
    }
    window.setTimeout(() => { button.textContent = '复制命令'; }, 1800);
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

  function setQRCodeUnavailable(message) {
    const qrLink = $('#public-share-qr-link');
    const downloadLink = $('#download-qr');
    const qrImage = $('#public-share-qr');
    const printCardQR = $('#print-card-qr');
    qrLink.hidden = true;
    downloadLink.hidden = true;
    disableLink(qrLink);
    disableLink(downloadLink);
    qrImage.removeAttribute('src');
    qrImage.alt = '二维码暂不可用';
    printCardQR.removeAttribute('src');
    printCardQR.alt = '二维码暂不可用';
    const qrStatus = $('#public-share-qr-status');
    qrStatus.textContent = message;
    qrStatus.hidden = false;
    const printStatus = $('#print-card-status');
    printStatus.textContent = '二维码暂不可用，分享卡片无法打印或下载。';
    printStatus.classList.add('is-error');
    $('#print-share-card').disabled = true;
    $('#download-share-card').disabled = true;
  }

  function handleQRCodeError() {
    if (shareNoLongerAvailable) return;
    setQRCodeUnavailable('二维码加载失败，请使用上方分享地址，或点击“复制链接”打开分享页面。');
  }

  function mediaKind(file) {
    const name = String(file.name || '');
    const extension = name.slice(name.lastIndexOf('.') + 1).toLowerCase();
    if (['jpg', 'jpeg', 'png', 'webp'].includes(extension)) return 'image';
    if (extension === 'mp3') return 'audio';
    return '';
  }

  function previewURL(file) {
    const value = file.previewURL || file.previewUrl || file.preview_url;
    return value ? absoluteURL(value) : '';
  }

  function currentImageGalleryEntries() {
    return visibleFileIndices().reduce((entries, index) => {
      const file = shareFiles[index];
      const url = previewURL(file);
      if (mediaKind(file) === 'image' && url) entries.push({ index, file, url });
      return entries;
    }, []);
  }

  function clearImageGallery(restoreFocus = true) {
    const opener = imageGalleryOpener;
    imageGalleryRequest += 1;
    imageGalleryEntries = [];
    imageGalleryPosition = -1;
    imageGalleryOpener = null;
    const image = $('#share-image-gallery-image');
    image.removeAttribute('src');
    image.removeAttribute('data-preview-url');
    image.alt = '';
    image.onload = null;
    image.onerror = null;
    $('#share-image-gallery-name').textContent = '';
    $('#share-image-gallery-counter').textContent = '';
    $('#share-image-gallery-status').textContent = '';
    const download = $('#share-image-gallery-download');
    download.removeAttribute('href');
    download.removeAttribute('download');
    download.removeAttribute('aria-disabled');
    download.removeAttribute('tabindex');
    $('#share-image-gallery').removeAttribute('data-restore-focus');
    if (restoreFocus && opener?.isConnected) opener.focus();
  }

  function closeImageGallery(restoreFocus = true) {
    const dialog = $('#share-image-gallery');
    if (dialog.open) {
      dialog.dataset.restoreFocus = restoreFocus ? 'true' : 'false';
      dialog.close();
      return;
    }
    clearImageGallery(restoreFocus);
  }

  function updateImageGallery() {
    const dialog = $('#share-image-gallery');
    if (!dialog.open || imageGalleryPosition < 0 || imageGalleryPosition >= imageGalleryEntries.length) return;
    const entry = imageGalleryEntries[imageGalleryPosition];
    const name = fileName(entry.file);
    const image = $('#share-image-gallery-image');
    const status = $('#share-image-gallery-status');
    const download = $('#share-image-gallery-download');
    const request = ++imageGalleryRequest;
    $('#share-image-gallery-name').textContent = name;
    $('#share-image-gallery-counter').textContent = `${imageGalleryPosition + 1} / ${imageGalleryEntries.length}`;
    $('#share-image-gallery-prev').disabled = imageGalleryPosition <= 0;
    $('#share-image-gallery-next').disabled = imageGalleryPosition >= imageGalleryEntries.length - 1;
    image.alt = `${name} 预览`;
    image.removeAttribute('src');
    image.dataset.previewURL = entry.url;
    image.onload = () => {
      if (request !== imageGalleryRequest || image.dataset.previewURL !== entry.url) return;
      status.textContent = '';
    };
    image.onerror = () => {
      if (request !== imageGalleryRequest || image.dataset.previewURL !== entry.url) return;
      status.textContent = '图片预览无法加载，请下载文件查看。';
    };
    status.textContent = '正在加载图片…';
    const downloadURL = fileURL(entry.file);
    if (downloadURL) {
      download.href = downloadURL;
      download.download = name;
      download.removeAttribute('aria-disabled');
      download.removeAttribute('tabindex');
    } else {
      disableLink(download);
    }
    image.src = entry.url;
  }

  function openImageGallery(index, opener) {
    if (shareNoLongerAvailable) return;
    const entries = currentImageGalleryEntries();
    const position = entries.findIndex((entry) => entry.index === index);
    if (position < 0) return;
    closeImageGallery(false);
    imageGalleryEntries = entries;
    imageGalleryPosition = position;
    imageGalleryOpener = opener || null;
    const dialog = $('#share-image-gallery');
    if (!dialog.open) dialog.showModal();
    updateImageGallery();
  }

  function moveImageGallery(step) {
    if (!$('#share-image-gallery').open) return;
    const nextPosition = imageGalleryPosition + step;
    if (nextPosition < 0 || nextPosition >= imageGalleryEntries.length) return;
    imageGalleryPosition = nextPosition;
    updateImageGallery();
  }

  function supportsTextPreview(file) {
    const name = String(file.name || '');
    const extension = name.slice(name.lastIndexOf('.') + 1).toLowerCase();
    return ['txt', 'md', 'json', 'csv', 'log'].includes(extension) && Boolean(previewURL(file));
  }

  function closeFileTextPreview(restoreFocus = false) {
    const active = activeFileTextPreview;
    fileTextPreviewRequest += 1;
    activeFileTextPreview = null;
    if (!active) return;
    active.button.setAttribute('aria-expanded', 'false');
    active.panel.hidden = true;
    active.status.textContent = '';
    active.status.classList.remove('is-error');
    active.content.textContent = '';
    if (restoreFocus && active.button.isConnected) active.button.focus();
  }

  async function toggleFileTextPreview(index, file, button, panel, status, content) {
    if (activeFileTextPreview?.index === index) {
      closeFileTextPreview(true);
      return;
    }
    closeFileTextPreview();
    const active = { index, button, panel, status, content };
    activeFileTextPreview = active;
    button.setAttribute('aria-expanded', 'true');
    panel.hidden = false;
    status.classList.remove('is-error');
    status.textContent = '正在加载预览…';
    content.textContent = '';
    const request = ++fileTextPreviewRequest;
    try {
      const response = await fetch(previewURL(file), { credentials: 'same-origin' });
      if (request !== fileTextPreviewRequest || activeFileTextPreview !== active) return;
      if (response.status === 410) {
        showExpiredState();
        return;
      }
      if ((response.headers.get('X-Preview-Error') || '').toLowerCase() === 'unavailable') {
        throw new Error('文件暂时不可用，请下载入口重试。');
      }
      if (!response.ok) throw new Error(await errorMessage(response));
      const text = await response.text();
      if (request !== fileTextPreviewRequest || activeFileTextPreview !== active) return;
      content.textContent = text;
      const truncated = (response.headers.get('X-Preview-Truncated') || '').toLowerCase() === 'true';
      status.textContent = truncated ? '仅显示文件开头部分，预览内容已截断。' : '预览已加载。';
    } catch (error) {
      if (request !== fileTextPreviewRequest || activeFileTextPreview !== active) return;
      status.textContent = error.message || '读取预览失败，请稍后重试。';
      status.classList.add('is-error');
    }
  }

  function setPrintCard(title, address, qrURL) {
    $('#print-card-title').textContent = title || '文件分享';
    $('#print-card-address').textContent = address || '';
    const qr = $('#print-card-qr');
    qr.src = qrURL || '';
    qr.alt = `${title || '文件分享'}二维码`;
    $('#print-card-panel').hidden = !qrURL || !address;
    const status = $('#print-card-status');
    status.textContent = '';
    status.classList.remove('is-error');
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
    shareNoLongerAvailable = true;
    for (const state of resumableDownloads.values()) state.controller?.abort();
    closeImageGallery(false);
    window.clearInterval(expiryTimer);
    expiryTimer = 0;
    const status = closed ? '分享已结束' : '分享已到期';
    $('#share-title').textContent = status;
    $('#share-summary').textContent = closed
      ? '创建者已提前结束此分享，当前无法获取内容。'
      : '此分享已到期，当前无法获取内容。';
    $('#share-unlock-panel').hidden = true;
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
    queuedIndices.clear();
    $('#share-download-queue').hidden = true;
    setQueueStatus(closed ? '分享已结束，队列下载已关闭。' : '分享已到期，队列下载已关闭。', true);
    $('#print-card-panel').hidden = true;
    $('#public-share-text').textContent = '';
    $('#public-share-text').hidden = true;
    renderFiles([], closed ? '分享已结束，下载入口已关闭。' : '分享已到期，下载入口已关闭。');
    setQRCodeUnavailable(`${status}，二维码不可用。`);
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
    closeImageGallery(false);
    shareFiles = files;
    shareFileFilter = '';
    queuedIndices.clear();
    $('#share-resumable-hint').hidden = files.length === 0;
    renderVisibleFiles(emptyMessage);
    void restoreResumableProgress(files, ++resumableRestoreGeneration);
  }

  async function restoreResumableProgress(files, generation) {
    const helper = window.LanparcelResumableDownload;
    if (!helper?.getProgress) return;
    await Promise.all(files.map(async (file, index) => {
      const url = fileURL(file);
      const size = resumableFileSize(file);
      if (!url || size === null) return;
      try {
        const progress = await helper.getProgress({
          id: resumableTransferID(index),
          url,
          name: fileName(file),
          size,
        });
        if (generation !== resumableRestoreGeneration || shareFiles[index] !== file || !progress) return;
        if (progress.offset === 0 && !progress.complete) return;
        const state = resumableState(index, file);
        if (state.status !== 'idle') return;
        state.offset = progress.offset;
        state.size = size;
        state.status = progress.complete ? 'complete' : 'paused';
        state.message = progress.complete
          ? `本机已缓存 · ${formatSize(size)}`
          : `本机已有进度 · ${formatSize(progress.offset)} / ${formatSize(size)}`;
        updateResumableControls(index);
      } catch (error) {
        if (generation !== resumableRestoreGeneration || shareFiles[index] !== file) return;
        const state = resumableState(index, file);
        if (state.status !== 'idle') return;
        state.status = 'error';
        state.message = error.message || '无法读取本地下载进度。';
        updateResumableControls(index);
      }
    }));
  }

  function renderVisibleFiles(emptyMessage = '此分享中没有可下载的文件。') {
    const list = $('#public-share-files');
    closeImageGallery(false);
    closeFileTextPreview();
    const visible = visibleFileIndices();
    list.replaceChildren();
    visible.forEach((index) => {
      const file = shareFiles[index];
      const row = document.createElement('article');
      row.className = 'public-share-file';
      row.dataset.shareFileRow = String(index);
      const heading = document.createElement('div');
      heading.className = 'public-share-file-heading';
      const select = document.createElement('label');
      select.className = 'public-share-file-select';
      const checkbox = document.createElement('input');
      checkbox.type = 'checkbox';
      checkbox.checked = queuedIndices.has(index);
      checkbox.dataset.shareFileIndex = String(index);
      checkbox.setAttribute('aria-label', `将 ${fileName(file)} 加入下载队列`);
      checkbox.addEventListener('change', () => setQueued(index, checkbox.checked));
      select.append(checkbox);
      const info = document.createElement('div');
      info.className = 'public-share-file-info';
      const name = document.createElement('strong');
      name.textContent = fileName(file);
      name.title = name.textContent;
      const size = document.createElement('span');
      size.textContent = formatSize(fileSize(file));
      info.append(name, size);
      const download = document.createElement('a');
      download.className = 'button button-secondary';
      const downloadURL = fileURL(file);
      if (downloadURL) download.href = downloadURL;
      else disableLink(download);
      download.textContent = '下载';
      download.setAttribute('aria-label', `下载 ${name.textContent}`);
      const actions = document.createElement('div');
      actions.className = 'public-share-file-actions';
      let textPreviewPanel = null;
      if (supportsTextPreview(file)) {
        const preview = document.createElement('button');
        preview.className = 'button button-secondary';
        preview.type = 'button';
        preview.textContent = '预览';
        preview.setAttribute('aria-label', `预览 ${name.textContent}`);
        preview.setAttribute('aria-expanded', 'false');
        preview.setAttribute('aria-controls', `share-file-text-preview-${index}`);
        const textPreview = document.createElement('section');
        textPreview.className = 'public-share-text-file-preview';
        textPreview.id = `share-file-text-preview-${index}`;
        textPreview.setAttribute('aria-labelledby', `share-file-text-preview-title-${index}`);
        textPreview.hidden = true;
        const previewHeading = document.createElement('div');
        previewHeading.className = 'public-share-text-file-preview-heading';
        const previewTitle = document.createElement('h3');
        previewTitle.id = `share-file-text-preview-title-${index}`;
        previewTitle.textContent = `${fileName(file)} · 文本预览`;
        const close = document.createElement('button');
        close.className = 'text-button';
        close.type = 'button';
        close.textContent = '关闭预览';
        close.setAttribute('aria-label', `关闭 ${fileName(file)} 的文本预览`);
        const status = document.createElement('p');
        status.className = 'public-share-text-file-preview-status';
        status.setAttribute('role', 'status');
        status.setAttribute('aria-live', 'polite');
        const content = document.createElement('pre');
        content.className = 'public-share-text-file-preview-content';
        content.setAttribute('tabindex', '0');
        content.setAttribute('aria-label', `${fileName(file)} 的文本内容`);
        previewHeading.append(previewTitle, close);
        textPreview.append(previewHeading, status, content);
        preview.addEventListener('click', () => {
          toggleFileTextPreview(index, file, preview, textPreview, status, content);
        });
        close.addEventListener('click', () => closeFileTextPreview(true));
        actions.append(preview);
        textPreviewPanel = textPreview;
      }
      const kind = mediaKind(file);
      const mediaURL = previewURL(file);
      if (kind === 'image' && mediaURL) {
        const imageTrigger = document.createElement('button');
        imageTrigger.className = 'button button-secondary public-share-image-trigger';
        imageTrigger.type = 'button';
        imageTrigger.textContent = '预览图片';
        imageTrigger.setAttribute('aria-label', `预览 ${name.textContent}`);
        imageTrigger.dataset.shareImageIndex = String(index);
        imageTrigger.addEventListener('click', () => openImageGallery(index, imageTrigger));
        actions.append(imageTrigger);
      }
      actions.append(download);
      heading.append(select, info, actions);
      row.append(heading);
      const resumeSize = resumableFileSize(file);
      if (fileURL(file) && resumeSize !== null && window.LanparcelResumableDownload?.run) {
        row.append(createResumableControls(index, file));
      }
      if (textPreviewPanel) row.append(textPreviewPanel);

      if (kind === 'audio' && mediaURL) {
        const preview = document.createElement('div');
        preview.className = 'public-share-audio-preview';
        const button = document.createElement('button');
        button.className = 'button button-secondary';
        button.type = 'button';
        button.textContent = '加载音频播放器';
        button.setAttribute('aria-label', `加载 ${name.textContent} 的音频播放器`);
        const hint = document.createElement('span');
        hint.className = 'public-share-audio-hint';
        hint.textContent = '加载后可播放并拖动进度条跳转';
        button.addEventListener('click', () => {
          const audio = document.createElement('audio');
          audio.className = 'public-share-audio-player';
          audio.controls = true;
          audio.preload = 'metadata';
          audio.src = mediaURL;
          audio.setAttribute('aria-label', `${name.textContent} 音频播放器`);
          audio.addEventListener('error', () => {
            hint.textContent = '音频无法播放，请下载文件后再试。';
          }, { once: true });
          button.replaceWith(audio);
          audio.load();
        }, { once: true });
        preview.append(button, hint);
        row.append(preview);
      }
      list.append(row);
    });
    if (!visible.length && emptyMessage) {
      const empty = document.createElement('p');
      empty.className = 'public-share-empty';
      empty.textContent = normalizeFileFilter(shareFileFilter) ? '没有匹配的文件。' : emptyMessage;
      list.append(empty);
    }
    updateQueue();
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
    const status = $('#public-share-copy-status');
    let result = 'failed';
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(input.value);
        result = 'copied';
      }
    } catch (_) {}

    if (result !== 'copied') {
      let fallback;
      try {
        fallback = document.createElement('textarea');
        fallback.value = input.value;
        fallback.setAttribute('readonly', '');
        fallback.className = 'clipboard-fallback';
        document.body.append(fallback);
        fallback.focus();
        fallback.select();
        if (document.execCommand('copy')) result = 'copied';
      } catch (_) {
      } finally {
        fallback?.remove();
      }
    }

    if (result !== 'copied') {
      try {
        input.focus();
        input.select();
        result = 'selected';
      } catch (_) {}
    }

    const messages = {
      copied: '已复制到剪贴板。',
      selected: '链接已选中，请使用设备的复制操作。',
      failed: '复制失败，请手动复制上方链接。',
    };
    status.textContent = messages[result];
    status.hidden = false;
    status.classList.toggle('is-error', result === 'failed');
  }

  function renderShare(share) {
    $('#share-unlock-panel').hidden = true;
    pageError.hidden = true;
    $('#public-share').hidden = false;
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
      : `共 ${count} 项 · 可先预览照片、试听音频，再选择文件下载`;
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

    const reachedExpiry = expiry && !Number.isNaN(expiry.getTime()) && expiry.getTime() <= Date.now();
    if (share.expired || share.closed) {
      showExpiredState(reachedExpiry ? expiry : null, share.closed && !reachedExpiry);
      return;
    }

    if (expiry && (Number.isNaN(expiry.getTime()) || expiry.getTime() <= Date.now())) {
      showExpiredState(Number.isNaN(expiry.getTime()) ? null : expiry);
      return;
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
    setPrintCard(share.name || (textShare ? '文字分享' : '文件分享'), shortURL, qrURL);

    const countdown = $('#share-countdown');
    if (!expiry) {
      countdown.textContent = '';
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

  async function loadShare() {
    if (!shareID) throw new Error('分享链接无效');
    const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}`, { credentials: 'same-origin' });
    if (response.status === 410) {
      showExpiredState();
      return;
    }
    if (!response.ok) throw new Error(await errorMessage(response));
    const share = await response.json();
    if (share.locked || share.passwordRequired) {
      document.title = '需要密码 · Lanparcel';
      $('#share-title').textContent = '此分享需要密码';
      $('#share-summary').textContent = '请输入分享密码以查看分享内容。';
      $('#share-unlock-panel').hidden = false;
      $('#public-share').hidden = true;
      return;
    }
    renderShare(share);
  }

  async function unlockShare(event) {
    event.preventDefault();
    const password = $('#share-unlock-password');
    const submit = $('#share-unlock-submit');
    const status = $('#share-unlock-error');
    submit.disabled = true;
    submit.textContent = '正在验证…';
    status.textContent = '';
    status.hidden = true;
    try {
      const response = await fetch(`/api/public-share/${encodeURIComponent(shareID)}/unlock`, {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ password: password.value }),
      });
      if (response.status === 410) {
        showExpiredState();
        return;
      }
      if (!response.ok) throw new Error(await errorMessage(response));
      const share = await response.json();
      if (share.locked || share.passwordRequired) throw new Error('分享尚未解锁，请检查密码后重试。');
      renderShare(share);
    } catch (error) {
      status.textContent = error instanceof TypeError
        ? '网络连接失败，请检查连接后重试。'
        : error.message || '解锁失败，请检查密码后重试。';
      status.hidden = false;
      password.focus();
    } finally {
      submit.disabled = false;
      submit.textContent = '解锁分享';
    }
  }

  $('#share-unlock-form').addEventListener('submit', unlockShare);
  $('#copy-public-share').addEventListener('click', copyLink);
  $('#public-share-qr').addEventListener('error', handleQRCodeError);
  $('#print-card-qr').addEventListener('error', handleQRCodeError);
  const copySharedTextButton = $('#copy-shared-text');
  if (copySharedTextButton) copySharedTextButton.addEventListener('click', copySharedText);
  $('#print-share-card').addEventListener('click', printCard);
  $('#download-share-card').addEventListener('click', downloadPrintCard);
  $('#share-select-all').addEventListener('change', (event) => {
    shareFiles.forEach((_, index) => {
      if (event.currentTarget.checked) queuedIndices.add(index);
      else queuedIndices.delete(index);
    });
    renderVisibleFiles();
  });
  $('#clear-share-queue').addEventListener('click', () => {
    queuedIndices.clear();
    document.querySelectorAll('[data-share-file-index]').forEach((checkbox) => { checkbox.checked = false; });
    updateQueue();
    setQueueStatus('队列已清空');
  });
  $('#download-share-queue').addEventListener('click', downloadQueuedFiles);
  $('#download-share-checksums').addEventListener('click', downloadQueuedChecksums);
  $('#copy-share-checksum-command').addEventListener('click', copyChecksumCommand);
  $('#share-file-filter').addEventListener('input', (event) => {
    shareFileFilter = event.currentTarget.value;
    renderVisibleFiles();
  });
  $('#clear-share-file-filter').addEventListener('click', () => {
    shareFileFilter = '';
    renderVisibleFiles();
    $('#share-file-filter').focus();
  });
  $('#select-share-filtered').addEventListener('click', () => {
    visibleFileIndices().forEach((index) => queuedIndices.add(index));
    renderVisibleFiles();
  });
  const imageGallery = $('#share-image-gallery');
  imageGallery.addEventListener('close', () => {
    clearImageGallery(imageGallery.dataset.restoreFocus !== 'false');
  });
  imageGallery.addEventListener('cancel', (event) => {
    event.preventDefault();
    closeImageGallery(true);
  });
  $('#share-image-gallery-close').addEventListener('click', () => closeImageGallery(true));
  $('#share-image-gallery-prev').addEventListener('click', () => moveImageGallery(-1));
  $('#share-image-gallery-next').addEventListener('click', () => moveImageGallery(1));
  imageGallery.addEventListener('keydown', (event) => {
    if (event.key === 'ArrowLeft') {
      event.preventDefault();
      moveImageGallery(-1);
    } else if (event.key === 'ArrowRight') {
      event.preventDefault();
      moveImageGallery(1);
    }
  });
  loadShare().catch((error) => {
    $('#share-title').textContent = '无法打开此分享';
    $('#share-summary').textContent = '';
    pageError.textContent = error.message || '读取分享信息失败，请确认链接仍在有效期内。';
    pageError.hidden = false;
  });
})();
