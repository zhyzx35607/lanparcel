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
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'download-queue-'));
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixtures = new Map([
  ['队列说明.txt', '第一份文件：多选队列验证。\n'],
  ['旅行照片.jpg', 'JPG-SAMPLE-TRAVEL-北京-第一天'],
  ['项目清单.csv', '名称,数量\n便签,3\n'],
]);
const totalBytes = [...fixtures.values()].reduce((total, content) => total + Buffer.byteLength(content), 0);

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const process = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  let errorOutput = '';
  process.stdout.setEncoding('utf8');
  process.stderr.setEncoding('utf8');
  process.stdout.on('data', (chunk) => { output += chunk; });
  process.stderr.on('data', (chunk) => { errorOutput += chunk; });

  try {
    const url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${output}\n${errorOutput}`)), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
        if (match) {
          clearTimeout(timeout);
          resolve(match[1]);
        }
      };
      process.stdout.on('data', checkOutput);
      process.once('error', (error) => { clearTimeout(timeout); reject(error); });
      process.once('exit', (code, signal) => {
        clearTimeout(timeout);
        reject(new Error(`服务提前退出 (${code ?? signal})：${output}\n${errorOutput}`));
      });
      checkOutput();
    });
    return { process, url };
  } catch (error) {
    if (process.exitCode === null && process.signalCode === null) process.kill('SIGTERM');
    throw error;
  }
};

const stopServer = async (process) => {
  if (process.exitCode !== null || process.signalCode !== null) return;
  const exited = new Promise((resolve) => process.once('exit', resolve));
  process.kill('SIGTERM');
  let timeout;
  const stopped = await Promise.race([
    exited.then(() => true),
    new Promise((resolve) => { timeout = setTimeout(() => resolve(false), 5_000); }),
  ]);
  clearTimeout(timeout);
  if (!stopped) {
    process.kill('SIGKILL');
    await exited;
  }
};

let browser;
let server;
try {
  await fs.mkdir(shareDirectory, { recursive: true });
  const fixturePaths = [];
  for (const [name, content] of fixtures) {
    const fixturePath = path.join(temporaryDirectory, name);
    await fs.writeFile(fixturePath, content);
    fixturePaths.push(fixturePath);
  }

  const started = await startServer();
  server = started.process;
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ acceptDownloads: true });
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  await page.goto(started.url, { waitUntil: 'networkidle' });

  await page.locator('#file-input').setInputFiles(fixturePaths);
  await page.waitForFunction((expectedCount) => {
    const rows = [...document.querySelectorAll('#upload-list .upload-item')];
    return rows.length === expectedCount && rows.every((row) => row.classList.contains('success'));
  }, fixtures.size, { timeout: 30_000 });
  for (const name of fixtures.keys()) {
    await page.locator('#file-rows .entry-name', { hasText: name }).waitFor({ state: 'visible' });
  }

  for (const name of fixtures.keys()) {
    await page.locator(`#file-rows input[data-path="${name}"]`).check();
  }
  assert.equal(await page.locator('#selected-count').textContent(), String(fixtures.size), '队列文件数错误');
  const selectedFilesText = await page.locator('#selected-files').textContent();
  for (const name of fixtures.keys()) assert.ok(selectedFilesText.includes(name), `已选清单缺少 ${name}`);
  assert.ok((await page.locator('#selected-size').textContent()).includes(`${totalBytes} B`), '队列总大小错误');
  assert.equal(await page.locator('#download-zip').isEnabled(), true, '有多个文件时打包按钮未启用');

  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.locator('#download-zip').click(),
  ]);
  const archivePath = path.join(temporaryDirectory, 'queue.zip');
  await download.saveAs(archivePath);
  const { stdout: namesOutput } = await execFileAsync('unzip', ['-Z1', archivePath]);
  const archivedNames = namesOutput.trim().split(/\r?\n/).filter(Boolean).sort();
  assert.deepEqual(archivedNames, [...fixtures.keys()].sort(), 'ZIP 中文件清单与队列不一致');
  for (const [name, content] of fixtures) {
    const { stdout } = await execFileAsync('unzip', ['-p', archivePath, name], { encoding: 'buffer' });
    assert.deepEqual(Buffer.from(stdout), Buffer.from(content), `ZIP 中的文件内容错误：${name}`);
  }

  for (const [name, content] of fixtures) {
    const row = page.locator('#file-rows tr').filter({ hasText: name });
    const link = await row.locator('a.row-download').getAttribute('href');
    const response = await page.request.get(new URL(link, started.url).toString());
    assert.equal(response.status(), 200, `ZIP 下载后原分享链接失效：${name}`);
    assert.deepEqual(await response.body(), Buffer.from(content), `原分享文件内容改变：${name}`);
  }

  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    uploaded: fixtures.size,
    selected: fixtures.size,
    totalBytes,
    archiveEntries: archivedNames,
    originalLinksStillWork: true,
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
