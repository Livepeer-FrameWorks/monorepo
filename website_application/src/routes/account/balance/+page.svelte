<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import AutomaticTopup from "$lib/components/AutomaticTopup.svelte";
  import BillingDetailsForm, {
    type BillingDetailsState,
  } from "$lib/components/billing/BillingDetailsForm.svelte";
  import { resolve } from "$app/paths";
  import { getIconComponent } from "$lib/iconUtils";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { toast } from "$lib/stores/toast.js";
  import { getDocsSiteUrl } from "$lib/config";
  import {
    formatCents,
    formatCurrency,
    formatEcbRate,
    type CurrencyConversionFields,
  } from "$lib/utils/formatters";
  import { topupCurrency } from "$lib/utils/presentment-currency";
  import {
    BALANCE_NOTICES,
    BALANCE_RULES,
    balanceNotice,
  } from "$lib/components/PrepaidBalanceWidget.svelte";
  import {
    GetPrepaidBalanceStore,
    GetBalanceTransactionsStore,
    GetBillingStatusStore,
    GetBillingDetailsStore,
    CreateCardTopupStore,
    CreateCryptoTopupStore,
    GetCryptoTopupStatusStore,
  } from "$houdini";

  // Icons
  const WalletIcon = getIconComponent("Wallet");
  const CreditCardIcon = getIconComponent("CreditCard");
  const CoinsIcon = getIconComponent("Coins");
  const HistoryIcon = getIconComponent("History");
  const RefreshIcon = getIconComponent("RefreshCw");
  const AlertIcon = getIconComponent("AlertTriangle");
  const CheckIcon = getIconComponent("Check");
  const CopyIcon = getIconComponent("Copy");

  // Stores
  const balanceQuery = new GetPrepaidBalanceStore();
  const transactionsQuery = new GetBalanceTransactionsStore();
  const billingStatusQuery = new GetBillingStatusStore();
  const billingDetailsQuery = new GetBillingDetailsStore();
  const cardTopupMutation = new CreateCardTopupStore();
  const cryptoTopupMutation = new CreateCryptoTopupStore();
  const cryptoStatusMutation = new GetCryptoTopupStatusStore();
  const docsSiteUrl = getDocsSiteUrl().replace(/\/$/, "");

  // The prepaid balance and its transactions are EUR. Top-ups are charged in
  // the tenant's presentment currency, which follows the billing country, and
  // credit EUR at the ECB rate locked when the checkout or quote is created.
  const LEDGER_CURRENCY = "EUR";

  // State
  let loading = $state(true);
  // Null until billing details report the tenant's currency; the top-up form needs it.
  let presentmentCurrency = $state<string | null>(null);
  let balance = $state<{
    paymentGrace?: import("$lib/components/PrepaidBalanceWidget.svelte").PaymentGraceInfo | null;
    balanceCents: number;
    reservedBalanceCents: number;
    availableBalanceCents: number;
    currency: string;
    isLowBalance: boolean;
  } | null>(null);
  let transactions = $state<
    Array<{
      id: string;
      amountCents: number;
      balanceAfterCents: number;
      transactionType: string;
      description: string | null;
      createdAt: string;
    }>
  >([]);
  let totalTransactions = $state(0);
  let ledgerEmpty = $state(false);
  // A prepaid account is admitted on its balance; a postpaid account's balance
  // is credit its next invoice takes, so the spent-balance rule does not apply.
  let admittedOnBalance = $state(true);
  let suspended = $state(false);
  let noticeNow = $state(Date.now());
  $effect(() => {
    const timer = setInterval(() => {
      noticeNow = Date.now();
    }, 1000);
    return () => clearInterval(timer);
  });
  const notice = $derived(
    balance
      ? balanceNotice({
          admittedOnBalance,
          suspended,
          availableBalanceCents: balance.availableBalanceCents,
          isLowBalance: balance.isLowBalance,
          ledgerEmpty,
          paymentGrace: balance.paymentGrace,
          now: noticeNow,
        })
      : null
  );

  // Top-up form state. LPT is hidden until a non-Chainlink price source ships.
  let topupAmount = $state(10);
  let topupMethod = $state<"card" | "crypto">("card");
  let cardProvider = $state<"STRIPE" | "MOLLIE">("STRIPE");
  let availableCardProviders = $state<Array<"STRIPE" | "MOLLIE">>([]);
  let cryptoAsset = $state<"ETH" | "USDC">("USDC");
  let topupLoading = $state(false);
  let topupGuidance = $state<string | null>(null);
  let topupNeedsBillingDetails = $state(false);
  let billingProfileIncomplete = $state(false);
  // Card payments always need complete details; a crypto payment only when it was refused for them.
  const showBillingForm = $derived(
    topupNeedsBillingDetails ||
      (topupMethod === "card" && billingProfileIncomplete && availableCardProviders.length > 0)
  );
  let minimumTopupAmount = $derived(topupMethod === "card" ? 5 : 0.01);

  // Crypto deposit state — populated post-quote.
  let cryptoDeposit = $state<{
    topupId: string;
    requestedNetMinor: number;
    requestedCurrency: string;
    depositAddress: string;
    asset: string;
    expiresAt: string;
    expectedAmountToken: string;
    quotedPriceUsd: string;
    quoteSource: string;
    network: string;
    conversion: CurrencyConversionFields | null;
  } | null>(null);

  // Keep the accepted net request beside the provider's gross charge.
  let cardCheckout = $state<{
    checkoutUrl: string;
    requestedNetMinor: number;
    requestedCurrency: string;
    amountCents: number;
    currency: string;
    conversion: CurrencyConversionFields | null;
  } | null>(null);

  // Polling status — set from GetCryptoTopupStatus on a 15s interval.
  let cryptoStatus = $state<{
    status: string;
    txHash: string | null;
    confirmations: number;
    creditedAmountCents: number | null;
    creditedAmountCurrency: string | null;
    conversion: CurrencyConversionFields | null;
  } | null>(null);

  let pollTimer: ReturnType<typeof setInterval> | null = null;
  const POLL_INTERVAL_MS = 15_000;

  onMount(() => {
    loadData();
  });

  onDestroy(() => {
    stopPolling();
  });

  function stopPolling() {
    if (pollTimer) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  async function pollOnce(topupId: string) {
    try {
      const result = await cryptoStatusMutation.mutate({ topupId });
      const data = result.data?.cryptoTopupStatus;
      if (!data) return;
      cryptoStatus = {
        status: data.status,
        txHash: data.txHash ?? null,
        confirmations: data.confirmations,
        creditedAmountCents: data.creditedAmountCents ?? null,
        creditedAmountCurrency: data.creditedAmountCurrency ?? null,
        conversion: data.conversion ?? null,
      };
      if (data.status === "completed") {
        stopPolling();
        toast.success("Top-up credited!");
        await loadData();
      } else if (data.status === "expired") {
        stopPolling();
      }
    } catch {
      // Silent — next tick will try again. Don't spam the user with toasts.
    }
  }

  function startPolling(topupId: string) {
    stopPolling();
    pollOnce(topupId);
    pollTimer = setInterval(() => pollOnce(topupId), POLL_INTERVAL_MS);
  }

  async function loadData() {
    loading = true;
    try {
      const [balanceResult, txResult, billingResult, detailsResult] = await Promise.all([
        balanceQuery.fetch({ policy: "NetworkOnly" }),
        transactionsQuery.fetch({ policy: "NetworkOnly", variables: { page: { first: 10 } } }),
        billingStatusQuery.fetch({ policy: "NetworkOnly" }),
        billingDetailsQuery.fetch({ policy: "NetworkOnly" }).catch(() => null),
      ]);

      if (balanceResult.data?.prepaidBalance) {
        balance = {
          balanceCents: balanceResult.data.prepaidBalance.balanceCents,
          reservedBalanceCents: balanceResult.data.prepaidBalance.reservedBalanceCents,
          availableBalanceCents: balanceResult.data.prepaidBalance.availableBalanceCents,
          currency: balanceResult.data.prepaidBalance.currency,
          isLowBalance: balanceResult.data.prepaidBalance.isLowBalance,
          paymentGrace: balanceResult.data.prepaidBalance.paymentGrace,
        };
      }

      if (txResult.data?.balanceTransactionsConnection) {
        transactions = txResult.data.balanceTransactionsConnection.nodes.map((n) => ({
          id: n.id,
          amountCents: n.amountCents,
          balanceAfterCents: n.balanceAfterCents,
          transactionType: n.transactionType,
          description: n.description,
          createdAt: n.createdAt,
        }));
        totalTransactions = txResult.data.balanceTransactionsConnection.totalCount;
        ledgerEmpty = totalTransactions === 0;
      }

      admittedOnBalance =
        billingResult.data?.billingStatus?.subscription?.billingModel !== "postpaid";
      suspended = billingResult.data?.billingStatus?.billingStatus === "suspended";
      presentmentCurrency = topupCurrency(detailsResult?.data?.billingDetails);
      billingProfileIncomplete = detailsResult?.data?.billingDetails?.isComplete === false;
      const configuredProviders = billingResult.data?.billingStatus?.setupProviders ?? [];
      availableCardProviders = configuredProviders
        .map((provider) => provider.toUpperCase())
        .filter(
          (provider): provider is "STRIPE" | "MOLLIE" =>
            provider === "STRIPE" || provider === "MOLLIE"
        );
      if (!availableCardProviders.includes(cardProvider) && availableCardProviders[0]) {
        cardProvider = availableCardProviders[0];
      }
    } catch {
      toast.error("Failed to load balance data");
    } finally {
      loading = false;
    }
  }

  // Continues with the payment the details were needed for. A new billing country can change the
  // currency of the amount shown, which the customer then confirms first.
  async function continueAfterBillingDetails(details: BillingDetailsState) {
    billingProfileIncomplete = !details.isComplete;
    topupNeedsBillingDetails = false;
    topupGuidance = null;
    const currency = topupCurrency(details);
    if (currency !== presentmentCurrency) {
      presentmentCurrency = currency;
      topupGuidance = `Billing details saved. Your billing country is charged in ${currency}, so check the amount before you pay.`;
      return;
    }
    toast.success("Billing details saved");
    await (topupMethod === "card" ? handleCardTopup() : handleCryptoTopup());
  }

  async function handleCardTopup() {
    if (!presentmentCurrency) return;
    if (!availableCardProviders.includes(cardProvider)) {
      toast.error("No fiat payment provider is currently configured");
      return;
    }
    if (topupAmount < 5) {
      toast.error(`Fiat top-ups have a ${formatCurrency(5, presentmentCurrency)} minimum`);
      return;
    }

    const requestedNetMinor = Math.round(topupAmount * 100);
    const requestedCurrency = presentmentCurrency;
    topupLoading = true;
    topupGuidance = null;
    topupNeedsBillingDetails = false;
    cardCheckout = null;
    try {
      const result = await cardTopupMutation.mutate({
        input: {
          amountCents: requestedNetMinor,
          provider: cardProvider,
          successUrl: `${window.location.origin}${resolve("/account/balance")}?success=true`,
          cancelUrl: `${window.location.origin}${resolve("/account/balance")}?cancelled=true`,
        },
      });

      if (result.errors?.length) {
        topupNeedsBillingDetails = paymentErrorNeedsBillingDetails(result.errors[0]);
        throw new Error(paymentErrorMessage(result.errors[0], "Failed to create checkout session"));
      }

      const checkout = result.data?.createCardTopup;
      if (checkout?.checkoutUrl) {
        cardCheckout = {
          checkoutUrl: checkout.checkoutUrl,
          requestedNetMinor,
          requestedCurrency,
          amountCents: checkout.amountCents,
          currency: checkout.currency,
          conversion: checkout.conversion ?? null,
        };
      }
    } catch (error) {
      const message = error instanceof Error ? error.message : "Failed to create checkout session";
      topupGuidance = message;
      toast.error(message);
    } finally {
      topupLoading = false;
    }
  }

  async function handleCryptoTopup() {
    if (!presentmentCurrency) return;
    if (topupAmount < 0.01) {
      toast.error(`Crypto top-ups have a ${formatCurrency(0.01, presentmentCurrency)} minimum`);
      return;
    }

    const requestedNetMinor = Math.round(topupAmount * 100);
    const requestedCurrency = presentmentCurrency;
    topupLoading = true;
    topupGuidance = null;
    topupNeedsBillingDetails = false;
    cardCheckout = null;
    try {
      const result = await cryptoTopupMutation.mutate({
        input: {
          amountCents: requestedNetMinor,
          asset: cryptoAsset,
        },
      });

      if (result.errors?.length) {
        topupNeedsBillingDetails = paymentErrorNeedsBillingDetails(result.errors[0]);
        throw new Error(paymentErrorMessage(result.errors[0], "Failed to create deposit address"));
      }

      if (result.data?.createCryptoTopup) {
        const r = result.data.createCryptoTopup;
        cryptoDeposit = {
          topupId: r.topupId,
          requestedNetMinor,
          requestedCurrency,
          depositAddress: r.depositAddress,
          asset: r.assetSymbol,
          expiresAt: r.expiresAt,
          expectedAmountToken: r.expectedAmountToken,
          quotedPriceUsd: r.quotedPriceUsd,
          quoteSource: r.quoteSource,
          network: r.network,
          conversion: r.conversion ?? null,
        };
        cryptoStatus = null;
        startPolling(r.topupId);
        toast.success("Deposit address created");
      }
    } catch (error) {
      const message = error instanceof Error ? error.message : "Failed to create deposit address";
      topupGuidance = message;
      toast.error(message);
    } finally {
      topupLoading = false;
    }
  }

  function copyAddress() {
    if (cryptoDeposit?.depositAddress) {
      navigator.clipboard.writeText(cryptoDeposit.depositAddress);
      toast.success("Address copied to clipboard");
    }
  }

  function conversionRate(conversion: CurrencyConversionFields): string | null {
    return formatEcbRate(
      conversion.originalCurrency,
      conversion.unitsPerEur,
      conversion.referenceDate
    );
  }

  function formatDate(dateStr: string): string {
    return new Date(dateStr).toLocaleDateString("en-US", {
      month: "short",
      day: "numeric",
      year: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  }

  function getTransactionIcon(type: string) {
    switch (type) {
      case "topup":
        return CheckIcon;
      case "usage":
        return HistoryIcon;
      default:
        return CoinsIcon;
    }
  }

  function isPositiveAmount(cents: number): boolean {
    return cents >= 1;
  }

  function paymentErrorMessage(error: unknown, fallback: string): string {
    if (!error || typeof error !== "object") return fallback;
    const candidate = error as {
      message?: unknown;
      extensions?: { code?: unknown; required_fields?: unknown };
    };
    const fields = Array.isArray(candidate.extensions?.required_fields)
      ? candidate.extensions.required_fields.filter(
          (field): field is string => typeof field === "string" && field.length > 0
        )
      : [];
    if (candidate.extensions?.code === "BILLING_PROFILE_REQUIRED") {
      const labels: Record<string, string> = {
        customer_type: "personal or business billing",
        name: "customer name",
        billing_name: "customer name",
        email: "billing email",
        billing_email: "billing email",
        street: "street address",
        city: "city",
        postal_code: "postal code",
        country: "billing country",
        "billing_address.street": "street address",
        "billing_address.city": "city",
        "billing_address.postal_code": "postal code",
        "billing_address.country": "billing country",
      };
      const required = [...new Set(fields.map((field) => labels[field] || "billing details"))];
      const suffix = required.length > 0 ? ` Required: ${required.join(", ")}.` : "";
      return `Complete your billing profile before paying.${suffix}`;
    }
    return typeof candidate.message === "string" && candidate.message.length > 0
      ? candidate.message
      : fallback;
  }

  function paymentErrorNeedsBillingDetails(error: unknown): boolean {
    if (!error || typeof error !== "object") return false;
    const code = (error as { extensions?: { code?: unknown } }).extensions?.code;
    return (
      typeof code === "string" &&
      [
        "BILLING_PROFILE_REQUIRED",
        "CUSTOMER_TYPE_REQUIRED",
        "BILLING_COUNTRY_REQUIRED",
        "CONSUMER_VAT_CLAIM",
        "VAT_NUMBER_REQUIRED",
        "VAT_NUMBER_INVALID",
        "CONSUMER_LOCATION_CONFLICT",
        "CONSUMER_LOCATION_EVIDENCE_REQUIRED",
      ].includes(code)
    );
  }
</script>

<svelte:head>
  <title>Balance - FrameWorks</title>
</svelte:head>

<div class="h-full flex flex-col">
  <!-- Fixed Page Header -->
  <div class="px-4 sm:px-6 lg:px-8 py-4 border-b border-[hsl(var(--tn-fg-gutter)/0.3)] shrink-0">
    <div class="flex justify-between items-center">
      <div class="flex items-center gap-3">
        <WalletIcon class="w-5 h-5 text-primary" />
        <div>
          <h1 class="text-xl font-bold text-foreground">Prepaid Balance</h1>
          <p class="text-sm text-muted-foreground">Manage your prepaid balance and top-ups</p>
        </div>
      </div>
      <Button variant="ghost" onclick={loadData} disabled={loading}>
        <RefreshIcon class="w-4 h-4 {loading ? 'animate-spin' : ''}" />
      </Button>
    </div>
  </div>

  <!-- Scrollable Content -->
  <div class="flex-1 overflow-y-auto">
    {#if loading}
      <div class="flex items-center justify-center min-h-64">
        <div class="loading-spinner w-8 h-8"></div>
      </div>
    {:else}
      <div class="dashboard-grid">
        <!-- Current Balance Card -->
        <div class="slab">
          <div class="slab-header">
            <div class="flex items-center gap-2">
              <WalletIcon class="w-4 h-4 text-primary" />
              <h3>Current Balance</h3>
            </div>
          </div>
          <div class="slab-body--padded">
            {#if balance}
              <div
                class="text-4xl font-bold tabular-nums"
                class:text-destructive={admittedOnBalance &&
                  balance.availableBalanceCents <= 0 &&
                  notice !== "unfunded"}
              >
                {formatCents(balance.availableBalanceCents, balance.currency)}
              </div>
              <p class="text-xs text-muted-foreground mt-2">
                {formatCents(balance.balanceCents, balance.currency)} settled ·
                {formatCents(balance.reservedBalanceCents, balance.currency)} reserved in active usage
              </p>
              {#if !admittedOnBalance}
                <p class="text-sm text-muted-foreground mt-3">
                  Your account is billed monthly. This balance is credit that your next invoice
                  takes.
                </p>
              {:else if notice === "suspended" || notice === "spent"}
                <div class="flex items-start gap-2 mt-3 text-destructive">
                  <AlertIcon class="w-4 h-4 shrink-0 mt-0.5" />
                  <span class="text-sm">{BALANCE_NOTICES[notice]}</span>
                </div>
              {:else if notice === "grace"}
                <p class="text-warning" role="status">
                  {BALANCE_NOTICES.grace} Until {new Date(
                    balance!.paymentGrace!.endsAt!
                  ).toLocaleString()} or {formatCents(
                    balance!.paymentGrace!.remainingCreditCents,
                    LEDGER_CURRENCY
                  )} more usage, whichever comes first.
                </p>
              {:else if notice === "unfunded"}
                <p class="text-sm mt-3" role="status">{BALANCE_NOTICES.unfunded}</p>
              {:else if notice === "low"}
                <div class="flex items-center gap-2 mt-3 text-warning">
                  <AlertIcon class="w-4 h-4" />
                  <span class="text-sm">{BALANCE_NOTICES.low}</span>
                </div>
              {/if}
              {#if admittedOnBalance}
                <dl class="mt-4 space-y-1 text-xs text-muted-foreground">
                  {#each BALANCE_RULES as rule (rule.when)}
                    <div class="flex gap-2">
                      <dt class="w-28 shrink-0 font-medium text-foreground">{rule.when}</dt>
                      <dd>{rule.effect}</dd>
                    </div>
                  {/each}
                </dl>
              {/if}
              <p class="text-sm text-muted-foreground mt-4">
                Usage is itemized by meter; your current pricing determines which items are charged.
                <!-- eslint-disable svelte/no-navigation-without-resolve -->
                <a
                  href={`${docsSiteUrl}/builders/billing`}
                  class="text-primary hover:underline"
                  target="_blank"
                  rel="noopener">Learn more</a
                >
                <!-- eslint-enable svelte/no-navigation-without-resolve -->
              </p>
            {:else}
              <p class="text-muted-foreground">No balance data available</p>
            {/if}
          </div>
        </div>

        <!-- Top-Up Card -->
        <div class="slab">
          <div class="slab-header">
            <div class="flex items-center gap-2">
              <CoinsIcon class="w-4 h-4 text-success" />
              <h3>Top Up Balance</h3>
            </div>
          </div>
          <div class="slab-body--padded border-b border-border text-sm text-muted-foreground">
            A settled top-up activates PAYG when automatic funded usage is enabled. Otherwise Free
            limits remain active until you choose to use your balance for PAYG. PAYG pays for usage
            from your EUR balance, with its own prices and no Free allowance carry-over. If you
            chose Free, enable PAYG from the billing page when you want to spend the retained
            balance. Adding credit to a paid monthly plan keeps that plan and applies the credit to
            its invoices. When PAYG credit is exhausted, eligible verified accounts return to Free
            and its limits after paid usage settles. Existing recordings keep their expiry dates.
            Earlier Free usage still counts toward the same month's allowance.
            <a class="text-primary underline" href={resolve("/account/billing")}
              >Review plans and usage prices before funding</a
            >.
          </div>
          {#if !presentmentCurrency}
            <div class="slab-body--padded">
              <div class="flex items-start gap-2 text-destructive" role="alert">
                <AlertIcon class="w-4 h-4 mt-0.5 shrink-0" />
                <p class="text-sm">
                  Your billing currency could not be loaded, so top-ups are unavailable. Reload the
                  page, or check your billing details in settings.
                </p>
              </div>
              <Button
                href={`${resolve("/settings")}#billing-details`}
                variant="ghost"
                size="sm"
                class="mt-2 px-0"
              >
                Billing details
              </Button>
            </div>
          {:else}
            <div class="slab-body--padded space-y-4">
              <!-- Amount -->
              <div>
                <span class="block text-sm font-medium text-muted-foreground mb-2"
                  >Service credit before VAT ({presentmentCurrency})</span
                >
                <div class="flex gap-2">
                  {#each topupMethod === "card" ? [5, 10, 25, 50, 100] : [0.01, 1, 5, 10, 25] as amount (amount)}
                    <Button
                      variant={topupAmount === amount ? "default" : "outline"}
                      size="sm"
                      onclick={() => (topupAmount = amount)}
                    >
                      {formatCurrency(amount, presentmentCurrency)}
                    </Button>
                  {/each}
                </div>
                {#if presentmentCurrency !== LEDGER_CURRENCY}
                  <p class="mt-2 text-xs text-muted-foreground">
                    Charged in {presentmentCurrency}, the currency of your billing country. Your
                    balance is credited in EUR at the ECB reference rate locked when the checkout or
                    deposit quote is created.
                  </p>
                {/if}
                <div class="mt-2">
                  <Input
                    type="number"
                    min={minimumTopupAmount}
                    max={100000}
                    step={topupMethod === "card" ? 1 : 0.01}
                    bind:value={topupAmount}
                    placeholder="Custom amount"
                    class="w-32"
                  />
                </div>
              </div>

              <!-- Method -->
              <div>
                <span class="block text-sm font-medium text-muted-foreground mb-2"
                  >Payment Method</span
                >
                <div class="flex gap-2">
                  <Button
                    variant={topupMethod === "card" ? "default" : "outline"}
                    onclick={() => (topupMethod = "card")}
                    class="gap-2"
                  >
                    <CreditCardIcon class="w-4 h-4" />
                    Card
                  </Button>
                  <Button
                    variant={topupMethod === "crypto" ? "default" : "outline"}
                    onclick={() => (topupMethod = "crypto")}
                    class="gap-2"
                  >
                    <CoinsIcon class="w-4 h-4" />
                    Crypto
                  </Button>
                </div>
              </div>

              {#if topupMethod === "crypto"}
                <div>
                  <span class="block text-sm font-medium text-muted-foreground mb-2"
                    >Asset (ETH or USDC)</span
                  >
                  <div class="flex gap-2">
                    {#each ["ETH", "USDC"] as asset (asset)}
                      <Button
                        variant={cryptoAsset === asset ? "default" : "outline"}
                        size="sm"
                        onclick={() => (cryptoAsset = asset as "ETH" | "USDC")}
                      >
                        {asset}
                      </Button>
                    {/each}
                  </div>
                </div>
                <p class="text-xs text-muted-foreground">
                  Confirm your billing country and choose personal or business billing before
                  paying. Payments up to €100 may use a simplified invoice; larger payments or
                  VAT-number claims need complete invoice details.
                </p>
              {:else}
                <div>
                  <span class="block text-sm font-medium text-muted-foreground mb-2"
                    >Fiat Provider</span
                  >
                  <div class="flex gap-2">
                    {#each availableCardProviders as provider (provider)}
                      <Button
                        variant={cardProvider === provider ? "default" : "outline"}
                        size="sm"
                        onclick={() => (cardProvider = provider as "STRIPE" | "MOLLIE")}
                      >
                        {provider === "STRIPE" ? "Stripe" : "Mollie"}
                      </Button>
                    {/each}
                  </div>
                  {#if availableCardProviders.length === 0}
                    <p class="mt-2 text-xs text-warning">
                      No fiat payment provider is currently configured. Use crypto or contact
                      support.
                    </p>
                  {:else}
                    <p class="mt-2 text-xs text-muted-foreground">
                      Minimum {formatCurrency(5, presentmentCurrency)}. The provider may enforce a
                      higher currency-specific minimum.
                    </p>
                  {/if}
                </div>
              {/if}

              {#if topupGuidance}
                <div class="rounded-md border border-warning/40 bg-warning/10 p-3 text-sm">
                  <p>{topupGuidance}</p>
                </div>
              {/if}

              {#if showBillingForm}
                <section
                  class="rounded-md border border-border p-4 space-y-4"
                  aria-label="Billing details for this payment"
                >
                  <div>
                    <h4 class="font-medium">Billing details</h4>
                    <p class="text-sm text-muted-foreground">
                      We need these once, for your invoice. Your amount is kept.
                    </p>
                  </div>
                  <BillingDetailsForm
                    idPrefix="topup"
                    requireComplete
                    busy={topupLoading}
                    saveLabel={topupMethod === "card"
                      ? `Save and pay for ${formatCurrency(topupAmount, presentmentCurrency)} credit`
                      : "Save and get deposit address"}
                    onSaved={continueAfterBillingDetails}
                  />
                </section>
              {/if}
            </div>
            <div class="slab-actions">
              {#if showBillingForm}
                <p class="text-sm text-muted-foreground">
                  Fill in your billing details above to continue.
                </p>
              {:else if topupMethod === "card"}
                <Button
                  onclick={handleCardTopup}
                  disabled={topupLoading || topupAmount < 5 || availableCardProviders.length === 0}
                  class="gap-2"
                >
                  {topupLoading
                    ? "Processing..."
                    : `Pay for ${formatCurrency(topupAmount, presentmentCurrency)} credit (VAT added)`}
                </Button>
              {:else}
                <Button
                  onclick={handleCryptoTopup}
                  disabled={topupLoading || topupAmount < 0.01}
                  class="gap-2"
                >
                  {topupLoading ? "Creating..." : "Get Deposit Address"}
                </Button>
              {/if}
            </div>
          {/if}
        </div>

        <!-- Accepted card top-up quote -->
        {#if cardCheckout}
          <div class="slab col-span-full">
            <div class="slab-header">
              <div class="flex items-center gap-2">
                <CreditCardIcon class="w-4 h-4 text-success" />
                <h3>Checkout Ready</h3>
              </div>
            </div>
            <div class="slab-body--padded">
              <p class="text-sm text-foreground">
                Charge: <span class="font-semibold tabular-nums"
                  >{formatCents(cardCheckout.amountCents, cardCheckout.currency)}</span
                >, including applicable VAT.
              </p>
              <p class="mt-1 text-sm text-foreground">
                Service credit: <span class="font-semibold tabular-nums"
                  >{formatCents(
                    cardCheckout.requestedNetMinor,
                    cardCheckout.requestedCurrency
                  )}</span
                > before VAT.
              </p>
            </div>
            <div class="slab-actions">
              <!-- eslint-disable svelte/no-navigation-without-resolve -->
              <Button href={cardCheckout.checkoutUrl} class="gap-2">Continue to checkout</Button>
              <!-- eslint-enable svelte/no-navigation-without-resolve -->
            </div>
          </div>
        {/if}

        <!-- Crypto Deposit Address (if created) -->
        {#if cryptoDeposit}
          <div class="slab col-span-full">
            <div class="slab-header">
              <div class="flex items-center gap-2">
                <CoinsIcon class="w-4 h-4 text-success" />
                <h3>Deposit {cryptoDeposit.asset}</h3>
              </div>
            </div>
            <div class="slab-body--padded">
              <p class="text-sm text-foreground mb-1">
                Send <span class="font-semibold tabular-nums"
                  >{cryptoDeposit.expectedAmountToken}
                  {cryptoDeposit.asset}</span
                >
                to the address below on
                <span class="font-mono text-xs">{cryptoDeposit.network}</span>.
              </p>
              <p class="text-xs text-muted-foreground mb-3">
                Locked at ${cryptoDeposit.quotedPriceUsd}/{cryptoDeposit.asset} ({cryptoDeposit.quoteSource}).
                Quote valid until {formatDate(cryptoDeposit.expiresAt)}.
              </p>
              {#if cryptoDeposit.conversion}
                <p class="text-xs text-muted-foreground mb-3">
                  Charge: {formatCents(
                    cryptoDeposit.conversion.originalAmountCents,
                    cryptoDeposit.conversion.originalCurrency
                  )}, including applicable VAT.
                </p>
              {/if}
              <p class="text-sm text-foreground mb-3">
                Service credit: <span class="font-semibold tabular-nums"
                  >{formatCents(
                    cryptoDeposit.requestedNetMinor,
                    cryptoDeposit.requestedCurrency
                  )}</span
                > before VAT. The token amount includes applicable VAT.
              </p>
              <div
                class="flex items-center gap-2 p-3 bg-muted/30 rounded-md font-mono text-sm break-all"
              >
                <span class="flex-1">{cryptoDeposit.depositAddress}</span>
                <Button variant="ghost" size="sm" onclick={copyAddress}>
                  <CopyIcon class="w-4 h-4" />
                </Button>
              </div>

              {#if cryptoStatus}
                <div class="mt-4 p-3 rounded-md bg-muted/20 text-sm">
                  {#if cryptoStatus.status === "pending"}
                    <p class="text-muted-foreground">Waiting for your transaction…</p>
                  {:else if cryptoStatus.status === "confirming"}
                    <p>
                      Detected{#if cryptoStatus.txHash}
                        (<span class="font-mono text-xs break-all">{cryptoStatus.txHash}</span
                        >){/if}.
                      {cryptoStatus.confirmations} confirmation{cryptoStatus.confirmations === 1
                        ? ""
                        : "s"} so far — crediting once confirmed.
                    </p>
                  {:else if cryptoStatus.status === "completed"}
                    <p class="text-success">
                      Credited {#if cryptoStatus.creditedAmountCents !== null && cryptoStatus.creditedAmountCurrency}{formatCents(
                          cryptoStatus.creditedAmountCents,
                          cryptoStatus.creditedAmountCurrency
                        )}{/if}{#if cryptoStatus.conversion && conversionRate(cryptoStatus.conversion)}
                        ({formatCents(
                          cryptoStatus.conversion.originalAmountCents,
                          cryptoStatus.conversion.originalCurrency
                        )} at {conversionRate(cryptoStatus.conversion)}){/if}.
                      {#if cryptoStatus.txHash}
                        <span class="font-mono text-xs break-all">tx: {cryptoStatus.txHash}</span>
                      {/if}
                    </p>
                  {:else if cryptoStatus.status === "expired"}
                    <p class="text-warning">Address expired. Generate a new one to continue.</p>
                  {/if}
                </div>
              {/if}
            </div>
          </div>
        {/if}

        <AutomaticTopup />

        <!-- Transaction History -->
        <div class="slab col-span-full">
          <div class="slab-header">
            <div class="flex items-center gap-2">
              <HistoryIcon class="w-4 h-4 text-muted-foreground" />
              <h3>Transaction History</h3>
            </div>
            <span class="text-sm text-muted-foreground">{totalTransactions} transactions</span>
          </div>
          <div class="slab-body">
            {#if transactions.length === 0}
              <div class="p-4 text-center text-muted-foreground">No transactions yet</div>
            {:else}
              <div class="divide-y divide-[hsl(var(--tn-fg-gutter)/0.3)]">
                {#each transactions as tx (tx.id)}
                  {@const TxIcon = getTransactionIcon(tx.transactionType)}
                  <div class="flex items-center justify-between p-4">
                    <div class="flex items-center gap-3">
                      {#if isPositiveAmount(tx.amountCents)}
                        <div
                          class="w-8 h-8 rounded-full flex items-center justify-center bg-success/10"
                        >
                          <TxIcon class="w-4 h-4 text-success" />
                        </div>
                      {:else}
                        <div class="w-8 h-8 rounded-full flex items-center justify-center bg-muted">
                          <TxIcon class="w-4 h-4 text-muted-foreground" />
                        </div>
                      {/if}
                      <div>
                        <p class="font-medium capitalize">{tx.transactionType}</p>
                        <p class="text-sm text-muted-foreground">
                          {tx.description || formatDate(tx.createdAt)}
                        </p>
                      </div>
                    </div>
                    <div class="text-right">
                      {#if isPositiveAmount(tx.amountCents)}
                        <p class="font-medium tabular-nums text-success">
                          +{formatCents(tx.amountCents, LEDGER_CURRENCY)}
                        </p>
                      {:else}
                        <p class="font-medium tabular-nums text-foreground">
                          {formatCents(tx.amountCents, LEDGER_CURRENCY)}
                        </p>
                      {/if}
                      <p class="text-sm text-muted-foreground tabular-nums">
                        Balance: {formatCents(tx.balanceAfterCents, LEDGER_CURRENCY)}
                      </p>
                    </div>
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        </div>
      </div>
    {/if}
  </div>
</div>
