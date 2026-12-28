import { fileURLToPath, URL } from 'node:url'
import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vitest/config'

// The frontend's test runner. Kept beside vite.config.js rather than merged into
// it: the build config carries the dev proxy and Tailwind, neither of which a test
// run needs, and vitest.config.ts takes precedence when both exist.
//
// The `vue()` options must stay identical to vite.config.js, or an SFC that uses
// props destructuring compiles differently under test than in the browser.
// `dedupe: ['vue']` guards the classic two-copies-of-Vue failure if a dependency
// ever hoists its own; with one copy installed it is a no-op.
export default defineConfig({
  plugins: [
    vue({
      script: {
        defineModel: true,
        propsDestructure: true,
      },
    }),
  ],
  resolve: {
    dedupe: ['vue'],
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  test: {
    // happy-dom rather than jsdom: it starts in ~90 ms and renders everything the
    // shadcn/reka-ui components in this repository need.
    environment: 'happy-dom',
    // Tests live next to the code they cover, so tsconfig type-checks them and
    // eslint lints them without a second include path.
    include: ['src/**/*.test.ts'],
    // Explicit imports from 'vitest' instead of injected globals: the eslint
    // config declares its globals by hand and does not list describe/it/expect.
    globals: false,
    // Nothing one test sets up reaches the next. Since vitest 4, restoreMocks only
    // puts back what vi.spyOn replaced; mockReset clears every vi.fn()'s calls and
    // returns it to the implementation it was created with (a vi.mock factory's),
    // and unstubGlobals undoes vi.stubGlobal (the window's confirm(), which the
    // test window does not have).
    restoreMocks: true,
    mockReset: true,
    unstubGlobals: true,
    // No test reaches the network: a real request fails the test that sent it.
    setupFiles: ['src/testing/noNetwork.ts'],
    coverage: {
      provider: 'v8',
      // lcov is for SonarCloud, with the paths from the repository's root.
      reporter: ['text', 'json-summary', ['lcovonly', { projectRoot: '../../..' }]],
      reportsDirectory: 'coverage',
      include: ['src/**/*.{ts,vue}'],
      exclude: [
        'src/**/*.test.ts',
        'src/main.ts',
        'src/testing/**',
        'src/vite-env.d.ts',
      ],
    },
  },
})
