<script lang="ts">
  import { onMount } from "svelte";
  import { resolve } from "$app/paths";
  import { GetBillingStatusStore, GetPrepaidBalanceStore } from "$houdini";
  import { Button } from "$lib/components/ui/button";
  import { balanceNotice } from "$lib/components/PrepaidBalanceWidget.svelte";

  const balanceQuery = new GetPrepaidBalanceStore();
  const statusQuery = new GetBillingStatusStore();
  let needsCredit = $state(false);

  // A page about streams works without this notice, so a failed read shows none.
  onMount(async () => {
    try {
      const [balance, status] = await Promise.all([balanceQuery.fetch(), statusQuery.fetch()]);
      const prepaid = balance.data?.prepaidBalance;
      const billing = status.data?.billingStatus;
      if (!prepaid || !billing?.subscription) return;
      needsCredit =
        balanceNotice({
          admittedOnBalance: billing.subscription.billingModel !== "postpaid",
          suspended: billing.billingStatus === "suspended",
          availableBalanceCents: prepaid.availableBalanceCents,
          isLowBalance: prepaid.isLowBalance,
          paymentGrace: prepaid.paymentGrace,
        }) === "spent";
    } catch {
      needsCredit = false;
    }
  });
</script>

{#if needsCredit}
  <section
    class="flex flex-wrap items-center justify-between gap-3 border-b border-warning/40 bg-warning/10 px-4 sm:px-6 lg:px-8 py-3"
    aria-label="Prepaid credit"
  >
    <p class="text-sm">
      <span class="font-medium">Add credit before you go live.</span>
      Your account pays from prepaid credit and has none left, so new broadcasts are refused.
    </p>
    <Button href={resolve("/account/balance")} size="sm">Add credit</Button>
  </section>
{/if}
