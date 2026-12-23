/** Throws unless this build serves the path of the Chartroom's public address. */
export function assertBasePath(appUrl: string, base: string): void {
  // A dev server may run without a public address.
  if (!appUrl) return;
  const path = new URL(appUrl).pathname.replace(/\/+$/, "");
  if (path !== base) {
    throw new Error(
      `WEBAPP_PUBLIC_URL ${appUrl} has the path "${path}", but this image was built for "${base}" (build argument VITE_APP_URL)`
    );
  }
}
