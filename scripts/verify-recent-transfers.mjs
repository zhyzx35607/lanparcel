import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const redactDiagnostics = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');
const temporaryDirectory = await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-recent-transfers-'));
const tempDirectory = path.join(temporaryDirectory, 'tmp');
process.env.TMPDIR = tempDirectory;
const shareDirectory = path.join(temporaryDirectory, 'share');
const fixturePath = path.join(temporaryDirectory, '最近传输示例.txt');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixture = Buffer.from('LanParcel 最近传输记录重启后仍可再次分享并下载。\n', 'utf8');
const runtimeEnv = {
  ...process.env,
  TMPDIR: tempDirectory,
  TEMP: tempDirectory,
  TMP: tempDirectory,
  GOCACHE: path.join(temporaryDirectory, 'go-cache'),
  GOTMPDIR: tempDirectory,
};

const startServer = async () => {
  const server = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    env: runtimeEnv,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  server.stdout.setEncoding('utf8');
  server.stderr.setEncoding('utf8');
  server.stdout.on('data', (chunk) => { output += chunk; });
  server.stderr.on('data', (chunk) => { errorOutput += chunk; });

  const url = await new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error(`服务启动超时：${redactDiagnostics(`${output}\n${errorOutput}`)}`)), 15_000);
    const checkOutput = () => {
      const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
      if (!match) return;
      clearTimeout(timeout);
      resolve(match[1]);
    };
    server.stdout.on('data', checkOutput);
    server.once('error', (error) => {
      clearTimeout(timeout);
      reject(error);
    });
    server.once('exit', (code, signal) => {
      clearTimeout(timeout);
      reject(new Error(`服务提前退出 (${code ?? signal})：${redactDiagnostics(`${output}\n${errorOutput}`)}`));
    });
    checkOutput();
  }).catch((error) => {
    if (server.exitCode === null && server.signalCode === null) server.kill('SIGTERM');
    throw error;
  });

  return { server, url };
};

const stopServer = async (server) => {
  if (server.exitCode !== null || server.signalCode !== null) return;
  const exited = new Promise((resolve) => server.once('exit', resolve));
  if (server.exitCode !== null || server.signalCode !== null) return;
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

const waitForImage = async (image) => image.evaluate((node) => new Promise((resolve, reject) => {
  if (node.complete && node.naturalWidth > 0) return resolve();
  node.addEventListener('load', resolve, { once: true });
  node.addEventListener('error', () => reject(new Error('分享二维码加载失败')), { once: true });
}));

let browser;
let server;
const diagnostics = {
  consoleErrors: [],
  pageErrors: [],
  http5xx: [],
};
const monitorPage = (page) => {
  page.on('console', (message) => {
    if (message.type() === 'error') diagnostics.consoleErrors.push(message.text());
  });
  page.on('pageerror', (error) => diagnostics.pageErrors.push(error.message));
  page.on('response', (response) => {
    if (response.status() >= 500) {
      diagnostics.http5xx.push(`${response.status()} ${response.url()}`);
    }
  });
};
try {
  await fs.mkdir(tempDirectory, { recursive: true });
  await fs.mkdir(shareDirectory, { recursive: true });
  await fs.writeFile(fixturePath, fixture);
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], {
    cwd: repositoryRoot,
    env: runtimeEnv,
  });

  let started = await startServer();
  server = started.server;
  browser = await chromium.launch({
    headless: true,
    env: runtimeEnv,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const firstContext = await browser.newContext({ acceptDownloads: true });
  const firstPage = await firstContext.newPage();
  monitorPage(firstPage);
  await firstPage.goto(started.url, { waitUntil: 'networkidle' });
  await firstPage.locator('#file-input').setInputFiles(fixturePath);

  const initialCard = firstPage.locator('.recent-transfer-card').first();
  await initialCard.waitFor({ state: 'visible', timeout: 30_000 });
  await firstPage.waitForFunction(() => document.querySelector('.recent-transfer-card .recent-transfer-status')?.textContent.includes('可下载'), null, { timeout: 10_000 });
  assert.match(await initialCard.locator('.recent-transfer-status').textContent(), /可下载/);
  assert.equal(await initialCard.locator('.recent-transfer-name').textContent(), path.basename(fixturePath));
  assert.match(await initialCard.locator('.recent-transfer-meta').textContent(), /文件 · .* · 传输时间/);
  assert.equal(await initialCard.locator('.recent-transfer-download').isEnabled(), true);
  assert.deepEqual(await fs.readFile(path.join(shareDirectory, path.basename(fixturePath))), fixture,
    '首页上传没有将示例文件写入真实分享目录');
  const recentID = await initialCard.getAttribute('data-recent-id');
  assert.ok(recentID, '最近传输卡片缺少记录 ID');

  await firstContext.close();
  await stopServer(server);
  server = undefined;

  started = await startServer();
  server = started.server;
  const context = await browser.newContext({ acceptDownloads: true });
  const ownerPage = await context.newPage();
  monitorPage(ownerPage);
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });

  const card = ownerPage.locator(`.recent-transfer-card[data-recent-id="${recentID}"]`);
  await card.waitFor({ state: 'visible', timeout: 10_000 });
  assert.match(await card.locator('.recent-transfer-status').textContent(), /可下载/);
  assert.equal(await card.locator('.recent-transfer-share').isEnabled(), true,
    '重启后源文件存在但再次分享操作不可用');

  await card.locator('.recent-transfer-share').click();
  const resultCard = ownerPage.locator('#share-result-list .share-result-card').first();
  await resultCard.waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(await resultCard.locator('.share-result-title').textContent(), path.basename(fixturePath));
  assert.equal(await resultCard.locator('.share-management-status').textContent(), '分享链接可正常访问。');
  await waitForImage(resultCard.locator('.share-qr-image'));
  const shareURL = await resultCard.locator('.share-link-input').inputValue();
  assert.ok(shareURL, '从最近记录再次分享后没有生成分享短链接');

  const visitorPage = await context.newPage();
  monitorPage(visitorPage);
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 1,
    '再次分享的页面没有显示可下载文件');

  const downloadLink = card.locator('.recent-transfer-download');
  assert.equal(await downloadLink.evaluate((node) => node.tagName), 'A');
  assert.match(await downloadLink.getAttribute('href'), /\/api\/recent-transfers\/[^/]+\/download/);
  const [download] = await Promise.all([
    ownerPage.waitForEvent('download'),
    downloadLink.click(),
  ]);
  assert.equal(download.suggestedFilename(), path.basename(fixturePath));
  assert.deepEqual(await fs.readFile(await download.path()), fixture, '浏览器下载的文件内容与上传文件不一致');

  const [visitorDownload] = await Promise.all([
    visitorPage.waitForEvent('download'),
    visitorPage.locator('#public-share-files .public-share-file a').click(),
  ]);
  assert.equal(visitorDownload.suggestedFilename(), path.basename(fixturePath));
  assert.deepEqual(await fs.readFile(await visitorDownload.path()), fixture, '访客下载的文件内容与上传文件不一致');

  await fs.rm(path.join(shareDirectory, path.basename(fixturePath)));
  await ownerPage.locator('#refresh-recent-transfers').click();
  await ownerPage.waitForFunction((id) => {
    const card = [...document.querySelectorAll('.recent-transfer-card')]
      .find((item) => item.dataset.recentId === id);
    return card?.querySelector('.recent-transfer-status')?.textContent.includes('无法下载');
  }, recentID, { timeout: 10_000 });
  assert.match(await card.locator('.recent-transfer-status').textContent(), /源文件或文件夹已移动或删除，无法下载/);
  assert.equal(await card.locator('.recent-transfer-download').isDisabled(), true,
    '源文件已删除后下载操作仍可用');
  await card.locator('.recent-transfer-delete').click();
  await ownerPage.locator('#recent-transfers-empty').waitFor({ state: 'visible' });

  await ownerPage.locator('#file-input').setInputFiles(fixturePath);
  const clearAllCard = ownerPage.locator('.recent-transfer-card').first();
  await clearAllCard.waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(await clearAllCard.locator('.recent-transfer-name').textContent(), path.basename(fixturePath));
  await ownerPage.locator('#clear-recent-transfers').click();
  await ownerPage.locator('#recent-transfers-empty').waitFor({ state: 'visible' });

  assert.deepEqual(diagnostics.consoleErrors, [], `浏览器 console.error：${diagnostics.consoleErrors.join('; ')}`);
  assert.deepEqual(diagnostics.pageErrors, [], `浏览器页面异常：${diagnostics.pageErrors.join('; ')}`);
  assert.deepEqual(diagnostics.http5xx, [], `HTTP 5xx 响应：${diagnostics.http5xx.join('; ')}`);

  console.log(JSON.stringify({
    result: '通过',
    upload: '首页上传写入临时分享目录并显示最近传输记录',
    persistence: '程序重启后仍显示本地示例文件的最近传输记录',
    reshare: '再次分享成功，分享详情与二维码可用',
    visitor: '访客页面显示文件并成功下载',
    download: '拥有者可从最近记录直接下载且内容与上传文件逐字节一致',
    missingSource: '源文件删除后显示中文不可下载状态并禁用下载',
    deletion: '删除单条记录后列表恢复为空状态',
    clearAll: '再次上传后清空全部记录，列表恢复为空状态',
    diagnostics,
  }, null, 2));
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
