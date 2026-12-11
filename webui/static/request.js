(() => {
  const $ = (selector) => document.querySelector(selector);
  const requestID = decodeURIComponent(location.pathname.split('/').filter(Boolean).pop() || '');
  let selectedFiles = [];

  function formatSize(bytes) {
    if (!bytes) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let value = bytes;
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1; }
    return `${unit ? value.toFixed(value >= 10 ? 1 : 2) : value} ${units[unit]}`;
  }

  async function responseError(response) {
    const body = await response.text();
    if (!body) return `请求失败（HTTP ${response.status}）`;
    try {
      const parsed = JSON.parse(body);
      return parsed.error || parsed.message || body;
    } catch (_) { return body; }
  }

  function showError(message) {
    $('#visitor-error').textContent = message;
    $('#visitor-error').hidden = false;
  }

  async function loadRequest() {
    if (!requestID) throw new Error('上传请求链接无效。');
    const response = await fetch(`/api/request/${encodeURIComponent(requestID)}`, { credentials: 'same-origin' });
    if (!response.ok) throw new Error(await responseError(response));
    const request = await response.json();
    const expiresAt = request.expiresAt || request.expires_at;
    const invalid = request.valid === false || request.open === false || request.closed === true || request.isClosed === true || request.status === 'closed' || request.status === 'expired';
    if (invalid || (expiresAt && new Date(expiresAt).getTime() <= Date.now())) throw new Error('此上传请求已关闭或过期。');
    if (expiresAt) {
      $('#request-title').textContent = `上传文件 · 有效至 ${new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }).format(new Date(expiresAt))}`;
    }
  }

  function renderSelectedFiles() {
    const list = $('#visitor-file-list');
    list.replaceChildren();
    selectedFiles.forEach((file) => {
      const row = document.createElement('div');
      row.className = 'visitor-file';
      const name = document.createElement('span');
      name.textContent = file.name;
      name.title = file.name;
      const size = document.createElement('small');
      size.textContent = formatSize(file.size);
      row.append(name, size);
      list.append(row);
    });
    $('#visitor-selected').hidden = selectedFiles.length === 0;
    $('#visitor-upload').disabled = selectedFiles.length === 0;
  }

  function enqueue(files) {
    selectedFiles = [...selectedFiles, ...Array.from(files)];
    renderSelectedFiles();
    $('#visitor-files').value = '';
    $('#visitor-success').hidden = true;
    $('#visitor-error').hidden = true;
    $('#visitor-progress').hidden = true;
    $('#visitor-progress-track').setAttribute('aria-valuenow', '0');
  }

  function upload() {
    if (!selectedFiles.length) return;
    const button = $('#visitor-upload');
    const progress = $('#visitor-progress');
    const track = $('#visitor-progress-track');
    const bar = $('#visitor-progress-bar');
    const label = $('#visitor-progress-label');
    const form = new FormData();
    selectedFiles.forEach((file) => form.append('files', file, file.name));
    button.disabled = true;
    $('#visitor-clear').disabled = true;
    $('#visitor-files').disabled = true;
    $('#visitor-error').hidden = true;
    progress.hidden = false;
    label.textContent = '正在上传…';
    bar.style.width = '0%';
    track.setAttribute('aria-valuenow', '0');

    const xhr = new XMLHttpRequest();
    xhr.open('POST', `/api/request-upload/${encodeURIComponent(requestID)}`);
    xhr.withCredentials = true;
    xhr.upload.addEventListener('progress', (event) => {
      if (event.lengthComputable) {
        const percent = Math.min(99, Math.round(event.loaded / event.total * 100));
        bar.style.width = `${percent}%`;
        label.textContent = `正在上传… ${percent}%`;
        track.setAttribute('aria-valuenow', String(percent));
      }
    });
    xhr.addEventListener('load', () => {
      if (xhr.status < 200 || xhr.status >= 300) {
        let message = xhr.responseText || `请求失败（HTTP ${xhr.status}）`;
        try {
          const parsed = JSON.parse(message);
          message = parsed.error || parsed.message || message;
        } catch (_) {}
        showError(message);
        progress.hidden = true;
        button.disabled = false;
        $('#visitor-clear').disabled = false;
        $('#visitor-files').disabled = false;
        return;
      }
      const uploaded = selectedFiles.length;
      selectedFiles = [];
      renderSelectedFiles();
      $('#visitor-clear').disabled = false;
      $('#visitor-files').disabled = false;
      bar.style.width = '100%';
      track.setAttribute('aria-valuenow', '100');
      label.textContent = '上传完成';
      $('#visitor-success').textContent = `已发送 ${uploaded} 个文件。`;
      $('#visitor-success').hidden = false;
      button.disabled = true;
    });
    xhr.addEventListener('error', () => {
      showError('上传失败，请检查网络后重试。');
      progress.hidden = true;
      button.disabled = false;
      $('#visitor-clear').disabled = false;
      $('#visitor-files').disabled = false;
    });
    xhr.send(form);
  }

  $('#visitor-files').addEventListener('change', (event) => enqueue(event.target.files));
  $('#visitor-clear').addEventListener('click', () => {
    selectedFiles = [];
    renderSelectedFiles();
    $('#visitor-success').hidden = true;
    $('#visitor-error').hidden = true;
    $('#visitor-progress').hidden = true;
    $('#visitor-progress-track').setAttribute('aria-valuenow', '0');
  });
  $('#visitor-upload').addEventListener('click', upload);
  const dropzone = $('#visitor-dropzone');
  dropzone.addEventListener('dragover', (event) => { event.preventDefault(); dropzone.classList.add('dragging'); });
  dropzone.addEventListener('dragleave', (event) => { if (!dropzone.contains(event.relatedTarget)) dropzone.classList.remove('dragging'); });
  dropzone.addEventListener('drop', (event) => { event.preventDefault(); dropzone.classList.remove('dragging'); enqueue(event.dataTransfer.files); });
  loadRequest().catch((error) => {
    showError(error.message || '无法读取上传请求。');
    $('#visitor-uploader').hidden = true;
  });
})();
