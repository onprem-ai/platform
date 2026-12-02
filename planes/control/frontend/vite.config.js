import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import tailwindcss from '@tailwindcss/vite'
import { fileURLToPath, URL } from 'node:url'

// Use polling instead of inotify watchers (required in containers to avoid watcher limits)
const usePolling = !!process.env.VITE_USE_FILESYSTEM_POLLING

export default defineConfig({
  plugins: [
    vue({
      script: {
        defineModel: true,
        propsDestructure: true
      }
    }),
    tailwindcss(),
  ],
  build: {
    // Source maps ship with the build and are served beside it, so a crash report's
    // JavaScript stack (utils/crashReports.ts) names the source file and line in the
    // browser, for support and for the customer's own administrators alike.
    sourcemap: true,
  },
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  server: {
    host: '0.0.0.0',
    port: 5173,
    watch: usePolling ? {
      usePolling: true,
      interval: 200,
    } : undefined,
    // No proxy: in development the browser opens the edge proxy
    // (https://localhost:3443), which passes /api/, /mcp, /mcp/flat and /socket.io/ to the
    // control plane and everything else to this server, exactly as production's
    // edge does (planes/control/frontend/edge/nginx.conf). Hot module replacement
    // reaches the browser through the same edge, on the page's own origin: with no
    // `server.hmr.clientPort` or `protocol` set, Vite's client opens its websocket on
    // the port and scheme the page was loaded from. Never pin a port here: the edge's
    // control plane port is published under any number (CONTROL_PLANE_PORT) and a
    // gateway in front may serve it on yet another (443), so a pinned port breaks
    // hot reload for every address but one.
    // The edge passes the browser's Host through, an address Vite does not know;
    // the edge is the only way in, so every host it forwards is accepted.
    allowedHosts: true,
  },
})
