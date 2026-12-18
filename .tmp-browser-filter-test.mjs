import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = '/data/factory-workspaces/auto-20261219-lanparcel-share-filename-filter';
const temporaryRoot = path.join(repositoryRoot, '.tmp-browser');
const redactDiagnostics = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');
await fs.mkdir(temporaryRoot, { recursive: true });
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'download-queue-'));
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixtures = new Map([
  ['队列说明.txt', '第一份文件：多选队列验证。\n'],
  ['旅行照片.jpg', 'JPG-SAMPLE-TRAVEL-北京-第一天'],
  ['项目清单.csv', '名称,数量\n便签,3\n'],
]);
const totalBytes = [...fixtures.values()].reduce((total, content) => total + Buffer.byteLength(content), 0);

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const process = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  process.stdout.setEncoding('utf8');
  process.stderr.setEncoding('utf8');
  process.stdout.on('data', (chunk) => { output += chunk; });
  process.stderr.on('data', (chunk) => { errorOutput += chunk; });

  try {
    const url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${redactDiagnostics(`${output}\n${errorOutput}`)}`)), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/?\?token=[^\s]+)/);
        if (match) {
          clearTimeout(timeout);
          resolve(match[1]);
        }
      };
      process.stdout.on('data', checkOutput);
      process.once('error', (error) => { clearTimeout(timeout); reject(error); });
      process.once('exit', (code, signal) => {
        clearTimeout(timeout);
        reject(new Error(`服务提前退出 (${code ?? signal})：${redactDiagnostics(`${output}\n${errorOutput}`)}`));
      });
      checkOutput();
    });
    return { process, url };
  } catch (error) {
    if (process.exitCode === null && process.signalCode === null) process.kill('SIGTERM');
    throw error;
  }
};

const stopServer = async (process) => {
  if (process.exitCode !== null || process.signalCode !== null) return;
  const exited = new Promise((resolve) => process.once('exit', resolve));
  process.kill('SIGTERM');
  let timeout;
  const stopped = await Promise.race([
    exited.then(() => true),
    new Promise((resolve) => { timeout = setTimeout(() => resolve(false), 5_000); }),
  ]);
  clearTimeout(timeout);
  if (!stopped) {
    process.kill('SIGKILL');
    await exited;
  }
};

let browser;
let server;
try {
  await fs.mkdir(shareDirectory, { recursive: true });
  const fixturePaths = [];
  for (const [name, content] of fixtures) {
    const fixturePath = path.join(temporaryDirectory, name);
    await fs.writeFile(fixturePath, content);
    fixturePaths.push(fixturePath);
  }

  const started = await startServer();
  server = started.process;
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ acceptDownloads: true });
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(redactDiagnostics(error.message)));
  await page.goto(started.url, { waitUntil: 'networkidle' });

  await page.locator('#file-input').setInputFiles(fixturePaths);
  await page.waitForFunction((expectedCount) => {
    const rows = [...document.querySelectorAll('#upload-list .upload-item')];
    return rows.length === expectedCount && rows.every((row) => row.classList.contains('success'));
  }, fixtures.size, { timeout: 30_000 });
  for (const name of fixtures.keys()) {
    await page.locator('#file-rows .entry-name', { hasText: name }).waitFor({ state: 'visible' });
  }

  for (const name of fixtures.keys()) {
    await page.locator(`#file-rows input[data-path="${name}"]`).check();
  }
  assert.equal(await page.locator('#selected-count').textContent(), String(fixtures.size), '队列文件数错误');
  const selectedFilesText = await page.locator('#selected-files').textContent();
  for (const name of fixtures.keys()) assert.ok(selectedFilesText.includes(name), `已选清单缺少 ${name}`);
  assert.ok((await page.locator('#selected-size').textContent()).includes(`${totalBytes} B`), '队列总大小错误');
  assert.equal(await page.locator('#download-zip').isEnabled(), true, '有多个文件时打包按钮未启用');

  const archiveName = '下载队列-旅行与项目.zip';
  await page.locator('#archive-name').fill(archiveName);

  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.locator('#download-zip').click(),
  ]);
  assert.equal(download.suggestedFilename(), archiveName, '下载的压缩包名称错误');
  const archivePath = path.join(temporaryDirectory, 'queue.zip');
  await download.saveAs(archivePath);
  const { stdout: namesOutput } = await execFileAsync('unzip', ['-Z1', archivePath]);
  const archivedNames = namesOutput.trim().split(/\r?\n/).filter(Boolean).sort();
  assert.deepEqual(archivedNames, [...fixtures.keys()].sort(), 'ZIP 中文件清单与队列不一致');
  for (const [name, content] of fixtures) {
    const { stdout } = await execFileAsync('unzip', ['-p', archivePath, name], { encoding: 'buffer' });
    assert.deepEqual(Buffer.from(stdout), Buffer.from(content), `ZIP 中的文件内容错误：${name}`);
  }

  for (const [name, content] of fixtures) {
    const row = page.locator('#file-rows tr').filter({ hasText: name });
    const link = await row.locator('a.row-download').getAttribute('href');
    const response = await page.request.get(new URL(link, started.url).toString());
    assert.equal(response.status(), 200, `ZIP 下载后原分享链接失效：${name}`);
    assert.deepEqual(await response.body(), Buffer.from(content), `原分享文件内容改变：${name}`);
  }

  const shareResultCount = await page.locator('.share-result-card[data-share-key]').count();
  await page.locator('#create-share').click();
  await page.waitForFunction((previousCount) =>
    document.querySelectorAll('.share-result-card[data-share-key]').length > previousCount,
  shareResultCount, { timeout: 15_000 });
  const shareURL = await page.locator('.share-result-card[data-share-key] .share-link-input').last().inputValue();
  assert.ok(shareURL, '没有为多项文件生成公开分享链接');

  const visitorPage = await browser.newPage({ acceptDownloads: true });
  visitorPage.on('pageerror', (error) => pageErrors.push(redactDiagnostics(error.message)));
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  const shareRows = visitorPage.locator('#public-share-files .public-share-file');
  await shareRows.first().waitFor({ state: 'visible' });
  assert.equal(await shareRows.count(), fixtures.size, '公开分享页文件数量错误');

  const filterInput = visitorPage.locator('#share-file-filter');
  await filterInput.fill('照片');
  assert.equal(await shareRows.count(), 1, '中文筛选应只显示一个文件');
  assert.equal(await shareRows.first().locator('.public-share-file-info strong').textContent(), '旅行照片.jpg');
  assert.match(await visitorPage.locator('#share-file-filter-summary').textContent(), /匹配 1 \/ 3 个文件/);
  await filterInput.fill(' 旅 行 照 片 ');
  assert.equal(await shareRows.count(), 1, '筛选应忽略文件名空格');
  await filterInput.fill('TXT');
  assert.equal(await shareRows.count(), 1, '英文大小写不敏感筛选应匹配扩展名');
  await filterInput.fill('旅行');
  assert.equal(await shareRows.count(), 1, '中文筛选恢复应只显示一个文件');
  await visitorPage.locator('#select-share-filtered').click();
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').count(), 1, '选择当前结果应只加入可见文件');
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').first().textContent(), '旅行照片.jpg');
  await filterInput.fill('');
  assert.equal(await shareRows.count(), fixtures.size, '清空筛选应恢复全部文件');
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').count(), 1, '清空筛选不应丢失队列选择');
  assert.equal(await visitorPage.locator('[data-share-file-index="1"]').isChecked(), true, '已选可见文件复原后应保持勾选');
  await visitorPage.locator('#share-select-all').check();
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').count(), fixtures.size, '全选应选择全部可见文件');
  await filterInput.fill('项目');
  assert.equal(await visitorPage.locator('#share-select-all').isChecked(), true, '筛选后全选状态应反映当前可见文件');
  await visitorPage.locator('#share-select-all').uncheck();
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').count(), 2, '筛选后取消全选应保留隐藏队列选择');
  assert.equal((await visitorPage.locator('#share-queue-list').textContent()).includes('旅行照片.jpg'), true, '筛选后取消全选不应清除隐藏项');
  await visitorPage.locator('#clear-share-queue').click();
  await filterInput.fill('');
  assert.equal(await visitorPage.locator('#share-queue-list .share-queue-item strong').count(), 2, '取消当前结果选择后隐藏项应仍在队列');
  for (const name of fixtures.keys()) {
    assert.equal(await shareRows.filter({ hasText: name }).count(), 1, `公开分享页缺少 ${name}`);
  }

  const queuedIndices = [0, 2];
  const queuedFiles = queuedIndices.map((index) => [...fixtures.entries()][index]);
  const queuedBytes = queuedFiles.reduce((total, [, content]) => total + Buffer.byteLength(content), 0);
  for (const index of queuedIndices) {
    await visitorPage.locator(`[data-share-file-index="${index}"]`).check();
  }
  assert.ok((await visitorPage.locator('#share-queue-summary').textContent()).includes(`2 个文件 · ${queuedBytes} B`), '公开分享队列数量或大小错误');
  const queuedNames = await visitorPage.locator('#share-queue-list .share-queue-item strong').allTextContents();
  assert.deepEqual(queuedNames, queuedFiles.map(([name]) => name), '公开分享队列内容错误');

  const publicArchiveName = '公开分享-选中项.zip';
  await visitorPage.locator('#share-archive-name').fill(publicArchiveName);
  const [publicDownload] = await Promise.all([
    visitorPage.waitForEvent('download'),
    visitorPage.locator('#download-share-queue').click(),
  ]);
  assert.equal(publicDownload.suggestedFilename(), publicArchiveName, '公开分享压缩包名称错误');
  const publicArchivePath = path.join(temporaryDirectory, 'public-share-queue.zip');
  await publicDownload.saveAs(publicArchivePath);
  const { stdout: publicNamesOutput } = await execFileAsync('unzip', ['-Z1', publicArchivePath]);
  const publicArchivedNames = publicNamesOutput.trim().split(/\r?\n/).filter(Boolean).sort();
  assert.deepEqual(publicArchivedNames, queuedFiles.map(([name]) => name).sort(), '公开分享 ZIP 内容与队列不一致');
  for (const [name, content] of queuedFiles) {
    const { stdout } = await execFileAsync('unzip', ['-p', publicArchivePath, name], { encoding: 'buffer' });
    assert.deepEqual(Buffer.from(stdout), Buffer.from(content), `公开分享 ZIP 中的文件内容错误：${name}`);
  }

  const [singleDownload] = await Promise.all([
    visitorPage.waitForEvent('download'),
    shareRows.nth(queuedIndices[0]).locator('a').click(),
  ]);
  assert.equal(singleDownload.suggestedFilename(), queuedFiles[0][0], '公开分享原文件下载名称错误');
  assert.deepEqual(await fs.readFile(await singleDownload.path()), Buffer.from(queuedFiles[0][1]), '公开分享原文件无法单独下载');

  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    uploaded: fixtures.size,
    selected: fixtures.size,
    totalBytes,
    archiveEntries: archivedNames,
    publicShareQueued: queuedFiles.map(([name]) => name),
    publicShareArchiveEntries: publicArchivedNames,
    publicShareOriginalDownload: singleDownload.suggestedFilename(),
    originalLinksStillWork: true,
  }, null, 2));
} catch (error) {
  const safeError = new Error(redactDiagnostics(error instanceof Error ? error.message : String(error)));
  if (error instanceof Error && error.stack) safeError.stack = redactDiagnostics(error.stack);
  throw safeError;
} finally {
  try {
    await browser?.close();
  } finally {
    try {
      if (server) await stopServer(server);
    } finally {
      await fs.rm(temporaryDirectory, { recursive: true, force: true });
    }
  }
}
