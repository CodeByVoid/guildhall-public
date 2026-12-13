import { get } from 'svelte/store';
import { describe, expect, it } from 'vitest';
import {
  LOCALES,
  createLocaleStore,
  formatClockTime,
  formatCountdown,
  normalizeLocale,
  tStore,
  translate
} from './index';

describe('l10n catalog wrapper (R22 en / zh-Hans)', () => {
  it('exposes strictly en and zh-Hans locales and maps legacy zh-CN to zh-Hans', () => {
    expect(LOCALES).toEqual(['en', 'zh-Hans']);
    expect(normalizeLocale('zh-CN')).toBe('zh-Hans');
    expect(normalizeLocale('zh_cn')).toBe('zh-Hans');
    expect(normalizeLocale('zh-Hans-CN')).toBe('zh-Hans');
    expect(normalizeLocale('zh')).toBe('zh-Hans');
    expect(normalizeLocale('en-US')).toBe('en');
    expect(normalizeLocale(undefined)).toBe('en');
  });

  it('translates keys in both en and zh-Hans with typed ICU params and no hardcoded window times', () => {
    expect(translate('en', 'common.appName')).toBe('Guild Hall');
    expect(translate('zh-Hans', 'common.appName')).toBe('百工坊');
    expect(translate('en', 'privacy.notice.ack')).toBe('I have read this');
    expect(translate('zh-Hans', 'privacy.notice.ack')).toBe('我已阅读');
    expect(translate('en', 'hub.status.window.chip', { end: '04:30' })).toContain('04:30');
    expect(translate('zh-Hans', 'hub.status.window.chip', { end: '04:30' })).toContain('04:30');
    expect(formatCountdown(90 * 60_000, 'en')).toContain('1');
    expect(formatCountdown(15 * 60_000, 'zh-Hans')).toContain('15');
    // 24-hour clock in zh-Hans
    expect(formatClockTime(Date.UTC(2026, 11, 13, 15, 30), 'zh-Hans', false, 'UTC')).toBe('15:30');
  });

  it('switches locale reactively and updates document.documentElement.lang', () => {
    const store = createLocaleStore('en');
    expect(get(store)).toBe('en');
    expect(document.documentElement.lang).toBe('en');

    store.set('zh-CN');
    expect(get(store)).toBe('zh-Hans');
    expect(document.documentElement.lang).toBe('zh-Hans');

    expect(store.toggle()).toBe('en');
    expect(get(tStore)('common.appName')).toBeTruthy();
  });
});
