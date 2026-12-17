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
const temporaryDirectory = await fs.mkdtemp(path.join(temporaryRoot, 'archive-download-'));
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fixtures = new Map([
  ['根目录说明.txt', '根目录文件内容\n'],
  ['资料/项目/说明.txt', '项目说明：由真实文件目录打包。\n'],
  ['资料/项目/参考资料.txt', '参考内容：保留同级文件。\n'],
  ['资料/项目/第二层/项目清单.csv', '名称,数量\n文件,3\n'],
]);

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
        const match = output.match(/访问地址：(http:\/\/127\.0\.0\.1:\d+\/?\?token=[^\s]+)/);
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

const writeFixtures = async () => {
  await fs.mkdir(shareDirectory, { recursive: true });
  for (const [relativePath, content] of fixtures) {
    const filePath = path.join(shareDirectory, relativePath);
    await fs.mkdir(path.dirname(filePath), { recursive: true });
    await fs.writeFile(filePath, content);
  }
};

let browser;
let server;
try {
  await writeFixtures();
  const started = await startServer();
  server = started.process;
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ acceptDownloads: true });
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  await page.goto(started.url, { waitUntil: 'networkidle' });

  await page.locator('#file-rows input[data-path="根目录说明.txt"]').check();
  await page.locator('#file-rows .entry-name').filter({ hasText: /^资料$/ }).click();
  await page.locator('#file-rows .entry-name').filter({ hasText: /^项目$/ }).click();
  await page.locator('#select-all').check();
  await page.locator('#file-rows .entry-name').filter({ hasText: /^第二层$/ }).click();
  await page.locator('#file-rows input[data-path="资料/项目/第二层/项目清单.csv"]').check();

  const totalBytes = [...fixtures.values()].reduce((total, content) => total + Buffer.byteLength(content), 0);
  assert.equal(await page.locator('#selected-count').textContent(), String(fixtures.size), '已选文件数错误');
  assert.ok((await page.locator('#selected-size').textContent()).includes(`${totalBytes} B`), '已选文件大小错误');
  assert.equal(await page.locator('#download-zip').isEnabled(), true, '打包下载按钮未启用');

  const archiveName = '局域网资料合集';
  await page.locator('#archive-name').fill(archiveName);
  const [archiveDownload] = await Promise.all([
    page.waitForEvent('download'),
    page.locator('#download-zip').click(),
  ]);
  assert.ok(archiveDownload.suggestedFilename().includes(archiveName), `压缩包名称未生效：${archiveDownload.suggestedFilename()}`);
  assert.match(archiveDownload.suggestedFilename(), /\.zip$/i, '下载文件扩展名不是 ZIP');
  const archivePath = path.join(temporaryDirectory, archiveDownload.suggestedFilename());
  await archiveDownload.saveAs(archivePath);
  await page.waitForFunction(() => document.querySelector('#archive-progress-label')?.textContent?.includes('已就绪'));
  assert.equal(await page.locator('#archive-error').isVisible(), false, '成功打包后显示失败提示');

  const unzipScript = [
    'import base64, json, sys, zipfile',
    'with zipfile.ZipFile(sys.argv[1]) as archive:',
    '    print(json.dumps({name: base64.b64encode(archive.read(name)).decode() for name in archive.namelist()}, ensure_ascii=False))',
  ].join('\n');
  const { stdout: extractedJSON } = await execFileAsync('python3', ['-c', unzipScript, archivePath]);
  const extracted = JSON.parse(extractedJSON);
  assert.deepEqual(Object.keys(extracted).sort(), [...fixtures.keys()].sort(), 'ZIP 中的相对路径或文件数量错误');
  for (const [relativePath, expectedContent] of fixtures) {
    assert.deepEqual(Buffer.from(extracted[relativePath], 'base64'), Buffer.from(expectedContent), `ZIP 文件内容错误：${relativePath}`);
  }

  const [singleDownload] = await Promise.all([
    page.waitForEvent('download'),
    page.locator('#file-rows tr:has(input[data-path="资料/项目/第二层/项目清单.csv"]) a.row-download').click(),
  ]);
  const singlePath = path.join(temporaryDirectory, singleDownload.suggestedFilename());
  await singleDownload.saveAs(singlePath);
  assert.deepEqual(await fs.readFile(singlePath), Buffer.from(fixtures.get('资料/项目/第二层/项目清单.csv')),
    '原有单文件下载流程内容错误');

  await fs.rm(path.join(shareDirectory, '资料/项目/说明.txt'));
  const [failedResponse] = await Promise.all([
    page.waitForResponse((response) => response.url().includes('/api/zip')),
    page.locator('#download-zip').click(),
  ]);
  assert.equal(failedResponse.status(), 404, '缺失文件应返回清晰的 HTTP 错误');
  await page.locator('#archive-error').waitFor({ state: 'visible' });
  assert.match(await page.locator('#archive-error').textContent(), /打包下载失败/,
    '打包失败时未显示页面提示');
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);

  console.log(JSON.stringify({
    selectedFiles: fixtures.size,
    totalBytes,
    archiveName: archiveDownload.suggestedFilename(),
    archiveEntries: Object.keys(extracted).sort(),
    singleFileDownload: singleDownload.suggestedFilename(),
    failurePrompt: await page.locator('#archive-error').textContent(),
  }, null, 2));
} finally {
  try {
    await browser?.close();
  } finally {
    try {
      if (server) await stopServer(server);
    } finally {
      await fs.rm(temporaryDirectory, { recursive: true, force: true });
      try {
        await fs.rmdir(temporaryRoot);
      } catch (error) {
        if (error.code !== 'ENOTEMPTY' && error.code !== 'ENOENT') throw error;
      }
    }
  }
}
