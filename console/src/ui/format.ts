import { timestampDate, type Timestamp } from "@bufbuild/protobuf/wkt";
import type { Date as PbDate } from "../gen/google/type/date_pb.ts";

/** enumLabel turns e.g. "SCREENING_CASE_STATE_OPEN" style names into "open". */
export function enumLabel(names: Record<number, string>, v: number): string {
  const n = names[v];
  return n === undefined ? String(v) : n.toLowerCase().replace(/_/g, " ");
}

export function ts(t: Timestamp | undefined): string {
  if (!t) return "";
  return timestampDate(t).toISOString().replace("T", " ").replace(/\.\d+Z$/, "Z");
}

export function date(d: PbDate | undefined): string {
  if (!d || d.year === 0) return "";
  return `${String(d.year).padStart(4, "0")}-${String(d.month).padStart(2, "0")}-${String(d.day).padStart(2, "0")}`;
}

const MINOR_DIGITS: Record<string, number> = { AED: 2, USD: 2, EUR: 2, GBP: 2, SAR: 2, KWD: 3, BHD: 3, OMR: 3, JPY: 0 };

/** money formats minor units exactly (bigint arithmetic, no floats). */
export function money(minor: bigint, currency: string): string {
  const digits = MINOR_DIGITS[currency] ?? 2;
  const neg = minor < 0n;
  const abs = neg ? -minor : minor;
  const scale = 10n ** BigInt(digits);
  const whole = (abs / scale).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  const frac = digits > 0 ? "." + (abs % scale).toString().padStart(digits, "0") : "";
  return `${neg ? "-" : ""}${whole}${frac} ${currency}`;
}

/** parseMoney reads "1,234.50" as minor units; null if not a valid amount. */
export function parseMoney(text: string, currency: string): bigint | null {
  const digits = MINOR_DIGITS[currency] ?? 2;
  const t = text.trim().replace(/,/g, "");
  const m = /^(\d{1,15})(?:\.(\d+))?$/.exec(t);
  if (!m || !m[1]) return null;
  const frac = m[2] ?? "";
  if (frac.length > digits) return null;
  return BigInt(m[1]) * 10n ** BigInt(digits) + BigInt(frac.padEnd(digits, "0") || "0");
}

export const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
export const REASON_RE = /^[a-z][a-z0-9_]{0,63}$/;
