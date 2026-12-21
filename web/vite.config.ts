/// <reference types="vitest/config" />
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The build goes straight into the Go package that embeds it
// (internal/webui/dist). That directory keeps a tracked .keep, so it is not
// emptied here; scripts/clean-dist.mjs removes the previous build first.
const humd = process.env.HUM_DEV_SERVER ?? 'http://127.0.0.1:8080';

export default defineConfig({
  plugins: [react()],
  build: {
    outDir: '../internal/webui/dist',
    emptyOutDir: false,
    assetsDir: 'assets',
    sourcemap: false,
  },
  server: {
    proxy: {
      '/api': { target: humd, changeOrigin: false },
      '/healthz': { target: humd },
      '/readyz': { target: humd },
    },
  },
  test: {
    environment: 'node',
    include: ['src/**/*.test.ts'],
  },
});
