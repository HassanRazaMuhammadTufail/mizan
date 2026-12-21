// Runtime configuration, served as /config.json next to the app
// (deploy/console/config.json). It holds no secrets: the console is a public
// OIDC client and the browser can read everything it is given.

export interface ConsoleConfig {
  /** Keycloak realm issuer, e.g. https://localhost:8543/realms/mizan-staff */
  issuer: string;
  /** Public OIDC client id in that realm. */
  clientId: string;
  /** Base URL of the staff API's gRPC-Web route, e.g. https://staff.localhost:8443/api */
  apiBaseUrl: string;
  /** Sign out after this many seconds without keyboard or pointer input. */
  idleTimeoutSeconds: number;
}

export class ConfigError extends Error {}

const MIN_IDLE = 5;
const MAX_IDLE = 900; // the realm's ssoSessionIdleTimeout

function httpsOrLoopback(value: unknown, field: string): string {
  if (typeof value !== "string" || value.length > 300) throw new ConfigError(`${field}: not a string`);
  let u: URL;
  try {
    u = new URL(value);
  } catch {
    throw new ConfigError(`${field}: not a URL`);
  }
  const loopback = u.hostname === "localhost" || u.hostname === "127.0.0.1" || u.hostname.endsWith(".localhost");
  if (u.protocol !== "https:" && !(u.protocol === "http:" && loopback)) {
    throw new ConfigError(`${field}: must be https (http only on loopback)`);
  }
  if (u.username || u.password || u.search || u.hash) throw new ConfigError(`${field}: no credentials, query or fragment`);
  return value.replace(/\/+$/, "");
}

/** parseConfig validates an untrusted JSON value. */
export function parseConfig(raw: unknown): ConsoleConfig {
  if (typeof raw !== "object" || raw === null) throw new ConfigError("config: not an object");
  const r = raw as Record<string, unknown>;
  const clientId = r["clientId"];
  if (typeof clientId !== "string" || !/^[A-Za-z0-9_.-]{1,64}$/.test(clientId)) {
    throw new ConfigError("clientId: invalid");
  }
  const idle = r["idleTimeoutSeconds"];
  if (typeof idle !== "number" || !Number.isInteger(idle) || idle < MIN_IDLE || idle > MAX_IDLE) {
    throw new ConfigError(`idleTimeoutSeconds: integer ${MIN_IDLE}..${MAX_IDLE}`);
  }
  return {
    issuer: httpsOrLoopback(r["issuer"], "issuer"),
    clientId,
    apiBaseUrl: httpsOrLoopback(r["apiBaseUrl"], "apiBaseUrl"),
    idleTimeoutSeconds: idle,
  };
}

export async function loadConfig(fetchFn: typeof fetch = fetch): Promise<ConsoleConfig> {
  const res = await fetchFn("/config.json", { cache: "no-store", credentials: "omit" });
  if (!res.ok) throw new ConfigError(`config: HTTP ${res.status}`);
  return parseConfig(await res.json());
}
