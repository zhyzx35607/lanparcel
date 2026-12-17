import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const temporaryRoot = path.join(repositoryRoot, '.tmp-browser');
await fs.mkdir(temporaryRoot, { recursive: true });
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'text-share-'));
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const shares = [
  { type: 'text', text: '局域网文字分享冒烟验证：中文内容可直接阅读。' },
  { type: 'link', text: 'https://example.com/局域网分享?source=lanparcel' },
  { type: 'code', text: 'func greet() {\n\tfmt.Println("你好，世界")\n}\n' },
];

const startServer = async () => {
  const env = {
    ...process.env,
    TMPDIR: temporaryDirectory,
    XDG_STATE_HOME: path.join(temporaryDirectory, 'state'),
  };
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot, env });
  const server = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    env,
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
  await fs.mkdir(shareDirectory, { recursive: true });
  const started = await startServer();
  server = started.server;
  browser = await chromium.launch({
    headless: true,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const context = await browser.newContext();
  const ownerPage = await context.newPage();
  const pageErrors = [];
  ownerPage.on('pageerror', (error) => pageErrors.push(error.message));
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], {
    origin: new URL(started.url).origin,
  });

  const createdURLs = [];
  for (const share of shares) {
    await ownerPage.locator('#text-share-type').selectOption(share.type);
    await ownerPage.locator('#text-share-content').fill(share.text);
    await ownerPage.locator('#create-text-share').click();
    await ownerPage.waitForFunction((previousURL) => {
      const input = document.querySelector('#text-share-url');
      return input?.value.startsWith(`${location.origin}/s/`) && input.value !== previousURL;
    }, createdURLs.at(-1) || '', { timeout: 15_000 });
    const shareURL = await ownerPage.locator('#text-share-url').inputValue();
    assert.ok(shareURL.startsWith(`${new URL(started.url).origin}/s/`), '分享地址不是服务生成的 /s/ 短链接');
    await ownerPage.waitForFunction(() => {
      const qr = document.querySelector('#text-share-qr');
      return qr?.complete && qr.naturalWidth > 0;
    }, null, { timeout: 5_000 });
    createdURLs.push(shareURL);
  }

  const visitorPage = await context.newPage();
  visitorPage.on('pageerror', (error) => pageErrors.push(error.message));
  await visitorPage.goto(createdURLs[2], { waitUntil: 'networkidle' });
  const sharedText = visitorPage.locator('#public-share-text');
  await sharedText.waitFor({ state: 'visible' });
  assert.equal(await sharedText.textContent(), shares[2].text, '代码分享正文不匹配');
  assert.equal(await sharedText.evaluate((node) => node.classList.contains('is-code')), true, '代码分享未启用等宽代码展示');
  assert.equal(await sharedText.evaluate((node) => node.tagName.toLowerCase()), 'pre', '代码分享没有保留换行格式');
  await visitorPage.locator('#copy-shared-text').click();
  await visitorPage.waitForFunction(async (text) => navigator.clipboard.readText() === text, shares[2].text, { timeout: 5_000 });

  await ownerPage.waitForFunction(() => document.querySelectorAll('#recent-text-shares a.text-share-recent-link').length >= 3);
  const recentURLs = await ownerPage.locator('#recent-text-shares a.text-share-recent-link').evaluateAll((links) => links.map((link) => link.href));
  assert.ok(recentURLs.includes(createdURLs[2]), '最近文字分享没有保留刚创建的分享链接');
  const latestRecentLink = ownerPage.locator(`#recent-text-shares a.text-share-recent-link[href="${createdURLs[2]}"]`);
  const [recentPage] = await Promise.all([
    ownerPage.waitForEvent('popup'),
    latestRecentLink.click(),
  ]);
  recentPage.on('pageerror', (error) => pageErrors.push(error.message));
  await recentPage.waitForLoadState('networkidle');
  assert.equal(await recentPage.locator('#public-share-text').textContent(), shares[2].text, '从最近分享打开后内容不匹配');

  for (const [index, shareURL] of createdURLs.entries()) {
    const response = await context.request.get(shareURL);
    assert.equal(response.status(), 200, `${shares[index].type}分享链接无法访问`);
  }
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    shareTypes: shares.map(({ type }) => type),
    copiedCode: '真实浏览器剪贴板内容一致',
    recentShare: '从工作台最近分享重新打开成功',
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
