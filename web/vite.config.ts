import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import path from 'node:path';

export default defineConfig(({ command }) => ({
  // Use the exact fnOS unified gateway prefix in production builds so assets ALWAYS
  // resolve to /app/opensync/assets/* even if the iframe loads /app/opensync
  // without a trailing slash. Our Go StripGatewayPrefix middleware serves /app/opensync/*
  // transparently both under fnOS gateway and on local --dev servers.
  base: command === 'serve' ? '/' : '/app/opensync/',
  plugins: [react()],
  build: {
    outDir: path.resolve(__dirname, '../internal/webui/dist'),
    emptyOutDir: true,
    sourcemap: false,
    assetsInlineLimit: 1024,
    chunkSizeWarningLimit: 750,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes('node_modules')) {
            return undefined;
          }
          const normalized = id.replace(/\\/g, '/');
          const parts = normalized.split('/node_modules/');
          const pkgPath = parts[parts.length - 1];
          if (pkgPath.startsWith('@douyinfe/semi-icons')) {
            return 'semi-icons';
          }
          // Keep Semi components in Rollup's normal import graph. Forcing every
          // @douyinfe module into one chunk pulls modal-only components into the
          // initial load and defeats React.lazy code splitting.
          if (pkgPath.startsWith('@tanstack/')) {
            return 'tanstack-query';
          }
          if (
            pkgPath.startsWith('react-markdown/') ||
            pkgPath.startsWith('remark-gfm/') ||
            pkgPath.startsWith('remark-') ||
            pkgPath.startsWith('micromark') ||
            pkgPath.startsWith('unified/') ||
            pkgPath.startsWith('mdast-')
          ) {
            return 'markdown';
          }
          if (
            pkgPath.startsWith('react/') ||
            pkgPath.startsWith('react-dom/') ||
            pkgPath.startsWith('scheduler/')
          ) {
            return 'react-vendor';
          }
          return undefined;
        },
      },
    },
  },
  server: {
    port: 5173,
    // The in-app decryption guide imports ../docs/RCLONE_CRYPT_DECRYPT.md.
    fs: { allow: [path.resolve(__dirname, '..')] },
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:8080',
        changeOrigin: true,
        ws: true,
      },
      '/healthz': {
        target: 'http://127.0.0.1:8080',
        changeOrigin: true,
      },
    },
  },
}));
