import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { defineConfig } from 'vite'

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: { emptyOutDir: false, sourcemap: false },
  server: { proxy: { '/api': 'http://127.0.0.1:8700' } },
})
