import { startupChunks } from './build/startupChunks'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'
import tailwindcss from '@tailwindcss/vite'
import path from 'node:path'
import { lucideImports } from './build/lucideImports'

export default defineConfig({
  plugins: [react(), tailwindcss(), lucideImports()],
  build: {
    rollupOptions: {
      output: { onlyExplicitManualChunks: true, manualChunks: startupChunks() },
    },
  },
  resolve: {
    alias: { '@': path.resolve(__dirname, './src') },
  },
  server: {
    port: 5173,
    proxy: { '/api': 'http://127.0.0.1:8080' },
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: './src/test/setup.ts',
  },
})
