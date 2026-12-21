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
const redactDiagnostics = (value) => value
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^\s&]*/g, '$1[已脱敏]');
const temporaryDirectory = await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-folder-upload-'));
const sourceDirectory = path.join(temporaryDirectory, 'source', '资料');
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const expected = new Map([
  ['资料/子目录文件.txt', '新目录内容：中文冲突样例\n'],
  ['资料/项目资料/第一层/第二层/第三层/介绍.txt', '项目说明：包含三层嵌套目录。\n'],
  ['资料/相册/旅行/北京/第一天/照片.jpg', 'JPG-SAMPLE-TRAVEL-北京-第一天'],
  ['资料/相册/家庭/照片集/精选/照片.jpg', 'JPG-SAMPLE-FAMILY-照片集-精选'],
]);
const originalConflict = '原有目录内容\n';
const expectedBytes = [...expected.values()].reduce((total, content) => total + Buffer.byteLength(content), 0);

const writeFixture = async (relativePath, content) => {
  const filePath = path.join(sourceDirectory, relativePath);
  await fs.mkdir(path.dirname(filePath), { recursive: true });
  await fs.writeFile(filePath, content);
};

const prepareFixtures = async () => {
  for (const [relativePath, content] of expected) {
    await writeFixture(relativePath.slice('资料/'.length), content);
  }
  const conflictPath = path.join(shareDirectory, '资料/子目录文件.txt');
  await fs.mkdir(path.dirname(conflictPath), { recursive: true });
  await fs.writeFile(conflictPath, originalConflict);
};

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });
  const server = spawn(binaryPath, [
    'serve', '--dir', shareDirectory, '--port', '0',
  ], { cwd: repositoryRoot, stdio: ['ignore', 'pipe', 'pipe'] });
  let output = '';
  let errorOutput = '';
  server.stdout.setEncoding('utf8');
  server.stderr.setEncoding('utf8');
  server.stdout.on('data', (chunk) => { output += chunk; });
  server.stderr.on('data', (chunk) => { errorOutput += chunk; });

  let url;
  try {
    url = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${redactDiagnostics(`${output}\n${errorOutput}`)}`)), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/?\?token=[^\s]+)/);
        if (match) {
          clearTimeout(timeout);
          resolve(match[1]);
        }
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
  } catch (error) {
    if (server.exitCode === null && server.signalCode === null) server.kill('SIGTERM');
    throw error;
  }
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
let fallbackPage;
try {
  await prepareFixtures();
  const started = await startServer();
  server = started.server;
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage();
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  await page.goto(started.url, { waitUntil: 'networkidle' });
  assert.equal(await page.locator('#folder-choose').isVisible(), true, '页面未显示文件夹选择入口');

  const token = new URL(started.url).searchParams.get('token');
  const traversalResult = await page.evaluate(async (tokenValue) => {
    const form = new FormData();
    form.append('paths', '../越界.txt');
    form.append('files', new Blob(['越界内容'], { type: 'text/plain' }), '越界.txt');
    const query = new URLSearchParams({ conflict: 'rename', token: tokenValue });
    const response = await fetch(`/api/folder-upload?${query}`, { method: 'POST', body: form });
    return { httpStatus: response.status, body: await response.json() };
  }, token);
  assert.equal(traversalResult.httpStatus, 200, '目录越界请求未得到结构化处理结果');
  assert.equal(traversalResult.body.files?.[0]?.status, 'error', '服务未拒绝越界相对路径');
  assert.equal(traversalResult.body.files?.[0]?.error, '文件相对路径无效', '越界路径错误提示不正确');
  await assert.rejects(fs.stat(path.join(temporaryDirectory, '越界.txt')), { code: 'ENOENT' }, '越界文件被写入上传目录之外');

  fallbackPage = await browser.newPage();
  await fallbackPage.addInitScript(() => {
    let prototype = HTMLInputElement.prototype;
    while (prototype) {
      if (Object.prototype.hasOwnProperty.call(prototype, 'webkitdirectory')) {
        delete prototype.webkitdirectory;
        break;
      }
      prototype = Object.getPrototypeOf(prototype);
    }
  });
  await fallbackPage.goto(started.url, { waitUntil: 'networkidle' });
  assert.equal(await fallbackPage.locator('#folder-choose').isVisible(), false, '不支持文件夹选择时仍显示文件夹入口');
  assert.equal(await fallbackPage.locator('#upload-help').textContent(), '此浏览器不支持选择文件夹，可使用“选择文件”一次多选文件。', '普通多文件降级提示不正确');
  await fallbackPage.close();
  fallbackPage = null;

  const chooseFolder = async () => {
    await page.locator('#folder-input').setInputFiles(sourceDirectory);
    await page.locator('#folder-selection').waitFor({ state: 'visible' });
    const summary = await page.locator('#folder-summary').textContent();
    assert.match(summary, /4 个文件/);
    assert.match(summary, new RegExp(`${expectedBytes} B`));
    const treePaths = await page.locator('#folder-tree .folder-tree-file').evaluateAll((nodes) => nodes.map((node) => {
      const names = [node.querySelector('span').textContent.replace(/^▧\s*/, '')];
      let directory = node.parentElement.closest('li.folder-tree-directory');
      while (directory) {
        names.unshift(directory.querySelector(':scope > details > summary').textContent.replace(/^▰\s*/, ''));
        directory = directory.parentElement.closest('li.folder-tree-directory');
      }
      return names.join('/');
    }));
    assert.deepEqual([...treePaths].sort(), [...expected.keys()].sort(), '页面目录树中的相对路径错误');
    assert.match(await page.locator('.folder-empty-note').textContent(), /空目录不会上传或保留/);
  };

  const uploadWith = async (conflictMode, expectedStatuses) => {
    await page.locator(`input[name="folder-conflict"][value="${conflictMode}"]`).check();
    await page.locator('#folder-upload').click();
    await page.waitForFunction(() => {
      const button = document.querySelector('#folder-upload');
      const label = document.querySelector('#folder-progress-label');
      return button && !button.disabled && label?.textContent?.startsWith('处理完成：');
    }, null, { timeout: 30_000 });
    const rows = await page.locator('#folder-results .folder-result').allTextContents();
    assert.equal(rows.length, expected.size, `结果行数量错误：${rows.join(' | ')}`);
    assert.equal(await page.locator('#folder-progress-bar').evaluate((node) => node.style.width), '100%');
    assert.match(await page.locator('#folder-progress-label').textContent(), /处理完成：/);
    for (const status of expectedStatuses) {
      assert.ok(rows.some((row) => row.includes(status.path) && row.includes(status.label)), `结果中缺少 ${status.path} ${status.label}: ${rows.join(' | ')}`);
    }
  };

  await chooseFolder();
  await uploadWith('rename', [...expected.keys()].map((filePath) => ({ path: filePath, label: '已上传' })));
  for (const [relativePath, content] of expected) {
    if (relativePath === '资料/子目录文件.txt') continue;
    const actual = await fs.readFile(path.join(shareDirectory, relativePath));
    assert.equal(actual.toString('utf8'), content, `文件内容错误：${relativePath}`);
    assert.equal(actual.byteLength, Buffer.byteLength(content), `文件大小错误：${relativePath}`);
  }
  const firstCopy = await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (1).txt'), 'utf8');
  assert.equal(firstCopy, expected.get('资料/子目录文件.txt'));
  assert.equal(Buffer.byteLength(firstCopy), Buffer.byteLength(expected.get('资料/子目录文件.txt')));
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件.txt'), 'utf8'), originalConflict, '另存操作覆盖了已有文件');

  await uploadWith('skip', [...expected.keys()].map((filePath) => ({ path: filePath, label: '已跳过' })));
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件.txt'), 'utf8'), originalConflict);
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (1).txt'), 'utf8'), firstCopy);
  await assert.rejects(fs.stat(path.join(shareDirectory, '资料/子目录文件 (2).txt')));

  await uploadWith('rename', [...expected.keys()].map((filePath) => ({ path: filePath, label: '已上传' })));
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (2).txt'), 'utf8'), expected.get('资料/子目录文件.txt'));
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    files: expected.size,
    totalBytes: expectedBytes,
    uploadResults: ['另存成功', '冲突跳过', '再次另存成功'],
    verifiedPaths: [...expected.keys()],
  }, null, 2));
} finally {
  try {
    await fallbackPage?.close();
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
}
