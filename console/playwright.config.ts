import { defineConfig, devices } from "@playwright/test";

const port = Number(process.env["MOCK_PORT"] ?? 4173);

export default defineConfig({
  testDir: "test/e2e",
  fullyParallel: false,
  workers: 1, // one mock server with shared state
  retries: 0,
  timeout: 60_000,
  reporter: [["list"]],
  outputDir: "test-results",
  use: {
    baseURL: `http://127.0.0.1:${port}`,
    trace: "off",
    screenshot: "only-on-failure",
  },
  projects: [{ name: "chromium", use: { ...devices["Desktop Chrome"] } }],
  webServer: {
    command: "node .test-build/e2e/mock-server.mjs",
    url: `http://127.0.0.1:${port}/config.json`,
    reuseExistingServer: false,
    stdout: "pipe",
    env: { MOCK_PORT: String(port) },
  },
});
