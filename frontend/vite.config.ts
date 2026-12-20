import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import path from 'path'

const controlPlaneTarget = process.env.CONTROL_PLANE_URL || 'http://localhost:8080'

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 3000,
    proxy: {
      '/v1': {
        target: controlPlaneTarget,
        changeOrigin: true,
      },
      '/ws': {
        target: controlPlaneTarget.replace(/^http/, 'ws'),
        ws: true,
      },
    },
  },
})
