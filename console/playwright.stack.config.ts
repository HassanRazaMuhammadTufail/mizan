// Playwright against the real stack (make console-e2e, console/test/stack/run.sh),
// not the mock server: the browser runs on the compose network, and
// test/stack/forward.ts makes 127.0.0.1:8443 Kong and 127.0.0.1:8543
// Keycloak inside the container, so the URLs are the laptop's.
import { defineConfig, devices } from "@playwright/test";

// Chromium accepts a certificate chain holding one of these keys (the local
// CA, Kong's and Keycloak's leaves) and no other untrusted certificate.
const spki = process.env["E2E_SPKI"] ?? "";

export default defineConfig({
  testDir: "test/stack",
  globalSetup: "./test/stack/forward.ts",
  fullyParallel: false,
  workers: 1, // one stack, one story
  retries: 0,
  timeout: 180_000,
  expect: { timeout: 15_000 },
  reporter: [["list"]],
  outputDir: "test-results/stack",
  use: {
    baseURL: "https://staff.localhost:8443",
    trace: "off",
    screenshot: "only-on-failure",
    launchOptions: { args: spki ? [`--ignore-certificate-errors-spki-list=${spki}`] : [] },
  },
  projects: [{ name: "chromium", use: { ...devices["Desktop Chrome"] } }],
});
