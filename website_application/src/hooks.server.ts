import type { Handle, ServerInit } from "@sveltejs/kit";
import { base } from "$app/paths";
import { publicConfig } from "$lib/public-config";
import { assertBasePath } from "$lib/base-path";

// The base path is compiled into every asset URL, so an address with another
// path would load a page without its scripts. Failing here stops the start.
export const init: ServerInit = () => assertBasePath(publicConfig.appUrl, base);

// Session cookies are only sent to the Bridge host, so pages render signed out
// here and the browser loads account data.
export const handle: Handle = async ({ event, resolve }) => {
  const response = await resolve(event);
  // The app domain owns no search surface (marketing/docs do); keep every page
  // crawlable-but-noindexed so already-indexed URLs get dropped by Google.
  response.headers.set("X-Robots-Tag", "noindex, nofollow");
  return response;
};
