#!/usr/bin/env node
// Copies the built SvelteKit static SPA from `web/build/` into `backend/webapp/assets/`
// for Go `//go:embed` packaging in guildd (Dev Plan §11.8, WP-162, ADR 0270).
//
// Usage:
//   GUILDHALL_BASE_PATH=/app pnpm -C web build && pnpm -C web sync:webapp
//
// Security invariant (Dev Plan §11.12): strips any `*.map` source-map files so
// source maps are never embedded or served to clients.

import { cpSync, existsSync, mkdirSync, readdirSync, rmSync, statSync } from 'node:fs';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = fileURLToPath(new URL('.', import.meta.url));
const webDir = resolve(scriptDir, '..');
const buildDir = resolve(webDir, 'build');
const targetDir = resolve(webDir, '..', 'backend', 'webapp', 'assets');

if (!existsSync(join(buildDir, 'index.html'))) {
  console.error(
    `sync-webapp: ${join(buildDir, 'index.html')} not found. Run "GUILDHALL_BASE_PATH=/app pnpm -C web build" first.`
  );
  process.exit(1);
}

mkdirSync(targetDir, { recursive: true });

// Clean previous synced files inside backend/webapp/assets/ without removing the directory itself.
for (const entry of readdirSync(targetDir)) {
  rmSync(join(targetDir, entry), { recursive: true, force: true });
}

let copiedCount = 0;
let skippedMaps = 0;

function copyTree(src, dst) {
  mkdirSync(dst, { recursive: true });
  for (const entry of readdirSync(src)) {
    const srcPath = join(src, entry);
    const dstPath = join(dst, entry);
    const st = statSync(srcPath);
    if (st.isDirectory()) {
      copyTree(srcPath, dstPath);
    } else {
      if (extname(entry).toLowerCase() === '.map') {
        skippedMaps += 1;
        continue;
      }
      cpSync(srcPath, dstPath);
      copiedCount += 1;
    }
  }
}

copyTree(buildDir, targetDir);
console.log(
  `sync-webapp: copied ${copiedCount} asset(s) from web/build -> backend/webapp/assets (skipped ${skippedMaps} source map(s)).`
);
