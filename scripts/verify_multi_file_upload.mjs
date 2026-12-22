import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const temporaryRoot = path.resolve(process.env.TMPDIR || os.tmpdir());
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'lanparcel-multi-upload-'));
const fixtureDirectory = path.join(temporaryDirectory, 'fixtures');
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const artifactDirectory = path.join(repositoryRoot, 'docs/verification/artifacts/multi-file-upload');
const screenshotPath = path.join(artifactDirectory, 'mobile-results.png');
const reportPath = path.join(artifactDirectory, 'run.json');
const successName = 'sample-success.txt';
const retryName = 'sample-retry.txt';
const collisionName = 'sample-collision.txt';
const collisionRenamed = 'sample-collision (1).txt';
const successContents = Buffer.from('Lanparcel multi-file smoke fixture: successful upload.\n');
const retryContents = Buffer.from('Lanparcel multi-file smoke fixture: retry after a temporary failure.\n');
const collisionOriginalContents = Buffer.from('Existing content must remain unchanged.\n');
const collisionUploadContents = Buffer.from('A duplicate filename must be preserved under a new name.\n');
const escapeRegExp = (value) => value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
const sha256 = (value) => createHash('sha256').update(value).digest('hex');
const redact = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');

const startServer = async () => {
  const child = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  child.stdout.setEncoding('utf8');
  child.stderr.setEncoding('utf8');
  child.stdout.on('data', (chunk) => { output += chunk; });
  child.stderr.on('data', (chunk) => { errorOutput += chunk; });

  try {
    const url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error('service startup timed out')), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/?\?token=[^\s]+)/);
        if (!match) return;
        clearTimeout(timeout);
        resolve(match[1]);
      };
      child.stdout.on('data', checkOutput);
      child.once('error', (error) => {
        clearTimeout(timeout);
        reject(error);
      });
      child.once('exit', (code, signal) => {
        clearTimeout(timeout);
        reject(new Error(`service exited before startup (${code ?? signal})`));
      });
      checkOutput();
    });
    return { child, url };
  } catch (error) {
    await stopServer(child);
    throw new Error(`${error.message}: ${redact(`${output}\n${errorOutput}`)}`);
  }
};

const stopServer = async (child) => {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  const exited = new Promise((resolve) => child.once('exit', resolve));
  child.kill('SIGTERM');
  let timeout;
  const stopped = await Promise.race([
    exited.then(() => true),
    new Promise((resolve) => { timeout = setTimeout(() => resolve(false), 5_000); }),
  ]);
  clearTimeout(timeout);
  if (!stopped) {
    child.kill('SIGKILL');
    await exited;
  }
};

let browser;
let server;
try {
  await fs.mkdir(fixtureDirectory, { recursive: true });
  await fs.mkdir(shareDirectory, { recursive: true });
  await fs.mkdir(artifactDirectory, { recursive: true });
  const successPath = path.join(fixtureDirectory, successName);
  const retryPath = path.join(fixtureDirectory, retryName);
  const collisionPath = path.join(fixtureDirectory, collisionName);
  await fs.writeFile(successPath, successContents);
  await fs.writeFile(retryPath, retryContents);
  await fs.writeFile(collisionPath, collisionUploadContents);
  await fs.writeFile(path.join(shareDirectory, collisionName), collisionOriginalContents);
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });

  const started = await startServer();
  server = started.child;
  const accessToken = new URL(started.url).searchParams.get('token');
  browser = await chromium.launch({ headless: true });
  const context = await browser.newContext({
    acceptDownloads: true,
    viewport: { width: 390, height: 844 },
  });
  const page = await context.newPage();
  const pageErrors = [];
  const consoleErrors = [];
  const expectedConsoleErrors = [];
  const unexpectedServerErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  page.on('console', (message) => {
    if (message.type() !== 'error') return;
    if (message.text() === 'Failed to load resource: the server responded with a status of 503 (Service Unavailable)') {
      expectedConsoleErrors.push(message.text());
      return;
    }
    consoleErrors.push(message.text());
  });
  const expectedFailureRequests = new Set();
  let expectedFailureResponses = 0;
  page.on('response', (response) => {
    if (response.status() < 500) return;
    if (response.status() === 503 && expectedFailureRequests.has(response.request())) {
      expectedFailureResponses += 1;
      return;
    }
    unexpectedServerErrors.push(`${response.status()} ${new URL(response.url()).pathname}`);
  });
  await page.goto(started.url, { waitUntil: 'networkidle' });

  const initialPageText = await page.locator('body').innerText();
  assert.doesNotMatch(initialPageText, /token=/i, 'initial page text exposed a token-bearing URL');

  const requestCounts = new Map([[successName, 0], [retryName, 0], [collisionName, 0]]);
  let unexpectedUploadCount = 0;
  let injectedFailureCount = 0;
  await page.route('**/api/upload**', async (route) => {
    const request = route.request();
    const requestBody = request.postDataBuffer() || Buffer.alloc(0);
    const filenames = [successName, retryName, collisionName].filter((name) => requestBody.includes(Buffer.from(`filename="${name}"`)));
    if (!filenames.length) {
      unexpectedUploadCount += 1;
      await route.continue();
      return;
    }
    for (const filename of filenames) requestCounts.set(filename, requestCounts.get(filename) + 1);
    if (requestBody.includes(Buffer.from(`filename="${retryName}"`)) && injectedFailureCount === 0) {
      injectedFailureCount += 1;
      expectedFailureRequests.add(request);
      await route.fulfill({
        status: 503,
        contentType: 'application/json; charset=utf-8',
        body: JSON.stringify({ error: 'temporary smoke-test failure' }),
      });
      return;
    }
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([successPath, retryPath, collisionPath]);
  const uploadItem = (filename, state) => page.locator(`.upload-item.${state}`).filter({
    has: page.locator('.upload-name', { hasText: filename }),
  });
  const failedSelection = uploadItem(retryName, 'failed');
  await failedSelection.waitFor({ state: 'visible', timeout: 30_000 });
  assert.equal(injectedFailureCount, 1, 'the retry fixture did not receive exactly one injected failure');
  assert.equal(expectedFailureResponses, 1, 'the single injected 503 was not observed exactly once');
  assert.equal(unexpectedUploadCount, 0, 'an upload request had an unexpected fixture name');
  assert.deepEqual(Object.fromEntries(requestCounts), { [successName]: 1, [retryName]: 1, [collisionName]: 1 }, 'initial multi-file selection did not upload each file once');

  await fs.mkdir(path.dirname(screenshotPath), { recursive: true });
  const qrRedactionSelectors = [
    '.share-qr-preview',
    '.share-qr-actions',
    '.share-qr-image',
    '.share-qr-link',
    '#text-share-qr-link',
    '#text-share-qr',
    '.public-share-qr-wrap',
    '#public-share-qr',
  ];
  await page.evaluate((qrSelectors) => {
    const changes = [];
    const tokenPattern = /(token=)[^&#\s"'<>]*/gi;
    const shareIDPattern = /(\/s\/|\/api\/share\/)[^/?#\s"'<>]+/gi;
    const screenshotStyle = document.createElement('style');
    screenshotStyle.dataset.screenshotRedaction = 'true';
    screenshotStyle.textContent = qrSelectors.join(',') + '{visibility:hidden!important}';
    document.head.append(screenshotStyle);
    const redact = (target, key, value) => {
      const redacted = value
        .replace(tokenPattern, '$1[已脱敏]')
        .replace(shareIDPattern, '$1[已脱敏]');
      if (redacted === value) return;
      changes.push({ target, key, value });
      target[key] = redacted;
    };
    const walker = document.createTreeWalker(document.documentElement, NodeFilter.SHOW_TEXT);
    let node = walker.nextNode();
    while (node) {
      redact(node, 'nodeValue', node.nodeValue || '');
      node = walker.nextNode();
    }
    for (const element of document.querySelectorAll('*')) {
      for (const attribute of [...element.attributes]) {
        const redacted = attribute.value
          .replace(tokenPattern, '$1[已脱敏]')
          .replace(shareIDPattern, '$1[已脱敏]');
        if (redacted === attribute.value) continue;
        changes.push({ target: element, key: attribute.name, value: attribute.value, attribute: true });
        const isSensitiveImageSource = attribute.name === 'src'
          && element instanceof HTMLImageElement
          && redacted !== attribute.value;
        element.setAttribute(attribute.name, isSensitiveImageSource
          ? 'data:image/gif;base64,R0lGODlhAQABAAD/ACwAAAAAAQABAAACADs='
          : redacted);
      }
      if (element instanceof HTMLInputElement) redact(element, 'value', element.value);
      if (element instanceof HTMLTextAreaElement) redact(element, 'value', element.value);
    }
    window.__lanparcelScreenshotRedactions = changes;
  }, qrRedactionSelectors);
  try {
    const redactedDocument = await page.locator('html').evaluate((element) => element.outerHTML);
    assert.ok(!redactedDocument.includes(accessToken), 'screenshot DOM still contained the access token');
    assert.doesNotMatch(redactedDocument, /[?&]token=(?!\[已脱敏\])[^&\s"'<>]+/i, 'screenshot DOM still contained an unredacted token parameter');
    assert.doesNotMatch(redactedDocument, /\/(?:s|api\/share)\/(?!\[已脱敏\])[^/?#\s"'<>]+/i, 'screenshot DOM still contained an unredacted share ID');
    assert.equal(await page.locator('style[data-screenshot-redaction="true"]').count(), 1, 'screenshot QR redaction style was not installed');
    const screenshotPrivacy = await page.evaluate((selectors) => {
      const qrElements = [...document.querySelectorAll(selectors.join(','))];
      const visibleQrElements = qrElements.filter((element) => {
        const style = window.getComputedStyle(element);
        return element.getClientRects().length > 0
          && style.display !== 'none'
          && style.visibility !== 'hidden'
          && Number(style.opacity) !== 0;
      });
      return {
        qrElementCount: qrElements.length,
        visibleQrElementCount: visibleQrElements.length,
        inputValues: [...document.querySelectorAll('input, textarea')].map((element) => element.value),
      };
    }, qrRedactionSelectors);
    assert.ok(screenshotPrivacy.qrElementCount > 0, 'screenshot had no QR elements to verify as redacted');
    assert.equal(screenshotPrivacy.visibleQrElementCount, 0, 'screenshot QR elements were still visible');
    assert.ok(screenshotPrivacy.inputValues.every((value) => !value.includes(accessToken)), 'screenshot input values still contained the access token');
    assert.ok(screenshotPrivacy.inputValues.every((value) => !/[?&]token=(?!\[已脱敏\])[^&\s]+/i.test(value)), 'screenshot input values still contained an unredacted token parameter');
    await page.screenshot({ path: screenshotPath, fullPage: true });
    assert.ok((await fs.stat(screenshotPath)).size > 0, 'mobile screenshot was not written');
  } finally {
    await page.evaluate(() => {
      for (const { target, key, value, attribute } of window.__lanparcelScreenshotRedactions || []) {
        if (attribute) target.setAttribute(key, value);
        else target[key] = value;
      }
      document.querySelector('style[data-screenshot-redaction="true"]')?.remove();
      delete window.__lanparcelScreenshotRedactions;
    });
  }

  await assert.rejects(fs.stat(path.join(shareDirectory, successName)), { code: 'ENOENT' }, 'failed selection unexpectedly created a successful file');
  await assert.rejects(fs.stat(path.join(shareDirectory, retryName)), { code: 'ENOENT' }, 'failed selection unexpectedly created a retry file');

  await failedSelection.locator('.retry-button').click();
  await uploadItem(retryName, 'success').waitFor({ timeout: 30_000 });
  assert.deepEqual(Object.fromEntries(requestCounts), { [successName]: 2, [retryName]: 2, [collisionName]: 2 }, 'retry did not re-upload the complete multi-file selection');
  assert.deepEqual(await fs.readFile(path.join(shareDirectory, retryName)), retryContents, 'retried upload content differed from its fixture');

  const successfulLink = page.getByRole('link', { name: `下载 ${successName}` });
  await successfulLink.waitFor({ state: 'visible', timeout: 30_000 });
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    successfulLink.click(),
  ]);
  assert.equal(download.suggestedFilename(), successName, 'successful upload download used the wrong filename');
  const successfulDownloadContents = await fs.readFile(await download.path());
  assert.deepEqual(successfulDownloadContents, successContents, 'successful upload download content differed from its fixture');
  assert.deepEqual(await fs.readFile(path.join(shareDirectory, successName)), successContents, 'successful upload was not retained in the share directory');

  const originalCollisionPath = path.join(shareDirectory, collisionName);
  const uploadedCollisionPath = path.join(shareDirectory, collisionRenamed);
  assert.deepEqual(await fs.readFile(originalCollisionPath), collisionOriginalContents, 'same-name upload silently overwrote the existing file');
  assert.deepEqual(await fs.readFile(uploadedCollisionPath), collisionUploadContents, 'same-name upload was not preserved under the generated name');
  const collisionEntry = page.locator('#file-rows .entry-name').filter({ hasText: new RegExp(`^${escapeRegExp(collisionRenamed)}$`) });
  await collisionEntry.waitFor({ state: 'visible', timeout: 30_000 });
  const collisionDownloadLink = page.getByRole('link', { name: `下载 ${collisionRenamed}` });
  await collisionDownloadLink.waitFor({ state: 'visible', timeout: 30_000 });
  const collisionDownloadURL = await collisionDownloadLink.getAttribute('href');
  assert.ok(collisionDownloadURL, 'renamed duplicate did not expose a download link');
  const collisionDownload = await page.request.get(new URL(collisionDownloadURL, started.url).toString());
  assert.equal(collisionDownload.status(), 200, 'renamed duplicate download failed');
  const collisionDownloadContents = await collisionDownload.body();
  assert.deepEqual(collisionDownloadContents, collisionUploadContents, 'renamed duplicate download differed byte-for-byte from the uploaded fixture');
  const originalEntry = page.locator('#file-rows .entry-name').filter({ hasText: new RegExp(`^${escapeRegExp(collisionName)}$`) });
  await originalEntry.waitFor({ state: 'visible', timeout: 30_000 });
  const originalDownloadLink = page.getByRole('link', { name: `下载 ${collisionName}` });
  const originalDownloadURL = await originalDownloadLink.getAttribute('href');
  assert.ok(originalDownloadURL, 'pre-existing same-name file did not remain downloadable');
  const originalDownload = await page.request.get(new URL(originalDownloadURL, started.url).toString());
  assert.equal(originalDownload.status(), 200, 'pre-existing same-name file download failed');
  const originalDownloadContents = await originalDownload.body();
  assert.deepEqual(originalDownloadContents, collisionOriginalContents, 'pre-existing same-name file download was overwritten');

  assert.deepEqual(pageErrors, [], `browser page errors: ${pageErrors.join('; ')}`);
  assert.equal(expectedConsoleErrors.length, 1, 'the injected 503 did not produce exactly one expected browser network error');
  assert.deepEqual(consoleErrors, [], `browser console errors: ${consoleErrors.map(redact).join('; ')}`);
  assert.deepEqual(unexpectedServerErrors, [], `unexpected HTTP 5xx responses: ${unexpectedServerErrors.map(redact).join('; ')}`);

  const screenshotHash = sha256(await fs.readFile(screenshotPath));
  const report = {
    audit: '真实网页入口移动端多文件上传冒烟',
    entry: '/',
    viewport: { width: 390, height: 844 },
    filesSelected: 3,
    injectedFailures: injectedFailureCount,
    uploadRequests: Object.fromEntries(requestCounts),
    resultsVisiblePerItem: true,
    retryWholeSelection: true,
    successfulFileDownloadByteEqual: true,
    downloadedBytesSha256: {
      successfulFile: sha256(successfulDownloadContents),
      renamedDuplicate: sha256(collisionDownloadContents),
      preservedOriginal: sha256(originalDownloadContents),
    },
    duplicateName: {
      original: collisionName,
      newUploadStoredAs: collisionRenamed,
      originalPreserved: true,
      newUploadDownloadByteEqual: true,
      originalDownloadByteEqual: true,
    },
    screenshot: path.basename(screenshotPath),
    screenshotSha256: screenshotHash,
    accessTokenRecorded: false,
  };
  await fs.writeFile(reportPath, `${JSON.stringify(report, null, 2)}\n`);
  console.log(JSON.stringify({ ...report, screenshot: screenshotPath, report: reportPath }, null, 2));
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
