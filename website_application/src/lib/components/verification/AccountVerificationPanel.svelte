<script lang="ts">
  import { resolve } from "$app/paths";
  import { CreditCard, Wallet, CheckCircle2, AlertTriangle } from "lucide-svelte";
  import { VERIFICATION_COPY, refusalMessage } from "$lib/verification";
  import type { AccountVerificationState } from "$lib/verification";

  // The two ways to verify, side by side, with the account's current state.
  let {
    verification,
    starting = false,
    error = null,
    pending = false,
    onAddCard,
  }: {
    verification: AccountVerificationState | null;
    starting?: boolean;
    error?: string | null;
    pending?: boolean;
    onAddCard: () => void;
  } = $props();

  const refusal = $derived(
    verification && !verification.verified ? refusalMessage(verification.lastRefusal) : null
  );
</script>

<div class="space-y-6">
  {#if verification?.verified}
    <div
      role="status"
      data-testid="verification-success"
      class="flex items-start gap-3 border border-success/30 bg-success/10 p-4"
    >
      <CheckCircle2 class="h-5 w-5 shrink-0 text-success" />
      <p class="text-sm text-foreground">{VERIFICATION_COPY.success}</p>
    </div>
  {:else}
    {#if refusal}
      <div
        role="alert"
        data-testid="verification-refusal"
        class="flex items-start gap-3 border border-error/30 bg-error/10 p-4"
      >
        <AlertTriangle class="h-5 w-5 shrink-0 text-error" />
        <p class="text-sm text-foreground">{refusal}</p>
      </div>
    {/if}
    {#if error}
      <p role="alert" class="text-sm text-error">{error}</p>
    {/if}
    {#if pending}
      <p role="status" class="text-sm text-muted-foreground">
        Checking your card. This takes a few seconds.
      </p>
    {/if}
    <div class="grid grid-cols-1 gap-4 md:grid-cols-2">
      <div class="slab flex flex-col gap-3 p-5">
        <CreditCard class="h-6 w-6 text-primary" />
        <h2 class="text-base font-semibold">{VERIFICATION_COPY.cardOption}</h2>
        <p class="flex-1 text-sm text-muted-foreground">
          Save a card in a secure Stripe checkout. Nothing is charged.
        </p>
        <button
          type="button"
          class="inline-flex items-center justify-center bg-primary px-3 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-50"
          disabled={starting || verification?.onHold === true}
          onclick={onAddCard}
        >
          {starting ? "Opening checkout…" : VERIFICATION_COPY.cardOption}
        </button>
      </div>
      <div class="slab flex flex-col gap-3 p-5">
        <Wallet class="h-6 w-6 text-primary" />
        <h2 class="text-base font-semibold">{VERIFICATION_COPY.topupOption}</h2>
        <p class="flex-1 text-sm text-muted-foreground">
          Top up any amount by card or crypto. The balance pays for usage beyond the free tier.
        </p>
        <a
          href={resolve("/account/balance")}
          class="inline-flex items-center justify-center border border-border px-3 py-2 text-sm font-medium hover:bg-muted/40"
        >
          {VERIFICATION_COPY.topupOption}
        </a>
      </div>
    </div>
    <p class="text-sm text-muted-foreground">{VERIFICATION_COPY.terms}</p>
  {/if}
</div>
