// Global setup for playwright.stack.config.ts: TCP forwarders inside the
// browser's container, so https://staff.localhost:8443 (Chromium resolves
// *.localhost to loopback) reaches Kong and https://localhost:8543 reaches
// Keycloak on the compose network. TLS passes through untouched: the browser
// talks to Kong and Keycloak themselves.
import { connect, createServer, type Server } from "node:net";

const routes: [number, string, number][] = [
  [8443, "kong", 8443],
  [8543, "keycloak", 8443],
];

export default async function setup(): Promise<() => Promise<void>> {
  const servers: Server[] = [];
  for (const [port, host, to] of routes) {
    const srv = createServer((down) => {
      const up = connect(to, host);
      down.pipe(up).pipe(down);
      const close = () => {
        down.destroy();
        up.destroy();
      };
      down.on("error", close);
      up.on("error", close);
    });
    await new Promise<void>((resolve, reject) => {
      srv.once("error", reject);
      srv.listen(port, "127.0.0.1", resolve);
    });
    servers.push(srv);
  }
  return async () => {
    await Promise.all(servers.map((s) => new Promise((r) => s.close(r))));
  };
}
