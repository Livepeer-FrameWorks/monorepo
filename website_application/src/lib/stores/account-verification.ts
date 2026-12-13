import { writable, type Readable } from "svelte/store";
import { GetAccountVerificationStore } from "$houdini";
import type { AccountVerificationState } from "$lib/verification";

// One shared copy of the account's trust level for the banner, the stream
// page and the verify page. Null while unknown.
const state = writable<AccountVerificationState | null>(null);
let inflight: Promise<AccountVerificationState | null> | null = null;

export const accountVerification: Readable<AccountVerificationState | null> = {
  subscribe: state.subscribe,
};

// loadAccountVerification fetches the trust level once; refresh forces a new
// read, as after returning from card verification.
export function loadAccountVerification(refresh = false): Promise<AccountVerificationState | null> {
  if (inflight && !refresh) return inflight;
  inflight = new GetAccountVerificationStore()
    .fetch({ policy: "NetworkOnly" })
    .then((result) => {
      const next = result.data?.accountVerification ?? null;
      if (next) state.set(next);
      return next;
    })
    .catch(() => null);
  return inflight;
}
