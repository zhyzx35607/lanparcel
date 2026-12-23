(() => {
  const databaseName = 'lanparcel-share-downloads';
  const chunkSize = 4 * 1024 * 1024;
  const transferOperations = new Map();
  let databasePromise = null;

  async function withTransferLock(id, operation) {
    const previous = transferOperations.get(id) || Promise.resolve();
    let release;
    const current = new Promise((resolve) => { release = resolve; });
    transferOperations.set(id, current);
    await previous;
    try {
      return await operation();
    } finally {
      release();
      if (transferOperations.get(id) === current) transferOperations.delete(id);
    }
  }

  function requestResult(request) {
    return new Promise((resolve, reject) => {
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error || new Error('无法读取本地下载记录'));
    });
  }

  function transactionResult(transaction) {
    return new Promise((resolve, reject) => {
      transaction.oncomplete = resolve;
      transaction.onabort = () => reject(transaction.error || new Error('无法保存本地下载进度'));
      transaction.onerror = () => reject(transaction.error || new Error('无法保存本地下载进度'));
    });
  }

  function openDatabase() {
    if (!window.indexedDB) return Promise.reject(new Error('此浏览器无法保存下载进度，请使用“直接下载”。'));
    if (databasePromise) return databasePromise;
    databasePromise = new Promise((resolve, reject) => {
      const request = window.indexedDB.open(databaseName, 1);
      request.onupgradeneeded = () => {
        const database = request.result;
        if (!database.objectStoreNames.contains('transfers')) {
          database.createObjectStore('transfers', { keyPath: 'id' });
        }
        if (!database.objectStoreNames.contains('chunks')) {
          database.createObjectStore('chunks', { keyPath: ['transferId', 'start'] });
        }
      };
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error || new Error('无法打开本地下载缓存'));
      request.onblocked = () => reject(new Error('本地下载缓存正在被其他标签页占用，请关闭其他分享页后重试。'));
    }).catch((error) => {
      databasePromise = null;
      throw error;
    });
    return databasePromise;
  }

  async function readTransfer(id) {
    const database = await openDatabase();
    const transaction = database.transaction('transfers', 'readonly');
    const done = transactionResult(transaction);
    const transfer = await requestResult(transaction.objectStore('transfers').get(id));
    await done;
    return transfer;
  }

  async function writeTransfer(transfer) {
    const database = await openDatabase();
    const transaction = database.transaction('transfers', 'readwrite');
    const done = transactionResult(transaction);
    transaction.objectStore('transfers').put(transfer);
    await done;
  }

  async function writeChunkAndTransfer(transfer, blob, start) {
    const database = await openDatabase();
    const transaction = database.transaction(['chunks', 'transfers'], 'readwrite');
    const done = transactionResult(transaction);
    transaction.objectStore('chunks').put({ transferId: transfer.id, start, blob });
    transaction.objectStore('transfers').put(transfer);
    await done;
  }

  async function readChunks(id, size) {
    const database = await openDatabase();
    const transaction = database.transaction('chunks', 'readonly');
    const done = transactionResult(transaction);
    const range = IDBKeyRange.bound([id, 0], [id, size]);
    const chunks = await requestResult(transaction.objectStore('chunks').getAll(range));
    await done;
    return chunks;
  }

  async function removeTransfer(id, directory) {
    if (directory) {
      try { await directory.removeEntry(dataFileName(id)); } catch (error) {
        if (error.name !== 'NotFoundError') throw error;
      }
    }
    const database = await openDatabase();
    const transaction = database.transaction(['chunks', 'transfers'], 'readwrite');
    const done = transactionResult(transaction);
    transaction.objectStore('transfers').delete(id);
    transaction.objectStore('chunks').delete(IDBKeyRange.bound([id, 0], [id, Number.MAX_SAFE_INTEGER]));
    await done;
  }

  function dataFileName(id) {
    return `share-${encodeURIComponent(id)}.part`;
  }

  async function getOPFSDirectory() {
    if (typeof navigator.storage?.getDirectory !== 'function') return null;
    try {
      const root = await navigator.storage.getDirectory();
      return await root.getDirectoryHandle('lanparcel-share-downloads', { create: true });
    } catch (_) {
      return null;
    }
  }

  function validatorFrom(response) {
    const etag = response.headers.get('ETag');
    return /^"[^"]*"$/.test(etag || '') ? `etag:${etag}` : '';
  }

  function hasUsableValidator(value) {
    return typeof value === 'string' && /^etag:"[^"]*"$/.test(value);
  }

  function contentRange(response) {
    const match = /^bytes (\d+)-(\d+)\/(\d+)$/i.exec(response.headers.get('Content-Range') || '');
    if (!match) return null;
    return { start: Number(match[1]), end: Number(match[2]), size: Number(match[3]) };
  }

  function transferSignature(url, name, size) {
    return JSON.stringify([url, name, size]);
  }

  async function prepareOPFSFile(directory, transfer) {
    const handle = await directory.getFileHandle(dataFileName(transfer.id), { create: true });
    const file = await handle.getFile();
    if (file.size !== transfer.offset) {
      const offset = file.size < transfer.offset ? 0 : transfer.offset;
      const writable = await handle.createWritable({ keepExistingData: true });
      await writable.truncate(offset);
      await writable.close();
      if (offset !== transfer.offset) {
        transfer = { ...transfer, offset, complete: false, validator: '', type: '' };
        await writeTransfer(transfer);
      }
    }
    return { handle, transfer };
  }

  async function loadTransfer(id, signature, size, directory) {
    let transfer = await readTransfer(id);
    if (!transfer) return null;

    const validOffset = Number.isSafeInteger(transfer.offset) && transfer.offset >= 0 && transfer.offset <= size
      && (transfer.complete ? transfer.offset === size : transfer.offset < size || size === 0);
    if (transfer.signature !== signature || transfer.size !== size || !validOffset || !['opfs', 'idb'].includes(transfer.backend)) {
      await removeTransfer(id, directory);
      return null;
    }
    if (transfer.offset > 0 && transfer.offset < size && !hasUsableValidator(transfer.validator)) {
      await removeTransfer(id, directory);
      return null;
    }

    if (transfer.backend === 'opfs') {
      if (!directory) throw new Error('无法访问本地下载缓存，请使用“直接下载”。');
      const prepared = await prepareOPFSFile(directory, transfer);
      transfer = prepared.transfer;
    } else {
      const chunks = await readChunks(id, size);
      let offset = 0;
      let validChunks = true;
      for (const chunk of chunks) {
        if (chunk.start !== offset || !(chunk.blob instanceof Blob) || offset + chunk.blob.size > transfer.offset) {
          validChunks = false;
          break;
        }
        offset += chunk.blob.size;
      }
      if (!validChunks || offset !== transfer.offset) {
        await removeTransfer(id, directory);
        return null;
      }
    }
    return transfer;
  }

  async function completedBlob(transfer, directory) {
    if (transfer.backend === 'opfs') {
      const handle = await directory.getFileHandle(dataFileName(transfer.id));
      const file = await handle.getFile();
      if (file.size !== transfer.size) throw new Error('本地缓存长度不完整，请清除进度后重新下载。');
      return file;
    }

    const chunks = await readChunks(transfer.id, transfer.size);
    let offset = 0;
    const parts = [];
    for (const chunk of chunks) {
      if (chunk.start !== offset || !(chunk.blob instanceof Blob)) {
        throw new Error('本地缓存不完整，请清除进度后重新下载。');
      }
      parts.push(chunk.blob);
      offset += chunk.blob.size;
    }
    if (offset !== transfer.size) throw new Error('本地缓存长度不完整，请清除进度后重新下载。');
    return new Blob(parts, { type: transfer.type || '' });
  }

  async function storeChunk(transfer, blob, directory) {
    const next = {
      ...transfer,
      offset: transfer.offset + blob.size,
      complete: transfer.offset + blob.size === transfer.size,
    };
    if (transfer.backend === 'opfs') {
      const handle = await directory.getFileHandle(dataFileName(transfer.id), { create: true });
      const writable = await handle.createWritable({ keepExistingData: true });
      try {
        await writable.seek(transfer.offset);
        await writable.write(blob);
        await writable.close();
      } catch (error) {
        try { await writable.abort(); } catch (_) {}
        throw error;
      }
      await writeTransfer(next);
    } else {
      await writeChunkAndTransfer(next, blob, transfer.offset);
    }
    return next;
  }

  async function acceptFullResponse(response, transfer, directory, onProgress) {
    await removeTransfer(transfer.id, directory);
    onProgress(0, transfer.size);
    transfer = {
      ...transfer,
      offset: 0,
      validator: validatorFrom(response),
      type: response.headers.get('Content-Type') || '',
      complete: false,
    };
    const reader = response.body?.getReader();
    if (!reader) {
      if (transfer.size === 0) return storeChunk(transfer, new Blob([]), directory);
      throw new Error('此浏览器无法读取下载分片，请使用“下载”链接。');
    }

    const buffer = new Uint8Array(Math.min(chunkSize, transfer.size));
    let buffered = 0;
    let received = 0;
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        received += value.byteLength;
        if (received > transfer.size) {
          await removeTransfer(transfer.id, directory);
          onProgress(0, transfer.size);
          throw new Error('完整响应长度与分享文件信息不一致，旧进度已清除，请重新开始下载。');
        }
        let position = 0;
        while (position < value.byteLength) {
          const length = Math.min(buffer.length - buffered, value.byteLength - position);
          buffer.set(value.subarray(position, position + length), buffered);
          position += length;
          buffered += length;
          if (buffered === buffer.length && transfer.offset + buffered < transfer.size) {
            transfer = await storeChunk(transfer, new Blob([buffer]), directory);
            onProgress(transfer.offset, transfer.size);
            buffered = 0;
          }
        }
      }
      if (received !== transfer.size) throw new Error('响应未下载完整，已保存的分片可继续重试。');
      transfer = await storeChunk(transfer, new Blob([buffer.subarray(0, buffered)]), directory);
      onProgress(transfer.offset, transfer.size);
      return transfer;
    } catch (error) {
      try { await reader.cancel(); } catch (_) {}
      throw error;
    } finally {
      reader.releaseLock();
    }
  }

  async function getProgress(options) {
    const { id, url, name, size } = options;
    const directory = await getOPFSDirectory();
    const signature = transferSignature(url, name, size);
    const transfer = await loadTransfer(id, signature, size, directory);
    if (!transfer) return null;
    return { offset: transfer.offset, complete: transfer.complete && transfer.offset === size };
  }

  async function run(options) {
    const { id, url, name, size, signal, onProgress } = options;
    const directory = await getOPFSDirectory();
    const signature = transferSignature(url, name, size);
    let transfer = await loadTransfer(id, signature, size, directory);

    if (!transfer) {
      transfer = { id, signature, size, backend: directory ? 'opfs' : 'idb', offset: 0, validator: '', type: '', complete: false };
      await writeTransfer(transfer);
      if (transfer.backend === 'opfs') await prepareOPFSFile(directory, transfer);
    }
    onProgress(transfer.offset, size);

    while (transfer.offset < size || !transfer.complete) {
      if (signal.aborted) throw new DOMException('下载已暂停', 'AbortError');
      const start = transfer.offset;
      const end = Math.min(start + chunkSize, size) - 1;
      const headers = size === 0 ? {} : { Range: `bytes=${start}-${end}` };
      if (hasUsableValidator(transfer.validator)) {
        headers['If-Range'] = transfer.validator.slice(5);
      }
      const response = await fetch(url, { headers, credentials: 'same-origin', cache: 'no-store', signal });
      if (response.status === 410) {
        await response.body?.cancel();
        const error = new Error('分享已过期，无法继续下载。');
        error.status = 410;
        throw error;
      }
      if (response.status === 200) {
        transfer = await acceptFullResponse(response, transfer, directory, onProgress);
        break;
      }
      if (response.status !== 206) {
        await response.body?.cancel();
        if (response.status === 416) {
          await removeTransfer(id, directory);
          onProgress(0, size);
        }
        throw new Error('服务器未提供分片下载，请使用“直接下载”。');
      }
      const range = contentRange(response);
      if (!range || range.start !== start || range.end !== end || range.size !== size) {
        await response.body?.cancel();
        await removeTransfer(id, directory);
        onProgress(0, size);
        throw new Error('分片响应与文件信息不一致，请重新打开分享页后重试。');
      }
      const validator = validatorFrom(response);
      if (!hasUsableValidator(validator) || (transfer.validator && transfer.validator !== validator)) {
        await response.body?.cancel();
        await removeTransfer(id, directory);
        onProgress(0, size);
        throw new Error('分享文件验证信息缺失或已更新，旧进度已清除，请重新开始下载。');
      }
      const blob = await response.blob();
      if (blob.size !== end - start + 1) throw new Error('下载分片长度不完整，可继续重试。');

      transfer = await storeChunk({
        ...transfer,
        validator,
        type: transfer.type || response.headers.get('Content-Type') || '',
      }, blob, directory);
      onProgress(transfer.offset, size);
    }

    if (signal.aborted) throw new DOMException('下载已暂停', 'AbortError');
    return completedBlob(transfer, directory);
  }

  async function clear(id) {
    const directory = await getOPFSDirectory();
    await removeTransfer(id, directory);
  }

  window.LanparcelResumableDownload = {
    run: (options) => withTransferLock(options.id, () => run(options)),
    clear: (id) => withTransferLock(id, () => clear(id)),
    getProgress: (options) => withTransferLock(options.id, () => getProgress(options)),
  };
})();
