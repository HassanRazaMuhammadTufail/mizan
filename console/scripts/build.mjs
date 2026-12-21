// Builds dist/: one ES module bundle, the page and the stylesheet. No CDN,
// no inline script or style, no eval (the CSP forbids all three).
import { build } from "esbuild";
import { copyFile, mkdir, rm, readFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const here = dirname(dirname(fileURLToPath(import.meta.url)));
const dist = join(here, "dist");
await rm(dist, { recursive: true, force: true });
await mkdir(dist, { recursive: true });

const result = await build({
  entryPoints: [join(here, "src/main.ts")],
  outfile: join(dist, "app.js"),
  bundle: true,
  format: "esm",
  platform: "browser",
  target: ["es2022", "chrome120", "firefox121", "safari17"],
  minify: true,
  sourcemap: false,
  legalComments: "eof",
  metafile: true,
  logLevel: "warning",
  define: { "process.env.NODE_ENV": '"production"' },
});
await copyFile(join(here, "static/index.html"), join(dist, "index.html"));
await copyFile(join(here, "static/app.css"), join(dist, "app.css"));

// Refuse a bundle that contains a sink the CSP would block anyway.
const js = await readFile(join(dist, "app.js"), "utf8");
for (const bad of ["innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"]) {
  if (js.includes(bad)) {
    console.error(`build: bundle contains ${bad}`);
    process.exit(1);
  }
}
const bytes = Object.values(result.metafile.outputs).reduce((n, o) => n + o.bytes, 0);
console.log(`build: dist/app.js ${bytes} bytes, dist/index.html, dist/app.css`);
