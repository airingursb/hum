// Content hashes as humd names them: `sha256:<64 lowercase hex>`.

export function toHex(bytes: ArrayBuffer | Uint8Array): string {
  const view = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let s = '';
  for (const b of view) s += b.toString(16).padStart(2, '0');
  return s;
}

export async function sha256Hex(data: Uint8Array): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', data as BufferSource);
  return toHex(digest);
}

/** UTF-8 bytes of a text plus its `sha256:` name and size, ready for uploads:check. */
export async function contentId(text: string): Promise<{ bytes: Uint8Array; sha256: string; size: number }> {
  const bytes = new TextEncoder().encode(text);
  return { bytes, sha256: `sha256:${await sha256Hex(bytes)}`, size: bytes.byteLength };
}

/** `sha256:9f2c3b…a3b` -> `9f2c3b1f…192a3b` for display. */
export function shortHash(h: string | null | undefined, n = 8): string {
  if (!h) return '';
  const hex = h.startsWith('sha256:') ? h.slice(7) : h;
  return hex.length <= n * 2 ? hex : `${hex.slice(0, n)}…${hex.slice(-4)}`;
}
