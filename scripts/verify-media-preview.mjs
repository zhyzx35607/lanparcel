import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import net from 'node:net';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const redactDiagnostics = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');
process.chdir(repositoryRoot);
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(repositoryRoot, '.tmp-playwright-browsers');
const { chromium } = await import('playwright');
const fixtureDirectory = path.join(repositoryRoot, 'docs', 'verification', 'media-preview');
const fixtureNames = ['landscape.jpg', 'landscape.png', 'tone.mp3', 'note.txt'];
const temporaryDirectory = await fs.mkdtemp(path.join(repositoryRoot, '.tmp-media-preview-'));
const absoluteTemporaryDirectory = path.join(temporaryDirectory, 'tmp');
const shortTemporaryDirectory = path.relative(repositoryRoot, absoluteTemporaryDirectory);
process.env.TMPDIR = shortTemporaryDirectory;
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const runtimeEnv = {
  ...process.env,
  TMPDIR: absoluteTemporaryDirectory,
  TEMP: absoluteTemporaryDirectory,
  TMP: absoluteTemporaryDirectory,
  XDG_CACHE_HOME: path.join(temporaryDirectory, 'xdg-cache'),
  XDG_CONFIG_HOME: path.join(temporaryDirectory, 'xdg-config'),
  GOCACHE: process.env.GOCACHE || path.join(temporaryDirectory, 'go-cache'),
  GOMODCACHE: process.env.GOMODCACHE || path.join(temporaryDirectory, 'go-mod-cache'),
  GOTMPDIR: absoluteTemporaryDirectory,
  GOENV: 'off',
};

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
    env: runtimeEnv,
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
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${redactDiagnostics(`${output}\n${errorOutput}`)}`)), 15_000);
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
        reject(new Error(`服务提前退出 (${code ?? signal})：${redactDiagnostics(`${output}\n${errorOutput}`)}`));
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
  await fs.mkdir(runtimeEnv.XDG_CACHE_HOME, { recursive: true });
  await fs.mkdir(runtimeEnv.XDG_CONFIG_HOME, { recursive: true });
  await fs.mkdir(shareDirectory, { recursive: true });
  const fixtures = await Promise.all(fixtureNames.map(async (name) => ({
    name,
    path: path.join(fixtureDirectory, name),
    content: await fs.readFile(path.join(fixtureDirectory, name)),
  })));
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot, env: runtimeEnv });

  const started = await startServer(await findAvailablePort());
  server = started.server;
  browser = await chromium.launch({
    headless: true,
    env: {
      ...runtimeEnv,
      TMPDIR: shortTemporaryDirectory,
      TEMP: shortTemporaryDirectory,
      TMP: shortTemporaryDirectory,
    },
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const context = await browser.newContext({ acceptDownloads: true });
  const ownerPage = await context.newPage();
  const pageErrors = [];
  const browserErrors = [];
  ownerPage.on('pageerror', (error) => pageErrors.push(redactDiagnostics(error.message)));
  ownerPage.on('console', (message) => {
    if (message.type() === 'error') browserErrors.push(redactDiagnostics(message.text()));
  });
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  await ownerPage.locator('#upload-share-expiry').selectOption('10m');
  await ownerPage.locator('#file-input').setInputFiles(fixtures.map((fixture) => fixture.path));

  await ownerPage.waitForFunction((expectedCount) => (
    document.querySelectorAll('#file-rows input[data-path]').length === expectedCount
  ), fixtureNames.length, { timeout: 30_000 });
  await ownerPage.locator('#select-all').check();
  assert.equal(await ownerPage.locator('#selected-count').textContent(), String(fixtureNames.length),
    '上传后全选没有包含四种样例文件');
  await ownerPage.locator('#create-share').click();

  const card = ownerPage.locator('#share-result-list .share-result-card[data-share-key^="manual-"]').first();
  try {
    await card.waitFor({ state: 'visible', timeout: 30_000 });
  } catch (error) {
    const shareError = await ownerPage.locator('#share-error').textContent();
    throw new Error(`${error.message}\n分享错误：${shareError}\n浏览器错误：${browserErrors.join('; ')}`);
  }
  await ownerPage.waitForFunction(() => (
    document.querySelector('.share-management-status')?.textContent === '分享链接可正常访问。'
  ), null, { timeout: 30_000 });
  const shareURL = await card.locator('.share-link-input').inputValue();
  assert.ok(shareURL, '上传后没有生成真实分享链接');

  const shareID = new URL(shareURL).pathname.split('/').filter(Boolean).at(-1);
  const metadataResponse = await context.request.get(new URL(`/api/public-share/${shareID}`, started.url).href);
  assert.equal(metadataResponse.status(), 200, '真实分享详情无法访问');
  const metadata = await metadataResponse.json();
  assert.equal(metadata.files.length, fixtureNames.length, '分享文件数量与上传文件不一致');
  const filesByName = new Map(metadata.files.map((file) => [file.name, file]));
  const jpeg = filesByName.get('landscape.jpg');
  const png = filesByName.get('landscape.png');
  const mp3 = filesByName.get('tone.mp3');
  const text = filesByName.get('note.txt');
  assert.ok(jpeg?.previewURL, 'JPEG 分享详情没有原文件预览地址');
  assert.ok(png?.previewURL, 'PNG 分享详情没有原文件预览地址');
  assert.ok(jpeg?.downloadURL, 'JPEG 分享详情没有原文件下载地址');
  assert.ok(png?.downloadURL, 'PNG 分享详情没有原文件下载地址');
  assert.ok(mp3?.previewURL, 'MP3 分享详情没有原文件预览地址');
  assert.ok(text?.previewURL, '文本文件详情缺少预览地址');
  const jpegPreviewURL = new URL(jpeg.previewURL, started.url).href;
  const pngPreviewURL = new URL(png.previewURL, started.url).href;
  const mp3PreviewURL = new URL(mp3.previewURL, started.url).href;
  const textPreviewURL = new URL(text.previewURL, started.url).href;
  const jpegDownloadURL = new URL(jpeg.downloadURL, started.url).href;
  const pngDownloadURL = new URL(png.downloadURL, started.url).href;

  const visitorPage = await context.newPage();
  visitorPage.on('pageerror', (error) => pageErrors.push(redactDiagnostics(error.message)));
  const mediaRequests = [];
  visitorPage.on('request', (request) => {
    if (request.url().includes('/preview/')) mediaRequests.push(request.url());
  });
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });

  assert.equal(await visitorPage.locator('#share-image-gallery').evaluate((dialog) => dialog.open), false,
    '打开分享页时图片图库不应自动打开');
  assert.equal(await visitorPage.locator('button[aria-label="预览 landscape.jpg"]').count(), 1,
    'JPEG 文件没有显示预览图片按钮');
  assert.equal(await visitorPage.locator('button[aria-label="预览 landscape.png"]').count(), 1,
    'PNG 文件没有显示预览图片按钮');
  assert.equal(mediaRequests.includes(jpegPreviewURL), false, '打开分享页时不应请求 JPEG 预览');
  assert.equal(mediaRequests.includes(pngPreviewURL), false, '打开分享页时不应请求 PNG 预览');

  const waitForDecodedGalleryImage = async (expectedURL) => {
    await visitorPage.waitForFunction((expected) => {
      const image = document.querySelector('#share-image-gallery-image');
      return image?.complete && image.currentSrc === expected
        && image.naturalWidth > 0 && image.naturalHeight > 0;
    }, expectedURL, { timeout: 15_000 });
  };
  const jpegResponsePromise = visitorPage.waitForResponse((response) => response.url() === jpegPreviewURL, { timeout: 15_000 });
  await visitorPage.locator('button[aria-label="预览 landscape.jpg"]').click();
  const jpegResponse = await jpegResponsePromise;
  assert.equal(jpegResponse.status(), 200, '浏览器加载 JPEG 预览失败');
  assert.equal(jpegResponse.headers()['content-type'], 'image/jpeg', 'JPEG 预览未以内嵌图片类型返回');
  await waitForDecodedGalleryImage(jpegPreviewURL);
  assert.equal(await visitorPage.locator('#share-image-gallery-name').textContent(), 'landscape.jpg');
  assert.equal(await visitorPage.locator('#share-image-gallery-counter').textContent(), '1 / 2');
  assert.equal(await visitorPage.locator('#share-image-gallery-prev').isDisabled(), true, '图库首张图片的上一张按钮应禁用');
  assert.equal(await visitorPage.locator('#share-image-gallery-next').isDisabled(), false, '图库首张图片的下一张按钮应可用');
  const jpegPreview = visitorPage.locator('#share-image-gallery-image');
  const jpegDimensions = await jpegPreview.evaluate((image) => ({ width: image.naturalWidth, height: image.naturalHeight }));
  assert.ok(jpegDimensions.width > 0 && jpegDimensions.height > 0, '分享页没有显示 JPEG 照片');
  const galleryDownload = visitorPage.locator('#share-image-gallery-download');
  assert.equal(await galleryDownload.evaluate((link) => link.href), jpegDownloadURL, 'JPEG 图库下载链接没有指向原文件');
  assert.equal(await galleryDownload.getAttribute('download'), 'landscape.jpg', 'JPEG 图库下载链接没有保留原文件名');
  const [jpegDownload] = await Promise.all([
    visitorPage.waitForEvent('download'),
    galleryDownload.click(),
  ]);
  assert.equal(jpegDownload.suggestedFilename(), 'landscape.jpg');
  assert.deepEqual(
    await fs.readFile(await jpegDownload.path()),
    fixtures.find((fixture) => fixture.name === 'landscape.jpg').content,
    'JPEG 图库下载内容与上传前不一致',
  );

  const pngResponsePromise = visitorPage.waitForResponse((response) => response.url() === pngPreviewURL, { timeout: 15_000 });
  await visitorPage.locator('#share-image-gallery-next').click();
  const pngResponse = await pngResponsePromise;
  assert.equal(pngResponse.status(), 200, '浏览器加载 PNG 预览失败');
  assert.equal(pngResponse.headers()['content-type'], 'image/png', 'PNG 预览未以内嵌图片类型返回');
  await waitForDecodedGalleryImage(pngPreviewURL);
  assert.equal(await visitorPage.locator('#share-image-gallery-name').textContent(), 'landscape.png');
  assert.equal(await visitorPage.locator('#share-image-gallery-counter').textContent(), '2 / 2');
  assert.equal(await visitorPage.locator('#share-image-gallery-prev').isDisabled(), false, '图库末张图片的上一张按钮应可用');
  assert.equal(await visitorPage.locator('#share-image-gallery-next').isDisabled(), true, '图库末张图片的下一张按钮应禁用');
  const pngDimensions = await jpegPreview.evaluate((image) => ({ width: image.naturalWidth, height: image.naturalHeight }));
  assert.ok(pngDimensions.width > 0 && pngDimensions.height > 0, '分享页没有显示 PNG 照片');
  assert.equal(await galleryDownload.evaluate((link) => link.href), pngDownloadURL, 'PNG 图库下载链接没有指向原文件');
  assert.equal(await galleryDownload.getAttribute('download'), 'landscape.png', 'PNG 图库下载链接没有保留原文件名');
  const [pngDownload] = await Promise.all([
    visitorPage.waitForEvent('download'),
    galleryDownload.click(),
  ]);
  assert.equal(pngDownload.suggestedFilename(), 'landscape.png');
  assert.deepEqual(
    await fs.readFile(await pngDownload.path()),
    fixtures.find((fixture) => fixture.name === 'landscape.png').content,
    'PNG 图库下载内容与上传前不一致',
  );
  await visitorPage.locator('#share-image-gallery-prev').click();
  await visitorPage.waitForFunction(() => document.querySelector('#share-image-gallery-name')?.textContent === 'landscape.jpg');
  assert.equal(await visitorPage.locator('#share-image-gallery-counter').textContent(), '1 / 2');
  await visitorPage.locator('#share-image-gallery-close').click();
  await visitorPage.waitForFunction(() => !document.querySelector('#share-image-gallery')?.open);
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 4);
  for (const name of fixtureNames) {
    assert.equal(
      await visitorPage.locator(`#public-share-files a[aria-label="下载 ${name}"]`).count(),
      1,
      `${name} 原有下载按钮没有保留`,
    );
  }
  assert.equal(await visitorPage.locator('audio.public-share-audio-player').count(), 0, '打开分享页时不应预先创建音频播放器');
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file-info strong').filter({ hasText: 'note.txt' }).count(), 1);
  const textPreviewResponse = await context.request.get(textPreviewURL);
  assert.equal(textPreviewResponse.status(), 200, '文本预览请求失败');
  assert.equal(textPreviewResponse.headers()['content-type'], 'text/plain; charset=utf-8', '文本预览没有以内嵌纯文本类型返回');
  assert.equal(await textPreviewResponse.text(), await fs.readFile(path.join(fixtureDirectory, 'note.txt'), 'utf8'), '文本预览没有保留原始内容');
  assert.equal(textPreviewResponse.headers()['x-content-type-options'], 'nosniff', '文本预览缺少 nosniff 响应头');
  assert.equal(mediaRequests.includes(mp3PreviewURL), false, '尚未点击加载时浏览器已请求 MP3 预览');

  const rangedPreview = await visitorPage.evaluate(async (url) => {
    const response = await fetch(url, { headers: { Range: 'bytes=0-127' } });
    return {
      status: response.status,
      contentRange: response.headers.get('content-range'),
      bytes: (await response.arrayBuffer()).byteLength,
    };
  }, mp3PreviewURL);
  assert.equal(rangedPreview.status, 206, '音频 Range 请求没有返回 HTTP 206');
  assert.match(rangedPreview.contentRange || '', /^bytes 0-127\/\d+$/);
  assert.equal(rangedPreview.bytes, 128, '音频 Range 响应长度不正确');

  const audioResponsePromise = visitorPage.waitForResponse((response) => response.url() === mp3PreviewURL, { timeout: 15_000 });
  await visitorPage.locator('button[aria-label="加载 tone.mp3 的音频播放器"]').click();
  const audioResponse = await audioResponsePromise;
  assert.ok([200, 206].includes(audioResponse.status()), `MP3 预览请求失败：HTTP ${audioResponse.status()}`);
  assert.equal(audioResponse.headers()['content-type'], 'audio/mpeg', 'MP3 预览未以内嵌音频类型返回');
  const audio = visitorPage.locator('audio.public-share-audio-player');
  await visitorPage.waitForFunction(() => {
    const player = document.querySelector('audio.public-share-audio-player');
    return player?.readyState >= 1 && Number.isFinite(player.duration) && player.seekable.length > 0;
  }, null, { timeout: 15_000 });
  const duration = await audio.evaluate((player) => player.duration);
  assert.ok(duration > 4, `MP3 时长异常：${duration}`);

  const seekTarget = duration * 0.65;
  await audio.evaluate((player, target) => { player.currentTime = target; }, seekTarget);
  await visitorPage.waitForFunction((target) => {
    const player = document.querySelector('audio.public-share-audio-player');
    return player && Math.abs(player.currentTime - target) < 0.25;
  }, seekTarget, { timeout: 5_000 });
  const seekedTime = await audio.evaluate((player) => player.currentTime);
  assert.ok(seekedTime > duration / 2, `音频没有跳到后半段：${seekedTime}/${duration}`);

  await audio.focus();
  await visitorPage.keyboard.press('Space');
  await visitorPage.waitForFunction((startTime) => {
    const player = document.querySelector('audio.public-share-audio-player');
    return player && !player.paused && player.currentTime > startTime + 0.15;
  }, seekedTime, { timeout: 8_000 });
  const playedState = await audio.evaluate((player) => ({ currentTime: player.currentTime, paused: player.paused }));
  assert.equal(playedState.paused, false, '浏览器没有实际播放音频');
  assert.ok(playedState.currentTime > seekedTime, '播放时间没有前进');

  const [download] = await Promise.all([
    visitorPage.waitForEvent('download'),
    visitorPage.locator('#public-share-files a[aria-label="下载 note.txt"]').click(),
  ]);
  assert.equal(download.suggestedFilename(), 'note.txt');
  const downloadedText = await fs.readFile(await download.path());
  const originalText = fixtures.find((fixture) => fixture.name === 'note.txt').content;
  assert.deepEqual(downloadedText, originalText, '文本下载内容与上传前不一致');

  await ownerPage.close();
  await stopServer(server);
  server = undefined;
  const manifestPath = path.join(shareDirectory, '.lanparcel', 'qr-shares.json');
  const shares = JSON.parse(await fs.readFile(manifestPath, 'utf8'));
  assert.ok(shares[shareID], '持久化分享清单中找不到刚创建的分享');
  shares[shareID].expiresAt = new Date(Date.now() - 1_000).toISOString();
  await fs.writeFile(manifestPath, `${JSON.stringify(shares, null, 2)}\n`);
  server = (await startServer(new URL(started.url).port)).server;
  await visitorPage.goto(shareURL, { waitUntil: 'networkidle' });
  assert.equal(await visitorPage.locator('#share-title').textContent(), '分享已到期');
  assert.match(await visitorPage.locator('#share-summary').textContent(), /分享已到期/);
  assert.equal(await visitorPage.locator('#public-share-files .public-share-file').count(), 0);
  assert.match(await visitorPage.locator('#public-share-files').textContent(), /分享已到期，下载入口已关闭/);
  const expiredDownload = await visitorPage.evaluate(async (url) => (await fetch(url)).status,
    new URL(text.downloadURL, started.url).href);
  const expiredPreview = await visitorPage.evaluate(async (url) => (await fetch(url)).status, jpegPreviewURL);
  assert.equal(expiredDownload, 410, '分享过期后下载接口仍可访问');
  assert.equal(expiredPreview, 410, '分享过期后照片预览接口仍可访问');
  const expiredMetadataResponse = await context.request.get(new URL(`/api/public-share/${shareID}`, started.url).href);
  assert.equal(expiredMetadataResponse.status(), 200, '到期分享详情无法读取');
  const expiredMetadata = await expiredMetadataResponse.json();
  assert.equal(expiredMetadata.expired, true, '过期分享详情没有标记为失效');
  assert.equal(expiredMetadata.files.length, 0, '过期分享仍暴露文件信息');
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);

  console.log(JSON.stringify({
    previewShare: '从上传页创建分享，并从真实接收链接打开详情',
    jpeg: `浏览器已显示原 JPEG（${jpegDimensions.width}×${jpegDimensions.height}，HTTP ${jpegResponse.status()}）`,
    png: `浏览器已显示原 PNG（${pngDimensions.width}×${pngDimensions.height}，HTTP ${pngResponse.status()}）`,
    range: `音频 Range 返回 HTTP ${rangedPreview.status}，${rangedPreview.contentRange}`,
    mp3: `按需请求 MP3 预览（HTTP ${audioResponse.status()}），时长 ${duration.toFixed(3)} 秒；跳至 ${seekedTime.toFixed(3)} 秒后实际播放至 ${playedState.currentTime.toFixed(3)} 秒`,
    textDownload: `note.txt 已下载并逐字节匹配（${downloadedText.length} 字节）`,
    downloadsRetained: 'PNG、MP3 和文本均保留原下载按钮',
    expiredShare: `真实分享详情到期后隐藏文件，预览和下载接口均返回 HTTP 410`,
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
      await stopServer(server);
    } finally {
      await fs.rm(temporaryDirectory, { recursive: true, force: true });
    }
  }
}
