import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { inflateRawSync } from 'node:zlib';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const artifactsRoot = path.join(process.env.TMPDIR || os.tmpdir(), 'lanparcel-selected-files-zip-artifacts');
await fs.mkdir(artifactsRoot, { recursive: true });
const artifactsDirectory = await fs.mkdtemp(path.join(artifactsRoot, 'run-'));
const temporaryDirectory = await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-selected-files-zip-'));
const sourceDirectory = path.join(temporaryDirectory, 'source', '资料');
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixtures = new Map([
  ['资料/说明/介绍.txt', Buffer.from('中文目录与说明文件。\n选中文件应保留完整相对路径。\n')],
  ['资料/甲/重复.txt', Buffer.concat([Buffer.from('甲目录中的同名文件\n'), Buffer.from([0, 1, 127, 128, 255])])],
  ['资料/乙/重复.txt', Buffer.concat([Buffer.from('乙目录中的独立内容\n'), Buffer.from([255, 254, 3, 2, 0])])],
  ['资料/未选择.txt', Buffer.from('这份文件不能出现在部分选择的 ZIP 中。\n')],
]);
const selectedPaths = [...fixtures.keys()].slice(0, 3);
const missingPath = '资料/未选择.txt';
const consoleErrors = [];
const expectedResourceErrors = [];
const pageErrors = [];
const serverErrors = [];
const selectedZIPRequests = [];
const screenshots = [];
let browser;
let server;
let receiverPage;
let selectedZIPPath;
let expectingMissingFile404 = false;
let failure;
const checks = {};

const redact = (value) => String(value)
  .replace(/https?:\/\/[^\s"'<>]+/g, '[redacted URL]')
  .replace(/(\/api\/(?:public-share|share)\/)[^/\s?]+/g, '$1[redacted]')
  .replace(/(\/s\/)[^/\s?]+/g, '$1[redacted]')
  .replace(/([?&](?:token|ownerToken)=)[^&\s]+/g, '$1[redacted]');

const safePath = (value) => {
  try {
    return new URL(value, 'http://localhost').pathname
      .replace(/(\/api\/public-share\/)[^/]+/, '$1[redacted]')
      .replace(/(\/s\/)[^/]+/, '$1[redacted]');
  } catch (_) {
    return '';
  }
};

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const child = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  server = child;
  let output = '';
  let errorOutput = '';
  child.stdout.setEncoding('utf8');
  child.stderr.setEncoding('utf8');
  child.stdout.on('data', (chunk) => { output += chunk; });
  child.stderr.on('data', (chunk) => { errorOutput += chunk; });
  return await new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error(`服务启动超时：${redact(output + errorOutput)}`)), 15_000);
    const checkOutput = () => {
      const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
      if (match) {
        clearTimeout(timeout);
        resolve(match[1]);
      }
    };
    child.stdout.on('data', checkOutput);
    child.once('error', (error) => { clearTimeout(timeout); reject(error); });
    child.once('exit', (code, signal) => {
      clearTimeout(timeout);
      reject(new Error(`服务提前退出 (${code ?? signal})：${redact(output + errorOutput)}`));
    });
    checkOutput();
  });
};

const stopServer = async () => {
  if (!server || server.exitCode !== null || server.signalCode !== null) return;
  const exited = new Promise((resolve) => server.once('exit', resolve));
  server.kill('SIGTERM');
  let timeout;
  const stopped = await Promise.race([
    exited.then(() => true),
    new Promise((resolve) => { timeout = setTimeout(() => resolve(false), 5_000); }),
  ]);
  clearTimeout(timeout);
  if (!stopped) {
    server.kill('SIGKILL');
    await exited;
  }
};

// These small fixtures use ordinary ZIP entries. Read their central directory so
// data descriptors emitted by Go's ZIP writer do not affect content boundaries.
const readArchive = async (archivePath) => {
  const archive = await fs.readFile(archivePath);
  const endOffset = archive.lastIndexOf(Buffer.from([0x50, 0x4b, 0x05, 0x06]));
  assert.ok(endOffset >= 0, '下载内容缺少 ZIP 结束记录');
  const entryCount = archive.readUInt16LE(endOffset + 10);
  let offset = archive.readUInt32LE(endOffset + 16);
  const entries = new Map();
  for (let index = 0; index < entryCount; index += 1) {
    assert.equal(archive.readUInt32LE(offset), 0x02014b50, 'ZIP 中央目录无效');
    const method = archive.readUInt16LE(offset + 10);
    const compressedSize = archive.readUInt32LE(offset + 20);
    const size = archive.readUInt32LE(offset + 24);
    const nameLength = archive.readUInt16LE(offset + 28);
    const extraLength = archive.readUInt16LE(offset + 30);
    const commentLength = archive.readUInt16LE(offset + 32);
    const localOffset = archive.readUInt32LE(offset + 42);
    const name = archive.subarray(offset + 46, offset + 46 + nameLength).toString('utf8');
    assert.equal(archive.readUInt32LE(localOffset), 0x04034b50, `ZIP 文件头无效：${name}`);
    const contentOffset = localOffset + 30
      + archive.readUInt16LE(localOffset + 26) + archive.readUInt16LE(localOffset + 28);
    const compressed = archive.subarray(contentOffset, contentOffset + compressedSize);
    assert.ok(method === 0 || method === 8, `ZIP 压缩方式无效：${method}`);
    const content = method === 8 ? inflateRawSync(compressed) : compressed;
    assert.equal(content.length, size, `ZIP 文件字节数错误：${name}`);
    assert.equal(entries.has(name), false, `ZIP 中出现重复路径：${name}`);
    entries.set(name, content);
    offset += 46 + nameLength + extraLength + commentLength;
  }
  return entries;
};

const screenshot = async (page, name) => {
  await page.screenshot({
    path: path.join(artifactsDirectory, name),
    fullPage: true,
    mask: [page.locator('input[type="url"], .share-qr-image, #public-share-qr, #print-card-address, #print-card-qr, #text-share-qr')],
    maskColor: '#263d30',
  });
  screenshots.push(name);
};

const attachDiagnostics = (page) => {
  page.on('pageerror', (error) => pageErrors.push(redact(error.stack || error.message)));
  page.on('console', (message) => {
    if (message.type() !== 'error') return;
    const location = message.location();
    const path = safePath(location.url || '');
    const expected = expectingMissingFile404
      && path === safePath(selectedZIPPath)
      && /^Failed to load resource: the server responded with a status of 404 \(Not Found\)$/.test(message.text());
    const entry = { message: redact(message.text()), path };
    (expected ? expectedResourceErrors : consoleErrors).push(entry);
  });
};

try {
  await fs.mkdir(shareDirectory, { recursive: true });
  for (const [relativePath, content] of fixtures) {
    const sourcePath = path.join(temporaryDirectory, 'source', relativePath);
    await fs.mkdir(path.dirname(sourcePath), { recursive: true });
    await fs.writeFile(sourcePath, content);
  }
  const startURL = await startServer();
  browser = await chromium.launch({ headless: true, executablePath: process.env.CHROMIUM_PATH });
  const context = await browser.newContext({ acceptDownloads: true, viewport: { width: 1280, height: 1000 } });
  context.on('page', attachDiagnostics);
  await context.route('**/favicon.ico', (route) => route.fulfill({ status: 204, body: '' }));
  context.on('response', (response) => {
    if (response.status() >= 500) serverErrors.push({ status: response.status(), url: redact(response.url()) });
  });
  context.on('request', (request) => {
    if (request.method() === 'POST' && /\/api\/public-share\/[^/]+\/zip$/.test(new URL(request.url()).pathname)) {
      selectedZIPRequests.push(request.postDataJSON());
    }
  });
  const uploadPage = await context.newPage();
  await uploadPage.goto(startURL, { waitUntil: 'networkidle' });
  await uploadPage.locator('#folder-input').setInputFiles(sourceDirectory);
  await uploadPage.locator('input[name="folder-conflict"][value="rename"]').check();
  const uploaded = uploadPage.waitForResponse((response) =>
    new URL(response.url()).pathname === '/api/folder-upload' && response.request().method() === 'POST');
  await uploadPage.locator('#folder-upload').click();
  const uploadResponse = await uploaded;
  assert.equal(uploadResponse.status(), 200, '文件夹上传失败');
  const uploadResult = await uploadResponse.json();
  assert.equal(uploadResult.files.length, fixtures.size, '实际上传的文件数错误');
  assert.ok(uploadResult.files.every((file) => file.status === 'uploaded'), '文件夹中存在上传失败的文件');
  await uploadPage.locator('.share-open-link').waitFor({ state: 'visible' });
  await screenshot(uploadPage, '01-upload-share-redacted.png');
  const popup = context.waitForEvent('page');
  await uploadPage.locator('.share-open-link').click();
  receiverPage = await popup;
  await receiverPage.waitForLoadState('networkidle');
  assert.match(new URL(receiverPage.url()).pathname, /^\/s\/[^/]+$/, '未通过真实分享入口打开接收页');
  selectedZIPPath = `/api/public-share/${new URL(receiverPage.url()).pathname.split('/').at(-1)}/zip`;
  checks.realFolderUploadAndShare = true;

  const rows = receiverPage.locator('#public-share-files .public-share-file');
  await rows.first().waitFor({ state: 'visible' });
  const displayedPaths = await rows.locator('strong').allTextContents();
  assert.deepEqual([...displayedPaths].sort(), [...fixtures.keys()].sort(), '接收页未保留中文相对路径');
  const checkboxFor = (relativePath) => receiverPage.getByRole('checkbox', { name: `选择 ${relativePath}`, exact: true });
  const selectAll = receiverPage.locator('#select-all-share-files');
  const selectedCount = receiverPage.locator('#selected-share-count');
  const selectedStatus = receiverPage.locator('#download-selected-status');
  const selectedButton = receiverPage.locator('#download-selected-files');
  const requestsBeforeEmpty = selectedZIPRequests.length;
  await selectedButton.click();
  assert.equal(await selectedStatus.textContent(), '请先勾选要下载的文件。', '空选提示错误');
  assert.equal(selectedZIPRequests.length, requestsBeforeEmpty, '空选时发送了打包请求');
  checks.emptySelection = true;

  await selectAll.check();
  assert.equal(await rows.locator('input:checked').count(), fixtures.size, '全选未选中全部文件');
  assert.equal(await selectedCount.textContent(), `已选 ${fixtures.size} 个文件`, '全选计数错误');
  await selectAll.uncheck();
  assert.equal(await rows.locator('input:checked').count(), 0, '取消全选后仍有勾选项');
  assert.equal(await selectedCount.textContent(), '已选 0 个文件', '取消全选计数错误');
  checks.selectAllAndClear = true;

  for (const relativePath of selectedPaths) await checkboxFor(relativePath).check();
  assert.equal(await selectedCount.textContent(), `已选 ${selectedPaths.length} 个文件`, '部分选择计数错误');
  assert.equal(await selectAll.evaluate((input) => input.indeterminate), true, '部分选择未显示半选状态');
  await screenshot(receiverPage, '02-selected-files-redacted.png');
  const zipResponsePromise = receiverPage.waitForResponse((response) =>
    new URL(response.url()).pathname === selectedZIPPath && response.request().method() === 'POST');
  const [zipDownload] = await Promise.all([
    receiverPage.waitForEvent('download'),
    selectedButton.click(),
  ]);
  const zipResponse = await zipResponsePromise;
  assert.equal(zipResponse.status(), 200, '所选 ZIP 请求失败');
  assert.match(zipResponse.headers()['content-type'], /^application\/zip/, '所选下载未返回 ZIP');
  assert.equal(zipDownload.suggestedFilename(), 'lanparcel.zip', 'ZIP 下载文件名错误');
  const archivePath = path.join(artifactsDirectory, 'selected-files.zip');
  await zipDownload.saveAs(archivePath);
  assert.equal(await zipDownload.failure(), null, 'ZIP 下载未完成');
  const entries = await readArchive(archivePath);
  assert.deepEqual([...entries.keys()].sort(), [...selectedPaths].sort(), 'ZIP 包含未选文件或缺少所选文件');
  for (const relativePath of selectedPaths) {
    assert.deepEqual(entries.get(relativePath), fixtures.get(relativePath), `ZIP 文件字节内容错误：${relativePath}`);
  }
  assert.equal(entries.has(missingPath), false, 'ZIP 中包含未勾选文件');
  assert.deepEqual(selectedZIPRequests[0].indexes, selectedPaths.map((name) => displayedPaths.indexOf(name)).sort((a, b) => a - b), '打包请求的索引错误');
  await receiverPage.waitForFunction(() => !document.querySelector('#download-selected-files').disabled);
  assert.equal(await selectedStatus.textContent(), '已开始下载所选 3 个文件的 ZIP。');
  checks.selectedZIPPathsAndBytes = [...entries.keys()];
  checks.unselectedFileExcluded = true;

  const singlePath = '资料/说明/介绍.txt';
  const [singleDownload] = await Promise.all([
    receiverPage.waitForEvent('download'),
    receiverPage.getByRole('link', { name: `下载 ${singlePath}`, exact: true }).click(),
  ]);
  const singleDownloadPath = path.join(artifactsDirectory, 'single-file.txt');
  await singleDownload.saveAs(singleDownloadPath);
  assert.equal(await singleDownload.failure(), null, '单文件下载失败');
  assert.deepEqual(await fs.readFile(singleDownloadPath), fixtures.get(singlePath), '单文件下载内容错误');
  checks.singleFileDownload = true;

  await selectAll.check();
  await selectAll.uncheck();
  await checkboxFor(missingPath).check();
  await fs.unlink(path.join(shareDirectory, missingPath));
  let unexpectedDownload = false;
  receiverPage.on('download', () => { unexpectedDownload = true; });
  const missingResponsePromise = receiverPage.waitForResponse((response) =>
    new URL(response.url()).pathname === selectedZIPPath && response.request().method() === 'POST');
  expectingMissingFile404 = true;
  await selectedButton.click();
  const missingResponse = await missingResponsePromise;
  assert.equal(missingResponse.status(), 404, '移除源文件后未返回 404');
  assert.match(missingResponse.headers()['content-type'], /^application\/json/, '移除错误响应未返回 JSON');
  const missingPayload = await missingResponse.json();
  assert.equal(missingPayload.error, '所选文件已不存在，请重新选择后再试');
  await receiverPage.waitForFunction(() => !document.querySelector('#download-selected-files').disabled);
  assert.equal(await selectedStatus.textContent(), missingPayload.error, '页面未展示源文件移除提示');
  expectingMissingFile404 = false;
  await screenshot(receiverPage, '03-missing-file-error-redacted.png');
  assert.equal(unexpectedDownload, false, '错误 JSON 被当作文件下载');
  assert.equal(expectedResourceErrors.length, 1, '预期源文件 404 未被准确记录，或出现额外的 404 错误');
  assert.deepEqual(expectedResourceErrors[0], {
    message: 'Failed to load resource: the server responded with a status of 404 (Not Found)',
    path: safePath(selectedZIPPath),
  }, '浏览器 404 诊断不符合已验证的缺失源文件响应');
  checks.removedFileJSONError = { status: missingResponse.status(), message: missingPayload.error };
  assert.equal(selectedZIPRequests.length, 2, '所选打包请求次数错误');
  assert.deepEqual(pageErrors, [], '浏览器出现 pageerror');
  assert.deepEqual(consoleErrors, [], '浏览器出现非预期 console error');
  assert.deepEqual(serverErrors, [], '出现 HTTP 5xx 响应');
} catch (error) {
  failure = redact(error.stack || error.message || error);
  if (receiverPage && !receiverPage.isClosed()) {
    try { await screenshot(receiverPage, 'failure-redacted.png'); } catch (_) {}
  }
} finally {
  for (const cleanup of [() => browser?.close(), stopServer, () => fs.rm(temporaryDirectory, { recursive: true, force: true })]) {
    try { await cleanup(); } catch (error) { failure ||= redact(error.stack || error.message || error); }
  }
  const exitCode = failure ? 1 : 0;
  const result = {
    status: failure ? 'failed' : 'passed',
    exitCode,
    artifactsDirectory,
    checks,
    diagnostics: { consoleErrors, pageErrors, http5xx: serverErrors, expected404ResourceErrors: expectedResourceErrors },
    screenshots,
    ...(failure ? { failure } : {}),
  };
  await fs.writeFile(path.join(artifactsDirectory, 'result.json'), `${JSON.stringify(result, null, 2)}\n`);
  await fs.writeFile(path.join(artifactsDirectory, 'exit-code.txt'), `${exitCode}\n`);
  console.log(JSON.stringify(result, null, 2));
  process.exitCode = exitCode;
}
