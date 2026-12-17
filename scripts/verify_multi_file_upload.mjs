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
const temporaryRoot = path.resolve(process.env.TMPDIR || os.tmpdir());
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'lanparcel-multi-upload-'));
const fixtureDirectory = path.join(temporaryDirectory, 'fixtures');
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const screenshotPath = path.join(temporaryRoot, 'lanparcel-multi-file-upload-mobile.png');
const successName = 'sample-success.txt';
const retryName = 'sample-retry.txt';
const successContents = Buffer.from('Lanparcel multi-file smoke fixture: successful upload.\n');
const retryContents = Buffer.from('Lanparcel multi-file smoke fixture: retry after a temporary failure.\n');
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
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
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
  const successPath = path.join(fixtureDirectory, successName);
  const retryPath = path.join(fixtureDirectory, retryName);
  await fs.writeFile(successPath, successContents);
  await fs.writeFile(retryPath, retryContents);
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

  const requestCounts = new Map([[successName, 0], [retryName, 0]]);
  let unexpectedUploadCount = 0;
  let injectedFailureCount = 0;
  await page.route('**/api/upload**', async (route) => {
    const request = route.request();
    const requestBody = request.postDataBuffer() || Buffer.alloc(0);
    const filename = [successName, retryName].find((name) => requestBody.includes(Buffer.from(`filename="${name}"`)));
    if (!filename) {
      unexpectedUploadCount += 1;
      await route.continue();
      return;
    }
    requestCounts.set(filename, requestCounts.get(filename) + 1);
    if (filename === retryName && injectedFailureCount === 0) {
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

  await page.locator('#file-input').setInputFiles([successPath, retryPath]);
  const uploadItem = (filename, state) => page.locator(`.upload-item.${state}`).filter({
    has: page.locator('.upload-name', { hasText: filename }),
  });
  await uploadItem(successName, 'success').waitFor({ state: 'visible', timeout: 30_000 });
  await uploadItem(retryName, 'failed').waitFor({ state: 'visible', timeout: 30_000 });
  assert.equal(injectedFailureCount, 1, 'the retry fixture did not receive exactly one injected failure');
  assert.equal(expectedFailureResponses, 1, 'the single injected 503 was not observed exactly once');
  assert.equal(unexpectedUploadCount, 0, 'an upload request had an unexpected fixture name');
  assert.deepEqual(Object.fromEntries(requestCounts), { [successName]: 1, [retryName]: 1 }, 'initial multi-file selection did not upload each file once');

  await fs.mkdir(path.dirname(screenshotPath), { recursive: true });
  await page.evaluate(() => {
    const changes = [];
    const tokenPattern = /(token=)[^&#\s"'<>]*/gi;
    const redact = (target, key, value) => {
      const redacted = value.replace(tokenPattern, '$1[已脱敏]');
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
        const redacted = attribute.value.replace(tokenPattern, '$1[已脱敏]');
        if (redacted === attribute.value) continue;
        changes.push({ target: element, key: attribute.name, value: attribute.value, attribute: true });
        element.setAttribute(attribute.name, redacted);
      }
      if (element instanceof HTMLInputElement) redact(element, 'value', element.value);
      if (element instanceof HTMLTextAreaElement) redact(element, 'value', element.value);
    }
    window.__lanparcelScreenshotRedactions = changes;
  });
  try {
    const redactedDocument = await page.locator('html').evaluate((element) => element.outerHTML);
    assert.ok(!redactedDocument.includes(accessToken), 'screenshot DOM still contained the access token');
    assert.doesNotMatch(redactedDocument, /[?&]token=(?!\[已脱敏\])[^&\s"'<>]+/i, 'screenshot DOM still contained an unredacted token parameter');
    await page.screenshot({ path: screenshotPath, fullPage: true });
    assert.ok((await fs.stat(screenshotPath)).size > 0, 'mobile screenshot was not written');
  } finally {
    await page.evaluate(() => {
      for (const { target, key, value, attribute } of window.__lanparcelScreenshotRedactions || []) {
        if (attribute) target.setAttribute(key, value);
        else target[key] = value;
      }
      delete window.__lanparcelScreenshotRedactions;
    });
  }

  const successfulLink = page.getByRole('link', { name: `下载 ${successName}` });
  await successfulLink.waitFor({ state: 'visible', timeout: 30_000 });
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    successfulLink.click(),
  ]);
  assert.equal(download.suggestedFilename(), successName, 'successful upload download used the wrong filename');
  assert.deepEqual(await fs.readFile(await download.path()), successContents, 'successful upload download content differed from its fixture');
  assert.deepEqual(await fs.readFile(path.join(shareDirectory, successName)), successContents, 'successful upload was not retained in the share directory');
  await assert.rejects(fs.stat(path.join(shareDirectory, retryName)), { code: 'ENOENT' }, 'failed upload unexpectedly created a file');

  await uploadItem(retryName, 'failed').locator('.retry-button').click();
  await uploadItem(retryName, 'success').waitFor({ timeout: 30_000 });
  assert.deepEqual(Object.fromEntries(requestCounts), { [successName]: 1, [retryName]: 2 }, 'retry re-uploaded the already-successful file or did not retry the failed file');
  assert.deepEqual(await fs.readFile(path.join(shareDirectory, retryName)), retryContents, 'retried upload content differed from its fixture');
  assert.deepEqual(pageErrors, [], `browser page errors: ${pageErrors.join('; ')}`);
  assert.equal(expectedConsoleErrors.length, 1, 'the injected 503 did not produce exactly one expected browser network error');
  assert.deepEqual(consoleErrors, [], `browser console errors: ${consoleErrors.map(redact).join('; ')}`);
  assert.deepEqual(unexpectedServerErrors, [], `unexpected HTTP 5xx responses: ${unexpectedServerErrors.map(redact).join('; ')}`);

  console.log(JSON.stringify({
    filesSelected: 2,
    injectedFailures: injectedFailureCount,
    uploadRequests: Object.fromEntries(requestCounts),
    successfulFileDownloadVerified: true,
    retryPreservedSuccessfulUpload: true,
    mobileScreenshot: screenshotPath,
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
