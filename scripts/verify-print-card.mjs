import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import net from 'node:net';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const temporaryDirectory = await fs.mkdtemp(path.join(repositoryRoot, '.tmp-print-card-'));
process.env.TMPDIR = path.join(temporaryDirectory, 'tmp');
const shareDirectory = path.join(temporaryDirectory, 'share');
const fixturePath = path.join(temporaryDirectory, '打印卡片冒烟文件.txt');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixture = '打印分享卡片真实浏览器冒烟验证。\n';

const findAvailablePort = async () => {
  const probe = net.createServer();
  await new Promise((resolve, reject) => {
    probe.once('error', reject);
    probe.listen(0, '127.0.0.1', resolve);
  });
  const { port } = probe.address();
  await new Promise((resolve, reject) => probe.close((error) => error ? reject(error) : resolve()));
  return port;
};

const startServer = async (port) => {
  const server = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', String(port)], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  server.stdout.setEncoding('utf8');
  server.stderr.setEncoding('utf8');
  server.stdout.on('data', (chunk) => { output += chunk; });
  server.stderr.on('data', (chunk) => { errorOutput += chunk; });
  try {
    const url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${output}\n${errorOutput}`)), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/?\?token=[^\s]+)/);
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
    });
    return { server, url };
  } catch (error) {
    if (server.exitCode === null && server.signalCode === null) server.kill('SIGTERM');
    throw error;
  }
};

const stopServer = async (server) => {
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

let browser;
let server;
try {
  await fs.mkdir(process.env.TMPDIR, { recursive: true });
  await fs.mkdir(shareDirectory, { recursive: true });
  await fs.writeFile(fixturePath, fixture);
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });

  const started = await startServer(await findAvailablePort());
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
  await ownerPage.locator('#upload-share-expiry').selectOption('10m');
  await ownerPage.locator('#file-input').setInputFiles(fixturePath);

  const shareCard = ownerPage.locator('.share-result-card[data-share-key]').first();
  await shareCard.waitFor({ state: 'visible', timeout: 30_000 });
  await ownerPage.waitForFunction(() => (
    document.querySelector('.share-management-status')?.textContent === '分享链接可正常访问。'
  ), null, { timeout: 30_000 });
  const shareURL = await shareCard.locator('.share-link-input').inputValue();
  assert.ok(shareURL, '真实分享没有生成接收地址');

  const visitorPage = await context.newPage();
  await visitorPage.addInitScript(() => {
    window.__printCalls = 0;
    window.print = () => { window.__printCalls += 1; };
  });
  visitorPage.on('pageerror', (error) => pageErrors.push(error.message));
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  const printPanel = visitorPage.locator('#print-card-panel');
  await printPanel.waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(await visitorPage.locator('#print-card-title').textContent(), '打印卡片冒烟文件.txt');
  assert.equal(await visitorPage.locator('#print-card-address').textContent(), shareURL);
  const qr = visitorPage.locator('#print-card-qr');
  await visitorPage.waitForFunction(() => {
    const image = document.querySelector('#print-card-qr');
    return image?.complete && image.naturalWidth > 0;
  }, null, { timeout: 10_000 });
  assert.ok(await qr.getAttribute('src'), '打印卡片没有二维码地址');
  const qrAlt = await qr.getAttribute('alt');
  assert.ok(qrAlt?.includes('打印卡片冒烟文件.txt'), '二维码缺少分享名称');

  await visitorPage.locator('#print-share-card').click();
  assert.equal(await visitorPage.evaluate(() => window.__printCalls), 1, '打印按钮没有调用浏览器打印');

  const downloadPromise = visitorPage.waitForEvent('download');
  await visitorPage.locator('#download-share-card').click();
  const download = await downloadPromise;
  assert.equal(download.suggestedFilename(), 'lanparcel-分享卡片.png');
  const downloadedPNG = await fs.readFile(await download.path());
  assert.deepEqual([...downloadedPNG.subarray(0, 8)], [137, 80, 78, 71, 13, 10, 26, 10], '下载文件不是 PNG');
  assert.ok(downloadedPNG.length > 1_000, '下载的分享卡片图片为空');
  assert.equal(await visitorPage.locator('#print-card-status').textContent(), '分享卡片已下载');
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    shareURL,
    preview: '真实分享详情页显示名称、接收地址和二维码',
    print: '打印按钮调用 window.print',
    png: `${download.suggestedFilename()}（${downloadedPNG.length} 字节）`,
  }, null, 2));
} finally {
  try {
    await browser?.close();
  } finally {
    try {
      await stopServer(server);
    } finally {
      await fs.rm(temporaryDirectory, { recursive: true, force: true });
    }
  }
}
