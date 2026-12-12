import { readable } from "svelte/store";

export const page = readable({
  params: {} as Record<string, string>,
  url: new URL("http://localhost/"),
});
