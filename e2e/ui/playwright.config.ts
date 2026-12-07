import { defineConfig, devices } from '@playwright/test';

// The suite is a client of the running Compose stack (ADR 0054): no webServer, and nothing that keeps a page on disk,
// because the agent key is shown once on a page and an artifact of it would keep the key. A failed matcher writes the
// page's text to error-context.md, so preserveOutput 'never' deletes each test's output folder after the test.
export default defineConfig({
  preserveOutput: 'never',
  testDir: '.',
  testMatch: '*.spec.ts',
  reporter: 'list',
  fullyParallel: true,
  use: {
    baseURL: process.env.ALLOWANCE_UI_URL ?? 'http://127.0.0.1:8081',
    headless: process.env.PW_HEADED !== '1',
    trace: 'off',
    video: 'off',
    screenshot: 'off',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
});
