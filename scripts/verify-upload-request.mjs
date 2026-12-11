import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import fs from 'node:fs/promises';
import path from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
await fs.mkdir(path.join(repositoryRoot, 'node_modules', '.cache'), { recursive: true });
const temporaryDirectory = await fs.mkdtemp(path.join(repositoryRoot, 'node_modules', '.cache', 'lanparcel-upload-request-'));
process.env.TMPDIR = temporaryDirectory;
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const goEnvironment = {
  ...process.env,
  GOCACHE: path.join(temporaryDirectory, 'go-build'),
  GOPATH: path.join(temporaryDirectory, 'go-path'),
  GOMODCACHE: path.join(temporaryDirectory, 'go-mod'),
  TMPDIR: temporaryDirectory,
  GOTOOLCHAIN: 'local',
};
const receiveDirectory = '收集冒烟验证';
const fileName = '来自访客的文件.txt';
const fileContents = '收集链接端到端验证：你好，Lanparcel！\n';

const startServer = async () => {
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot, env: goEnvironment });
  const child = spawn(binaryPath, ['serve', '--dir', shareDirectory, '--port', '0'], {
    cwd: repositoryRoot,
    env: goEnvironment,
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
      const timeout = setTimeout(() => reject(new Error(`服务启动超时：${output}\n${errorOutput}`)), 15_000);
      const checkOutput = () => {
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\?token=[^\s]+)/);
        if (match) {
          clearTimeout(timeout);
          resolve(match[1]);
        }
      };
      child.stdout.on('data', checkOutput);
      child.once('error', (error) => { clearTimeout(timeout); reject(error); });
      child.once('exit', (code, signal) => {
        clearTimeout(timeout);
        reject(new Error(`服务提前退出 (${code ?? signal})：${output}\n${errorOutput}`));
      });
      checkOutput();
    });
    return { child, url };
  } catch (error) {
    if (child.exitCode === null && child.signalCode === null) {
      const exited = new Promise((resolve) => child.once('exit', resolve));
      child.kill('SIGTERM');
      await exited;
    }
    throw error;
  }
};

const stopServer = async (child) => {
  if (child.exitCode !== null || child.signalCode !== null) return;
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
let child;
try {
  await fs.mkdir(path.join(shareDirectory, receiveDirectory), { recursive: true });
  const started = await startServer();
  child = started.child;
  browser = await chromium.launch({ headless: true });
  const ownerPage = await browser.newPage();
  const pageErrors = [];
  ownerPage.on('pageerror', (error) => pageErrors.push(error.message));
  await ownerPage.goto(started.url, { waitUntil: 'networkidle' });
  await ownerPage.locator('#request-form').waitFor({ state: 'visible' });

  await ownerPage.locator('#request-dir-browse').click();
  const directoryOption = ownerPage.locator('#request-dir-list .request-dir-entry').filter({ hasText: receiveDirectory });
  await directoryOption.waitFor({ state: 'visible' });
  await directoryOption.click();
  await ownerPage.locator('#request-dir-picker-select').click();
  assert.equal(await ownerPage.locator('#request-dir').inputValue(), receiveDirectory, '目录选择器没有填入接收目录');
  await ownerPage.locator('#request-form button[type="submit"]').click();
  const requestCard = ownerPage.locator('.request-card').filter({ hasText: receiveDirectory });
  await requestCard.waitFor({ state: 'visible' });
  const visitorURL = await requestCard.locator('.request-link').getAttribute('href');
  assert.ok(visitorURL, '创建者页面没有展示收集链接');

  const visitorPage = await browser.newPage();
  visitorPage.on('pageerror', (error) => pageErrors.push(error.message));
  await visitorPage.goto(visitorURL, { waitUntil: 'networkidle' });
  await visitorPage.locator('#visitor-uploader').waitFor({ state: 'visible' });
  await visitorPage.locator('#visitor-files').setInputFiles({
    name: fileName,
    mimeType: 'text/plain',
    buffer: Buffer.from(fileContents),
  });
  await visitorPage.locator('#visitor-upload').click();
  await visitorPage.locator('#visitor-success').waitFor({ state: 'visible' });
  assert.match(await visitorPage.locator('#visitor-success').textContent(), /已发送 1 个文件/);
  assert.equal(await visitorPage.locator('#visitor-progress-label').textContent(), '上传完成');

  await requestCard.locator('.request-refresh-files').click();
  const fileRow = requestCard.locator('.request-file-row');
  await fileRow.waitFor({ state: 'visible' });
  assert.match(await fileRow.textContent(), new RegExp(fileName));
  assert.match(await requestCard.locator('.request-meta').textContent(), /1 个文件/);
  const openURL = await fileRow.locator('a').first().getAttribute('href');
  assert.ok(openURL, '创建者页面没有提供打开收到文件的入口');
  const openResponse = await ownerPage.request.get(new URL(openURL, started.url).href);
  assert.equal(openResponse.status(), 200, '创建者无法通过收到文件入口打开文件');
  assert.equal(await openResponse.text(), fileContents);

  const destinationURL = await requestCard.locator('.request-open-directory').getAttribute('href');
  assert.ok(destinationURL, '创建者页面没有提供打开接收目录的入口');
  const destination = new URL(destinationURL, started.url);
  assert.equal(destination.pathname, '/');
  assert.equal(destination.searchParams.get('path'), receiveDirectory, '打开接收目录入口没有指向指定目录');
  const destinationPage = await browser.newPage();
  destinationPage.on('pageerror', (error) => pageErrors.push(error.message));
  await destinationPage.goto(destination.href, { waitUntil: 'networkidle' });
  await destinationPage.locator('#breadcrumbs .crumb.current').waitFor({ state: 'visible' });
  assert.equal(await destinationPage.locator('#breadcrumbs .crumb.current').textContent(), receiveDirectory, '打开接收目录后路径导航位置错误');

  const savedPath = path.join(shareDirectory, receiveDirectory, fileName);
  assert.equal(await fs.readFile(savedPath, 'utf8'), fileContents, '落盘文件内容错误');
  assert.deepEqual(pageErrors, [], `网页运行时发生错误：${pageErrors.join('；')}`);
  console.log('收集链接冒烟验证通过：网页创建、上传、创建者查看和落盘内容均正确。');
} finally {
  if (browser) await browser.close();
  if (child) await stopServer(child);
  await fs.rm(temporaryDirectory, { recursive: true, force: true });
}
