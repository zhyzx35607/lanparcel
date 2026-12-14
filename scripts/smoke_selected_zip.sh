#!/usr/bin/env bash
set -uo pipefail

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
temporary_root="${TMPDIR:-/tmp}"
mkdir -p "$temporary_root"
run_directory="$(mktemp -d "$temporary_root/lanparcel-selected-zip.XXXXXX")"
log_path="$run_directory/execution.log"
results_path="$run_directory/results.json"

record_exit() {
  local status=$?
  printf '%s\n' "$status" > "$run_directory/exit-code.txt"
  if [[ ! -s "$results_path" ]]; then
    printf '{"status":"not-run","exitCode":%s}\n' "$status" > "$results_path"
  fi
  printf 'Artifacts: %s\nExit code: %s\n' "$run_directory" "$status" | tee -a "$log_path"
}
trap record_exit EXIT

printf 'Run directory: %s\n' "$run_directory" | tee -a "$log_path"

(
  set -euo pipefail
  export TMPDIR="$temporary_root"
  export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-${HOME:-/root}/.cache/ms-playwright}"
  mkdir -p "$run_directory/artifacts"

  cp "$repository_root/package.json" "$repository_root/package-lock.json" "$run_directory/"
  npm ci --offline --ignore-scripts --no-audit --no-fund --prefix "$run_directory"

  browser_executable="${PLAYWRIGHT_CHROMIUM_EXECUTABLE:-}"
  if [[ -z "$browser_executable" ]]; then
    browser_executable="$(find "$PLAYWRIGHT_BROWSERS_PATH" -type f -path '*/chrome-linux*/chrome' -perm -u+x -print 2>/dev/null | sort -V | tail -n 1)"
  fi
  if [[ -z "$browser_executable" || ! -x "$browser_executable" ]]; then
    printf 'No cached Chromium executable found under %s; browser downloads are disabled.\n' "$PLAYWRIGHT_BROWSERS_PATH" >&2
    exit 1
  fi
  export PLAYWRIGHT_CHROMIUM_EXECUTABLE="$browser_executable"
  printf 'Using cached Chromium: %s\n' "$PLAYWRIGHT_CHROMIUM_EXECUTABLE"

  go build -o "$run_directory/lanparcel" .

  cat > "$run_directory/smoke-selected-zip.mjs" <<'NODE'
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { execFile } from 'node:child_process';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const runDirectory = path.dirname(fileURLToPath(import.meta.url));
const fixtureDirectory = path.join(runDirectory, 'fixtures');
const artifactDirectory = path.join(runDirectory, 'artifacts');
const binaryPath = path.join(runDirectory, 'lanparcel');
const archivePath = path.join(artifactDirectory, 'selected-files.zip');
const screenshotPath = path.join(artifactDirectory, 'selected-files.png');
const resultsPath = path.join(runDirectory, 'results.json');
const fixtures = new Map([
  ['资料 夹/说明 文件.txt', '选中的中文说明文件，路径中包含空格。\n'],
  ['项目甲/README.txt', 'duplicate basename: project A\n'],
  ['项目乙/README.txt', 'duplicate basename: project B\n'],
  ['空 文件.txt', ''],
  ['未选择 文件.txt', '此文件必须保留在 ZIP 之外。\n'],
]);
const selectedPaths = [
  '资料 夹/说明 文件.txt',
  '项目甲/README.txt',
  '项目乙/README.txt',
  '空 文件.txt',
];
const unselectedPath = '未选择 文件.txt';
const expectedSize = selectedPaths.reduce((total, relativePath) => (
  total + Buffer.byteLength(fixtures.get(relativePath))
), 0);
const hash = (content) => createHash('sha256').update(content).digest('hex');

const writeFixtures = async () => {
  await fs.mkdir(fixtureDirectory, { recursive: true });
  for (const [relativePath, content] of fixtures) {
    const fixturePath = path.join(fixtureDirectory, ...relativePath.split('/'));
    await fs.mkdir(path.dirname(fixturePath), { recursive: true });
    await fs.writeFile(fixturePath, content);
  }
};

const startServer = async () => {
  const server = spawn(binaryPath, ['serve', '--dir', fixtureDirectory, '--port', '0'], {
    cwd: runDirectory,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let stdout = '';
  server.stdout.setEncoding('utf8');
  server.stdout.on('data', (chunk) => {
    stdout += chunk;
  });

  try {
    const url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error('服务启动超时（访问凭据已从日志中隐藏）')), 15_000);
      const checkOutput = () => {
        const match = stdout.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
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
        reject(new Error(`服务提前退出 (${code ?? signal})`));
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
let page;
const browserDiagnostics = {
  consoleErrors: [],
  pageErrors: [],
  httpErrorResponses: [],
  http5xxResponses: [],
  failedRequests: [],
};
const sanitizeDiagnostic = (value) => String(value)
  .replace(/https?:\/\/[^\s"'<>]+/g, '[地址已脱敏]')
  .replace(/token=[^&#\s"'<>]*/gi, 'token=[已脱敏]')
  .replace(/\/s\/[A-Za-z0-9_-]+/g, '/s/[分享编号已脱敏]');
try {
  await fs.mkdir(artifactDirectory, { recursive: true });
  await writeFixtures();
  const started = await startServer();
  server = started.server;
  console.log('本地分享服务已启动（访问地址与口令已脱敏）。');
  browser = await chromium.launch({
    headless: true,
    executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE,
    args: ['--no-sandbox'],
  });
  page = await browser.newPage({ acceptDownloads: true });
  page.on('console', (message) => {
    if (message.type() === 'error') browserDiagnostics.consoleErrors.push(sanitizeDiagnostic(message.text()));
  });
  page.on('pageerror', (error) => browserDiagnostics.pageErrors.push(sanitizeDiagnostic(error.message)));
  page.on('response', (response) => {
    if (response.status() >= 400) {
      browserDiagnostics.httpErrorResponses.push({
        status: response.status(),
        method: response.request().method(),
        resourceType: response.request().resourceType(),
      });
    }
    if (response.status() >= 500) {
      browserDiagnostics.http5xxResponses.push({
        status: response.status(),
        method: response.request().method(),
      });
    }
  });
  page.on('requestfailed', (request) => {
    browserDiagnostics.failedRequests.push({
      method: request.method(),
      resourceType: request.resourceType(),
      failure: sanitizeDiagnostic(request.failure()?.errorText || 'unknown'),
    });
  });
  await page.goto(started.url, { waitUntil: 'networkidle' });
  const shareResponse = await page.evaluate(async (paths) => {
    const response = await fetch('/api/share-links', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ paths }),
    });
    return { status: response.status, body: await response.json() };
  }, [...fixtures.keys()]);
  assert.equal(shareResponse.status, 201, `创建文件分享失败：${JSON.stringify(shareResponse.body)}`);
  const share = shareResponse.body;
  const shareId = share.shareId || share.id;
  assert.ok(shareId, '创建分享响应中缺少 shareId');
  assert.deepEqual(share.files.map((file) => file.name), [...fixtures.keys()], '分享文件清单不匹配');

  const shareURL = share.url || share.shareURL;
  assert.ok(shareURL, '创建分享响应中缺少分享 URL');
  const resolvedShareURL = new URL(shareURL, started.url);
  assert.equal(resolvedShareURL.pathname, `/s/${shareId}`, '创建的分享 URL 路径不匹配');
  await page.goto(resolvedShareURL.href, { waitUntil: 'networkidle' });
  await page.locator('#public-share-files').waitFor({ state: 'visible' });
  const fileCheckboxes = page.locator('.public-share-file-checkbox');
  assert.equal(await fileCheckboxes.count(), fixtures.size, '公开分享页文件复选框数量错误');
  const visibleFileNames = await page.locator('.public-share-file-info strong').allTextContents();
  assert.deepEqual(visibleFileNames, [...fixtures.keys()], '公开分享页文件名或顺序不匹配');
  assert.equal(await page.locator('.public-share-file-checkbox:checked').count(), 0, '公开分享页初始选择不为空');

  const emptySelectionDialogPromise = page.waitForEvent('dialog').then(async (dialog) => {
    const details = { type: dialog.type(), message: dialog.message() };
    await dialog.accept();
    return details;
  });
  await page.locator('#download-selected').click();
  const emptySelectionDialog = await emptySelectionDialogPromise;
  assert.equal(emptySelectionDialog.type, 'alert', '未选择文件时弹窗类型错误');
  assert.equal(emptySelectionDialog.message, '请至少选择一个文件再打包下载。', '未选择文件时提示文案错误');

  for (const relativePath of selectedPaths) {
    await page.getByRole('checkbox', { name: `选择 ${relativePath}`, exact: true }).check();
  }
  assert.equal(await page.locator('.public-share-file-checkbox:checked').count(), selectedPaths.length, '公开分享页选择数量错误');
  assert.ok((await page.locator('#selected-files-summary').textContent()).includes(`${expectedSize} B`), '已选文件大小错误');
  assert.equal(await page.getByRole('checkbox', { name: `选择 ${unselectedPath}`, exact: true }).isChecked(), false, '未选文件意外进入选择');
  assert.equal(await page.locator('#download-selected').isEnabled(), true, '所选文件打包下载按钮未启用');
  await page.locator('.public-share-main, #print-card-panel').evaluateAll((elements) => {
    elements.forEach((element) => element.remove());
  });
  await page.screenshot({ path: screenshotPath, fullPage: true });

  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.locator('#download-selected').click(),
  ]);
  await download.saveAs(archivePath);

  const { stdout: namesOutput } = await execFileAsync('unzip', ['-Z1', archivePath]);
  const archivedPaths = namesOutput.split(/\r?\n/).filter(Boolean).sort();
  assert.deepEqual(archivedPaths, [...selectedPaths].sort(), 'ZIP 中的文件路径或清单错误');
  assert.equal(archivedPaths.includes(unselectedPath), false, 'ZIP 包含了未选文件');

  const fileHashes = {};
  for (const relativePath of selectedPaths) {
    const { stdout } = await execFileAsync('unzip', ['-p', archivePath, relativePath], { encoding: 'buffer' });
    const actualHash = hash(Buffer.from(stdout));
    const expectedHash = hash(Buffer.from(fixtures.get(relativePath)));
    assert.equal(actualHash, expectedHash, `ZIP 文件 SHA-256 不匹配：${relativePath}`);
    fileHashes[relativePath] = actualHash;
  }
  assert.deepEqual(browserDiagnostics.consoleErrors, [], `浏览器 console.error：${browserDiagnostics.consoleErrors.join('; ')}`);
  assert.deepEqual(browserDiagnostics.pageErrors, [], `浏览器页面报错：${browserDiagnostics.pageErrors.join('; ')}`);
  assert.deepEqual(browserDiagnostics.httpErrorResponses, [], `收到 HTTP 4xx/5xx 响应：${JSON.stringify(browserDiagnostics.httpErrorResponses)}`);
  assert.deepEqual(browserDiagnostics.http5xxResponses, [], `收到 HTTP 5xx 响应：${JSON.stringify(browserDiagnostics.http5xxResponses)}`);
  assert.deepEqual(browserDiagnostics.failedRequests, [], `浏览器请求失败：${JSON.stringify(browserDiagnostics.failedRequests)}`);

  const result = {
    status: 'passed',
    selectedCount: selectedPaths.length,
    selectedPaths: [...selectedPaths].sort(),
    unselectedPath,
    totalBytes: expectedSize,
    archiveEntries: archivedPaths,
    sha256: fileHashes,
    ...browserDiagnostics,
    archive: path.relative(runDirectory, archivePath),
    screenshot: path.relative(runDirectory, screenshotPath),
  };
  await fs.writeFile(resultsPath, `${JSON.stringify(result, null, 2)}\n`);
  console.log(JSON.stringify(result, null, 2));
} catch (error) {
  if (page) {
    await page.locator('.public-share-main, #print-card-panel').evaluateAll((elements) => {
      elements.forEach((element) => element.remove());
    }).catch(() => {});
    await page.screenshot({ path: screenshotPath, fullPage: true }).catch(() => {});
  }
  const result = {
    status: 'failed',
    error: sanitizeDiagnostic(error.message),
    stack: sanitizeDiagnostic(error.stack),
    ...browserDiagnostics,
  };
  await fs.writeFile(resultsPath, `${JSON.stringify(result, null, 2)}\n`);
  throw error;
} finally {
  try {
    await browser?.close();
  } finally {
    if (server) await stopServer(server);
  }
}
NODE

  node "$run_directory/smoke-selected-zip.mjs"
) 2>&1 | tee "$log_path"
status=${PIPESTATUS[0]}
exit "$status"
