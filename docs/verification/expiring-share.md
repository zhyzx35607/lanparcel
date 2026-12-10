# Expiring share verification

Run on 2026-12-10 with `npm run test:share-lifecycle` (Node.js 22.23.1). The script built and launched a standalone Go executable and exercised it with Playwright Chromium. The created share's recorded expiry was `2026-12-10T19:58:07.747061768Z`.

- Before expiry, the 10-minute file share opened in the receiver page and downloaded `临时交付.txt`; the downloaded bytes matched the fixture.
- After advancing the persisted expiry time and restarting the same executable, the receiver page displayed `分享已到期` and `分享已到期，下载入口已关闭`; the download endpoint returned HTTP 410.
- The verifier also checked that expired file and text shares no longer expose their contents or file metadata.

Result: passed. The verifier's full JSON result is printed by the command above. Expiry was advanced in the persisted test data so the check did not wait ten minutes.
