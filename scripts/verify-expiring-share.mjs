import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const temporaryDirectory = await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-expiring-share-'));
process.env.TMPDIR = path.join(temporaryDirectory, 'tmp');
const shareDirectory = path.join(temporaryDirectory, 'share');
const fixturePath = path.join(temporaryDirectory, '临时交付.txt');
const revokedFixturePath = path.join(temporaryDirectory, '撤销验证.txt');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixture = 'LanParcel 临时文件分享真实浏览器冒烟验证。\n';
const revokedFixture = 'LanParcel 分享撤销真实浏览器冒烟验证。\n';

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

  const url = await new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error(`服务启动超时：${output}\n${errorOutput}`)), 15_000);
    const checkOutput = () => {
      const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/\?token=[^\s]+)/);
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
  await fs.writeFile(revokedFixturePath, revokedFixture);
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const port = await findAvailablePort();
  const started = await startServer(port);
  server = started.server;
  browser = await chromium.launch({
    headless: true,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const context = await browser.newContext({ acceptDownloads: true });
  const pageErrors = [];
  const consoleErrors = [];
  const serverErrors = [];
  context.on('page', (page) => {
    page.on('pageerror', (error) => pageErrors.push(error.message));
    page.on('console', (message) => {
      if (message.type() === 'error') {
        const location = message.location();
        consoleErrors.push(`${page.url()} ${message.text()} (${location.url}:${location.lineNumber})`);
      }
    });
    page.on('response', (response) => {
      if (response.status() >= 500) serverErrors.push(`${response.status()} ${response.url()}`);
    });
  });
  const ownerPage = await context.newPage();
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  await ownerPage.locator('#upload-share-expiry').selectOption('10m');
  await ownerPage.locator('#file-input').setInputFiles(fixturePath);

  const card = ownerPage.locator('.share-result-card[data-share-key]').first();
  await card.waitFor({ state: 'visible', timeout: 30_000 });
  await ownerPage.waitForFunction(() => {
    const status = document.querySelector('.share-management-status');
    return status?.textContent === '分享链接可正常访问。';
  }, null, { timeout: 30_000 });
  assert.match(await card.locator('.share-expiration:not(.share-created)').textContent(), /到期 .*剩余/);
  assert.match(await card.locator('.share-created').textContent(), /^创建于 .+/);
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
  assert.ok(share.createdAt, '分享详情没有返回创建时间');
  assert.ok(share.expiresAt, '分享详情没有返回到期时间');
  assert.ok(new Date(share.expiresAt).getTime() > Date.now(), '分享创建后已经到期');

  const textContent = '仅用于有效期验证的文字分享内容。';
  const ownerToken = new URL(started.url).searchParams.get('token');
  const textShareResponse = await context.request.post(new URL(`/api/shares?token=${encodeURIComponent(ownerToken)}`, started.url).href, {
    data: { text: textContent, shareExpiresIn: '10m' },
  });
  assert.equal(textShareResponse.status(), 201, '文字分享创建失败');
  const textShare = await textShareResponse.json();
  assert.equal(textShare.type, 'text');
  assert.equal(textShare.text, textContent, '有效期内文字分享内容不可读取');
  assert.ok(new Date(textShare.expiresAt).getTime() > Date.now(), '文字分享创建后已经到期');

  const textVisitorPage = await context.newPage();
  await textVisitorPage.goto(new URL(`/s/${textShare.id}`, started.url).href, { waitUntil: 'networkidle' });
  assert.equal(await textVisitorPage.locator('#public-share-text').textContent(), textContent);
  assert.match(await textVisitorPage.locator('#share-expiry').textContent(), /到期时间：/);
  assert.match(await textVisitorPage.locator('#share-countdown').textContent(), /剩余有效时间：/);

  const visitorPage = await context.newPage();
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

  await ownerPage.locator('#file-input').setInputFiles(revokedFixturePath);
  const revokedCard = ownerPage.locator('.share-result-card[data-share-key]').nth(1);
  await revokedCard.waitFor({ state: 'visible', timeout: 30_000 });
  await ownerPage.waitForFunction(() => {
    const cards = document.querySelectorAll('.share-result-card[data-share-key]');
    return cards.length > 1 && cards[1].querySelector('.share-management-status')?.textContent === '分享链接可正常访问。';
  }, null, { timeout: 30_000 });
  const revokedShareURL = await revokedCard.locator('.share-link-input').inputValue();
  assert.ok(revokedShareURL, '没有生成撤销验证短链接');
  await revokedCard.locator('.share-manage-close').click();
  await ownerPage.waitForFunction(() => {
    const cards = document.querySelectorAll('.share-result-card[data-share-key]');
    return cards[1]?.querySelector('.share-management-status')?.textContent === '已提前结束，访问者无法再下载。';
  }, null, { timeout: 10_000 });
  assert.equal(await revokedCard.locator('.share-manage-close').isDisabled(), true);
  assert.equal(await revokedCard.locator('.share-qr-link').isHidden(), true, '结束后的分享仍显示二维码入口');
  assert.equal(await revokedCard.locator('.share-qr-download').isHidden(), true, '结束后的分享仍显示二维码下载入口');

  await stopServer(server);
  server = undefined;

  const manifestPath = path.join(shareDirectory, '.lanparcel', 'qr-shares.json');
  const shares = JSON.parse(await fs.readFile(manifestPath, 'utf8'));
  assert.ok(shares[shareID], '持久化分享清单中找不到刚创建的分享');
  shares[shareID].expiresAt = new Date(Date.now() - 1_000).toISOString();
  assert.ok(shares[textShare.id], '持久化分享清单中找不到文字分享');
  shares[textShare.id].expiresAt = new Date(Date.now() - 1_000).toISOString();
  await fs.writeFile(manifestPath, `${JSON.stringify(shares, null, 2)}\n`);

  const restarted = await startServer(port);
  server = restarted.server;
  const expiredShareURL = new URL(`/s/${shareID}`, restarted.url).href;
  await visitorPage.goto(expiredShareURL, { waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#share-title').textContent(), '分享已到期');
  assert.match(await visitorPage.locator('#share-summary').textContent(), /分享已到期/);
  assert.match(await visitorPage.locator('#share-countdown').textContent(), /已到期/);
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 0);
  assert.match(await visitorPage.locator('#public-share-files').textContent(), /分享已到期，下载入口已关闭/);
  const deniedDownload = await context.request.get(new URL(`/api/public-share/${shareID}/download/0`, restarted.url).href);
  assert.equal(deniedDownload.status(), 410, '到期后服务端仍允许下载');
  const expiredMetadataResponse = await context.request.get(new URL(`/api/public-share/${shareID}`, restarted.url).href);
  assert.equal(expiredMetadataResponse.status(), 200, '到期分享元数据不可读取');
  const expiredMetadata = await expiredMetadataResponse.json();
  assert.equal(expiredMetadata.expired, true, '到期分享没有标记为失效');
  assert.equal(expiredMetadata.name, '', '到期文件分享元数据仍暴露分享名称');
  assert.equal(expiredMetadata.itemCount, 0, '到期文件分享元数据仍暴露文件数量');
  assert.deepEqual(expiredMetadata.files, [], '到期文件分享元数据仍暴露文件列表');
  assert.equal(JSON.stringify(expiredMetadata).includes(path.basename(fixturePath)), false, '到期文件分享元数据仍暴露文件名');
  const expiredLinkResponse = await context.request.get(new URL(`/api/share/${shareID}`, restarted.url).href);
  assert.equal(expiredLinkResponse.status(), 200, '到期分享元数据别名不可读取');
  const expiredLink = await expiredLinkResponse.json();
  assert.equal(expiredLink.expired, true, '到期分享元数据别名没有标记为失效');
  assert.equal(expiredLink.name, '', '到期分享元数据别名仍暴露文件名');
  assert.deepEqual(expiredLink.files, [], '到期分享元数据别名仍暴露文件列表');

  const expiredTextMetadataResponse = await context.request.get(new URL(`/api/public-share/${textShare.id}`, restarted.url).href);
  assert.equal(expiredTextMetadataResponse.status(), 200, '到期文字分享元数据不可读取');
  const expiredTextMetadata = await expiredTextMetadataResponse.json();
  assert.equal(expiredTextMetadata.expired, true, '到期文字分享没有标记为失效');
  assert.equal(expiredTextMetadata.text, undefined, '到期文字分享仍泄露正文');
  const expiredTextPage = await context.newPage();
  await expiredTextPage.goto(new URL(`/s/${textShare.id}`, restarted.url).href, { waitUntil: 'networkidle' });
  assert.equal(await expiredTextPage.locator('#share-title').textContent(), '分享已到期');
  assert.match(await expiredTextPage.locator('#share-summary').textContent(), /已到期/);

  const revokedShareID = new URL(revokedShareURL).pathname.split('/').filter(Boolean).at(-1);
  await visitorPage.goto(revokedShareURL, { waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#share-title').textContent(), '分享已结束');
  assert.equal(await visitorPage.locator('#share-summary').textContent(), '创建者已提前结束此分享，当前无法获取内容。');
  assert.equal(await visitorPage.locator('#share-expiry').textContent(), '此分享已被创建者提前结束');
  assert.match(await visitorPage.locator('#public-share-files').textContent(), /分享已结束，下载入口已关闭。/);
  const revokedDownload = await context.request.get(new URL(`/api/public-share/${revokedShareID}/download/0`, restarted.url).href);
  assert.equal(revokedDownload.status(), 410, '撤销后服务端仍允许下载');
  const revokedMetadataResponse = await context.request.get(new URL(`/api/public-share/${revokedShareID}`, restarted.url).href);
  assert.equal(revokedMetadataResponse.status(), 200, '撤销分享元数据不可读取');
  const revokedMetadata = await revokedMetadataResponse.json();
  assert.equal(revokedMetadata.closed, true, '已撤销分享未标记为结束');
  assert.equal(revokedMetadata.expired, true, '已撤销分享未标记为失效');
  await ownerPage.close();

  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  assert.deepEqual(consoleErrors, [], `浏览器控制台报错：${consoleErrors.join('; ')}`);
  assert.deepEqual(serverErrors, [], `浏览器请求收到 HTTP 5xx：${serverErrors.join('; ')}`);

  console.log(JSON.stringify({
    shareExpiry: share.expiresAt,
    beforeExpiry: '10 分钟分享详情与二维码可用，短链接可打开，文件可下载',
    textShare: '文字分享有效期内返回正文，模拟到期后正文不再返回且接收页显示失效提示',
    afterExpiry: '模拟到期后接收页面显示中文失效提示，详情元数据脱敏且下载接口返回 HTTP 410',
    afterRevocation: '网页创建者结束分享后，接收页面显示中文失效提示',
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
