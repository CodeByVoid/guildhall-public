package release

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"
)

// renderDownloadsPage renders the self-contained, zero-CDN Guild Hall (百工坊) client download center
// HTML page aligned with design/tokens.json (light & dark themes, WCAG AA contrast, bilingual en/zh-Hans,
// responsive 390px mobile & 1440px desktop, keyboard navigation, prominent Windows signing/SmartScreen
// banners, device auto-detection with manual platform switcher, and clean empty state).
func renderDownloadsPage(baseURL, filterApp, filterVersion string, items []DownloadArtifact, acceptLang string) string {
	lang := "en"
	if strings.Contains(strings.ToLower(acceptLang), "zh") {
		lang = "zh-Hans"
	}

	// Enrich artifacts with canonical bilingual signing labels and Windows SmartScreen notices
	// so both SSR HTML and client-side JS always render complete EN / zh-Hans guidance.
	items = enrichArtifactsForDisplay(items)

	// Build clean JSON payload embedded safely for client-side device recommendation, switcher,
	// theme/language toggle, and one-click SHA-256 copy (while keeping full SSR fallback HTML).
	itemsJSON, _ := json.Marshal(items)
	safeJSON := strings.ReplaceAll(string(itemsJSON), "</", `<\/`)

	jsonAPIURL := baseURL + "/?format=json"
	if filterApp != "" {
		jsonAPIURL = baseURL + "/" + filterApp + "/"
		if filterVersion != "" {
			jsonAPIURL += filterVersion + "/"
		}
		jsonAPIURL += "?format=json"
	}

	var b strings.Builder
	b.Grow(32 << 10)
	fmt.Fprintf(&b, `<!doctype html>
<html lang="%s" data-lang="%s">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>%s</title>
<style>
:root {
  --gh-brand-primary: #4F46E5;
  --gh-brand-hover: #4338CA;
  --gh-brand-active: #3730A3;
  --gh-brand-tint: #EEF2FF;
  --gh-brand-border: #C7D2FE;
  --gh-on-primary: #FFFFFF;
  --gh-text-primary: #111827;
  --gh-text-secondary: #4B5563;
  --gh-text-muted: #6B7280;
  --gh-surface-canvas: #F9FAFB;
  --gh-surface-primary: #FFFFFF;
  --gh-surface-secondary: #F3F4F6;
  --gh-surface-hover: #F3F4F6;
  --gh-border-subtle: #F3F4F6;
  --gh-border-default: #E5E7EB;
  --gh-border-strong: #D1D5DB;
  --gh-border-focus: #4F46E5;
  --gh-status-success: #047857;
  --gh-status-success-tint: #ECFDF5;
  --gh-status-success-border: #A7F3D0;
  --gh-status-warning: #B45309;
  --gh-status-warning-tint: #FFFBEB;
  --gh-status-warning-border: #FDE68A;
  --gh-status-failed: #B91C1C;
  --gh-status-failed-tint: #FEF2F2;
  --gh-status-failed-border: #FECACA;
  --gh-status-info: #1D4ED8;
  --gh-status-info-tint: #EFF6FF;
  --gh-status-info-border: #BFDBFE;
  --gh-shadow-sm: 0 1px 2px rgba(17, 24, 39, 0.05);
  --gh-shadow-md: 0 6px 20px rgba(17, 24, 39, 0.07), 0 1px 3px rgba(17, 24, 39, 0.05);
  --gh-font-sans: -apple-system, BlinkMacSystemFont, "SF Pro Text", "PingFang SC", "Segoe UI", "Microsoft YaHei UI", Roboto, "Noto Sans CJK SC", sans-serif;
  --gh-font-mono: "SF Mono", ui-monospace, "Cascadia Mono", "JetBrains Mono", Menlo, Consolas, monospace;
}
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    --gh-brand-primary: #818CF8;
    --gh-brand-hover: #A5B4FC;
    --gh-brand-active: #6366F1;
    --gh-brand-tint: #1E1B4B;
    --gh-brand-border: #4338CA;
    --gh-on-primary: #0B0F19;
    --gh-text-primary: #F9FAFB;
    --gh-text-secondary: #D1D5DB;
    --gh-text-muted: #9CA3AF;
    --gh-surface-canvas: #0B0F19;
    --gh-surface-primary: #111827;
    --gh-surface-secondary: #182132;
    --gh-surface-hover: #1F2937;
    --gh-border-subtle: #1F2937;
    --gh-border-default: #374151;
    --gh-border-strong: #4B5563;
    --gh-border-focus: #818CF8;
    --gh-status-success: #34D399;
    --gh-status-success-tint: #064E3B;
    --gh-status-success-border: #065F46;
    --gh-status-warning: #FBBF24;
    --gh-status-warning-tint: #451A03;
    --gh-status-warning-border: #92400E;
    --gh-status-failed: #F87171;
    --gh-status-failed-tint: #450A0A;
    --gh-status-failed-border: #991B1B;
    --gh-status-info: #60A5FA;
    --gh-status-info-tint: #172554;
    --gh-status-info-border: #1E40AF;
    --gh-shadow-sm: 0 1px 2px rgba(0, 0, 0, 0.35);
    --gh-shadow-md: 0 10px 28px rgba(0, 0, 0, 0.45);
  }
}
:root[data-theme="dark"] {
  --gh-brand-primary: #818CF8;
  --gh-brand-hover: #A5B4FC;
  --gh-brand-active: #6366F1;
  --gh-brand-tint: #1E1B4B;
  --gh-brand-border: #4338CA;
  --gh-on-primary: #0B0F19;
  --gh-text-primary: #F9FAFB;
  --gh-text-secondary: #D1D5DB;
  --gh-text-muted: #9CA3AF;
  --gh-surface-canvas: #0B0F19;
  --gh-surface-primary: #111827;
  --gh-surface-secondary: #182132;
  --gh-surface-hover: #1F2937;
  --gh-border-subtle: #1F2937;
  --gh-border-default: #374151;
  --gh-border-strong: #4B5563;
  --gh-border-focus: #818CF8;
  --gh-status-success: #34D399;
  --gh-status-success-tint: #064E3B;
  --gh-status-success-border: #065F46;
  --gh-status-warning: #FBBF24;
  --gh-status-warning-tint: #451A03;
  --gh-status-warning-border: #92400E;
  --gh-status-failed: #F87171;
  --gh-status-failed-tint: #450A0A;
  --gh-status-failed-border: #991B1B;
  --gh-status-info: #60A5FA;
  --gh-status-info-tint: #172554;
  --gh-status-info-border: #1E40AF;
  --gh-shadow-sm: 0 1px 2px rgba(0, 0, 0, 0.35);
  --gh-shadow-md: 0 10px 28px rgba(0, 0, 0, 0.45);
}
*, *::before, *::after { box-sizing: border-box; }
html, body {
  margin: 0;
  padding: 0;
  min-height: 100%%;
  background: var(--gh-surface-canvas);
  color: var(--gh-text-primary);
  font-family: var(--gh-font-sans);
  font-size: 15px;
  line-height: 1.55;
  -webkit-font-smoothing: antialiased;
  overflow-x: hidden;
}
a { color: var(--gh-brand-primary); text-decoration: none; }
a:hover { text-decoration: underline; }
:focus-visible {
  outline: 2px solid var(--gh-border-focus);
  outline-offset: 2px;
  border-radius: 6px;
}
.skip-link {
  position: absolute;
  left: -9999px;
  top: 8px;
  z-index: 50;
  padding: 10px 16px;
  background: var(--gh-brand-primary);
  color: var(--gh-on-primary);
  font-weight: 600;
  border-radius: 8px;
}
.skip-link:focus { left: 12px; }
.topbar {
  position: sticky;
  top: 0;
  z-index: 20;
  border-bottom: 1px solid var(--gh-border-default);
  background: var(--gh-surface-primary);
}
.topbar-inner {
  max-width: 1120px;
  margin: 0 auto;
  padding: 12px 20px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.brand {
  display: inline-flex;
  align-items: center;
  gap: 12px;
  color: var(--gh-text-primary);
  text-decoration: none;
  min-width: 0;
}
.brand:hover { text-decoration: none; }
.brand-mark {
  width: 36px;
  height: 36px;
  border-radius: 10px;
  background: var(--gh-brand-primary);
  color: var(--gh-on-primary);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  box-shadow: var(--gh-shadow-sm);
}
.brand-title {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.brand-name {
  font-size: 16px;
  font-weight: 700;
  letter-spacing: -0.015em;
  line-height: 1.2;
}
.brand-sub {
  font-size: 12px;
  color: var(--gh-text-muted);
  line-height: 1.25;
}
.topbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.btn-ghost {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  min-height: 38px;
  padding: 0 12px;
  border-radius: 8px;
  border: 1px solid var(--gh-border-default);
  background: var(--gh-surface-primary);
  color: var(--gh-text-primary);
  font-family: inherit;
  font-size: 13px;
  font-weight: 500;
  cursor: pointer;
  transition: background 150ms ease, border-color 150ms ease;
}
.btn-ghost:hover {
  background: var(--gh-surface-hover);
  border-color: var(--gh-border-strong);
  text-decoration: none;
}
.page {
  max-width: 1120px;
  margin: 0 auto;
  padding: 32px 20px 64px;
}
.hero-header {
  margin-bottom: 24px;
}
.hero-header h1 {
  margin: 0 0 8px;
  font-size: clamp(24px, 3vw, 32px);
  line-height: 1.2;
  letter-spacing: -0.025em;
  font-weight: 700;
}
.hero-header p {
  margin: 0;
  color: var(--gh-text-secondary);
  max-width: 68ch;
}
.breadcrumb {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--gh-text-muted);
  margin-bottom: 12px;
}
.hero-card {
  background: var(--gh-surface-primary);
  border: 1px solid var(--gh-border-default);
  border-radius: 16px;
  padding: 28px;
  box-shadow: var(--gh-shadow-md);
  margin-bottom: 32px;
}
.hero-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: 24px;
  align-items: start;
}
.hero-kicker {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  border-radius: 999px;
  background: var(--gh-brand-tint);
  border: 1px solid var(--gh-brand-border);
  color: var(--gh-brand-primary);
  font-size: 12px;
  font-weight: 600;
  margin-bottom: 12px;
}
.hero-platform-row {
  display: flex;
  align-items: center;
  gap: 14px;
  margin-bottom: 12px;
}
.platform-icon-lg {
  width: 48px;
  height: 48px;
  border-radius: 12px;
  background: var(--gh-surface-secondary);
  border: 1px solid var(--gh-border-default);
  color: var(--gh-text-primary);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}
.hero-title {
  margin: 0;
  font-size: 22px;
  font-weight: 700;
  letter-spacing: -0.02em;
  line-height: 1.25;
}
.hero-filename {
  margin: 2px 0 0;
  font-family: var(--gh-font-mono);
  font-size: 13px;
  color: var(--gh-text-secondary);
  word-break: break-all;
}
.meta-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin: 14px 0 18px;
  font-size: 13px;
  color: var(--gh-text-secondary);
}
.pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 3px 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 600;
  border: 1px solid var(--gh-border-default);
  background: var(--gh-surface-secondary);
  color: var(--gh-text-primary);
  white-space: nowrap;
}
.pill--success {
  background: var(--gh-status-success-tint);
  border-color: var(--gh-status-success-border);
  color: var(--gh-status-success);
}
.pill--warning {
  background: var(--gh-status-warning-tint);
  border-color: var(--gh-status-warning-border);
  color: var(--gh-status-warning);
}
.pill--danger {
  background: var(--gh-status-failed-tint);
  border-color: var(--gh-status-failed-border);
  color: var(--gh-status-failed);
}
.pill--info {
  background: var(--gh-status-info-tint);
  border-color: var(--gh-status-info-border);
  color: var(--gh-status-info);
}
.cta-col {
  display: flex;
  flex-direction: column;
  align-items: stretch;
  gap: 10px;
  min-width: 240px;
}
.btn-primary {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  min-height: 46px;
  padding: 0 20px;
  border-radius: 10px;
  border: 1px solid transparent;
  background: var(--gh-brand-primary);
  color: var(--gh-on-primary);
  font-family: inherit;
  font-size: 15px;
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
  box-shadow: var(--gh-shadow-sm);
  transition: background 150ms ease, transform 120ms ease;
}
.btn-primary:hover {
  background: var(--gh-brand-hover);
  text-decoration: none;
}
.btn-primary:active {
  background: var(--gh-brand-active);
  transform: translateY(1px);
}
.btn-secondary {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  min-height: 44px;
  padding: 0 14px;
  border-radius: 10px;
  border: 1px solid var(--gh-border-default);
  background: var(--gh-surface-primary);
  color: var(--gh-text-primary);
  font-family: inherit;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
  transition: background 150ms ease, border-color 150ms ease;
}
.btn-secondary:hover {
  background: var(--gh-surface-hover);
  border-color: var(--gh-border-strong);
  text-decoration: none;
}
.checksum-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--gh-surface-secondary);
  border: 1px solid var(--gh-border-default);
  margin-top: 16px;
}
.checksum-code {
  font-family: var(--gh-font-mono);
  font-size: 12px;
  color: var(--gh-text-primary);
  word-break: break-all;
  min-width: 0;
  flex: 1 1 260px;
}
.checksum-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}
.btn-mini {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 5px;
  min-height: 36px;
  padding: 0 11px;
  border-radius: 8px;
  border: 1px solid var(--gh-border-default);
  background: var(--gh-surface-primary);
  color: var(--gh-text-primary);
  font-family: inherit;
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
}
.btn-mini:hover {
  background: var(--gh-surface-hover);
  border-color: var(--gh-border-strong);
  text-decoration: none;
}
.callout-warning {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  margin-top: 16px;
  padding: 14px 16px;
  border-radius: 12px;
  background: var(--gh-status-warning-tint);
  border: 1px solid var(--gh-status-warning-border);
  color: var(--gh-text-primary);
}
.callout-warning-icon {
  color: var(--gh-status-warning);
  flex-shrink: 0;
  margin-top: 2px;
}
.callout-warning-title {
  margin: 0 0 4px;
  font-size: 14px;
  font-weight: 700;
  color: var(--gh-status-warning);
}
.callout-warning-body {
  margin: 0;
  font-size: 13px;
  color: var(--gh-text-primary);
}
.platform-tabs {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 20px;
}
.tab-btn {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  min-height: 44px;
  padding: 0 14px;
  border-radius: 10px;
  border: 1px solid var(--gh-border-default);
  background: var(--gh-surface-primary);
  color: var(--gh-text-secondary);
  font-family: inherit;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  transition: background 150ms ease, color 150ms ease, border-color 150ms ease;
}
.tab-btn:hover {
  background: var(--gh-surface-hover);
  color: var(--gh-text-primary);
}
.tab-btn[aria-pressed="true"] {
  background: var(--gh-brand-tint);
  border-color: var(--gh-brand-border);
  color: var(--gh-brand-primary);
}
.section-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin: 28px 0 14px;
}
.section-head h2 {
  margin: 0;
  font-size: 18px;
  font-weight: 700;
  letter-spacing: -0.015em;
}
.section-sub {
  font-size: 13px;
  color: var(--gh-text-muted);
}
.platform-group {
  margin-bottom: 24px;
}
.group-title {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0 0 12px;
  font-size: 15px;
  font-weight: 700;
  color: var(--gh-text-primary);
}
.artifact-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(310px, 1fr));
  gap: 16px;
}
.artifact-card {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  background: var(--gh-surface-primary);
  border: 1px solid var(--gh-border-default);
  border-radius: 14px;
  padding: 18px;
  box-shadow: var(--gh-shadow-sm);
  gap: 12px;
  min-width: 0;
}
.artifact-card-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 10px;
}
.artifact-title {
  margin: 0;
  font-size: 15px;
  font-weight: 700;
  line-height: 1.3;
  word-break: break-word;
}
.artifact-file {
  margin: 4px 0 0;
  font-family: var(--gh-font-mono);
  font-size: 12px;
  color: var(--gh-text-secondary);
  overflow-wrap: anywhere;
  word-break: normal;
}
.artifact-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  align-items: center;
}
.artifact-kv {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px 12px;
  font-size: 12px;
  color: var(--gh-text-secondary);
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--gh-surface-secondary);
}
.artifact-kv dt { color: var(--gh-text-muted); margin: 0; }
.artifact-kv dd { margin: 2px 0 0; font-weight: 600; color: var(--gh-text-primary); }
.artifact-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.artifact-actions .btn-primary {
  flex: 1 1 140px;
  min-height: 44px;
  font-size: 14px;
  padding: 0 14px;
}
.empty-card {
  background: var(--gh-surface-primary);
  border: 1px solid var(--gh-border-default);
  border-radius: 16px;
  padding: 40px 28px;
  box-shadow: var(--gh-shadow-md);
  text-align: left;
  max-width: 760px;
  margin: 12px auto 0;
}
.empty-icon {
  width: 52px;
  height: 52px;
  border-radius: 14px;
  background: var(--gh-brand-tint);
  border: 1px solid var(--gh-brand-border);
  color: var(--gh-brand-primary);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 16px;
}
.empty-card h2 {
  margin: 0 0 8px;
  font-size: 22px;
  font-weight: 700;
  letter-spacing: -0.02em;
}
.empty-card p {
  margin: 0 0 16px;
  color: var(--gh-text-secondary);
}
.next-steps {
  margin: 0 0 22px;
  padding: 16px 18px 16px 34px;
  border-radius: 12px;
  background: var(--gh-surface-secondary);
  border: 1px solid var(--gh-border-default);
  color: var(--gh-text-primary);
}
.next-steps li + li { margin-top: 8px; }
.empty-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
}
.page-footer {
  margin-top: 40px;
  padding-top: 18px;
  border-top: 1px solid var(--gh-border-default);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  font-size: 13px;
  color: var(--gh-text-muted);
}
.sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}
.hidden { display: none !important; }
@media (max-width: 760px) {
  .topbar-inner { padding: 10px 14px; }
  .page { padding: 20px 14px 48px; }
  .hero-card { padding: 20px 16px; }
  .hero-grid { grid-template-columns: 1fr; gap: 18px; }
  .cta-col { min-width: 0; width: 100%%; }
  .artifact-grid { grid-template-columns: 1fr; }
  .empty-card { padding: 24px 18px; }
}
@media (prefers-reduced-motion: reduce) {
  *, *::before, *::after { transition: none !important; animation: none !important; }
}
</style>
</head>
<body>
<a class="skip-link" href="#main-content" data-i18n="skip">Skip to downloads</a>
<header class="topbar">
  <div class="topbar-inner">
    <a class="brand" href="%s/">
      <span class="brand-mark" aria-hidden="true">
        <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3 3 8l9 5 9-5-9-5Z"/><path d="M3 13l9 5 9-5"/><path d="M3 18l9 5 9-5"/></svg>
      </span>
      <span class="brand-title">
        <span class="brand-name" data-i18n="brandName">%s</span>
        <span class="brand-sub" data-i18n="brandSub">%s</span>
      </span>
    </a>
    <nav class="topbar-actions" aria-label="Download center controls">
      <a class="btn-ghost" href="/app/" data-i18n="openWebApp">%s</a>
      <button type="button" class="btn-ghost" id="lang-toggle" aria-label="Toggle language">%s</button>
      <button type="button" class="btn-ghost" id="theme-toggle" aria-label="Toggle color theme" data-i18n="themeToggle">%s</button>
    </nav>
  </div>
</header>

<main id="main-content" class="page">`,
		lang, lang,
		pickLang(lang, "Guild Hall Downloads", "百工坊客户端下载中心"),
		html.EscapeString(baseURL),
		pickLang(lang, "Guild Hall", "百工坊"),
		pickLang(lang, "Client Download Center", "客户端下载中心"),
		pickLang(lang, "Open Web App", "打开网页版"),
		pickLang(lang, "中文", "EN"),
		pickLang(lang, "Theme", "切换主题"),
	)

	if filterApp != "" {
		fmt.Fprintf(&b, `<div class="breadcrumb"><a href="%s/" data-i18n="allDownloads">%s</a><span>/</span><span>%s</span>`,
			html.EscapeString(baseURL),
			pickLang(lang, "All downloads", "全部下载"),
			html.EscapeString(filterApp),
		)
		if filterVersion != "" {
			fmt.Fprintf(&b, `<span>/</span><span>%s</span>`, html.EscapeString(filterVersion))
		}
		b.WriteString(`</div>`)
	}

	fmt.Fprintf(&b, `
  <div class="hero-header">
    <h1 data-i18n="heroHeading">%s</h1>
    <p data-i18n="heroSub">%s</p>
  </div>
`,
		pickLang(lang, "Get Guild Hall for your devices", "下载适用于各设备的百工坊客户端"),
		pickLang(lang,
			"Served directly from your team's Tailscale hub with SHA-256 verification and transparent signing labels.",
			"由团队专属 Tailscale 中枢直接分发，提供 SHA-256 校验与透明的签名状态说明。"),
	)

	if len(items) == 0 {
		fmt.Fprintf(&b, `
  <section class="empty-card" data-testid="downloads-empty-state" aria-labelledby="empty-heading">
    <div class="empty-icon" aria-hidden="true">
      <svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg>
    </div>
    <h2 id="empty-heading" data-i18n="emptyTitle">%s</h2>
    <p data-i18n="emptyBody">%s</p>
    <ol class="next-steps">
      <li data-i18n="emptyStep1">%s</li>
      <li data-i18n="emptyStep2">%s</li>
      <li data-i18n="emptyStep3">%s</li>
    </ol>
    <div class="empty-actions">
      <a class="btn-primary" href="/app/" data-i18n="emptyOpenWeb">%s</a>
      <a class="btn-secondary" href="%s" data-i18n="viewManifestJSON">%s</a>
    </div>
  </section>
`,
			pickLang(lang, "No client installers published yet", "尚未发布客户端安装包"),
			pickLang(lang,
				"This hub's download catalog is currently empty. As soon as a release manager publishes a macOS, Windows, Android, or Apple build, it appears here automatically without restarting the hub.",
				"当前中枢下载目录为空。一旦发布负责人完成 macOS、Windows、Android 或 Apple 端打包发布，安装包将立即自动出现在此处，无需重启中枢。"),
			pickLang(lang, "Use the Web H5 app right now to sign in with Feishu and collaborate in threads.", "可以先直接打开网页版，通过飞书登录并参与会话协作。"),
			pickLang(lang, "Release managers can publish client builds from Build workspace or release pipelines.", "发布负责人可在「构建工作区」或发布流程中提交并发布客户端构建产物。"),
			pickLang(lang, "Verify developer accounts and Windows signing provider in Admin · Developer info and signing.", "在「管理 › 开发者信息与签名」中确认开发者账号及 Windows 签名提供方设置。"),
			pickLang(lang, "Open Web App (/app/)", "打开网页版 (/app/)"),
			html.EscapeString(jsonAPIURL),
			pickLang(lang, "Inspect JSON catalog", "查看 JSON 目录"),
		)
	} else {
		// Group artifacts by platform in deterministic product order; mobile shows ONLY real published artifacts!
		platformOrder := []string{"macos", "windows", "android", "ios", "tvos", "generic"}
		grouped := make(map[string][]DownloadArtifact)
		for _, a := range items {
			p := strings.ToLower(strings.TrimSpace(a.Platform))
			if p == "" {
				p = "generic"
			}
			grouped[p] = append(grouped[p], a)
		}
		var presentPlatforms []string
		for _, p := range platformOrder {
			if len(grouped[p]) > 0 {
				presentPlatforms = append(presentPlatforms, p)
			}
		}

		// Server-rendered Hero card defaults to the newest artifact (JS refines to match visitor's OS/arch).
		primary := items[0]
		writeHeroCard(&b, primary, lang)

		// Manual platform switcher tabs (only real available platforms).
		if len(presentPlatforms) > 1 {
			b.WriteString(`<div class="platform-tabs" role="group" aria-label="Platform selector" data-testid="platform-tabs">`)
			allEn := fmt.Sprintf("All platforms (%d)", len(items))
			allZh := fmt.Sprintf("全部平台 (%d)", len(items))
			fmt.Fprintf(&b, `<button type="button" class="tab-btn" data-platform-filter="all" aria-pressed="true" data-lang-en=%q data-lang-zh=%q>%s</button>`,
				allEn, allZh, html.EscapeString(pickLang(lang, allEn, allZh)))
			for _, p := range presentPlatforms {
				fmt.Fprintf(&b, `<button type="button" class="tab-btn" data-platform-filter="%s" aria-pressed="false">%s<span>%s</span> <span class="section-sub">(%d)</span></button>`,
					html.EscapeString(p),
					platformIconSVG(p, 16),
					html.EscapeString(platformDisplayName(p, lang)),
					len(grouped[p]),
				)
			}
			b.WriteString(`</div>`)
		}

		countEn := fmt.Sprintf("%d published artifact(s)", len(items))
		countZh := fmt.Sprintf("共 %d 个已发布安装包", len(items))
		fmt.Fprintf(&b, `
  <div class="section-head">
    <h2 data-i18n="otherPlatformsTitle">%s</h2>
    <span class="section-sub" data-lang-en=%q data-lang-zh=%q>%s</span>
  </div>
`,
			pickLang(lang, "Available installers by platform", "按平台查看全部可用安装包"),
			countEn,
			countZh,
			html.EscapeString(pickLang(lang, countEn, countZh)),
		)

		for _, p := range presentPlatforms {
			arts := grouped[p]
			fmt.Fprintf(&b, `<section class="platform-group" data-platform-group="%s">`, html.EscapeString(p))
			fmt.Fprintf(&b, `<h3 class="group-title">%s<span>%s</span></h3>`,
				platformIconSVG(p, 18),
				html.EscapeString(platformDisplayName(p, lang)),
			)
			b.WriteString(`<div class="artifact-grid">`)
			for _, a := range arts {
				writeArtifactCard(&b, a, lang)
			}
			b.WriteString(`</div></section>`)
		}
	}

	fmt.Fprintf(&b, `
  <div id="copy-live-region" class="sr-only" aria-live="polite"></div>
  <footer class="page-footer">
    <span data-i18n="footerTrust">%s</span>
    <a href="%s" data-i18n="jsonFeedLink">%s</a>
  </footer>
</main>
<script id="gh-downloads-data" type="application/json">%s</script>
<script>
(function(){
  const rawEl = document.getElementById('gh-downloads-data');
  let items = [];
  try { items = JSON.parse(rawEl ? rawEl.textContent : '[]') || []; } catch (_) {}

  const I18N = {
    en: {
      skip: 'Skip to downloads',
      brandName: 'Guild Hall',
      brandSub: 'Client Download Center',
      openWebApp: 'Open Web App',
      themeToggle: 'Theme',
      allDownloads: 'All downloads',
      heroHeading: 'Get Guild Hall for your devices',
      heroSub: "Served directly from your team's Tailscale hub with SHA-256 verification and transparent signing labels.",
      recommendedBadge: 'Recommended for this device',
      selectedBadge: 'Selected download',
      downloadNow: 'Download',
      copySha: 'Copy SHA-256',
      copied: 'Copied',
      shaFile: '.sha256 file',
      allPlatforms: 'All platforms',
      otherPlatformsTitle: 'Available installers by platform',
      sizeLabel: 'Size',
      updatedLabel: 'Updated',
      channelLabel: 'Channel',
      archLabel: 'Architecture',
      winNoticeTitle: 'Windows SmartScreen & signing notice',
      emptyTitle: 'No client installers published yet',
      emptyBody: "This hub's download catalog is currently empty. As soon as a release manager publishes a macOS, Windows, Android, or Apple build, it appears here automatically without restarting the hub.",
      emptyStep1: 'Use the Web H5 app right now to sign in with Feishu and collaborate in threads.',
      emptyStep2: 'Release managers can publish client builds from Build workspace or release pipelines.',
      emptyStep3: 'Verify developer accounts and Windows signing provider in Admin · Developer info and signing.',
      emptyOpenWeb: 'Open Web App (/app/)',
      viewManifestJSON: 'Inspect JSON catalog',
      footerTrust: 'All downloads are served over your private Tailscale hub. Always verify SHA-256 checksums.',
      jsonFeedLink: 'JSON catalog (?format=json)',
      langBtn: '中文'
    },
    'zh-Hans': {
      skip: '跳至下载列表',
      brandName: '百工坊',
      brandSub: '客户端下载中心',
      openWebApp: '打开网页版',
      themeToggle: '切换主题',
      allDownloads: '全部下载',
      heroHeading: '下载适用于各设备的百工坊客户端',
      heroSub: '由团队专属 Tailscale 中枢直接分发，提供 SHA-256 校验与透明的签名状态说明。',
      recommendedBadge: '推荐适配当前设备',
      selectedBadge: '当前所选安装包',
      downloadNow: '立即下载',
      copySha: '复制 SHA-256',
      copied: '已复制',
      shaFile: '.sha256 校验文件',
      allPlatforms: '全部平台',
      otherPlatformsTitle: '按平台查看全部可用安装包',
      sizeLabel: '文件大小',
      updatedLabel: '更新日期',
      channelLabel: '分发渠道',
      archLabel: '架构',
      winNoticeTitle: 'Windows 签名与 SmartScreen 提示',
      emptyTitle: '尚未发布客户端安装包',
      emptyBody: '当前中枢下载目录为空。一旦发布负责人完成 macOS、Windows、Android 或 Apple 端打包发布，安装包将立即自动出现在此处，无需重启中枢。',
      emptyStep1: '可以先直接打开网页版，通过飞书登录并参与会话协作。',
      emptyStep2: '发布负责人可在「构建工作区」或发布流程中提交并发布客户端构建产物。',
      emptyStep3: '在「管理 › 开发者信息与签名」中确认开发者账号及 Windows 签名提供方设置。',
      emptyOpenWeb: '打开网页版 (/app/)',
      viewManifestJSON: '查看 JSON 目录',
      footerTrust: '所有安装包均由私有 Tailscale 中枢直接分发，安装前可核对 SHA-256 校验值。',
      jsonFeedLink: 'JSON 目录 (?format=json)',
      langBtn: 'EN'
    }
  };

  function getLang() {
    try {
      const saved = localStorage.getItem('gh.downloads.lang');
      if (saved === 'en' || saved === 'zh-Hans') return saved;
    } catch (_) {}
    return document.documentElement.getAttribute('data-lang') === 'zh-Hans' ? 'zh-Hans' : 'en';
  }
  let curLang = getLang();

  function applyTheme(t) {
    if (t === 'dark' || t === 'light') {
      document.documentElement.setAttribute('data-theme', t);
      try { localStorage.setItem('gh.downloads.theme', t); } catch (_) {}
    } else {
      document.documentElement.removeAttribute('data-theme');
    }
  }
  try {
    const savedTheme = localStorage.getItem('gh.downloads.theme');
    if (savedTheme === 'dark' || savedTheme === 'light') applyTheme(savedTheme);
  } catch (_) {}

  function detectClient() {
    const ua = (navigator.userAgent || '').toLowerCase();
    const plat = ((navigator.userAgentData && navigator.userAgentData.platform) || navigator.platform || '').toLowerCase();
    let platform = 'generic';
    if (ua.includes('android')) platform = 'android';
    else if (ua.includes('iphone') || ua.includes('ipad') || ua.includes('ipod')) platform = 'ios';
    else if (ua.includes('windows') || plat.includes('win')) platform = 'windows';
    else if (ua.includes('mac') || plat.includes('mac')) platform = 'macos';
    let arch = '';
    if (ua.includes('arm64') || ua.includes('aarch64')) arch = 'arm64';
    else if (ua.includes('x86_64') || ua.includes('win64') || ua.includes('wow64') || ua.includes('x64')) arch = 'x64';
    return { platform, arch };
  }

  function pickRecommended(list) {
    if (!list.length) return null;
    const dev = detectClient();
    const samePlat = list.filter(a => (a.platform || '').toLowerCase() === dev.platform);
    if (!samePlat.length) return { item: list[0], matched: false };
    if (dev.arch) {
      const exact = samePlat.find(a => (a.arch || '').toLowerCase() === dev.arch || (a.arch || '').toLowerCase() === 'universal');
      if (exact) return { item: exact, matched: true };
    }
    return { item: samePlat[0], matched: true };
  }

  function formatBytes(n) {
    if (!n || n < 1024) return (n || 0) + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KiB';
    return (n / (1024 * 1024)).toFixed(2) + ' MiB';
  }

  function formatDate(ms) {
    if (!ms) return '—';
    try { return new Date(ms).toISOString().slice(0, 10); } catch (_) { return '—'; }
  }

  function platformLabel(p) {
    const m = { macos: 'macOS', windows: 'Windows', android: 'Android', ios: 'iOS / iPadOS', tvos: 'tvOS', generic: curLang === 'zh-Hans' ? '通用包' : 'Archive' };
    return m[p] || p;
  }

  function signingText(a) {
    if (curLang === 'zh-Hans') return a.signing_label_zh || a.signing_label_en || a.signing_label || '';
    return a.signing_label_en || a.signing_label || '';
  }

  function smartScreenText(a) {
    if (curLang === 'zh-Hans') return a.smartscreen_note_zh || a.smartscreen_note_en || '';
    return a.smartscreen_note_en || a.smartscreen_note_zh || '';
  }

  function platformIconHTML(p) {
    switch ((p || '').toLowerCase()) {
      case 'macos':
        return '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="4" width="18" height="12" rx="2"/><line x1="2" y1="20" x2="22" y2="20"/></svg>';
      case 'windows':
        return '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="3" width="8" height="8" rx="1"/><rect x="13" y="3" width="8" height="8" rx="1"/><rect x="3" y="13" width="8" height="8" rx="1"/><rect x="13" y="13" width="8" height="8" rx="1"/></svg>';
      case 'android':
      case 'ios':
        return '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="6" y="2" width="12" height="20" rx="2"/><line x1="12" y1="18" x2="12.01" y2="18"/></svg>';
      case 'tvos':
        return '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="2" y="5" width="20" height="13" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/></svg>';
      default:
        return '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/></svg>';
    }
  }

  function updateHero(item, isRecommended) {
    const hero = document.querySelector('[data-testid="downloads-hero"]');
    if (!hero || !item) return;
    const dict = I18N[curLang];
    const iconEl = hero.querySelector('[data-hero="icon"]');
    if (iconEl) iconEl.innerHTML = platformIconHTML(item.platform);
    const kicker = hero.querySelector('[data-hero="kicker"]');
    if (kicker) kicker.textContent = isRecommended ? dict.recommendedBadge : dict.selectedBadge;
    const title = hero.querySelector('[data-hero="title"]');
    if (title) title.textContent = platformLabel(item.platform) + ' · v' + item.version + (item.build_number ? ' (#' + item.build_number + ')' : '');
    const fn = hero.querySelector('[data-hero="filename"]');
    if (fn) fn.textContent = item.filename;
    const meta = hero.querySelector('[data-hero="meta"]');
    if (meta) {
      const parts = [formatBytes(item.size_bytes), formatDate(item.published_at)];
      if (item.arch) parts.push(item.arch);
      if (item.channel) parts.push(item.channel);
      meta.textContent = parts.join(' · ');
    }
    const sig = hero.querySelector('[data-hero="signing"]');
    if (sig) {
      sig.textContent = signingText(item) || '—';
      sig.className = 'pill ' + (item.windows_provider === 'none' ? 'pill--danger' : item.windows_provider === 'self_signed_test' ? 'pill--warning' : 'pill--success');
    }
    const dl = hero.querySelector('[data-hero="download"]');
    if (dl) {
      dl.setAttribute('href', item.download_url);
      dl.setAttribute('download', item.filename);
      const label = dl.querySelector('span');
      if (label) label.textContent = dict.downloadNow + ' ' + platformLabel(item.platform);
    }
    const shaLink = hero.querySelector('[data-hero="sha-link"]');
    if (shaLink) shaLink.setAttribute('href', item.checksum_url);
    const shaCode = hero.querySelector('[data-hero="sha-code"]');
    if (shaCode) shaCode.textContent = 'sha256: ' + item.sha256;
    const copyBtn = hero.querySelector('[data-copy-sha]');
    if (copyBtn) copyBtn.setAttribute('data-copy-sha', item.sha256);

    const warnBox = hero.querySelector('[data-hero="windows-warning"]');
    const warnBody = hero.querySelector('[data-hero="windows-warning-body"]');
    const note = smartScreenText(item);
    if (warnBox && warnBody) {
      if (note) {
        warnBox.classList.remove('hidden');
        warnBody.textContent = note;
      } else {
        warnBox.classList.add('hidden');
      }
    }
  }

  let selectedHero = pickRecommended(items);

  function applyLang() {
    const dict = I18N[curLang];
    document.documentElement.lang = curLang;
    document.documentElement.setAttribute('data-lang', curLang);
    document.title = curLang === 'zh-Hans' ? '百工坊客户端下载中心' : 'Guild Hall Downloads';
    document.querySelectorAll('[data-i18n]').forEach(el => {
      const k = el.getAttribute('data-i18n');
      if (k && dict[k]) el.textContent = dict[k];
    });
    document.querySelectorAll('[data-lang-en][data-lang-zh]').forEach(el => {
      el.textContent = curLang === 'zh-Hans' ? el.getAttribute('data-lang-zh') : el.getAttribute('data-lang-en');
    });
    const langBtn = document.getElementById('lang-toggle');
    if (langBtn) langBtn.textContent = dict.langBtn;
    if (selectedHero && selectedHero.item) updateHero(selectedHero.item, selectedHero.matched);
  }

  const langBtn = document.getElementById('lang-toggle');
  if (langBtn) {
    langBtn.addEventListener('click', () => {
      curLang = curLang === 'zh-Hans' ? 'en' : 'zh-Hans';
      try { localStorage.setItem('gh.downloads.lang', curLang); } catch (_) {}
      applyLang();
    });
  }

  const themeBtn = document.getElementById('theme-toggle');
  if (themeBtn) {
    themeBtn.addEventListener('click', () => {
      const current = document.documentElement.getAttribute('data-theme');
      const prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
      const next = current === 'dark' ? 'light' : current === 'light' ? 'dark' : (prefersDark ? 'light' : 'dark');
      applyTheme(next);
    });
  }

  // Platform filter switcher tabs + update hero spotlight when switching platform
  document.querySelectorAll('[data-platform-filter]').forEach(btn => {
    btn.addEventListener('click', () => {
      const target = btn.getAttribute('data-platform-filter') || 'all';
      document.querySelectorAll('[data-platform-filter]').forEach(b => {
        b.setAttribute('aria-pressed', b === btn ? 'true' : 'false');
      });
      document.querySelectorAll('[data-platform-group]').forEach(sec => {
        const gp = sec.getAttribute('data-platform-group');
        sec.classList.toggle('hidden', target !== 'all' && gp !== target);
      });
      if (target === 'all') {
        selectedHero = pickRecommended(items);
      } else {
        const match = items.find(a => (a.platform || '').toLowerCase() === target);
        if (match) selectedHero = { item: match, matched: false };
      }
      if (selectedHero && selectedHero.item) updateHero(selectedHero.item, selectedHero.matched);
    });
  });

  // One-click SHA-256 copy with keyboard-accessible live-region feedback
  const live = document.getElementById('copy-live-region');
  document.addEventListener('click', (ev) => {
    const btn = ev.target && ev.target.closest ? ev.target.closest('[data-copy-sha]') : null;
    if (!btn) return;
    const sha = btn.getAttribute('data-copy-sha') || '';
    if (!sha) return;
    const announce = () => {
      btn.textContent = I18N[curLang].copied;
      btn.setAttribute('data-copied', 'true');
      if (live) {
        live.textContent = curLang === 'zh-Hans'
          ? '已复制 SHA-256 校验值: ' + sha.slice(0, 12) + '…'
          : 'Copied SHA-256 checksum: ' + sha.slice(0, 12) + '…';
      }
      setTimeout(() => {
        btn.textContent = I18N[curLang].copySha;
        btn.removeAttribute('data-copied');
      }, 1800);
    };
    announce();
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(sha).catch(() => {});
    } else {
      const ta = document.createElement('textarea');
      ta.value = sha;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); } catch (_) {}
      document.body.removeChild(ta);
    }
  });

  applyLang();
})();
</script>
</body>
</html>
`,
		pickLang(lang, "All downloads are served over your private Tailscale hub. Always verify SHA-256 checksums.", "所有安装包均由私有 Tailscale 中枢直接分发，安装前可核对 SHA-256 校验值。"),
		html.EscapeString(jsonAPIURL),
		pickLang(lang, "JSON catalog (?format=json)", "JSON 目录 (?format=json)"),
		safeJSON,
	)
	return b.String()
}

func writeHeroCard(b *strings.Builder, a DownloadArtifact, lang string) {
	sigClass := signingPillClass(a)
	sigLabel := artifactSigningLabel(a, lang)
	warnHidden := " hidden"
	if a.SmartScreenNoteEN != "" || a.SmartScreenNoteZH != "" {
		warnHidden = ""
	}
	fmt.Fprintf(b, `
  <section class="hero-card" data-testid="downloads-hero" aria-label="Featured download">
    <div class="hero-grid">
      <div>
        <div class="hero-kicker" data-hero="kicker" data-i18n="recommendedBadge">%s</div>
        <div class="hero-platform-row">
          <span class="platform-icon-lg" data-hero="icon" aria-hidden="true">%s</span>
          <div style="min-width:0">
            <h2 class="hero-title" data-hero="title">%s · v%s%s</h2>
            <div class="hero-filename" data-hero="filename">%s</div>
          </div>
        </div>
        <div class="meta-row">
          <span class="pill %s" data-hero="signing">%s</span>
          <span data-hero="meta">%s</span>
        </div>
      </div>
      <div class="cta-col">
        <a class="btn-primary" data-hero="download" data-testid="hero-download-btn" href=%q download=%q>
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg>
          <span>%s %s</span>
        </a>
        <a class="btn-secondary" data-hero="sha-link" data-testid="hero-sha-link" href=%q data-i18n="shaFile">%s</a>
      </div>
    </div>
    <div class="checksum-bar">
      <code class="checksum-code" data-hero="sha-code">sha256: %s</code>
      <div class="checksum-actions">
        <button type="button" class="btn-mini" data-testid="hero-copy-sha" data-copy-sha=%q data-i18n="copySha">%s</button>
      </div>
    </div>
    <div class="callout-warning%s" role="note" data-hero="windows-warning">
      <span class="callout-warning-icon" aria-hidden="true">
        <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M10.29 3.86 1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0Z"/><line x1="12" y1="9" x2="12" y2="13"/><line x1="12" y1="17" x2="12.01" y2="17"/></svg>
      </span>
      <div>
        <p class="callout-warning-title" data-i18n="winNoticeTitle">%s</p>
        <p class="callout-warning-body" data-hero="windows-warning-body">%s</p>
      </div>
    </div>
  </section>
`,
		pickLang(lang, "Recommended for this device", "推荐适配当前设备"),
		platformIconSVG(a.Platform, 26),
		html.EscapeString(platformDisplayName(a.Platform, lang)),
		html.EscapeString(a.Version),
		formatBuildSuffix(a.BuildNumber),
		html.EscapeString(a.Filename),
		sigClass,
		html.EscapeString(sigLabel),
		html.EscapeString(formatHeroMeta(a)),
		a.DownloadURL,
		a.Filename,
		pickLang(lang, "Download", "立即下载"),
		html.EscapeString(platformDisplayName(a.Platform, lang)),
		a.ChecksumURL,
		pickLang(lang, ".sha256 file", ".sha256 校验文件"),
		html.EscapeString(a.SHA256),
		a.SHA256,
		pickLang(lang, "Copy SHA-256", "复制 SHA-256"),
		warnHidden,
		pickLang(lang, "Windows SmartScreen & signing notice", "Windows 签名与 SmartScreen 提示"),
		html.EscapeString(pickLang(lang, a.SmartScreenNoteEN, firstNonEmptyStr(a.SmartScreenNoteZH, a.SmartScreenNoteEN))),
	)
}

func writeArtifactCard(b *strings.Builder, a DownloadArtifact, lang string) {
	sigClass := signingPillClass(a)
	sigEN := firstNonEmptyStr(a.SigningLabelEN, a.SigningLabel, "Signed")
	sigZH := firstNonEmptyStr(a.SigningLabelZH, sigEN)
	archDisplay := a.Arch
	if archDisplay == "" {
		archDisplay = "—"
	}
	fmt.Fprintf(b, `
    <article class="artifact-card" data-testid="artifact-card" data-platform=%q data-filename=%q>
      <div>
        <div class="artifact-card-head">
          <div style="min-width:0">
            <h4 class="artifact-title">%s v%s%s</h4>
            <div class="artifact-file">%s</div>
          </div>
          <span class="pill %s signing-label" data-lang-en=%q data-lang-zh=%q>%s</span>
        </div>
        <dl class="artifact-kv" style="margin-top:12px">
          <div><dt data-i18n="sizeLabel">%s</dt><dd>%s</dd></div>
          <div><dt data-i18n="updatedLabel">%s</dt><dd>%s</dd></div>
          <div><dt data-i18n="archLabel">%s</dt><dd>%s</dd></div>
          <div><dt data-i18n="channelLabel">%s</dt><dd>%s</dd></div>
        </dl>`,
		a.Platform,
		a.Filename,
		html.EscapeString(a.AppKey),
		html.EscapeString(a.Version),
		formatBuildSuffix(a.BuildNumber),
		html.EscapeString(a.Filename),
		sigClass,
		sigEN,
		sigZH,
		html.EscapeString(pickLang(lang, sigEN, sigZH)),
		pickLang(lang, "Size", "文件大小"),
		html.EscapeString(formatHumanBytes(a.SizeBytes)),
		pickLang(lang, "Updated", "更新日期"),
		html.EscapeString(formatDateUTC(a.PublishedAt)),
		pickLang(lang, "Architecture", "架构"),
		html.EscapeString(archDisplay),
		pickLang(lang, "Channel", "分发渠道"),
		html.EscapeString(firstNonEmptyStr(a.Channel, "direct")),
	)

	if a.SmartScreenNoteEN != "" || a.SmartScreenNoteZH != "" {
		fmt.Fprintf(b, `
        <div class="callout-warning smartscreen-note" role="note">
          <span class="callout-warning-icon" aria-hidden="true">
            <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M10.29 3.86 1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0Z"/><line x1="12" y1="9" x2="12" y2="13"/><line x1="12" y1="17" x2="12.01" y2="17"/></svg>
          </span>
          <div>
            <p class="callout-warning-title" data-lang-en=%q data-lang-zh=%q>%s</p>
            <p class="callout-warning-body" data-lang-en=%q data-lang-zh=%q>%s</p>
          </div>
        </div>`,
			sigEN,
			sigZH,
			html.EscapeString(pickLang(lang, sigEN, sigZH)),
			a.SmartScreenNoteEN,
			firstNonEmptyStr(a.SmartScreenNoteZH, a.SmartScreenNoteEN),
			html.EscapeString(pickLang(lang, a.SmartScreenNoteEN, firstNonEmptyStr(a.SmartScreenNoteZH, a.SmartScreenNoteEN))),
		)
	}

	fmt.Fprintf(b, `
        <div class="checksum-bar">
          <code class="checksum-code">sha256:%s</code>
          <div class="checksum-actions">
            <button type="button" class="btn-mini" data-copy-sha=%q data-i18n="copySha">%s</button>
          </div>
        </div>
      </div>
      <div class="artifact-actions">
        <a class="btn-primary" href=%q download=%q data-i18n="downloadNow">%s</a>
        <a class="btn-secondary" href=%q data-i18n="shaFile">%s</a>
      </div>
    </article>`,
		html.EscapeString(a.SHA256),
		a.SHA256,
		pickLang(lang, "Copy SHA-256", "复制 SHA-256"),
		a.DownloadURL,
		a.Filename,
		pickLang(lang, "Download", "立即下载"),
		a.ChecksumURL,
		pickLang(lang, ".sha256 file", ".sha256 校验文件"),
	)
}

func signingPillClass(a DownloadArtifact) string {
	switch a.WindowsProvider {
	case "none":
		return "pill--danger"
	case "self_signed_test":
		return "pill--warning"
	default:
		return "pill--success"
	}
}

func artifactSigningLabel(a DownloadArtifact, lang string) string {
	if lang == "zh-Hans" {
		return firstNonEmptyStr(a.SigningLabelZH, a.SigningLabelEN, a.SigningLabel, "已签名")
	}
	return firstNonEmptyStr(a.SigningLabelEN, a.SigningLabel, "Signed")
}

func platformDisplayName(p, lang string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "macos":
		return "macOS"
	case "windows":
		return "Windows"
	case "android":
		return "Android"
	case "ios":
		return "iOS / iPadOS"
	case "tvos":
		return "tvOS"
	default:
		return pickLang(lang, "Other downloads", "其他安装包")
	}
}

func platformIconSVG(p string, size int) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "macos":
		return fmt.Sprintf(`<svg width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="4" width="18" height="12" rx="2"/><line x1="2" y1="20" x2="22" y2="20"/></svg>`, size, size)
	case "windows":
		return fmt.Sprintf(`<svg width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="3" width="8" height="8" rx="1"/><rect x="13" y="3" width="8" height="8" rx="1"/><rect x="3" y="13" width="8" height="8" rx="1"/><rect x="13" y="13" width="8" height="8" rx="1"/></svg>`, size, size)
	case "android", "ios":
		return fmt.Sprintf(`<svg width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="6" y="2" width="12" height="20" rx="2"/><line x1="12" y1="18" x2="12.01" y2="18"/></svg>`, size, size)
	case "tvos":
		return fmt.Sprintf(`<svg width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="2" y="5" width="20" height="13" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/></svg>`, size, size)
	default:
		return fmt.Sprintf(`<svg width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/></svg>`, size, size)
	}
}

func formatBuildSuffix(build int64) string {
	if build <= 0 {
		return ""
	}
	return fmt.Sprintf(" (#%d)", build)
}

func formatHeroMeta(a DownloadArtifact) string {
	parts := []string{formatHumanBytes(a.SizeBytes), formatDateUTC(a.PublishedAt)}
	if a.Arch != "" {
		parts = append(parts, a.Arch)
	}
	if a.Channel != "" {
		parts = append(parts, a.Channel)
	}
	return strings.Join(parts, " · ")
}

func formatHumanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KiB", float64(n)/1024.0)
	}
	return fmt.Sprintf("%.2f MiB", float64(n)/(1024.0*1024.0))
}

func formatDateUTC(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02")
}

func pickLang(lang, en, zh string) string {
	if lang == "zh-Hans" {
		return zh
	}
	return en
}

func enrichArtifactsForDisplay(items []DownloadArtifact) []DownloadArtifact {
	out := make([]DownloadArtifact, len(items))
	for i, a := range items {
		plat := strings.ToLower(strings.TrimSpace(a.Platform))
		prov := strings.ToLower(strings.TrimSpace(a.WindowsProvider))
		if a.SigningLabelEN == "" && a.SigningLabel != "" {
			a.SigningLabelEN = a.SigningLabel
		}
		if plat == "windows" {
			switch prov {
			case "", "none":
				if strings.EqualFold(strings.TrimSpace(a.SigningLabelEN), "unsigned") || prov == "none" {
					if a.SigningLabelEN == "" {
						a.SigningLabelEN = "Unsigned"
					}
					if a.SigningLabelZH == "" {
						a.SigningLabelZH = "未签名"
					}
					if a.SmartScreenNoteEN == "" {
						a.SmartScreenNoteEN = "This Windows build is unsigned. Windows SmartScreen will show a warning on first run; verify the SHA-256 checksum before installing."
					}
					if a.SmartScreenNoteZH == "" {
						a.SmartScreenNoteZH = "此 Windows 安装包未签名，首次运行时 Windows SmartScreen 将弹出安全提示；安装前请务必核对 SHA-256 校验值。"
					}
				}
			case "self_signed_test":
				if a.SigningLabelEN == "" {
					a.SigningLabelEN = "Test-signed, internal only"
				}
				if a.SigningLabelZH == "" {
					a.SigningLabelZH = "测试签名 · 仅限内部使用"
				}
				if a.SmartScreenNoteEN == "" {
					a.SmartScreenNoteEN = "Test-signed for internal team use only. Install your team's internal test root certificate or expect a Windows SmartScreen prompt."
				}
				if a.SmartScreenNoteZH == "" {
					a.SmartScreenNoteZH = "此安装包仅使用内部测试证书签名。安装前请先信任团队内部测试根证书，否则 Windows SmartScreen 将提示未知发布者。"
				}
			}
		}
		if a.SigningLabelZH == "" {
			switch strings.ToLower(strings.TrimSpace(a.SigningLabelEN)) {
			case "notarized · developer id":
				a.SigningLabelZH = "已公证 · Developer ID"
			case "signed · internal apk":
				a.SigningLabelZH = "已签名 · 内部 APK"
			case "unsigned":
				a.SigningLabelZH = "未签名"
			case "test-signed, internal only":
				a.SigningLabelZH = "测试签名 · 仅限内部使用"
			case "signed":
				a.SigningLabelZH = "已签名"
			}
		}
		out[i] = a
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
