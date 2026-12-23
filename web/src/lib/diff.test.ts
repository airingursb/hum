import { describe, expect, it } from 'vitest';
import { parseUnifiedDiff } from './diff';

describe('parseUnifiedDiff', () => {
  it('numbers lines on both sides and counts changes', () => {
    const d = parseUnifiedDiff(
      '--- a/demo/README.md\n+++ b/demo/README.md\n@@ -1,4 +1,4 @@\n # demo\n \n-old line\n+new line\n tail\n',
    );
    expect(d.oldPath).toBe('/demo/README.md');
    expect(d.newPath).toBe('/demo/README.md');
    expect(d.added).toBe(1);
    expect(d.removed).toBe(1);
    expect(d.lines.map((l) => [l.kind, l.oldNo, l.newNo])).toEqual([
      ['hunk', null, null],
      ['context', 1, 1],
      ['context', 2, 2],
      ['del', 3, null],
      ['add', null, 3],
      ['context', 4, 4],
    ]);
  });
  it('handles added files, several hunks and the no-newline marker', () => {
    const d = parseUnifiedDiff('--- /dev/null\n+++ b/x/a.txt\n@@ -0,0 +1,2 @@\n+a\n+b\n\\ No newline at end of file\n@@ -10,1 +11,1 @@\n-c\n+d\n');
    expect(d.oldPath).toBeNull();
    expect(d.newPath).toBe('/x/a.txt');
    expect(d.added).toBe(3);
    expect(d.removed).toBe(1);
    const meta = d.lines.find((l) => l.kind === 'meta');
    expect(meta?.text).toBe('\\ No newline at end of file');
    const last = d.lines[d.lines.length - 1]!;
    expect([last.kind, last.newNo]).toEqual(['add', 11]);
  });
  it('treats hunk text that looks like a header as content', () => {
    const d = parseUnifiedDiff('--- a/f\n+++ b/f\n@@ -1 +1 @@\n---- x\n++++ y\n');
    expect(d.lines.map((l) => [l.kind, l.text])).toEqual([
      ['hunk', '@@ -1 +1 @@'],
      ['del', '--- x'],
      ['add', '+++ y'],
    ]);
  });
});
