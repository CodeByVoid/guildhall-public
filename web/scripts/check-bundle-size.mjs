#!/usr/bin/env node
// Verifies Dev Plan §11.7 performance budgets:
//   - Initial JS + CSS for the shell <= 200 KiB gzipped (204,800 bytes)
//   - Per-route chunk <= 80 KiB gzipped (81,920 bytes)

import { readFileSync, readdirSync, statSync } from 'node:fs';
import { extname, join, relative, resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const SHELL_LIMIT_BYTES = 200 * 1024; // 200 KiB gzipped (binary KB = KiB per AGENTS.md)
const ROUTE_LIMIT_BYTES = 80 * 1024; // 80 KiB gzipped

const buildDir = resolve(process.cwd(), 'build');

function walk(dir) {
  const out = [];
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry);
    const st = statSync(full);
    if (st.isDirectory()) {
      out.push(...walk(full));
    } else {
      out.push(full);
    }
  }
  return out;
}

const allFiles = walk(buildDir);
const indexHtmlPath = join(buildDir, 'index.html');
const indexHtml = readFileSync(indexHtmlPath, 'utf8');

// Extract initial shell modulepreload / script / stylesheet assets referenced in index.html
// plus all entry/app/layout assets loaded on boot.
const basePathPrefix = (process.env.GUILDHALL_BASE_PATH ?? '').replace(/^\/+/, '').replace(/\/+$/, '');
const refPattern = /(?:href|src)="([^"]+\.(?:js|css))"/g;
const initialRefs = new Set();
let match;
while ((match = refPattern.exec(indexHtml)) !== null) {
  let ref = match[1].replace(/^\.\//, '').replace(/^\//, '');
  if (basePathPrefix && ref.startsWith(`${basePathPrefix}/`)) {
    ref = ref.slice(basePathPrefix.length + 1);
  }
  initialRefs.add(ref);
}

// Follow static ES imports from entry JS files so we measure the true transitive initial shell graph.
const importPattern = /\bimport\s*(?:[^"'`]*?\s+from\s+)?["'](\.[^"']+\.js)["']/g;
const visited = new Set();
const queue = [...initialRefs];

while (queue.length > 0) {
  const rel = queue.shift();
  if (visited.has(rel)) continue;
  visited.add(rel);
  const abs = join(buildDir, rel);
  let content;
  try {
    content = readFileSync(abs, 'utf8');
  } catch {
    continue;
  }
  if (extname(abs) === '.js') {
    const dir = resolve(abs, '..');
    let m;
    while ((m = importPattern.exec(content)) !== null) {
      const targetAbs = resolve(dir, m[1]);
      const targetRel = relative(buildDir, targetAbs).replaceAll('\\', '/');
      if (!visited.has(targetRel)) {
        queue.push(targetRel);
      }
    }
  }
}

// Also include root layout (nodes/0.*) JS and CSS because SvelteKit loads node 0 immediately on every route.
for (const abs of allFiles) {
  const rel = relative(buildDir, abs).replaceAll('\\', '/');
  if (/(?:^|\/)nodes\/0\.[^/]+\.(?:js|css)$/.test(rel)) {
    visited.add(rel);
  }
}

// Re-follow static imports from node 0 as well.
const extraQueue = [...visited];
const shellFiles = new Set();
while (extraQueue.length > 0) {
  const rel = extraQueue.shift();
  if (shellFiles.has(rel)) continue;
  const abs = join(buildDir, rel);
  let content;
  try {
    content = readFileSync(abs, 'utf8');
  } catch {
    continue;
  }
  shellFiles.add(rel);
  if (extname(abs) === '.js') {
    const dir = resolve(abs, '..');
    let m;
    while ((m = importPattern.exec(content)) !== null) {
      const targetAbs = resolve(dir, m[1]);
      const targetRel = relative(buildDir, targetAbs).replaceAll('\\', '/');
      if (!shellFiles.has(targetRel)) {
        extraQueue.push(targetRel);
      }
    }
  }
}

let shellGzipBytes = 0;
let shellRawBytes = 0;
let totalGzipBytes = 0;
let totalRawBytes = 0;
const shellRows = [];
const routeViolations = [];

for (const abs of allFiles) {
  const ext = extname(abs);
  if (ext !== '.js' && ext !== '.css') continue;
  const rel = relative(buildDir, abs).replaceAll('\\', '/');
  const buf = readFileSync(abs);
  const gz = gzipSync(buf, { level: 9 }).length;
  totalRawBytes += buf.length;
  totalGzipBytes += gz;

  if (shellFiles.has(rel)) {
    shellRawBytes += buf.length;
    shellGzipBytes += gz;
    shellRows.push({ rel, raw: buf.length, gz });
  }

  // Per-route chunks (nodes/N.* where N >= 1) must be <= 80 KiB gzipped.
  if (/(?:^|\/)nodes\/[1-9]\d*\.[^/]+\.(?:js|css)$/.test(rel) && gz > ROUTE_LIMIT_BYTES) {
    routeViolations.push({ rel, gz });
  }
}

shellRows.sort((a, b) => b.gz - a.gz);

const fmtKB = (b) => `${(b / 1024).toFixed(2)} KiB`;
console.log('=== Guild Hall Web Bundle Budget Report ===');
for (const row of shellRows) {
  console.log(`  [shell] ${row.rel}: ${fmtKB(row.gz)} gzip (${fmtKB(row.raw)} raw)`);
}
console.log(`Shell JS+CSS total:  ${fmtKB(shellGzipBytes)} gzip (${fmtKB(shellRawBytes)} raw) / limit 200.00 KiB`);
console.log(`All built JS+CSS:    ${fmtKB(totalGzipBytes)} gzip (${fmtKB(totalRawBytes)} raw)`);

if (shellGzipBytes > SHELL_LIMIT_BYTES) {
  console.error(
    `FAIL: Initial shell JS+CSS gzip size ${fmtKB(shellGzipBytes)} exceeds 200 KiB budget (${SHELL_LIMIT_BYTES} bytes).`
  );
  process.exit(1);
}
if (routeViolations.length > 0) {
  for (const v of routeViolations) {
    console.error(`FAIL: Route chunk ${v.rel} is ${fmtKB(v.gz)} gzip (limit 80 KiB).`);
  }
  process.exit(1);
}
console.log('PASS: Bundle size budgets met.');
