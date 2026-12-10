import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const temporaryDirectory = await fs.mkdtemp(path.join(repositoryRoot, '.tmp-expiring-share-'));
process.env.TMPDIR = path.join(temporaryDirectory, 'tmp');
const shareDirectory = path.join(temporaryDirectory, 'share');
const fixturePath = path.join(temporaryDirectory, '临时交付.txt');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixture = 'LanParcel 临时文件分享真实浏览器冒烟验证。\n';

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const server = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  server.stdout.setEncoding('utf8');
  server.stderr.setEncoding('utf8');
  server.stdout.on('data', (chunk) => { output += chunk; });
  server.stderr.on('data', (chunk) => { errorOutput += chunk; });

  const url = await new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error(`服务启动超时：${output}\n${errorOutput}`)), 15_000);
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
      reject(new Error(`服务提前退出 (${code ?? signal})：${output}\n${errorOutput}`));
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

let browser;
let server;
try {
  await fs.mkdir(process.env.TMPDIR, { recursive: true });
  await fs.mkdir(shareDirectory, { recursive: true });
  await fs.writeFile(fixturePath, fixture);
  const started = await startServer();
  server = started.server;
  browser = await chromium.launch({
    headless: true,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const context = await browser.newContext({ acceptDownloads: true });
  const ownerPage = await context.newPage();
  const pageErrors = [];
  ownerPage.on('pageerror', (error) => pageErrors.push(error.message));
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  await ownerPage.locator('#upload-share-expiry').selectOption('1h');
  await ownerPage.locator('#file-input').setInputFiles(fixturePath);

  const card = ownerPage.locator('.share-result-card[data-share-key]').first();
  await card.waitFor({ state: 'visible', timeout: 30_000 });
  await ownerPage.waitForFunction(() => {
    const status = document.querySelector('.share-management-status');
    return status?.textContent === '分享链接可正常访问。';
  }, null, { timeout: 30_000 });
  assert.match(await card.locator('.share-expiration').textContent(), /到期 .*剩余/);
  assert.equal(await card.locator('.share-manage-close').isDisabled(), false, '创建者结束分享按钮不可用');
  await card.locator('.share-qr-image').evaluate((image) => new Promise((resolve, reject) => {
    if (image.complete && image.naturalWidth > 0) return resolve();
    image.addEventListener('load', resolve, { once: true });
    image.addEventListener('error', () => reject(new Error('分享二维码加载失败')), { once: true });
  }));

  const shareURL = await card.locator('.share-link-input').inputValue();
  assert.ok(shareURL, '没有生成分享短链接');
  const shareID = new URL(shareURL).pathname.split('/').filter(Boolean).at(-1);
  const shareResponse = await context.request.get(new URL(`/api/public-share/${shareID}`, started.url).href);
  assert.equal(shareResponse.status(), 200, '分享详情不可访问');
  const share = await shareResponse.json();
  assert.ok(share.expiresAt, '分享详情没有返回到期时间');
  assert.ok(new Date(share.expiresAt).getTime() > Date.now(), '分享创建后已经到期');

  const initialExpiry = new Date(share.expiresAt).getTime();
  await card.locator('.share-manage-extend').click();
  await ownerPage.waitForFunction(async ({ id, minimumExpiry }) => {
    try {
      const response = await fetch(`/api/public-share/${encodeURIComponent(id)}`);
      if (!response.ok) return false;
      const current = await response.json();
      return new Date(current.expiresAt).getTime() >= minimumExpiry;
    } catch {
      return false;
    }
  }, { id: shareID, minimumExpiry: initialExpiry + 23 * 60 * 60 * 1000 }, { timeout: 10_000 });
  const extendedResponse = await context.request.get(new URL(`/api/public-share/${shareID}`, started.url).href);
  assert.equal(extendedResponse.status(), 200, '延长后分享详情不可访问');
  const extendedShare = await extendedResponse.json();
  const extension = new Date(extendedShare.expiresAt).getTime() - initialExpiry;
  assert.ok(Math.abs(extension - 24 * 60 * 60 * 1000) < 1_000, `延长有效期不等于 24 小时：${extension}ms`);

  const visitorPage = await context.newPage();
  visitorPage.on('pageerror', (error) => pageErrors.push(error.message));
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  assert.match(await visitorPage.locator('#share-expiry').textContent(), /到期时间：/);
  assert.match(await visitorPage.locator('#share-countdown').textContent(), /剩余有效时间：/);
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 1);

  const [download] = await Promise.all([
    visitorPage.waitForEvent('download'),
    visitorPage.locator('#public-share-files .public-share-file a').click(),
  ]);
  assert.equal(download.suggestedFilename(), path.basename(fixturePath));
  assert.equal(await fs.readFile(await download.path(), 'utf8'), fixture, '到期前下载的文件内容不一致');

  await card.locator('.share-manage-close').click();
  await ownerPage.waitForFunction(() => {
    const status = document.querySelector('.share-management-status');
    return status?.textContent.includes('已提前结束');
  }, null, { timeout: 10_000 });
  assert.equal(await card.locator('.share-manage-close').isDisabled(), true, '结束后的管理按钮仍可用');

  await visitorPage.reload({ waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#share-title').textContent(), '分享已失效');
  assert.match(await visitorPage.locator('#share-summary').textContent(), /创建者已提前结束/);
  assert.match(await visitorPage.locator('#share-countdown').textContent(), /已结束/);
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 0);
  assert.match(await visitorPage.locator('#public-share-files').textContent(), /分享已失效，下载入口已关闭/);
  const deniedDownload = await context.request.get(new URL(`/api/public-share/${shareID}/download/0`, started.url).href);
  assert.equal(deniedDownload.status(), 410, '手动结束后服务端仍允许下载');
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);

  console.log(JSON.stringify({
    shareExpiry: extendedShare.expiresAt,
    beforeClose: '分享详情与二维码可用，短链接可打开，文件可下载；创建者成功延长 24 小时',
    afterClose: '页面显示中文失效提示，下载入口隐藏且服务端返回 HTTP 410',
    downloadedFile: path.basename(fixturePath),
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
