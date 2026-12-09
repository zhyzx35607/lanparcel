(() => {
  const $ = (selector) => document.querySelector(selector);
  const token = new URLSearchParams(location.search).get('token');
  let currentPath = '';
  let entries = [];
  let searchTimer;
  const selected = new Set();
  const uploadJobs = new Map();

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

  function normalizeEntry(item) {
    return {
      name: item.name || item.Name || '',
      path: item.path || item.Path || item.name || item.Name || '',
      isDir: Boolean(item.isDir ?? item.is_dir ?? item.directory),
      size: Number(item.size ?? item.Size ?? 0),
      modTime: item.modTime || item.mod_time || item.modified || item.ModTime || '',
    };
  }

  function formatSize(bytes) {
    if (!bytes) return '—';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let value = bytes;
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1; }
    return `${unit ? value.toFixed(value >= 10 ? 1 : 2) : value} ${units[unit]}`;
  }

  function formatDate(value) {
    if (!value) return '—';
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? value : new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }).format(date);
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
    $('#selected-count').textContent = count;
    $('#download-zip').disabled = count < 2;
    $('#download-zip').title = count < 2 ? '请选择至少两个文件' : '';
    $('#zip-hint').hidden = count >= 2;
    for (const checkbox of document.querySelectorAll('[data-path]')) {
      checkbox.checked = selected.has(checkbox.dataset.path);
    }
    const all = $('#select-all');
    if (all) {
      all.checked = visible.length > 0 && visible.every((item) => selected.has(item.path));
      all.indeterminate = !all.checked && visible.some((item) => selected.has(item.path));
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
        checkbox.addEventListener('change', () => {
          if (checkbox.checked) selected.add(item.path); else selected.delete(item.path);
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
      nameWrap.append(icon, name);
      nameCell.append(nameWrap);
      const sizeCell = document.createElement('td');
      sizeCell.className = 'size-col';
      sizeCell.textContent = item.isDir ? '文件夹' : formatSize(item.size);
      const dateCell = document.createElement('td');
      dateCell.className = 'date-col';
      dateCell.textContent = formatDate(item.modTime);
      const actionCell = document.createElement('td');
      actionCell.className = 'action-col';
      if (!item.isDir) {
        const link = document.createElement('a');
        link.className = 'row-download';
        link.href = downloadURL(item.path);
        link.textContent = '下载 ↓';
        link.setAttribute('aria-label', `下载 ${item.name}`);
        actionCell.append(link);
      }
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
      const present = new Set(entries.filter((item) => !item.isDir).map((item) => item.path));
      for (const item of selected) if (!present.has(item)) selected.delete(item);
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
    selected.clear();
    loadFiles();
  }

  function updateUploadView() {
    const list = $('#upload-list');
    list.replaceChildren();
    for (const job of uploadJobs.values()) {
      const item = document.createElement('div');
      item.className = `upload-item ${job.state}`;
      const name = document.createElement('span');
      name.className = 'upload-name';
      name.textContent = job.file.name;
      const status = document.createElement('span');
      status.className = 'upload-status';
      status.textContent = job.state === 'uploading' ? `上传中 ${job.progress}%` : job.state === 'success' ? '已完成' : `上传失败：${job.error}`;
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
      list.append(item);
    }
    $('#uploads').hidden = uploadJobs.size === 0;
  }

  function uploadFile(job) {
    job.state = 'uploading';
    job.progress = 0;
    job.error = '';
    updateUploadView();
    const xhr = new XMLHttpRequest();
    job.xhr = xhr;
    xhr.open('POST', apiURL('/api/upload', { path: job.path }));
    xhr.withCredentials = true;
    xhr.upload.addEventListener('progress', (event) => {
      if (event.lengthComputable) {
        job.progress = Math.min(99, Math.round((event.loaded / event.total) * 100));
        updateUploadView();
      }
    });
    xhr.addEventListener('load', () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        job.state = 'success';
        job.progress = 100;
        updateUploadView();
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
    form.append('files', job.file, job.file.name);
    xhr.send(form);
  }

  function enqueueFiles(fileList) {
    for (const file of fileList) {
      const id = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
      const job = { id, file, path: currentPath, state: 'queued', progress: 0, error: '' };
      uploadJobs.set(id, job);
      uploadFile(job);
    }
    updateUploadView();
    $('#file-input').value = '';
  }

  $('#file-input').addEventListener('change', (event) => enqueueFiles(event.target.files));
  $('#refresh').addEventListener('click', loadFiles);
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
  $('#clear-selection').addEventListener('click', () => { selected.clear(); updateSelection(); });
  $('#download-zip').addEventListener('click', () => {
    if (!selected.size) return;
    const button = $('#download-zip');
    button.disabled = true;
    button.textContent = '已开始下载';
    const form = document.createElement('form');
    form.method = 'POST';
    form.action = apiURL('/api/zip');
    form.target = '_self';
    form.hidden = true;
    for (const path of selected) {
      const field = document.createElement('input');
      field.type = 'hidden';
      field.name = 'path';
      field.value = path;
      form.append(field);
    }
    document.body.append(form);
    form.submit();
    form.remove();
    window.setTimeout(() => {
      button.disabled = false;
      button.textContent = '打包下载';
    }, 2500);
  });
  loadFiles();
})();
