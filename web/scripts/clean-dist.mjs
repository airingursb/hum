// Removes the previous build from internal/webui/dist but keeps the tracked
// .keep file, so `go build` always sees the directory the embed needs.
import { readdirSync, rmSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const dist = join(dirname(fileURLToPath(import.meta.url)), '..', '..', 'internal', 'webui', 'dist');
for (const name of readdirSync(dist)) {
  if (name === '.keep') continue;
  rmSync(join(dist, name), { recursive: true, force: true });
}
