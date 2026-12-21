// Source rules the CSP and the design rely on, checked on the source itself.
import assert from "node:assert/strict";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { money, parseMoney } from "../../src/ui/format.ts";

// Tests run from the console directory (npm test).
const src = join(process.cwd(), "src");

function files(dir: string): string[] {
  return readdirSync(dir).flatMap((f) => {
    const p = join(dir, f);
    if (statSync(p).isDirectory()) return f === "gen" ? [] : files(p);
    return p.endsWith(".ts") ? [p] : [];
  });
}

const RULES: [RegExp, string][] = [
  [/\binnerHTML\b|\bouterHTML\b|insertAdjacentHTML|document\.write/, "HTML string sinks"],
  [/\blocalStorage\b/, "localStorage"],
  [/\bconsole\.(log|info|debug|warn|error|trace|dir)\b/, "console logging"],
  [/\beval\s*\(|new Function\s*\(/, "eval"],
  [/document\.cookie/, "cookies"],
  [/\.style\s*=|setAttribute\(\s*["']style["']/, "inline styles"],
  [/setAttribute\(\s*["']on/, "inline event handlers"],
];

test("src/ has no HTML sinks, web storage for tokens, console logging, eval or inline styles", () => {
  const found: string[] = [];
  for (const f of files(src)) {
    const text = readFileSync(f, "utf8").replace(/^\s*\/\/.*$/gm, "");
    for (const [re, what] of RULES) if (re.test(text)) found.push(`${f}: ${what}`);
  }
  assert.deepEqual(found, []);
});

test("sessionStorage holds only the pending login and the sign-out reason", () => {
  const uses = files(src).flatMap((f) => (readFileSync(f, "utf8").match(/sessionStorage\.\w+\([^)]*\)/g) ?? []));
  for (const u of uses) assert.match(u, /SIGNED_OUT_KEY|removeItem\(SIGNED_OUT_KEY\)|getItem\(SIGNED_OUT_KEY\)/);
});

test("money is exact", () => {
  assert.equal(money(123456789n, "AED"), "1,234,567.89 AED");
  assert.equal(money(-5n, "AED"), "-0.05 AED");
  assert.equal(money(1234n, "KWD"), "1.234 KWD");
  assert.equal(parseMoney("1,234.5", "AED"), 123450n);
  assert.equal(parseMoney("0.001", "AED"), null);
  assert.equal(parseMoney("-1", "AED"), null);
  assert.equal(parseMoney("9007199254740993", "AED"), null);
  assert.equal(parseMoney("90071992547409", "AED"), 9007199254740900n);
});
