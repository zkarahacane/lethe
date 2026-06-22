/// <reference types="vitest/config" />
import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// D-07/D-10: Vue 3 + Vite + TS scaffold. The SPA is served same-origin from the
// gateway's :8081 management listener in production (no CORS anywhere). In dev,
// the proxy forwards /api -> http://localhost:8081 so local dev matches the
// production same-origin contract.
export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  // Embedded at the gateway root; deep links resolve via the Go SPA fallback.
  base: '/',
  build: {
    // Embedded by web/console/embed.go via //go:embed all:dist.
    outDir: 'dist',
    // Do NOT emptyOutDir: that wipes the committed dist/.gitkeep placeholder
    // (owned by plan 14-01 for the Go embed). Vite overwrites its own hashed
    // assets in place; stale hashed files are harmless and CI builds in a clean
    // tree. Keeping the placeholder lets `go build ./...` compile on a fresh
    // checkout without a prior frontend build.
    emptyOutDir: false,
    // D-09: raise the per-chunk warning ceiling. The REAL ship gate is the
    // <5 MB TOTAL dist (`make bundle-gate` / CI `du -sm dist`), not Vite's
    // default 500 KB per-chunk heuristic. Combined with the manualChunks vendor
    // split below, a clean `npm run build` emits NO "chunks are larger than"
    // warning while the framework code is isolated for long-term cache hits.
    chunkSizeWarningLimit: 1000,
    rollupOptions: {
      output: {
        // Split the framework runtime (vue + vue-router + pinia) into a single
        // long-lived `vendor` chunk, separate from app code. This keeps each
        // emitted chunk well under the warning ceiling and lets browsers cache
        // the framework independently of app changes. Vite 8 bundles with
        // Rolldown, which requires manualChunks as a FUNCTION (the Rollup object
        // form is rejected); match any module resolved from node_modules for
        // the framework packages into the `vendor` chunk.
        manualChunks(id: string): string | undefined {
          if (/node_modules\/(?:vue|vue-router|pinia|@vue)\//.test(id)) {
            return 'vendor'
          }
          return undefined
        },
      },
    },
  },
  server: {
    proxy: {
      '/api': {
        target: 'http://localhost:8081',
        changeOrigin: true,
      },
    },
  },
  test: {
    globals: true,
    environment: 'jsdom',
    include: ['src/**/*.spec.ts'],
  },
})
