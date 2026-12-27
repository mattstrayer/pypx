import { defineVitestConfig } from '@nuxt/test-utils/config'

export default defineVitestConfig({
  test: {
    environment: 'nuxt',
    coverage: {
      provider: 'v8',
      // Counting untested files too is the point: pages and server routes with no
      // test show as 0% instead of dropping out of the total.
      include: ['app/**/*.{ts,vue}', 'server/**/*.ts'],
      exclude: ['app/**/__tests__/**', 'app/types/**'],
      reporter: ['text-summary', 'json-summary'],
    },
  },
})
