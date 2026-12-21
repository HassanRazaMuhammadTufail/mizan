// Saves bytes the staff API returned as a file. The data goes into a Blob
// and a blob: URL (a random id, never the content or any id in the
// address), which is revoked once the browser has taken it. Nothing is
// fetched from a URL carrying data, so nothing personal reaches a server
// log or the history.

export function saveFile(name: string, data: Uint8Array, type: string): void {
  const url = URL.createObjectURL(new Blob([new Uint8Array(data)], { type }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.rel = "noopener";
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
}
