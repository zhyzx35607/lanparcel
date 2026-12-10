import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import { chromium } from 'playwright';

const baseURL = process.env.LANPARCEL_TEST_URL;
const sourceDirectory = path.resolve('.tmp-browser/source/资料');
const shareDirectory = path.resolve('.tmp-browser/share');
assert.ok(baseURL, '缺少服务地址');

const expected = new Map([
  ['资料/子目录文件.txt', '新目录内容：中文冲突样例\n'],
  ['资料/项目资料/第一层/第二层/第三层/介绍.txt', '项目说明：包含三层嵌套目录。\n'],
  ['资料/相册/旅行/北京/第一天/照片.jpg', 'JPG-SAMPLE-TRAVEL-北京-第一天'],
  ['资料/相册/家庭/照片集/精选/照片.jpg', 'JPG-SAMPLE-FAMILY-照片集-精选'],
]);
const expectedBytes = [...expected.values()].reduce((total, content) => total + Buffer.byteLength(content), 0);
const browser = await chromium.launch({ headless: true });
try {
  const page = await browser.newPage();
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  await page.goto(baseURL, { waitUntil: 'networkidle' });
  assert.equal(await page.locator('#folder-choose').isVisible(), true, '页面未显示文件夹选择入口');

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
  await uploadWith('rename', [{ path: '资料/子目录文件.txt', label: '已上传' }]);
  for (const [relativePath, content] of expected) {
    const target = path.join(shareDirectory, relativePath);
    const actual = await fs.readFile(target);
    assert.equal(actual.toString('utf8'), content, `文件内容错误：${relativePath}`);
    assert.equal(actual.byteLength, Buffer.byteLength(content), `文件大小错误：${relativePath}`);
  }
  const originalConflict = await fs.readFile(path.join(shareDirectory, '资料/子目录文件.txt'), 'utf8');
  assert.equal(originalConflict, '原有目录内容\n', '另存操作覆盖了已有文件');
  const firstCopy = await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (1).txt'), 'utf8');
  assert.equal(firstCopy, expected.get('资料/子目录文件.txt'));

  await uploadWith('skip', [{ path: '资料/子目录文件.txt', label: '已跳过' }]);
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件.txt'), 'utf8'), originalConflict);
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (1).txt'), 'utf8'), firstCopy);
  await assert.rejects(fs.stat(path.join(shareDirectory, '资料/子目录文件 (2).txt')));

  await uploadWith('rename', [{ path: '资料/子目录文件.txt', label: '已上传' }]);
  assert.equal(await fs.readFile(path.join(shareDirectory, '资料/子目录文件 (2).txt'), 'utf8'), expected.get('资料/子目录文件.txt'));
  assert.deepEqual(pageErrors, [], `浏览器页面报错：${pageErrors.join('; ')}`);
  console.log(JSON.stringify({
    files: expected.size,
    totalBytes: expectedBytes,
    uploadResults: ['另存成功', '冲突跳过', '再次另存成功'],
    verifiedPaths: [...expected.keys()],
  }, null, 2));
} finally {
  await browser.close();
}
