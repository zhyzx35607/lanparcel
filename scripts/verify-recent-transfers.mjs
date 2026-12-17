import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import { createRequire } from 'node:module';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const require = createRequire(process.env.PLAYWRIGHT_REQUIRE_FROM ?? import.meta.url);
const { chromium } = require('playwright');
const redactDiagnostics = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');
const temporaryDirectory = path.resolve(await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-recent-transfers-')));
const tempDirectory = path.join(temporaryDirectory, 'tmp');
const shareDirectory = path.join(temporaryDirectory, 'share');
const fixturePath = path.join(temporaryDirectory, '最近传输示例.txt');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixture = Buffer.from('LanParcel 最近传输记录重启后仍可再次分享并下载。\n', 'utf8');
const runtimeEnv = {
  ...process.env,
  TMPDIR: tempDirectory,
  TEMP: tempDirectory,
  TMP: tempDirectory,
  GOCACHE: process.env.GOCACHE ?? path.join(temporaryDirectory, 'go-cache'),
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

const browserIssues = { console: [], page: [], http: [], responses: [] };
const watchPage = (page) => {
  page.on('console', (message) => {
    if (message.type() === 'error') {
      browserIssues.console.push(`${redactDiagnostics(message.text())} ${message.location().url}`.trim());
    }
  });
  page.on('pageerror', (error) => browserIssues.page.push(redactDiagnostics(error.message)));
  page.on('response', (response) => {
    if (response.status() >= 400) browserIssues.responses.push(`${response.status()} ${redactDiagnostics(response.url())}`);
    if (response.status() >= 500) {
      browserIssues.http.push(`${response.status()} ${redactDiagnostics(response.url())}`);
    }
  });
  return page;
};

let browser;
let server;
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
    env: {
      ...runtimeEnv,
      ...(process.env.PLAYWRIGHT_TMPDIR ? { TMPDIR: process.env.PLAYWRIGHT_TMPDIR } : {}),
    },
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const firstContext = await browser.newContext({ acceptDownloads: true });
  const firstPage = watchPage(await firstContext.newPage());
  await firstPage.goto(started.url, { waitUntil: 'networkidle' });
  await firstPage.locator('#file-input').setInputFiles(fixturePath);

  const initialCard = firstPage.locator('.recent-transfer-card').first();
  await initialCard.waitFor({ state: 'visible', timeout: 30_000 });
  await firstPage.waitForFunction(() => {
    const card = document.querySelector('.recent-transfer-card');
    return card?.querySelector('.recent-transfer-status')?.textContent.includes('可以再次分享');
  }, null, { timeout: 30_000 });
  assert.equal(await initialCard.locator('.recent-transfer-name').textContent(), path.basename(fixturePath));
  assert.match(await initialCard.locator('.recent-transfer-meta').textContent(), /文件 · .* · 上次分享/);
  assert.equal(await initialCard.locator('.recent-transfer-share').isEnabled(), true);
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
  const ownerPage = watchPage(await context.newPage());
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });

  const card = ownerPage.locator(`.recent-transfer-card[data-recent-id="${recentID}"]`);
  await card.waitFor({ state: 'visible', timeout: 10_000 });
  assert.match(await card.locator('.recent-transfer-status').textContent(), /源文件仍存在/);
  await card.locator('.recent-transfer-share').click();

  const resultCard = ownerPage.locator('#share-result-list .share-result-card').first();
  await resultCard.waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(await resultCard.locator('.share-result-title').textContent(), path.basename(fixturePath));
  assert.equal(await resultCard.locator('.share-management-status').textContent(), '分享链接可正常访问。');
  await waitForImage(resultCard.locator('.share-qr-image'));
  const shareURL = await resultCard.locator('.share-link-input').inputValue();
  assert.ok(shareURL, '从最近记录再次分享后没有生成分享短链接');

  const visitorPage = watchPage(await context.newPage());
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 1,
    '再次分享的页面没有显示可下载文件');
  const [download] = await Promise.all([
    visitorPage.waitForEvent('download'),
    visitorPage.locator('#public-share-files .public-share-file a').click(),
  ]);
  assert.equal(download.suggestedFilename(), path.basename(fixturePath));
  assert.deepEqual(await fs.readFile(await download.path()), fixture, '浏览器下载的文件内容与上传文件不一致');

  await fs.rm(path.join(shareDirectory, path.basename(fixturePath)));
  await ownerPage.locator('#refresh-recent-transfers').click();
  await ownerPage.waitForFunction((id) => {
    const card = [...document.querySelectorAll('.recent-transfer-card')]
      .find((item) => item.dataset.recentId === id);
    return card?.querySelector('.recent-transfer-status')?.textContent.includes('源文件已移动或删除');
  }, recentID, { timeout: 10_000 });
  assert.equal(await card.locator('.recent-transfer-share').isDisabled(), true,
    '源文件已删除后仍允许从最近记录再次分享');
  await card.locator('.recent-transfer-delete').click();
  await ownerPage.locator('#recent-transfers-empty').waitFor({ state: 'visible' });

  await ownerPage.locator('#file-input').setInputFiles(fixturePath);
  const clearAllCard = ownerPage.locator('.recent-transfer-card').first();
  await clearAllCard.waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(await clearAllCard.locator('.recent-transfer-name').textContent(), path.basename(fixturePath));
  await ownerPage.locator('#clear-recent-transfers').click();
  await ownerPage.locator('#recent-transfers-empty').waitFor({ state: 'visible' });
  assert.deepEqual(browserIssues.console, [], `浏览器控制台错误：${browserIssues.console.join('; ')}；失败请求：${browserIssues.responses.join('; ')}`);
  assert.deepEqual(browserIssues.page, [], `浏览器页面错误：${browserIssues.page.join('; ')}`);
  assert.deepEqual(browserIssues.http, [], `浏览器 HTTP 5xx：${browserIssues.http.join('; ')}`);

  console.log(JSON.stringify({
    persistence: '程序重启后仍显示本地示例文件的最近分享记录',
    reshare: '再次分享成功，分享详情与二维码可用',
    download: '浏览器实际下载内容与上传文件逐字节一致',
    missingSource: '源文件删除后显示中文状态并禁用再次分享',
    deletion: '删除单条记录后列表恢复为空状态',
    clearAll: '再次上传后清空全部记录，列表恢复为空状态',
    browserErrors: '无控制台错误、页面异常或 HTTP 5xx',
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
