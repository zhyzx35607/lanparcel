import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import { chromium } from 'playwright';

const baseURL = process.env.LANPARCEL_SMOKE_BASE_URL;
const shareURL = process.env.LANPARCEL_SMOKE_SHORT_URL;
const expectedName = process.env.LANPARCEL_SMOKE_EXPECTED_NAME;
const expectedContent = Buffer.from(process.env.LANPARCEL_SMOKE_EXPECTED_CONTENT ?? '', 'base64');
const qrScreenshotPath = process.env.LANPARCEL_SMOKE_QR_SCREENSHOT;
const downloadPath = process.env.LANPARCEL_SMOKE_DOWNLOAD_PATH;

for (const [name, value] of Object.entries({
  baseURL,
  shareURL,
  expectedName,
  qrScreenshotPath,
  downloadPath,
})) {
  assert.ok(value, `Missing browser smoke setting: ${name}`);
}

let browser;
try {
  browser = await chromium.launch({
    headless: true,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH }
      : {}),
  });
  const context = await browser.newContext({ acceptDownloads: true });
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], {
    origin: new URL(shareURL).origin,
  });
  const page = await context.newPage();
  const pageErrors = [];
  const consoleErrors = [];
  const http5xxResponses = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  page.on('console', (message) => {
    if (message.type() === 'error') consoleErrors.push(message.text());
  });
  page.on('response', (response) => {
    if (response.status() >= 500) {
      http5xxResponses.push(`${response.status()} ${response.url()}`);
    }
  });

  const response = await page.goto(shareURL, { waitUntil: 'networkidle' });
  assert.equal(response?.status(), 200, 'Public share page did not load successfully');
  await page.locator('#public-share').waitFor({ state: 'visible', timeout: 15_000 });
  assert.equal(page.url(), shareURL, 'Browser did not remain on the current share URL');

  const addressInput = page.locator('#public-share-url');
  await page.waitForFunction(
    () => document.querySelector('#public-share-url')?.value.length > 0,
    null,
    { timeout: 15_000 },
  );
  const displayedAddress = await addressInput.inputValue();
  assert.equal(displayedAddress, shareURL, 'Displayed address differs from current share URL');

  const qrImage = page.locator('#public-share-qr');
  await page.waitForFunction(() => {
    const image = document.querySelector('#public-share-qr');
    return image?.complete && image.naturalWidth > 0 && image.naturalHeight > 0;
  }, null, { timeout: 15_000 });
  await qrImage.screenshot({ path: qrScreenshotPath });

  await page.locator('#copy-public-share').click();
  await page.waitForFunction(
    () => document.querySelector('#public-share-copy-status')?.textContent === '已复制到剪贴板。',
    null,
    { timeout: 5_000 },
  );
  assert.equal(await page.locator('#share-page-error').isHidden(), true, 'Copy status changed the page error area');
  const clipboardAddress = await page.evaluate(() => navigator.clipboard.readText());
  assert.equal(clipboardAddress, shareURL, 'Clipboard differs from current share URL');

  const files = page.locator('#public-share-files .public-share-file');
  assert.equal(await files.count(), 1, 'Public share file list did not show exactly one file');
  assert.equal(await files.locator('strong').textContent(), expectedName);
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.getByRole('link', { name: `下载 ${expectedName}`, exact: true }).click(),
  ]);
  assert.equal(download.suggestedFilename(), expectedName);
  await download.saveAs(downloadPath);
  assert.deepEqual(await fs.readFile(downloadPath), expectedContent);
  assert.deepEqual(pageErrors, [], `Browser page errors: ${pageErrors.join('; ')}`);
  assert.deepEqual(consoleErrors, [], `Browser console errors: ${consoleErrors.join('; ')}`);
  assert.deepEqual(http5xxResponses, [], `HTTP 5xx responses: ${http5xxResponses.join('; ')}`);

  const fallbackPage = await context.newPage();
  fallbackPage.on('pageerror', (error) => pageErrors.push(error.message));
  await fallbackPage.route('**/qr.png', (route) => route.abort());
  const fallbackResponse = await fallbackPage.goto(shareURL, { waitUntil: 'networkidle' });
  assert.equal(fallbackResponse?.status(), 200, 'Share page failed when its QR image was unavailable');
  await fallbackPage.locator('#public-share').waitFor({ state: 'visible', timeout: 15_000 });
  const qrFailureStatus = fallbackPage.locator('#public-share-qr-status');
  await qrFailureStatus.waitFor({ state: 'visible', timeout: 5_000 });
  assert.match(await qrFailureStatus.textContent(), /请使用上方分享地址.*点击“复制链接”/);
  assert.equal(await fallbackPage.locator('#public-share-qr-link').isHidden(), true);
  assert.equal(await fallbackPage.locator('#download-qr').isHidden(), true);
  const fallbackAddress = fallbackPage.locator('#public-share-url');
  assert.equal(await fallbackAddress.inputValue(), shareURL, 'Text fallback differs from current share URL');
  await fallbackPage.locator('#copy-public-share').click();
  await fallbackPage.waitForFunction(
    () => document.querySelector('#public-share-copy-status')?.textContent === '已复制到剪贴板。',
    null,
    { timeout: 5_000 },
  );
  const fallbackClipboardAddress = await fallbackPage.evaluate(() => navigator.clipboard.readText());
  assert.equal(fallbackClipboardAddress, shareURL, 'Fallback clipboard differs from current share URL');
  assert.deepEqual(pageErrors, [], `Browser page errors: ${pageErrors.join('; ')}`);

  console.log(JSON.stringify({
    sharePage: 'opened',
    displayedAddress: 'matches current share URL',
    clipboardAddress: 'matches current share URL',
    qrScreenshot: 'captured',
    qrFailureFallback: 'address remains visible and copyable',
    fileList: 'one uploaded file shown',
    download: 'matches uploaded file',
    consoleErrors: consoleErrors.length,
    pageErrors: pageErrors.length,
    http5xxResponses: http5xxResponses.length,
  }));
} catch (error) {
  const safeMessage = String(error?.stack ?? error)
    .replaceAll(shareURL ?? '', '[redacted share URL]')
    .replaceAll(baseURL ?? '', '[redacted service URL]');
  console.error(safeMessage);
  process.exitCode = 1;
} finally {
  await browser?.close();
}
