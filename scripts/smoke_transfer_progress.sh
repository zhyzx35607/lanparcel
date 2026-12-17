#!/usr/bin/env bash

set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPOSITORY_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-${HOME:-}/.cache/ms-playwright}"

fail() {
  printf '冒烟验证失败：%s\n' "$*" >&2
  exit 1
}

command -v go >/dev/null 2>&1 || fail '缺少必需命令：go'
command -v node >/dev/null 2>&1 || fail '缺少必需命令：node'

if ! (
  cd -- "$REPOSITORY_ROOT"
  node --input-type=module -e "import('playwright').catch((error) => { console.error(error.message); process.exit(1); })"
); then
  fail '无法导入 Playwright；请先在仓库根目录安装 Node 依赖'
fi

cd -- "$REPOSITORY_ROOT"
exec node --input-type=module <<'NODE'
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { execFile, spawn } from 'node:child_process';
import { createReadStream } from 'node:fs';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { chromium } from 'playwright';

const execFileAsync = promisify(execFile);
const repositoryRoot = process.cwd();
const temporaryDirectory = await fs.mkdtemp(path.join(os.tmpdir(), 'lanparcel-transfer-progress-'));
const shareDirectory = path.join(temporaryDirectory, 'share');
const binaryPath = path.join(temporaryDirectory, 'lanparcel');
const fileName = 'transfer-progress-smoke.bin';
const sourcePath = path.join(temporaryDirectory, fileName);
const sizeMiB = Number.parseInt(process.env.LANPARCEL_PROGRESS_SIZE_MB || '16', 10);
const sizeBytes = sizeMiB * 1024 * 1024;
const redact = (value) => String(value)
  .replace(/访问地址：[^\s]+/g, '访问地址：[已脱敏]')
  .replace(/访问口令：[^\s]+/g, '访问口令：[已脱敏]')
  .replace(/([?&]token=)[^&\s]+/gi, '$1[已脱敏]');
const delay = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));

if (!Number.isInteger(sizeMiB) || sizeMiB < 8 || sizeMiB > 64) {
  throw new Error('LANPARCEL_PROGRESS_SIZE_MB 必须是 8 到 64 之间的整数');
}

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
      const timeout = setTimeout(() => reject(new Error('服务启动超时')), 15_000);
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
        reject(new Error(`服务提前退出（${code ?? signal}）`));
      });
      checkOutput();
    });
    return { child, url };
  } catch (error) {
    await stopServer(child);
    throw new Error(`${error.message}：${redact(`${output}\n${errorOutput}`)}`);
  }
};

const writeFixture = async () => {
  const blockSize = 1024 * 1024;
  const block = Buffer.allocUnsafe(blockSize);
  for (let index = 0; index < block.length; index += 1) {
    block[index] = (index * 31 + 17) % 251;
  }
  const handle = await fs.open(sourcePath, 'w');
  try {
    let remaining = sizeBytes;
    while (remaining > 0) {
      const length = Math.min(remaining, block.length);
      await handle.write(block, 0, length);
      remaining -= length;
    }
  } finally {
    await handle.close();
  }
};

const hashFile = async (filePath) => {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(filePath)) hash.update(chunk);
  return hash.digest('hex');
};

const waitForFile = async (filePath, timeoutMilliseconds = 30_000) => {
  const deadline = Date.now() + timeoutMilliseconds;
  while (Date.now() < deadline) {
    try {
      const stats = await fs.stat(filePath);
      if (stats.isFile()) return stats;
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    await delay(100);
  }
  throw new Error(`等待接收文件超时：${path.basename(filePath)}`);
};

let browser;
let server;
try {
  await fs.mkdir(shareDirectory, { recursive: true });
  await writeFixture();
  await execFileAsync('go', ['build', '-o', binaryPath, '.'], { cwd: repositoryRoot });

  const started = await startServer();
  server = started.child;
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage();
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));

  await page.goto(started.url, { waitUntil: 'networkidle', timeout: 15_000 });
  const uploadInput = page.locator('#file-input');
  await uploadInput.waitFor({ state: 'attached', timeout: 5_000 });
  await uploadInput.setInputFiles(sourcePath);

  const itemByName = page.locator('#upload-list .upload-item').filter({
    has: page.locator('.upload-name', { hasText: fileName }),
  });
  await itemByName.waitFor({ state: 'visible', timeout: 10_000 });
  const completedItem = page.locator('#upload-list .upload-item.success').filter({
    has: page.locator('.upload-name', { hasText: fileName }),
  });
  await completedItem.waitFor({ state: 'visible', timeout: 30_000 });

  const displayedName = await completedItem.locator('.upload-name').textContent();
  const displayedStatus = await completedItem.locator('.upload-status').textContent();
  const progressWidth = await completedItem.locator('.progress-bar').evaluate((element) => element.style.width);
  assert.equal(displayedName, fileName, '上传列表中的文件名不匹配');
  assert.match(displayedStatus || '', /已完成/, '上传列表未显示完成状态');
  assert.equal(progressWidth, '100%', '上传完成后进度条不是 100%');
  assert.deepEqual(pageErrors, [], `网页运行时发生错误：${pageErrors.join('；')}`);

  const savedPath = path.join(shareDirectory, fileName);
  const savedStats = await waitForFile(savedPath);
  const sourceStats = await fs.stat(sourcePath);
  const [sourceHash, savedHash] = await Promise.all([hashFile(sourcePath), hashFile(savedPath)]);
  assert.equal(savedStats.size, sourceStats.size, '接收文件大小与源文件不一致');
  assert.equal(savedHash, sourceHash, '接收文件 SHA-256 与源文件不一致');

  console.log(JSON.stringify({
    file: fileName,
    bytes: sourceStats.size,
    sha256: sourceHash,
    progress: progressWidth,
    status: '已完成',
  }, null, 2));
} catch (error) {
  console.error(`冒烟验证失败：${redact(error?.stack || error)}`);
  process.exitCode = 1;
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
NODE
