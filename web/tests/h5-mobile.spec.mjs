// Mobile viewport Playwright acceptance spec for WP-161 H5 full pages (Dev Plan §11.7, §11.9, WP-161).
// Run against a preview server (`pnpm -C web preview` or embedded guildd `/app/`) when Playwright is installed:
//   GUILDHALL_H5_URL=http://127.0.0.1:4173 npx playwright test web/tests/h5-mobile.spec.mjs
// Uses the pre-cached Chromium headless shell when available and stays completely offline-safe.

import { test, expect } from '@playwright/test';

const BASE_URL = process.env.GUILDHALL_H5_URL || 'http://127.0.0.1:4173';

const MOBILE_VIEWPORTS = [
  { name: 'iphone-14-mobile', width: 390, height: 844 },
  { name: 'pixel-mobile', width: 412, height: 915 }
];

const H5_ROUTES = [
  '/',
  '/projects',
  '/projects/proj_demo',
  '/projects/proj_demo/board',
  '/threads/thr_demo',
  '/threads/new',
  '/inbox',
  '/runs',
  '/search',
  '/settings',
  '/daily-log',
  '/backlog/bli_demo',
  '/notifications'
];

for (const vp of MOBILE_VIEWPORTS) {
  test.describe(`WP-161 H5 mobile viewport (${vp.name} ${vp.width}x${vp.height})`, () => {
    test.use({ viewport: { width: vp.width, height: vp.height } });

    test('loads all 13 H5 routes without uncaught page errors or horizontal overflow', async ({ page }) => {
      const errors = [];
      page.on('pageerror', (err) => errors.push(err.message));

      for (const route of H5_ROUTES) {
        await page.goto(`${BASE_URL}${route}`, { waitUntil: 'domcontentloaded' });
        const hasOverflow = await page.evaluate(
          () => document.documentElement.scrollWidth > window.innerWidth + 2
        );
        expect(hasOverflow, `Route ${route} should not overflow ${vp.width}px width`).toBe(false);

        const text = await page.evaluate(() => document.body.innerText || '');
        expect(text).not.toContain('01:00');
        expect(text).not.toContain('05:00');
      }

      expect(errors).toEqual([]);
    });

    test('keeps P05 Thread DOM <= 1,500 nodes even with deep-link ?seq=9500', async ({ page }) => {
      await page.goto(`${BASE_URL}/threads/thr_10k?seq=9500`, { waitUntil: 'domcontentloaded' });
      const nodeCount = await page.evaluate(() => document.querySelectorAll('*').length);
      expect(nodeCount).toBeLessThanOrEqual(1500);
    });
  });
}
