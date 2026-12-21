import assert from "node:assert/strict";
import { test } from "node:test";
import { ConfigError, parseConfig } from "../../src/config.ts";

const good = { issuer: "https://localhost:8543/realms/mizan-staff", clientId: "mizan-console", apiBaseUrl: "https://staff.localhost:8443/api/", idleTimeoutSeconds: 600 };

test("a valid config is accepted and trailing slashes trimmed", () => {
  assert.deepEqual(parseConfig(good), { ...good, apiBaseUrl: "https://staff.localhost:8443/api" });
});

test("http is allowed only on loopback", () => {
  assert.equal(parseConfig({ ...good, issuer: "http://127.0.0.1:4173/realms/mizan-staff" }).issuer, "http://127.0.0.1:4173/realms/mizan-staff");
  assert.throws(() => parseConfig({ ...good, issuer: "http://keycloak.example/realms/x" }), ConfigError);
});

test("bad values are refused", () => {
  for (const bad of [
    null,
    { ...good, clientId: "a b" },
    { ...good, idleTimeoutSeconds: 0 },
    { ...good, idleTimeoutSeconds: 3600 },
    { ...good, idleTimeoutSeconds: 1.5 },
    { ...good, apiBaseUrl: "javascript:alert(1)" },
    { ...good, apiBaseUrl: "https://user:pw@staff.localhost/api" },
    { ...good, issuer: "https://localhost:8543/realms/x?y=1" },
  ]) {
    assert.throws(() => parseConfig(bad), ConfigError, JSON.stringify(bad));
  }
});
