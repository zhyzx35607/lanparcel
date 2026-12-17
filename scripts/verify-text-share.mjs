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
const temporaryDirectory = await fs.mkdtemp(path.join(process.env.TMPDIR || os.tmpdir(), 'lanparcel-text-share-'));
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
  const consoleErrors = [];
  const serverErrors = [];
  ownerPage.on('pageerror', (error) => pageErrors.push(error.message));
  ownerPage.on('console', (message) => {
    if (message.type() === 'error') consoleErrors.push(message.text());
  });
  ownerPage.on('response', (response) => {
    if (response.status() >= 500) serverErrors.push(`${response.status()} ${response.url()}`);
  });
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  assert.equal(await ownerPage.locator('#create-text-share').count(), 1, '工作台存在重复的创建文字分享按钮 ID');
  assert.equal(await ownerPage.locator('#text-share-expiry').count(), 1, '工作台存在重复的文字分享有效期 ID');
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], {
    origin: new URL(started.url).origin,
  });

  const createdURLs = [];
  for (const share of shares) {
    await ownerPage.locator('#text-share-type').selectOption(share.type);
    await ownerPage.locator('#text-share-content').fill(share.text);
    await ownerPage.locator('#text-share-form #create-text-share').click();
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

  await ownerPage.locator('#text-body').fill('   ');
  await ownerPage.locator('#create-note-text-share').click();
  await ownerPage.waitForFunction(() => {
    const status = document.querySelector('#text-share-status');
    return !status?.hidden && status.classList.contains('is-error') && status.textContent.includes('请输入要分享的内容');
  });

  const noteText = '便签区按钮创建的文字分享：真实浏览器复验通过。';
  await ownerPage.locator('#text-body').fill(noteText);
  await ownerPage.locator('#text-note-share-expiry').selectOption('10m');
  const previousShareURL = await ownerPage.locator('#text-share-url').inputValue();
  const noteRequestPromise = ownerPage.waitForRequest((request) =>
    request.method() === 'POST' && new URL(request.url()).pathname === '/api/text-shares');
  await ownerPage.locator('#create-note-text-share').click();
  const noteRequest = await noteRequestPromise;
  assert.deepEqual(JSON.parse(noteRequest.postData()), {
    text: noteText,
    kind: 'text',
    shareExpiresIn: '10m',
  }, '便签区创建文字分享没有提交便签内容和有效期');
  await ownerPage.waitForFunction((previousURL) => {
    const input = document.querySelector('#text-share-url');
    return input?.value.startsWith(`${location.origin}/s/`) && input.value !== previousURL;
  }, previousShareURL, { timeout: 15_000 });
  await ownerPage.waitForFunction(() => !document.querySelector('#text-share-result')?.hidden);
  const noteShareURL = await ownerPage.locator('#text-share-url').inputValue();
  assert.ok(noteShareURL.startsWith(`${new URL(started.url).origin}/s/`), '便签区按钮没有生成分享短链接');
  await ownerPage.waitForFunction(() => {
    const qr = document.querySelector('#text-share-qr');
    return qr?.complete && qr.naturalWidth > 0;
  }, null, { timeout: 5_000 });
  await ownerPage.locator('#copy-text-share-url').click();
  await ownerPage.waitForFunction(async (url) => navigator.clipboard.readText() === url, noteShareURL, { timeout: 5_000 });
  createdURLs.push(noteShareURL);
  assert.deepEqual(consoleErrors, [], `成功创建分享时浏览器控制台报错：${consoleErrors.join('; ')}`);

  await ownerPage.locator('#text-share-type').selectOption('text');
  await ownerPage.locator('#text-share-content').fill('验证创建失败时显示明确错误。');
  await ownerPage.locator('#text-share-expiry').selectOption('custom');
  await ownerPage.locator('#text-share-expiry-at').fill('2000-01-01T00:00');
  const failedRequestPromise = ownerPage.waitForResponse((response) =>
    response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/text-shares');
  await ownerPage.locator('#text-share-form #create-text-share').click();
  const failedResponse = await failedRequestPromise;
  assert.equal(failedResponse.status(), 400, '无效到期时间没有被真实 API 拒绝');
  await ownerPage.waitForFunction(() => {
    const status = document.querySelector('#text-share-status');
    return !status?.hidden && status.classList.contains('is-error') && status.textContent.includes('自定义到期时间无效');
  });

  const visitorPage = await context.newPage();
  visitorPage.on('pageerror', (error) => pageErrors.push(error.message));
  visitorPage.on('console', (message) => {
    if (message.type() === 'error') consoleErrors.push(message.text());
  });
  visitorPage.on('response', (response) => {
    if (response.status() >= 500) serverErrors.push(`${response.status()} ${response.url()}`);
  });
  visitorPage.on('requestfailed', (request) => {
    serverErrors.push(`请求失败 ${request.url()}: ${request.failure()?.errorText || '未知原因'}`);
  });
  const noteShareID = new URL(noteShareURL).pathname.split('/').pop();
  const noteMetadataResponse = await context.request.get(
    new URL(`/api/public-share/${noteShareID}`, started.url).href,
  );
  assert.equal(noteMetadataResponse.status(), 200, '便签区创建的分享详情无法访问');
  const noteMetadata = await noteMetadataResponse.json();
  assert.equal(noteMetadata.type, 'text', `便签区分享类型不正确：${JSON.stringify(noteMetadata)}`);
  assert.equal(noteMetadata.text, noteText, '便签区分享详情正文不匹配');
  await visitorPage.goto(noteShareURL, { waitUntil: 'networkidle' });
  await visitorPage.waitForFunction(() => {
    const share = document.querySelector('#public-share');
    const error = document.querySelector('#share-page-error');
    return (share && !share.hidden) || (error && !error.hidden);
  }, null, { timeout: 5_000 });
  const receiverState = await visitorPage.evaluate(() => ({
    title: document.querySelector('#share-title')?.textContent,
    shareHidden: document.querySelector('#public-share')?.hidden,
    textHidden: document.querySelector('#public-share-text')?.hidden,
    text: document.querySelector('#public-share-text')?.textContent,
    error: document.querySelector('#share-page-error')?.textContent,
  }));
  assert.equal(receiverState.shareHidden, false, `接收页未显示分享卡片：${JSON.stringify(receiverState)}`);
  const noteSharedText = visitorPage.locator('#public-share-text');
  await noteSharedText.waitFor({ state: 'visible', timeout: 5_000 }).catch((error) => {
    throw new Error(`接收页未显示文字内容：${JSON.stringify(receiverState)}；${error.message}`);
  });
  assert.equal(await noteSharedText.textContent(), noteText, '便签区生成的分享链接内容不匹配');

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
  recentPage.on('pageerror', (error) => pageErrors.push(error.message));
  recentPage.on('console', (message) => {
    if (message.type() === 'error') consoleErrors.push(message.text());
  });
  recentPage.on('response', (response) => {
    if (response.status() >= 500) serverErrors.push(`${response.status()} ${response.url()}`);
  });
  for (const shareURL of createdURLs) {
    const response = await context.request.get(shareURL);
    assert.equal(response.status(), 200, `分享链接 ${shareURL} 无法访问`);
  }
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  assert.ok(
    consoleErrors.every((message) => message === 'Failed to load resource: the server responded with a status of 400 (Bad Request)'),
    `浏览器控制台存在非预期报错：${consoleErrors.join('; ')}`,
  );
  assert.deepEqual(serverErrors, [], `服务端返回 HTTP 5xx：${serverErrors.join('; ')}`);
  console.log(JSON.stringify({
    shareTypes: shares.map(({ type }) => type),
    noteForm: 'POST /api/text-shares 成功，链接与二维码可见，接收页正文一致',
    emptyNote: '空便签显示明确提示',
    failedRequest: '真实 API 返回 HTTP 400，页面显示明确错误',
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
