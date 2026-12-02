import { createServer, preview } from 'vite'

/**
 * Starts the local web server for an integration suite.
 * When SHARECODE_TEST_DIST=1 (set by scripts/predeploy.sh after `bun run build`),
 * serves the already-built `dist/` via Vite preview with the `/api` proxy —
 * avoiding per-suite unbundled Vite dev compilation and exercising the real bundle.
 * Standalone runs without SHARECODE_TEST_DIST fall back to the Vite dev server.
 */
export async function startTestWeb({ port, api, changeOrigin = true, cacheDir, optimizeDeps, define } = {}) {
  const proxy = { '/api': { target: api, ...(changeOrigin ? { changeOrigin: true } : {}), ws: true } }
  if (process.env.SHARECODE_TEST_DIST === '1') {
    return preview({
      preview: { host: '127.0.0.1', port, strictPort: true, proxy },
      logLevel: 'error',
    })
  }
  const server = await createServer({
    ...(cacheDir ? { cacheDir } : {}),
    ...(optimizeDeps ? { optimizeDeps } : {}),
    ...(define ? { define } : {}),
    server: { host: '127.0.0.1', port, strictPort: true, proxy },
    logLevel: 'error',
  })
  await server.listen()
  return server
}
