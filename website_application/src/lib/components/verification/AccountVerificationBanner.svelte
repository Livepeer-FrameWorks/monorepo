<script lang="ts">
  import { resolve } from "$app/paths";
  import { ShieldAlert as ShieldIcon } from "lucide-svelte";
  import { VERIFICATION_COPY, VERIFY_PATH, accountHeld } from "$lib/verification";
  import type { AccountVerificationState } from "$lib/verification";

  // The banner cannot be dismissed: it stays until the account is verified.
  let { verification }: { verification: AccountVerificationState | null } = $props();
</script>

{#if accountHeld(verification)}
  <div
    role="status"
    data-testid="account-verification-banner"
    class="flex flex-col gap-3 sm:flex-row sm:items-center border-b border-warning/30 bg-warning/10 px-4 py-3"
  >
    <ShieldIcon class="h-5 w-5 shrink-0 text-warning" />
    <div class="flex-1 min-w-0">
      <p class="text-sm font-semibold text-foreground">{VERIFICATION_COPY.bannerTitle}</p>
      <p class="text-sm text-muted-foreground">{VERIFICATION_COPY.bannerBody}</p>
    </div>
    <a
      href={resolve(VERIFY_PATH)}
      class="inline-flex shrink-0 items-center justify-center bg-primary px-3 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90"
    >
      {VERIFICATION_COPY.bannerAction}
    </a>
  </div>
{/if}
