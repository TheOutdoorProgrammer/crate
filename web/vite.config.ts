import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    rollupOptions: {
      output: {
        // Long-lived vendor chunk: app releases don't invalidate it.
        manualChunks(id: string) {
          if (/node_modules[\/](react|react-dom|react-router|react-router-dom|scheduler|@tanstack)[\/]/.test(id)) {
            return 'vendor';
          }
        },
      },
    },
  },
  server: {
    host: true,
    allowedHosts: true,
    proxy: {
      '/api': {
        target: 'http://localhost:6969',
        changeOrigin: true,
      },
    },
  },
})
