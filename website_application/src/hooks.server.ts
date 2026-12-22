import type { Handle } from "@sveltejs/kit";

// Session cookies are only sent to the Bridge host, so pages render signed out
// here and the browser loads account data.
export const handle: Handle = async ({ event, resolve }) => {
  const response = await resolve(event);
  // The app domain owns no search surface (marketing/docs do); keep every page
  // crawlable-but-noindexed so already-indexed URLs get dropped by Google.
  response.headers.set("X-Robots-Tag", "noindex, nofollow");
  return response;
};
