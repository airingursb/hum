import { describe, expect, it } from 'vitest';
import { formatVersion, isMoving, parentDir, parseVersion, principalName, splitRepoPath, treeHref } from './version';

describe('parseVersion', () => {
  it('parses line names with and without seq', () => {
    expect(parseVersion('main')).toEqual({ kind: 'line', line: 'main', seq: null });
    expect(parseVersion('main@1847')).toEqual({ kind: 'line', line: 'main', seq: 1847 });
    expect(parseVersion('legacy/hum@12')).toEqual({ kind: 'line', line: 'legacy/hum', seq: 12 });
  });
  it('parses drafts and git ids', () => {
    expect(parseVersion('draft/d_01JFR2K9Q8AB3CD4EF5GH6JK7M@r3')).toEqual({ kind: 'draft', draftId: 'd_01JFR2K9Q8AB3CD4EF5GH6JK7M', rev: 3 });
    expect(parseVersion('draft/d_01JFR2K9Q8AB3CD4EF5GH6JK7M')).toEqual({ kind: 'draft', draftId: 'd_01JFR2K9Q8AB3CD4EF5GH6JK7M', rev: null });
    expect(parseVersion('git:4b1d2c3')).toEqual({ kind: 'git', sha: '4b1d2c3' });
  });
  it('rejects names v0.1 does not have', () => {
    for (const v of ['main-green', 'tag/v1', 'main@', 'main@-1', 'legacy/@3', 'git:xyz', 'draft/d_short', '']) {
      expect(parseVersion(v)).toBeNull();
    }
  });
  it('round-trips through formatVersion', () => {
    for (const v of ['main', 'main@3', 'legacy/hum@9', 'draft/d_01JFR2K9Q8AB3CD4EF5GH6JK7M@r2', 'git:abcdef0']) {
      expect(formatVersion(parseVersion(v)!)).toBe(v);
    }
  });
  it('knows moving names', () => {
    expect(isMoving('main')).toBe(true);
    expect(isMoving('main@3')).toBe(false);
    expect(isMoving('draft/d_01JFR2K9Q8AB3CD4EF5GH6JK7M')).toBe(true);
  });
});

describe('paths', () => {
  it('builds tree routes', () => {
    expect(treeHref('/demo/docs/a b.md', 'main@3')).toBe('/tree/demo/docs/a%20b.md?v=main%403');
    expect(treeHref('/demo/')).toBe('/tree/demo/');
  });
  it('splits and walks up', () => {
    expect(splitRepoPath('/demo/docs/a.md')).toEqual({ repo: 'demo', rest: 'docs/a.md' });
    expect(parentDir('/demo/docs/a.md')).toBe('/demo/docs/');
    expect(parentDir('/demo/docs/')).toBe('/demo/');
    expect(parentDir('/demo/')).toBe('/');
  });
  it('shortens principals', () => {
    expect(principalName('user:alice')).toBe('alice');
    expect(principalName('app:indexer')).toBe('indexer');
  });
});
