// Compiles the unit tests and the browser test's mock server from
// TypeScript to .test-build/ with esbuild, so they run on any Node version
// without type-stripping flags (generated protobuf code uses enums, which
// Node's own type stripping does not support).
import { build } from "esbuild";
import { readdirSync, rmSync } from "node:fs";
import { join } from "node:path";

const out = ".test-build";
rmSync(out, { recursive: true, force: true });
const unit = readdirSync("test/unit").filter((f) => f.endsWith(".test.ts")).map((f) => join("test/unit", f));
await build({
  entryPoints: [...unit, "test/e2e/mock-server.ts"],
  outdir: out,
  outbase: "test",
  outExtension: { ".js": ".mjs" },
  bundle: true,
  packages: "external",
  platform: "node",
  format: "esm",
  target: "node22",
  sourcemap: "inline",
  logLevel: "warning",
});
