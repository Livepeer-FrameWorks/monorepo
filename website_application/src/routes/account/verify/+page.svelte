<script lang="ts">
  import { onMount } from "svelte";
  import { page } from "$app/state";
  import { StartCardVerificationStore } from "$houdini";
  import AccountVerificationPanel from "$lib/components/verification/AccountVerificationPanel.svelte";
  import { VERIFICATION_COPY } from "$lib/verification";
  import { accountVerification, loadAccountVerification } from "$lib/stores/account-verification";

  const startCard = new StartCardVerificationStore();
  let starting = $state(false);
  let error = $state<string | null>(null);
  let pending = $state(false);

  // Stripe confirms the saved card by webhook, so a return from checkout may
  // arrive before the account is verified; it is read again for a short while.
  async function awaitCardResult() {
    pending = true;
    for (let attempt = 0; attempt < 10; attempt++) {
      const state = await loadAccountVerification(true);
      if (state?.verified || state?.lastRefusal) break;
      await new Promise((done) => setTimeout(done, 2000));
    }
    pending = false;
  }

  onMount(() => {
    if (page.url.searchParams.get("card") === "success") {
      void awaitCardResult();
    } else {
      void loadAccountVerification(true);
    }
  });

  async function addCard() {
    starting = true;
    error = null;
    try {
      const result = await startCard.mutate({});
      const url = result.data?.startCardVerification?.checkoutUrl;
      if (!url) throw new Error(result.errors?.[0]?.message ?? "Card verification is unavailable");
      window.location.assign(url);
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
      starting = false;
    }
  }
</script>

<svelte:head>
  <title>Verify your account - FrameWorks</title>
</svelte:head>

<div class="mx-auto w-full max-w-4xl space-y-6 p-6">
  <div>
    <h1 class="text-xl font-semibold">{VERIFICATION_COPY.bannerTitle}</h1>
    <p class="mt-1 text-sm text-muted-foreground">{VERIFICATION_COPY.bannerBody}</p>
  </div>
  <AccountVerificationPanel
    verification={$accountVerification}
    {starting}
    {error}
    {pending}
    onAddCard={addCard}
  />
</div>
