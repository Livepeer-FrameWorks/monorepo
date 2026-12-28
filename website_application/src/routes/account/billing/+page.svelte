<script lang="ts">
  import { onMount, onDestroy, tick } from "svelte";
  import { SvelteMap } from "svelte/reactivity";
  import { get } from "svelte/store";
  import { base, resolve } from "$app/paths";
  import { auth } from "$lib/stores/auth";
  import { browserPlanStorage, forgetSignupPlan, resolveRequestedPlan } from "$lib/auth/signupPlan";
  import {
    fragment,
    GetBillingStatusStore,
    GetBillingLifecycleStore,
    GetBillingDetailsStore,
    GetBillingTiersStore,
    GetInvoicesStore,
    GetPaymentsStore,
    GetMollieMandatesStore,
    CreatePaymentStore,
    CreateStripeCheckoutStore,
    CreateMollieFirstPaymentStore,
    CreateMollieSubscriptionStore,
    ChangeBillingTierStore,
    PreviewFreeCancellationStore,
    ConfirmFreeCancellationStore,
    PromoteToPaidStore,
    EnablePrepaidUsageStore,
    CreateStripeBillingPortalStore,
    BillingTierFieldsStore,
  } from "$houdini";
  import { toast } from "$lib/stores/toast.js";
  import { Button } from "$lib/components/ui/button";
  import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle,
  } from "$lib/components/ui/dialog";
  import { getMarketingSiteUrl } from "$lib/config";
  import { invoiceLineAmountDisplay } from "$lib/utils/invoice-line-display";
  import { GridSeam } from "$lib/components/layout";
  import DashboardMetricCard from "$lib/components/shared/DashboardMetricCard.svelte";
  import EmptyState from "$lib/components/EmptyState.svelte";
  import BillingDetailsForm from "$lib/components/billing/BillingDetailsForm.svelte";
  import PrepaidBalanceWidget from "$lib/components/PrepaidBalanceWidget.svelte";
  import { getIconComponent } from "$lib/iconUtils";
  import {
    formatCents,
    formatEcbRate,
    formatEurConversion,
    invoiceChargeDisplay,
  } from "$lib/utils/formatters";
  import { PaymentMethod, type PaymentMethod$options } from "$houdini";

  // Houdini stores
  const billingStatusStore = new GetBillingStatusStore();
  const billingLifecycleStore = new GetBillingLifecycleStore();
  const billingDetailsStore = new GetBillingDetailsStore();
  const billingTiersStore = new GetBillingTiersStore();
  const invoicesStore = new GetInvoicesStore();
  const paymentsStore = new GetPaymentsStore();
  const mollieMandatesStore = new GetMollieMandatesStore();
  const createPaymentMutation = new CreatePaymentStore();
  const stripeCheckoutMutation = new CreateStripeCheckoutStore();
  const mollieFirstPaymentMutation = new CreateMollieFirstPaymentStore();
  const mollieSubscriptionMutation = new CreateMollieSubscriptionStore();
  const changeTierMutation = new ChangeBillingTierStore();
  const freeCancellationPreview = new PreviewFreeCancellationStore();
  const freeCancellationConfirm = new ConfirmFreeCancellationStore();
  type CancellationReview = {
    quotedAt: string;
    expiresAt: string;
    effectiveAt: string;
    fingerprint: string;
    dueNowMinor: number;
    refundNowMinor: number;
    walletCreditNowMinor: number;
    currency: string;
    futureUsageMessage: string;
  };
  let cancellationReview = $state<CancellationReview | null>(null);
  let cancellationReviewLoading = $state(false);
  let cancellationReviewError = $state("");
  let cancellationReviewSequence = 0;
  const promoteToPaidMutation = new PromoteToPaidStore();
  const enablePrepaidUsageMutation = new EnablePrepaidUsageStore();
  const billingPortalMutation = new CreateStripeBillingPortalStore();
  const pricingURL = `${getMarketingSiteUrl().replace(/\/$/, "")}/pricing`;
  const contactURL = `${getMarketingSiteUrl().replace(/\/$/, "")}/contact`;

  // Fragment stores for unmasking nested data
  const tierFragmentStore = new BillingTierFieldsStore();

  let isAuthenticated = false;
  let error = $state<string | null>(null);
  let selectedTierId = $state("");
  let setupLoadingProvider = $state<string | null>(null);
  let mollieFirstPaymentMethod = $state("creditcard");
  let changeTierLoadingId = $state<string | null>(null);
  let paymentLoadingInvoiceId = $state<string | null>(null);
  let portalLoading = $state(false);
  // Set when the Mollie return polled out before the mandate was confirmed.
  let molliePendingTierId = $state<string | null>(null);
  type TierChoice = {
    id?: string | null;
    tierName?: string | null;
    displayName?: string | null;
    tierLevel?: number | null;
    basePrice?: number | null;
    currency?: string | null;
  };
  let tierDialog = $state<TierChoice | null>(null);
  type BillingDocument = {
    id: string;
    kind:
      | "invoice"
      | "prepaid_statement"
      | "simplified_invoice"
      | "crypto_invoice"
      | "payment_receipt"
      | "credit_note"
      | "provider_invoice"
      | "provider_credit_note";
    document_number: string;
    amount_cents: number;
    currency: string;
    status: string;
    download_filename: string;
    // EUR amount and ECB rate of a document charged in another currency.
    eur_amount_cents?: number;
    units_per_eur?: string;
    fx_reference_date?: string;
  };
  let billingDocuments = $state<BillingDocument[]>([]);
  let invoiceCryptoPayment = $state<{
    invoiceId: string;
    walletAddress: string;
    asset: string;
    network: string;
    expectedAmountToken: string;
    quotedPriceUsd: string;
    quoteSource: string;
    expiresAt: string | null;
  } | null>(null);

  // Derived state from Houdini stores
  let loading = $derived(
    $billingStatusStore.fetching ||
      $billingDetailsStore.fetching ||
      $billingTiersStore.fetching ||
      $invoicesStore.fetching ||
      $paymentsStore.fetching
  );
  let billingStatus = $derived($billingStatusStore.data?.billingStatus ?? null);
  let billingDetails = $derived($billingDetailsStore.data?.billingDetails ?? null);
  let availableTiers = $derived($billingTiersStore.data?.billingTiers ?? []);
  let invoices = $derived($invoicesStore.data?.invoicesConnection?.edges?.map((e) => e.node) ?? []);
  let recentPayments = $derived(
    $paymentsStore.data?.paymentsConnection?.edges?.map((edge) => edge.node) ??
      billingStatus?.recentPayments ??
      []
  );
  let availableSetupProviders = $derived(
    new Set((billingStatus?.setupProviders ?? []).map((provider) => provider.toLowerCase()))
  );
  let availablePaymentMethods = $derived.by(() => {
    const methods =
      (billingStatus as { paymentMethods?: PaymentMethod$options[] } | null)?.paymentMethods ?? [];
    return new Set(methods.map((method) => String(method)));
  });

  // Unmask fragment data for currentTier using get() pattern
  let currentTier = $derived(
    billingStatus?.currentTier ? get(fragment(billingStatus.currentTier, tierFragmentStore)) : null
  );

  // Subscribe to auth store
  const unsubscribeAuth = auth.subscribe((authState) => {
    isAuthenticated = authState.isAuthenticated;
  });

  onDestroy(() => {
    unsubscribeAuth();
  });

  onMount(async () => {
    if (!isAuthenticated) {
      await auth.checkAuth();
    }
    const params = new URLSearchParams(window.location.search);
    const requestedInvoiceId = params.get("invoice");
    showPaymentReturnToast();
    await loadBillingData();
    // The grace notice email links here; the banner renders only once the
    // lifecycle has loaded, after the browser's own fragment scroll.
    if (window.location.hash === "#update-payment") {
      await tick();
      document.getElementById("update-payment")?.scrollIntoView({ block: "start" });
    }
    await handleSetupReturn(params);
    applyRequestedPlan();
    if (requestedInvoiceId && invoices.some((invoice) => invoice.id === requestedInvoiceId)) {
      expandedInvoiceId = requestedInvoiceId;
      document.getElementById(`invoice-${requestedInvoiceId}`)?.scrollIntoView({ block: "center" });
    }
  });

  // A plan picked at signup (?plan=<tier_name>) opens that tier's change flow
  // once: the confirmation, or payment setup with the tier selected.
  function applyRequestedPlan() {
    const { tier, cleanedHref } = resolveRequestedPlan(
      window.location.href,
      availableTiers,
      currentTier?.id
    );
    if (!cleanedHref) return;
    forgetSignupPlan(browserPlanStorage());
    window.history.replaceState(window.history.state, "", cleanedHref);
    if (tier) chooseTier(tier);
  }

  function showPaymentReturnToast() {
    const params = new URLSearchParams(window.location.search);
    const payment = params.get("payment");
    if (payment === "success") {
      toast.success("Payment submitted. Your invoice will update after confirmation.");
    } else if (payment === "cancelled") {
      toast.info("Payment cancelled");
    } else if (payment === "demo") {
      toast.success("Demo payment created");
    } else {
      return;
    }
    window.history.replaceState({}, "", resolve("/account/billing"));
  }

  async function loadBillingData() {
    try {
      // Also runs after a payment or a plan change, which the cache does not know of.
      await Promise.all([
        billingStatusStore.fetch({ policy: "CacheAndNetwork" }).catch(() => null),
        billingLifecycleStore.fetch({ policy: "CacheAndNetwork" }).catch(() => null),
        billingDetailsStore.fetch({ policy: "CacheAndNetwork" }).catch(() => null),
        billingTiersStore.fetch({ policy: "CacheAndNetwork" }).catch(() => null),
        invoicesStore.fetch({ policy: "CacheAndNetwork" }).catch(() => null),
        paymentsStore
          .fetch({ policy: "CacheAndNetwork", variables: { page: { first: 50 } } })
          .catch(() => null),
        loadBillingDocuments(),
      ]);
    } catch (err) {
      console.error("Failed to load billing data:", err);
      error = "Failed to load billing information. Please try again later.";
      toast.error("Failed to load billing information. Please refresh the page.");
    }
  }

  async function loadBillingDocuments() {
    const response = await fetch(`${base}/v1/billing/documents`, {
      credentials: "include",
    });
    if (!response.ok) {
      return;
    }
    const payload = (await response.json()) as { documents?: BillingDocument[] };
    billingDocuments = payload.documents ?? [];
  }

  function billingDocumentLabel(kind: BillingDocument["kind"]) {
    return {
      invoice: "Invoice",
      prepaid_statement: "Prepaid statement (nothing to pay)",
      simplified_invoice: "Simplified invoice",
      crypto_invoice: "Crypto invoice",
      payment_receipt: "Payment receipt",
      credit_note: "Credit note",
      provider_invoice: "Stripe invoice",
      provider_credit_note: "Stripe credit note",
    }[kind];
  }

  function billingDocumentURL(document: BillingDocument) {
    return `${base}/v1/billing/documents/${document.kind}/${document.id}`;
  }

  // Without a definite answer, a payment, checkout or deposit address may have been created.
  const paymentUnconfirmed =
    "We couldn't confirm the payment. Don't pay again until you've checked its status.";

  // The text of a definite refusal. A service failure or limit, a conflict or an error without a code is not one.
  function paymentRefusal(errors: readonly { message: string; extensions?: unknown }[] | null) {
    const error = errors?.[0];
    const code = (error?.extensions as { code?: unknown } | undefined)?.code;
    if (!error || typeof code !== "string") return undefined;
    const unknown = ["INTERNAL_ERROR", "UNAVAILABLE", "CONFLICT", "RATE_LIMITED"];
    return unknown.includes(code) ? undefined : error.message;
  }

  async function createPayment(
    invoiceId?: string,
    method: PaymentMethod$options = PaymentMethod.CARD
  ) {
    let targetInvoiceId: string | undefined;
    try {
      const targetInvoice = invoiceId
        ? invoices.find((inv) => inv.id === invoiceId)
        : invoices.find((inv) => inv.status === "PENDING" || inv.status === "OVERDUE");
      targetInvoiceId = targetInvoice?.id;
      if (!targetInvoiceId) {
        toast.error("No payable invoice found");
        return;
      }
      paymentLoadingInvoiceId = targetInvoiceId;
      const result = await createPaymentMutation.mutate({
        input: {
          method,
          invoiceId: targetInvoiceId,
          returnUrl: `${window.location.origin}${resolve("/account/billing")}`,
        },
      });
      const payment = result.data?.createPayment;
      if (payment?.__typename === "Payment") {
        if (payment.walletAddress) {
          invoiceCryptoPayment = {
            invoiceId: targetInvoiceId,
            walletAddress: payment.walletAddress,
            asset: payment.assetSymbol || String(method).replace("CRYPTO_", ""),
            network: payment.network || "",
            expectedAmountToken: payment.expectedAmountToken || "",
            quotedPriceUsd: payment.quotedPriceUsd || "",
            quoteSource: payment.quoteSource || "",
            expiresAt: payment.expiresAt ?? null,
          };
          toast.success("Deposit address created");
        } else if (payment.paymentUrl) {
          window.location.href = payment.paymentUrl;
          return;
        } else {
          toast.success("Payment created");
        }
      } else {
        toast.error(paymentRefusal(result.errors) ?? payment?.message ?? paymentUnconfirmed);
      }
      await loadBillingData();
    } catch (err) {
      console.error("Failed to create payment:", err);
      toast.error(paymentUnconfirmed);
    } finally {
      if (paymentLoadingInvoiceId === targetInvoiceId) {
        paymentLoadingInvoiceId = null;
      }
    }
  }

  function copyInvoiceCryptoAddress() {
    if (!invoiceCryptoPayment?.walletAddress) return;
    navigator.clipboard.writeText(invoiceCryptoPayment.walletAddress);
    toast.success("Address copied to clipboard");
  }

  function selectedPostpaidTier() {
    return availableTiers.find(
      (tier) =>
        tier.id === selectedTierId &&
        tier.tierLevel >= 1 &&
        tier.basePrice > 0 &&
        !tier.isEnterprise
    );
  }

  function setupErrorMessage(result: { message?: string } | null | undefined, fallback: string) {
    return result?.message || fallback;
  }

  function clearSetupReturnParams() {
    const url = new URL(window.location.href);
    url.searchParams.delete("setup");
    url.searchParams.delete("tier");
    window.history.replaceState({}, "", `${url.pathname}${url.search}${url.hash}`);
  }

  async function handleSetupReturn(params: URLSearchParams) {
    const provider = params.get("setup");
    const tierId = params.get("tier");
    if (provider === "cancelled") {
      toast.info("Billing setup cancelled");
      clearSetupReturnParams();
      return;
    }
    if (provider === "stripe") {
      setupLoadingProvider = "stripe";
      for (let attempt = 0; attempt < 15; attempt++) {
        const response = await billingStatusStore
          .fetch({ policy: "NetworkOnly" })
          .catch(() => null);
        if (response?.data?.billingStatus?.collectionReady) {
          toast.success("Stripe billing setup confirmed");
          clearSetupReturnParams();
          setupLoadingProvider = null;
          return;
        }
        await new Promise<void>((resolveDelay) => window.setTimeout(resolveDelay, 2000));
      }
      toast.info("Stripe setup is still confirming. This page will reflect the webhook shortly.");
      setupLoadingProvider = null;
      return;
    }
    if (provider !== "mollie" || !tierId) return;

    setupLoadingProvider = "mollie";
    molliePendingTierId = null;
    for (let attempt = 0; attempt < 15; attempt++) {
      await mollieMandatesStore.fetch({ policy: "NetworkOnly" }).catch(() => null);
      const mandate = $mollieMandatesStore.data?.mollieMandates.find(
        (candidate) => candidate.status.toLowerCase() === "valid"
      );
      if (mandate) {
        const response = await mollieSubscriptionMutation.mutate({
          tierId,
          mandateId: mandate.mandateId,
          description: "FrameWorks postpaid subscription",
        });
        const result = response.data?.createMollieSubscription;
        if (result?.__typename === "MollieSubscription") {
          toast.success("Mollie billing setup confirmed");
          clearSetupReturnParams();
          await loadBillingData();
          setupLoadingProvider = null;
          return;
        }
        toast.error(setupErrorMessage(result, "Failed to create the Mollie subscription"));
        setupLoadingProvider = null;
        return;
      }
      await new Promise<void>((resolveDelay) => window.setTimeout(resolveDelay, 2000));
    }
    molliePendingTierId = tierId;
    setupLoadingProvider = null;
  }

  async function openBillingPortal() {
    portalLoading = true;
    try {
      const response = await billingPortalMutation.mutate({
        returnUrl: `${window.location.origin}${resolve("/account/billing")}`,
      });
      const result = response.data?.createStripeBillingPortal;
      if (result?.__typename === "StripeBillingPortalSession") {
        window.location.href = result.portalUrl;
        return;
      }
      toast.error(result && "message" in result ? result.message : "Could not open Stripe");
    } catch {
      toast.error("Could not open Stripe");
    } finally {
      portalLoading = false;
    }
  }

  function showSection(id: string) {
    document.getElementById(id)?.scrollIntoView({ behavior: "smooth", block: "start" });
  }

  async function startPostpaidSetup(provider: "stripe" | "mollie") {
    if (!selectedTierId) {
      toast.error("Please select a billing tier");
      return;
    }
    const tier = selectedPostpaidTier();
    if (!tier) {
      toast.error("Select an eligible paid tier");
      return;
    }
    if (!billingDetails?.isComplete) {
      toast.error("Complete your billing email and address before starting postpaid setup");
      return;
    }
    if (!availableSetupProviders.has(provider)) {
      toast.error(`${provider === "stripe" ? "Stripe" : "Mollie"} is not configured`);
      return;
    }

    setupLoadingProvider = provider;
    try {
      if (provider === "stripe") {
        const billingURL = `${window.location.origin}${resolve("/account/billing")}`;
        const response = await stripeCheckoutMutation.mutate({
          tierId: tier.id,
          billingPeriod: tier.billingPeriod || "monthly",
          successUrl: `${billingURL}?setup=stripe&tier=${encodeURIComponent(tier.id)}`,
          cancelUrl: `${billingURL}?setup=cancelled`,
        });
        const result = response.data?.createStripeCheckout;
        if (result?.__typename === "StripeCheckoutSession") {
          window.location.href = result.checkoutUrl;
          return;
        }
        throw new Error(setupErrorMessage(result, "Failed to start Stripe setup"));
      }

      const returnURL = `${window.location.origin}${resolve("/account/billing")}?setup=mollie&tier=${encodeURIComponent(tier.id)}`;
      const response = await mollieFirstPaymentMutation.mutate({
        tierId: tier.id,
        method: mollieFirstPaymentMethod,
        redirectUrl: returnURL,
      });
      const result = response.data?.createMollieFirstPayment;
      if (result?.__typename === "MollieFirstPayment") {
        window.location.href = result.paymentUrl;
        return;
      }
      throw new Error(setupErrorMessage(result, "Failed to start Mollie setup"));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Failed to start postpaid setup");
    } finally {
      setupLoadingProvider = null;
    }
  }

  async function enableFundedUsage() {
    changeTierLoadingId = "payg";
    try {
      const response = await enablePrepaidUsageMutation.mutate(null);
      const result = response.data?.enablePrepaidUsage;
      if (!result || response.errors?.length)
        throw new Error(response.errors?.[0]?.message ?? "Could not enable PAYG usage");
      await loadBillingData();
      if (result.awaitingFunds) window.location.assign(resolve("/account/balance"));
      else if (result.activated) toast.success("PAYG is active. Usage is paid from your balance.");
      else toast.info("Your PAYG choice is saved; refresh billing to check activation.");
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "Could not enable PAYG usage");
    } finally {
      changeTierLoadingId = null;
    }
  }

  async function activateFreeAccount() {
    const freeTier = availableTiers.find((tier) => (tier.tierName ?? "").toLowerCase() === "free");
    if (!freeTier?.id) {
      toast.error("Free tier is unavailable");
      return;
    }
    changeTierLoadingId = freeTier.id;
    try {
      const response = await promoteToPaidMutation.mutate({ tierId: freeTier.id });
      const result = response.data?.promoteToPaid;
      if (result?.__typename === "PromoteToPaidPayload") {
        toast.success(
          "Free is active with its usage limits. Your credit is retained until you choose PAYG or a paid plan"
        );
        await loadBillingData();
        return;
      }
      throw new Error(result && "message" in result ? result.message : "Failed to activate Free");
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "Failed to activate Free");
    } finally {
      changeTierLoadingId = null;
    }
  }

  function isFreeTier(tier: TierChoice | null | undefined) {
    return (tier?.tierName ?? "").toLowerCase() === "free";
  }

  // Opens the confirmation for a plan change, or sends a paid upgrade without
  // collection to provider setup first.
  async function chooseTier(tier: TierChoice) {
    const sequence = ++cancellationReviewSequence;
    cancellationReview = null;
    cancellationReviewError = "";
    cancellationReviewLoading = false;
    if (!tier.id) {
      toast.error("Billing tier unavailable");
      return;
    }
    if (!currentTier?.tierLevel || tier.tierLevel == null) {
      toast.error("Current billing tier unavailable");
      return;
    }
    const isDowngrade = tier.tierLevel < currentTier.tierLevel;
    if (!isDowngrade && moneyNumber(tier.basePrice) > 0 && !billingStatus?.collectionReady) {
      selectedTierId = tier.id;
      showSection("payment-setup");
      toast.info("Set up Stripe or Mollie below before activating this paid plan");
      return;
    }
    tierDialog = tier;
    if (isDowngrade && isFreeTier(tier)) {
      cancellationReviewLoading = true;
      try {
        const result = await freeCancellationPreview.mutate({ tierId: tier.id });
        if (sequence !== cancellationReviewSequence || tierDialog?.id !== tier.id) return;
        if (!result.data?.previewFreeCancellation || result.errors?.length)
          throw new Error(
            result.errors?.[0]?.message ?? "Could not prepare the cancellation review."
          );
        cancellationReview = result.data.previewFreeCancellation;
      } catch (e) {
        if (sequence === cancellationReviewSequence)
          cancellationReviewError =
            e instanceof Error ? e.message : "Could not prepare the cancellation review.";
      } finally {
        if (sequence === cancellationReviewSequence) cancellationReviewLoading = false;
      }
    }
  }

  const tierDialogFacts = $derived.by(() => {
    const target = tierDialog;
    if (!target || !currentTier) return null;
    const currency = target.currency ?? currentTier.currency ?? "EUR";
    const isDowngrade = (target.tierLevel ?? 0) < (currentTier.tierLevel ?? 0);
    const effectiveAt = lifecycle?.downgradeEffectiveAt ?? null;
    const finalAt = isDowngrade && isFreeTier(target) ? (lifecycle?.freeMoveFinalAt ?? null) : null;
    return {
      isDowngrade,
      toFree: isFreeTier(target),
      newFee: formatCurrency(target.basePrice, currency),
      currentFee: formatCurrency(currentMonthlyFee, currentTier.currency ?? "EUR"),
      effectiveAt,
      finalAt,
    };
  });

  async function confirmTierChange() {
    const tier = tierDialog;
    if (!tier?.id) return;
    const isDowngrade = tierDialogFacts?.isDowngrade ?? false;
    const review = isDowngrade && isFreeTier(tier) ? cancellationReview : null;
    if (isDowngrade && isFreeTier(tier) && !review) return;
    tierDialog = null;
    await changeTier(tier.id, isDowngrade, review);
  }

  // Selecting the current plan while a downgrade is staged cancels it.
  async function keepCurrentTier() {
    if (!currentTier?.id) return;
    await changeTier(currentTier.id, false);
  }

  async function changeTier(
    tierId: string,
    isDowngrade: boolean,
    review: CancellationReview | null = null
  ) {
    changeTierLoadingId = tierId;
    // The version this page shows: a choice made against an older plan is
    // refused with PLAN_CHANGED instead of undoing a newer one.
    const choice = {
      requestId: crypto.randomUUID(),
      expectedPlanVersion: billingStatus?.subscription?.planChoiceVersion ?? null,
    };
    try {
      const result = review
        ? await freeCancellationConfirm
            .mutate({
              tierId,
              quotedAt: review.quotedAt,
              fingerprint: review.fingerprint,
              ...choice,
            })
            .then((r) => ({ data: r.data?.confirmFreeCancellation, errors: r.errors }))
        : await changeTierMutation
            .mutate({ tierId, ...choice })
            .then((r) => ({ data: r.data?.changeBillingTier, errors: r.errors }));
      const data = result.data;
      if (data?.__typename === "ChangeBillingTierPayload") {
        if (data.pendingTier) {
          const effective = data.effectiveAt ? formatDate(data.effectiveAt) : "period end";
          if (isDowngrade) {
            toast.success(
              `Plan change to ${data.pendingTier.displayName} scheduled for ${effective}`
            );
          } else {
            toast.info(data.message || "Upgrade accepted; payment is being confirmed");
          }
        } else {
          toast.success(
            data.message || `Now on ${data.appliedTier?.displayName ?? "the new plan"}`
          );
        }
        await loadBillingData();
        return;
      }
      if (data?.__typename === "ValidationError") {
        if (data.code === "COLLECTION_SETUP_REQUIRED" || data.code === "BILLING_PROFILE_REQUIRED") {
          selectedTierId = tierId;
          showSection("payment-setup");
        } else if (data.code === "INVOICES_OUTSTANDING") {
          showSection("invoices");
        } else if (data.code === "PLAN_CHANGED") {
          await loadBillingData();
        }
        toast.error(data.message);
        return;
      }
      toast.error(data && "message" in data ? data.message : "Could not change the plan");
    } catch {
      toast.error("Could not change the plan");
    } finally {
      changeTierLoadingId = null;
    }
  }

  function moneyNumber(value: unknown): number {
    if (typeof value === "number") return Number.isFinite(value) ? value : 0;
    if (typeof value === "string") {
      const parsed = parseFloat(value);
      return Number.isFinite(parsed) ? parsed : 0;
    }
    return 0;
  }

  function formatCurrency(amount: unknown, currency: string) {
    return new Intl.NumberFormat("en-US", {
      style: "currency",
      currency: currency,
    }).format(moneyNumber(amount));
  }

  function formatUnitPrice(amount: unknown, currency = "EUR") {
    const value = moneyNumber(amount);
    const precision = Math.abs(value) > 0 && Math.abs(value) < 0.01 ? 6 : 2;
    return new Intl.NumberFormat("en-US", {
      style: "currency",
      currency,
      minimumFractionDigits: precision,
      maximumFractionDigits: 9,
    }).format(value);
  }

  function paygRateUnit(rule: { meter: string; configJson: string }) {
    if (rule.meter === "delivered_minutes") return "delivered minute";
    if (rule.meter !== "storage_gb_seconds_cold") return null;
    try {
      const config = JSON.parse(rule.configJson);
      return config.rated_unit === "gibibyte_month" ? "GiB-month" : null;
    } catch {
      return null;
    }
  }

  function formatDate(dateString: string | null | undefined) {
    if (!dateString) return "N/A";
    return new Date(dateString).toLocaleDateString();
  }

  function paymentMethodAvailable(method: PaymentMethod$options) {
    return availablePaymentMethods.has(String(method));
  }

  function paymentMethodFromRecord(method: string): PaymentMethod$options | null {
    switch (method.toLowerCase()) {
      case "card":
        return PaymentMethod.CARD;
      case "crypto_usdc":
        return PaymentMethod.CRYPTO_USDC;
      case "crypto_eth":
        return PaymentMethod.CRYPTO_ETH;
      default:
        return null;
    }
  }

  function retryPayment(invoiceId: string, rawMethod: string) {
    const method = paymentMethodFromRecord(rawMethod);
    if (!method || !paymentMethodAvailable(method)) {
      toast.error("That payment method is not currently available");
      return;
    }
    createPayment(invoiceId, method);
  }

  function invoiceIsPayable(invoiceId: string) {
    return invoices.some(
      (invoice) =>
        invoice.id === invoiceId && (invoice.status === "PENDING" || invoice.status === "OVERDUE")
    );
  }

  function getStatusColor(status: string | null | undefined) {
    switch (status?.toLowerCase()) {
      case "active":
      case "confirmed":
      case "paid":
        return "text-success";
      case "past_due":
      case "pending":
      case "processing":
        return "text-warning";
      case "cancelled":
      case "failed":
        return "text-error";
      default:
        return "text-muted-foreground";
    }
  }

  // Track which invoice is expanded
  let expandedInvoiceId = $state<string | null>(null);

  function toggleInvoiceExpand(invoiceId: string) {
    expandedInvoiceId = expandedInvoiceId === invoiceId ? null : invoiceId;
  }

  type InvoiceLineItemLike = {
    lineKey: string;
    description: string;
    quantity: string;
    unit: string;
    dimensions: unknown;
    unitPrice: string;
    total: string;
    currency: string;
    clusterId?: string | null;
    clusterName?: string | null;
    clusterKind?: string | null;
    pricingSource?: string | null;
    pricingLabel?: string | null;
  };

  function lineItemDimensions(value: unknown): string[] {
    let parsed = value;
    if (typeof parsed === "string") {
      try {
        parsed = JSON.parse(parsed);
      } catch {
        return [];
      }
    }
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return [];
    return Object.entries(parsed as Record<string, unknown>)
      .filter(([, dimensionValue]) => typeof dimensionValue === "string" && dimensionValue !== "")
      .sort(([left], [right]) => left.localeCompare(right))
      .map(([key, dimensionValue]) => `${key.replaceAll("_", " ")}: ${dimensionValue}`);
  }

  type LineItemGroup = {
    key: string;
    label: string;
    kind: string | null;
    items: InvoiceLineItemLike[];
  };

  // groupLineItems splits invoice line items into render groups: one per
  // cluster (platform-official → tenant-private → marketplace order),
  // plus a "Subscription" bucket for tenant-scoped lines like
  // base_subscription. Mirrors the email template's shape so the
  // dashboard and email match.
  function groupLineItems(items: readonly InvoiceLineItemLike[]): LineItemGroup[] {
    const platformScoped: InvoiceLineItemLike[] = [];
    const byCluster = new SvelteMap<string, LineItemGroup>();
    const order: string[] = [];
    for (const item of items) {
      if (!item.clusterId) {
        platformScoped.push(item);
        continue;
      }
      const existing = byCluster.get(item.clusterId);
      if (existing) {
        existing.items.push(item);
        continue;
      }
      const grp: LineItemGroup = {
        key: `cluster-${item.clusterId}`,
        label: item.clusterName || item.clusterId,
        kind: item.clusterKind ?? null,
        items: [item],
      };
      byCluster.set(item.clusterId, grp);
      order.push(item.clusterId);
    }
    const out: LineItemGroup[] = [];
    for (const kind of ["platform_official", "tenant_private", "third_party_marketplace"]) {
      for (const cid of order) {
        const grp = byCluster.get(cid)!;
        if (grp.kind === kind) out.push(grp);
      }
    }
    for (const cid of order) {
      const grp = byCluster.get(cid)!;
      if (
        grp.kind !== "platform_official" &&
        grp.kind !== "tenant_private" &&
        grp.kind !== "third_party_marketplace"
      ) {
        out.push(grp);
      }
    }
    if (platformScoped.length > 0) {
      out.push({
        key: "subscription",
        label: "Subscription",
        kind: null,
        items: platformScoped,
      });
    }
    return out;
  }

  function supportLabel(level: string | null | undefined) {
    switch ((level ?? "").toLowerCase()) {
      case "":
        return null;
      case "community":
        return "Community support";
      case "basic":
        return "Email support";
      case "priority":
        return "Priority support";
      case "business_hours":
        return "Business-hours support";
      case "dedicated":
        return "Dedicated support";
      default:
        return `${level!.replaceAll("_", " ")} support`;
    }
  }

  function statusLabel(status: string | null | undefined) {
    switch ((status ?? "").toLowerCase()) {
      case "active":
        return "Active";
      case "past_due":
        return "Payment failed";
      case "pending_cancellation":
        return "Cancelled, active until period end";
      case "suspended":
        return "Suspended";
      case "cancelled":
        return "Cancelled";
      case "none":
        return "No subscription";
      default:
        return status || "Active";
    }
  }

  // Icons
  const CreditCardIcon = getIconComponent("CreditCard");
  const CalendarIcon = getIconComponent("Calendar");
  const CheckCircleIcon = getIconComponent("CheckCircle");
  const AlertIcon = getIconComponent("AlertTriangle");
  const ReceiptIcon = getIconComponent("Receipt");
  const SparklesIcon = getIconComponent("Sparkles");
  const GaugeIcon = getIconComponent("Gauge");
  const ArrowUpIcon = getIconComponent("ArrowUp");
  const CoinsIcon = getIconComponent("Coins");
  const CopyIcon = getIconComponent("Copy");

  // Derived: is this a prepaid account that can upgrade?
  const isPrepaid = $derived(billingStatus?.subscription?.billingModel === "prepaid");
  const pendingTier = $derived(billingStatus?.subscription?.pendingTier ?? null);
  const pendingEffectiveAt = $derived(billingStatus?.subscription?.pendingEffectiveAt ?? null);
  const lifecycle = $derived($billingLifecycleStore.data?.billingLifecycle ?? null);
  const pendingReason = $derived(lifecycle?.pendingReason ?? null);
  const pendingTierState = $derived(lifecycle?.pendingTierState ?? null);
  const arrangement = $derived(lifecycle?.operatorGrant ?? null);
  const freeFallback = $derived(lifecycle?.freeFallback ?? null);
  // The base fee this account pays, after any FrameWorks arrangement.
  const currentMonthlyFee = $derived(
    lifecycle?.effectiveBasePrice
      ? moneyNumber(lifecycle.effectiveBasePrice)
      : moneyNumber(currentTier?.basePrice)
  );
  const movingToFree = $derived(freeFallback !== null && freeFallback.stage !== "MOVED");
  // A failed renewal that the customer can still fix before the move date.
  const paymentGrace = $derived(
    freeFallback?.reason === "PAYMENT_FAILED" && freeFallback.stage === "SCHEDULED"
  );
  // Stripe still retries a past-due subscription: a new card in its portal
  // pays it. A cancelled one, or a Mollie mandate, needs a new setup.
  const graceFixInPortal = $derived(
    paymentGrace &&
      billingStatus?.collectionProvider === "stripe" &&
      freeFallback?.providerCancelled === false
  );
  // A move to Free the tenant chose with changeBillingTier; the plan stays
  // until its effective date, and pendingTierState says whether it can be undone.
  const stagedFreeMove = $derived(
    pendingReason === "DOWNGRADE" &&
      freeFallback?.reason === "CANCELLED" &&
      freeFallback.stage !== "MOVED"
  );
  // Purser refuses plan changes once the payment subscription is cancelled
  // or a move is settling its final invoice; until then a new choice replaces
  // a staged downgrade.
  const planLocked = $derived(
    pendingTierState === "FINAL" ||
      pendingTierState === "APPLYING" ||
      (freeFallback !== null &&
        freeFallback.stage !== "MOVED" &&
        (freeFallback.providerCancelled || freeFallback.stage === "APPLYING"))
  );
  const planChoiceNotice = $derived(
    arrangement
      ? "Your plan is arranged by FrameWorks. Contact us to change it."
      : !planLocked
        ? null
        : pendingReason === "DOWNGRADE" && pendingTier
          ? `Your plan changes to ${pendingTier.displayName}${pendingEffectiveAt ? ` on ${formatDate(pendingEffectiveAt)}` : ""}. Choose a new plan after the change.`
          : `Your plan moves to Free${freeFallback ? ` on ${formatDate(freeFallback.at)}` : ""}. Choose a new plan after the move.`
  );
  const showPaymentSetup = $derived(
    isPrepaid || !billingStatus?.collectionReady || (paymentGrace && !graceFixInPortal)
  );
  const recurringBillingProfileNeedsAttention = $derived(
    billingDetails !== null &&
      (!billingDetails.isComplete || billingDetails.taxReviewRequired) &&
      !isPrepaid &&
      billingStatus?.subscription != null &&
      !["cancelled", "ended"].includes(billingStatus.subscription.status) &&
      ["stripe", "mollie"].includes(
        (
          billingStatus.collectionProvider ||
          billingStatus.subscription.paymentMethod ||
          ""
        ).toLowerCase()
      )
  );
</script>

<svelte:head>
  <title>Billing - FrameWorks</title>
</svelte:head>

<div class="h-full flex flex-col">
  <!-- Fixed Page Header -->
  <div class="px-4 sm:px-6 lg:px-8 py-4 border-b border-[hsl(var(--tn-fg-gutter)/0.3)] shrink-0">
    <div class="flex items-center gap-3">
      <CreditCardIcon class="w-5 h-5 text-primary" />
      <div>
        <h1 class="text-xl font-bold text-foreground">Billing</h1>
        <p class="text-sm text-muted-foreground">
          Manage your subscription, usage, and payment information
        </p>
      </div>
    </div>
  </div>

  <!-- Scrollable Content -->
  <div class="flex-1 overflow-y-auto">
    {#if loading}
      <div class="px-4 sm:px-6 lg:px-8 py-6">
        <div class="flex items-center justify-center min-h-64">
          <div class="loading-spinner w-8 h-8"></div>
        </div>
      </div>
    {:else if error}
      <div class="px-4 sm:px-6 lg:px-8 py-6">
        <div class="bg-destructive/20 border border-destructive p-4">
          <p class="text-destructive">{error}</p>
        </div>
      </div>
    {:else}
      <div class="page-transition">
        {#if recurringBillingProfileNeedsAttention}
          <div class="border-y border-warning/50 bg-warning/10 px-4 sm:px-6 lg:px-8 py-4">
            <p class="font-semibold text-warning">
              {billingDetails?.isComplete
                ? "Check your VAT details"
                : "Complete your billing profile"}
            </p>
            <p class="mt-1 text-sm text-muted-foreground">
              {#if billingDetails?.isComplete}
                Your recurring invoices include VAT while your saved billing details require review.
                Check your legal name, address, and any VAT number you supplied.
              {:else}
                Add your legal name, billing email, and complete address for your recurring
                invoices. A VAT or tax identifier is optional and is not treated as verified
                automatically.
              {/if}
            </p>
            <Button
              href={`${resolve("/settings")}#billing-details`}
              variant="outline"
              size="sm"
              class="mt-3"
            >
              Update billing details
            </Button>
          </div>
        {/if}
        <!-- Plan lifecycle banners (full-bleed) -->
        {#if freeFallback}
          <div
            id="update-payment"
            class="border-y px-4 sm:px-6 lg:px-8 py-4 {paymentGrace
              ? 'bg-warning/20 border-warning/50'
              : 'bg-muted/20 border-border/50'}"
          >
            <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div class="flex items-start gap-2">
                <AlertIcon
                  class="w-4 h-4 mt-0.5 shrink-0 {paymentGrace
                    ? 'text-warning'
                    : 'text-muted-foreground'}"
                />
                <div>
                  {#if freeFallback.stage === "MOVED"}
                    <p class="font-semibold">
                      Your account moved to Free on {formatDate(freeFallback.at)}
                    </p>
                    <p class="text-sm text-muted-foreground">
                      A final invoice covers your usage up to the move. Settle any open invoice
                      before choosing a paid plan again.
                    </p>
                  {:else if freeFallback.stage === "APPLYING"}
                    <p class="font-semibold">Moving your account to Free</p>
                    <p class="text-sm text-muted-foreground">
                      The final invoice for your usage up to {formatDate(freeFallback.at)} is being settled.
                      Your streams keep running within the Free plan's limits.
                    </p>
                  {:else if freeFallback.reason === "PAYMENT_FAILED"}
                    <p class="font-semibold text-warning">Payment failed</p>
                    <p class="text-sm text-muted-foreground">
                      Your {currentTier?.displayName ?? "current"} plan stays active until {formatDate(
                        freeFallback.at
                      )}, then moves to Free. {graceFixInPortal
                        ? "Update your card to keep the plan."
                        : "Set up payment again to keep the plan."}
                    </p>
                  {:else if stagedFreeMove}
                    <p class="font-semibold">Moving to Free on {formatDate(freeFallback.at)}</p>
                    <p class="text-sm text-muted-foreground">
                      Your {currentTier?.displayName ?? "current"} plan stays active until then. {pendingTierState ===
                      "SCHEDULED"
                        ? `Choose Keep ${currentTier?.displayName ?? "your plan"} below to stay on it.`
                        : "Your payment subscription is cancelled, so this change can no longer be undone."}
                    </p>
                  {:else}
                    <p class="font-semibold">Subscription cancelled</p>
                    <p class="text-sm text-muted-foreground">
                      Your {currentTier?.displayName ?? "current"} plan stays active until {formatDate(
                        freeFallback.at
                      )}, then moves to Free. Choose a new plan after the move.
                    </p>
                  {/if}
                </div>
              </div>
              {#if paymentGrace}
                <div class="flex flex-wrap gap-2">
                  {#if graceFixInPortal}
                    <Button onclick={openBillingPortal} disabled={portalLoading}>
                      {portalLoading ? "Opening Stripe..." : "Update payment method"}
                    </Button>
                  {:else}
                    <Button onclick={() => showSection("payment-setup")}>Set up payment</Button>
                  {/if}
                  {#if billingStatus && billingStatus.outstandingAmount > 0}
                    <Button variant="outline" onclick={() => showSection("invoices")}
                      >Pay open invoice</Button
                    >
                  {/if}
                </div>
              {/if}
            </div>
          </div>
        {/if}
        {#if arrangement}
          <div
            class="border-y border-accent-purple/50 bg-accent-purple/10 px-4 sm:px-6 lg:px-8 py-4"
          >
            <p class="font-semibold text-accent-purple">
              {arrangement.expiresAt
                ? `Plan arranged by FrameWorks until ${formatDate(arrangement.expiresAt)}`
                : "Plan arranged by FrameWorks"}
            </p>
            <p class="text-sm text-muted-foreground">
              {#if arrangement.basePrice != null}
                Base fee {formatCurrency(arrangement.basePrice, "EUR")} a month.
              {/if}
              {#if arrangement.waiveUsage}
                Usage is metered and shown at no charge.
              {/if}
              {#if arrangement.collection === "invoice"}
                FrameWorks sends invoices to pay by bank transfer.
              {/if}
              {#if arrangement.expiresAt}
                When it ends, the account
                {arrangement.fallbackTierDisplayName
                  ? `returns to the ${arrangement.fallbackTierDisplayName} plan`
                  : `stays on ${currentTier?.displayName ?? "its plan"}`} at the standard price.
              {/if}
              <!-- eslint-disable svelte/no-navigation-without-resolve -->
              <a
                href={contactURL}
                class="text-primary hover:underline"
                target="_blank"
                rel="noopener">Contact us</a
              >
              <!-- eslint-enable svelte/no-navigation-without-resolve -->
              to change it.
            </p>
          </div>
        {/if}
        {#if molliePendingTierId}
          <div class="border-y border-info/50 bg-info/10 px-4 sm:px-6 lg:px-8 py-4">
            <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <p class="text-sm">
                Mollie is still confirming your first payment. Bank payments can take a few minutes.
                Your paid plan starts once Mollie confirms it.
              </p>
              <Button
                variant="outline"
                disabled={setupLoadingProvider !== null}
                onclick={() =>
                  handleSetupReturn(
                    new URLSearchParams({ setup: "mollie", tier: molliePendingTierId ?? "" })
                  )}
              >
                {setupLoadingProvider === "mollie" ? "Checking..." : "Check again"}
              </Button>
            </div>
          </div>
        {/if}

        <!-- Current Subscription Status - GridSeam metrics -->
        {#if billingStatus}
          <GridSeam cols={4} stack="2x2" surface="panel" flush={true} class="mb-0">
            <div>
              <DashboardMetricCard
                icon={CreditCardIcon}
                iconColor="text-primary"
                value={currentTier?.displayName || "Free"}
                valueColor="text-foreground"
                label="Current Plan"
              />
            </div>
            <div>
              <DashboardMetricCard
                icon={CheckCircleIcon}
                iconColor={billingStatus.billingStatus === "active"
                  ? "text-success"
                  : "text-warning"}
                value={statusLabel(billingStatus.billingStatus)}
                valueColor={getStatusColor(billingStatus.billingStatus)}
                label="Status"
              />
            </div>
            <div>
              {#if movingToFree && freeFallback}
                <DashboardMetricCard
                  icon={CalendarIcon}
                  iconColor="text-warning"
                  value={formatDate(freeFallback.at)}
                  valueColor="text-warning"
                  label="Moves to Free"
                />
              {:else}
                <DashboardMetricCard
                  icon={CalendarIcon}
                  iconColor="text-info"
                  value={formatDate(billingStatus.nextBillingDate)}
                  valueColor="text-foreground"
                  label="Next Billing"
                />
              {/if}
            </div>
            <div>
              <DashboardMetricCard
                icon={CreditCardIcon}
                iconColor="text-muted-foreground"
                value={formatCurrency(currentMonthlyFee, currentTier?.currency || "EUR")}
                valueColor="text-foreground"
                label="Monthly Cost"
              />
            </div>
          </GridSeam>

          <!-- Outstanding Balance Alert -->
          {#if billingStatus.outstandingAmount > 0}
            <div class="bg-warning/20 border-y border-warning px-4 sm:px-6 lg:px-8 py-4">
              <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                <p class="text-warning font-semibold">
                  Outstanding Balance: {formatCurrency(
                    billingStatus.outstandingAmount,
                    billingStatus.currency
                  )}
                </p>
                <p class="text-sm text-muted-foreground">
                  {availablePaymentMethods.size > 0
                    ? "Choose the invoice and payment method below."
                    : "No payment methods are currently configured."}
                </p>
              </div>
            </div>
          {/if}
          {#if invoiceCryptoPayment}
            <div class="border-y border-success/60 bg-success/10 px-4 sm:px-6 lg:px-8 py-4">
              <div class="flex flex-col gap-3">
                <div class="flex items-center gap-2">
                  <CoinsIcon class="w-4 h-4 text-success" />
                  <p class="font-semibold">
                    Send {invoiceCryptoPayment.expectedAmountToken}
                    {invoiceCryptoPayment.asset}
                    on {invoiceCryptoPayment.network}
                  </p>
                </div>
                <p class="text-xs text-muted-foreground">
                  Locked at ${invoiceCryptoPayment.quotedPriceUsd}/{invoiceCryptoPayment.asset}
                  ({invoiceCryptoPayment.quoteSource}). Quote valid until {formatDate(
                    invoiceCryptoPayment.expiresAt
                  )}.
                </p>
                <div
                  class="flex items-center gap-2 p-3 bg-muted/30 rounded-md font-mono text-sm break-all"
                >
                  <span class="flex-1">{invoiceCryptoPayment.walletAddress}</span>
                  <Button variant="ghost" size="sm" onclick={copyInvoiceCryptoAddress}>
                    <CopyIcon class="w-4 h-4" />
                  </Button>
                </div>
              </div>
            </div>
          {/if}
        {/if}

        <!-- Main Content Grid -->
        <div class="dashboard-grid">
          <!-- Available Plans Slab -->
          {#if availableTiers.length > 0}
            <div class="slab col-span-full">
              <div class="slab-header">
                <div class="flex items-center gap-2">
                  <SparklesIcon class="w-4 h-4 text-accent-purple" />
                  <h3>Available Plans</h3>
                </div>
              </div>
              <div class="slab-body--padded">
                {#if planChoiceNotice}
                  <p class="mb-4 text-sm text-muted-foreground" data-testid="plan-choice-notice">
                    {planChoiceNotice}
                  </p>
                {/if}
                {#if currentTier?.tierName === "payg"}
                  <p
                    class="mb-4 text-sm text-muted-foreground"
                    data-testid="payg-exhaustion-policy"
                  >
                    When your PAYG credit is exhausted, eligible verified accounts return to Free
                    and its limits after paid usage settles. Existing recordings keep their expiry
                    dates. The next settled funding enables PAYG again unless you explicitly choose
                    Free.
                  </p>
                {/if}
                {#if isFreeTier(currentTier)}
                  <p class="mb-4 text-sm text-muted-foreground" data-testid="funding-preference">
                    {billingStatus?.subscription?.automaticPrepaidUsage
                      ? "Confirmed funding activates PAYG with its own usage prices. Free allowances stay with the Free phase. Until billing shows PAYG, Free limits still apply; use the PAYG button to retry activation."
                      : "Free and its usage limits remain active. Your credit is retained; choose Use balance for PAYG when you want to pay for usage."}
                  </p>
                {/if}
                <div class="grid grid-cols-1 md:grid-cols-3 gap-4">
                  {#each availableTiers as tier (tier.id ?? tier.tierName ?? tier.displayName)}
                    <div
                      class="p-4 border border-border/50 bg-muted/10 {currentTier?.id === tier.id
                        ? 'ring-2 ring-primary'
                        : ''}"
                    >
                      <h4 class="text-lg font-semibold mb-2">{tier.displayName}</h4>
                      <div class="text-2xl font-bold text-primary mb-2">
                        {#if tier.tierName === "payg"}
                          <span class="text-lg">Pay for usage from your balance</span>
                        {:else if tier.isEnterprise}
                          <span class="text-lg">Contact us</span>
                        {:else}
                          {formatCurrency(tier.basePrice, tier.currency)}
                          <span class="text-sm text-muted-foreground font-normal"
                            >/{tier.billingPeriod || "month"}</span
                          >
                        {/if}
                      </div>

                      {#if tier.tierName === "payg"}
                        <div class="mb-4 space-y-1 text-sm" data-testid="payg-usage-prices">
                          {#each tier.pricingRules ?? [] as rule (rule.meter)}
                            {@const unit = paygRateUnit(rule)}
                            {#if unit}
                              <p>{formatUnitPrice(rule.unitPrice, rule.currency)} per {unit}</p>
                            {/if}
                          {/each}
                          <!-- eslint-disable svelte/no-navigation-without-resolve -- prices are hosted on the external marketing site -->
                          <a
                            class="text-primary underline"
                            href={pricingURL}
                            target="_blank"
                            rel="noopener noreferrer">Review all usage prices</a
                          >
                          <!-- eslint-enable svelte/no-navigation-without-resolve -->
                          <p class="text-xs text-muted-foreground">
                            Free plan allowances do not carry into PAYG.
                          </p>
                        </div>
                      {/if}
                      {#if tier.description}
                        <p class="text-sm text-muted-foreground mb-4">{tier.description}</p>
                      {/if}

                      {#if tier.features}
                        <ul class="space-y-1 mb-4 text-sm">
                          {#if tier.features.processingCustomizable}
                            <li class="flex items-center">
                              <span class="text-success mr-2">✓</span> Custom processing profiles
                            </li>
                          {/if}
                          {#if supportLabel(tier.supportLevel)}
                            <li class="flex items-center">
                              <span class="text-info mr-2">●</span>
                              {supportLabel(tier.supportLevel)}
                            </li>
                          {/if}
                        </ul>
                      {/if}

                      {#if currentTier?.id === tier.id}
                        <div
                          class="w-full text-center py-2 text-sm text-muted-foreground border-t border-border/30 mt-4"
                        >
                          Current Plan
                        </div>
                        {#if isFreeTier(currentTier) && billingStatus?.subscription?.automaticPrepaidUsage && !planChoiceNotice}
                          <Button
                            class="w-full mt-3"
                            variant="outline"
                            disabled={changeTierLoadingId !== null}
                            onclick={activateFreeAccount}>Keep Free limits</Button
                          >
                        {/if}
                        {#if pendingTier}
                          <div
                            class="mt-3 border border-warning/50 bg-warning/10 px-3 py-2 text-xs text-warning"
                          >
                            {#if pendingReason === "TIER_UPGRADE"}
                              Your upgrade to {pendingTier.displayName} is being completed. Retrying the
                              upgrade will not start another purchase.
                            {:else if pendingReason === "STRIPE_CHECKOUT"}
                              Checkout for {pendingTier.displayName} is awaiting completion.
                            {:else if pendingTierState === "FINAL"}
                              Move to {pendingTier.displayName} confirmed for {formatDate(
                                pendingEffectiveAt
                              )}. Your payment subscription is cancelled, so this change can no
                              longer be undone.
                            {:else if pendingTierState === "APPLYING"}
                              Applying your change to {pendingTier.displayName} with the invoice that
                              just closed.
                            {:else}
                              Moving to {pendingTier.displayName} on {pendingEffectiveAt
                                ? formatDate(pendingEffectiveAt)
                                : "period end"}. You keep {tier.displayName} until then.
                            {/if}
                          </div>
                          {#if pendingReason === "DOWNGRADE" && pendingTierState === "SCHEDULED" && !arrangement}
                            <Button
                              class="w-full mt-3"
                              variant="outline"
                              disabled={changeTierLoadingId !== null}
                              onclick={keepCurrentTier}
                            >
                              {changeTierLoadingId === tier.id
                                ? "Updating..."
                                : `Keep ${tier.displayName}`}
                            </Button>
                          {/if}
                        {/if}
                      {:else if tier.tierName === "payg" && isFreeTier(currentTier) && !planChoiceNotice}
                        <Button
                          class="w-full mt-4"
                          disabled={changeTierLoadingId !== null}
                          onclick={enableFundedUsage}>Use balance for PAYG</Button
                        >
                      {:else if !isPrepaid && (tier.tierLevel ?? 0) >= 1}
                        <Button
                          class="w-full mt-4"
                          variant={(tier.tierLevel ?? 0) > (currentTier?.tierLevel ?? 0)
                            ? "default"
                            : "outline"}
                          disabled={changeTierLoadingId !== null || planChoiceNotice !== null}
                          onclick={() => chooseTier(tier)}
                        >
                          {#if changeTierLoadingId === tier.id}
                            Updating...
                          {:else if (tier.tierLevel ?? 0) > (currentTier?.tierLevel ?? 0)}
                            Upgrade
                          {:else if isFreeTier(tier)}
                            Move to Free
                          {:else}
                            Downgrade
                          {/if}
                        </Button>
                      {/if}
                    </div>
                  {/each}
                </div>
              </div>
            </div>
          {/if}

          <!-- Prepaid Balance -->
          <PrepaidBalanceWidget
            billingModel={billingStatus?.subscription?.billingModel}
            suspended={billingStatus?.billingStatus === "suspended"}
          />

          <!-- Provider-confirmed paid-plan setup -->
          {#if showPaymentSetup && $auth.user?.email}
            <div class="slab" id="payment-setup">
              <div class="slab-header">
                <div class="flex items-center gap-2">
                  <ArrowUpIcon class="w-4 h-4 text-success" />
                  <h3>
                    {isPrepaid
                      ? "Upgrade to Postpaid"
                      : paymentGrace
                        ? "Set Up Payment Again"
                        : "Activate a Paid Plan"}
                  </h3>
                </div>
              </div>
              <div class="slab-body--padded">
                {#if isPrepaid && $auth.user?.is_verified}
                  <div class="mb-4 border border-border bg-muted/30 p-3 text-sm">
                    <p class="font-medium">Want the Free monthly plan instead?</p>
                    <p class="mt-1 text-muted-foreground">
                      Free keeps itemized monthly usage statements at €0 and does not require
                      billing details or a payment method.
                    </p>
                    <Button
                      class="mt-3"
                      variant="outline"
                      onclick={activateFreeAccount}
                      disabled={changeTierLoadingId !== null}
                    >
                      {changeTierLoadingId ? "Activating..." : "Activate Free"}
                    </Button>
                  </div>
                {/if}
                <p class="text-sm text-muted-foreground mb-4">
                  {isPrepaid
                    ? "You're currently on prepaid billing. Choose a provider and complete its hosted setup before monthly postpaid billing is activated."
                    : paymentGrace
                      ? `Your last payment failed. Choose your plan and a provider to set up payment before ${formatDate(freeFallback?.at)}, and your plan continues.`
                      : "Your Free account does not need a payment method. To activate a paid tier, choose a provider and complete its hosted collection setup first."}
                </p>
                {#if !billingDetails?.isComplete && !recurringBillingProfileNeedsAttention}
                  <div class="mb-4 border border-warning/50 bg-warning/10 p-3 text-sm">
                    <p class="font-medium text-warning">Billing details required</p>
                    <p class="mt-1 text-muted-foreground">
                      Add a billing email and complete address before starting provider setup. A VAT
                      or tax identifier is optional and is not treated as verified automatically.
                    </p>
                    <div class="mt-3">
                      <BillingDetailsForm
                        idPrefix="planSetup"
                        requireComplete
                        onSaved={async () => {
                          await billingDetailsStore.fetch({ policy: "NetworkOnly" });
                          toast.success("Billing details saved. Choose how you want to pay.");
                        }}
                      />
                    </div>
                  </div>
                {/if}
                {#if availableTiers.length > 0}
                  <div class="space-y-2">
                    <label for="tierSelect" class="text-sm font-medium text-muted-foreground"
                      >Select a tier:</label
                    >
                    <select
                      id="tierSelect"
                      bind:value={selectedTierId}
                      class="w-full p-2 border border-input rounded-md bg-background text-foreground"
                    >
                      <option value="">Choose a tier...</option>
                      {#each availableTiers.filter((tier) => tier.tierLevel >= 1 && tier.basePrice > 0 && !tier.isEnterprise) as tier (tier.id)}
                        <option value={tier.id}>
                          {tier.displayName} - {formatCurrency(tier.basePrice, tier.currency)}/month
                        </option>
                      {/each}
                    </select>
                  </div>
                {:else}
                  <p class="text-sm text-muted-foreground">Loading billing tiers...</p>
                {/if}
                {#if availableSetupProviders.has("mollie")}
                  <div class="mt-4 space-y-2">
                    <label for="mollieMethod" class="text-sm font-medium text-muted-foreground"
                      >Mollie first-payment method:</label
                    >
                    <select
                      id="mollieMethod"
                      bind:value={mollieFirstPaymentMethod}
                      class="w-full p-2 border border-input rounded-md bg-background text-foreground"
                    >
                      <option value="creditcard">Credit card</option>
                      <option value="ideal">iDEAL</option>
                      <option value="bancontact">Bancontact</option>
                    </select>
                  </div>
                {/if}
              </div>
              <div class="slab-actions flex flex-wrap gap-2">
                {#if availableSetupProviders.has("stripe")}
                  <Button
                    onclick={() => startPostpaidSetup("stripe")}
                    disabled={setupLoadingProvider !== null ||
                      !selectedTierId ||
                      !billingDetails?.isComplete}
                  >
                    {setupLoadingProvider === "stripe" ? "Opening Stripe..." : "Set up with Stripe"}
                  </Button>
                {/if}
                {#if availableSetupProviders.has("mollie")}
                  <Button
                    variant="outline"
                    onclick={() => startPostpaidSetup("mollie")}
                    disabled={setupLoadingProvider !== null ||
                      !selectedTierId ||
                      !billingDetails?.isComplete}
                  >
                    {setupLoadingProvider === "mollie" ? "Opening Mollie..." : "Set up with Mollie"}
                  </Button>
                {/if}
                {#if availableSetupProviders.size === 0}
                  <p class="text-sm text-muted-foreground">
                    No postpaid provider is fully configured. Continue using prepaid billing or
                    contact support.
                  </p>
                {/if}
              </div>
            </div>
          {/if}

          <!-- Usage Link Slab -->
          <div class="slab">
            <div class="slab-header">
              <div class="flex items-center gap-2">
                <GaugeIcon class="w-4 h-4 text-primary" />
                <h3>Usage & Costs</h3>
              </div>
            </div>
            <div class="slab-body--padded">
              <p class="text-sm text-muted-foreground mb-4">
                Track your streaming hours, bandwidth consumption, and see what it's costing you.
              </p>
              <Button href={resolve("/analytics/usage")} variant="default" class="w-full gap-2">
                <GaugeIcon class="w-4 h-4" />
                View Usage & Costs
              </Button>
            </div>
          </div>

          {#if billingDocuments.length > 0}
            <div class="slab col-span-full">
              <div class="slab-header">
                <div class="flex items-center gap-2">
                  <ReceiptIcon class="w-4 h-4 text-info" />
                  <h3>Billing documents</h3>
                </div>
              </div>
              <div class="slab-body--flush overflow-x-auto">
                <table class="w-full text-sm">
                  <thead>
                    <tr class="border-b border-border/50 text-muted-foreground">
                      <th class="text-left py-3 px-4">Document</th>
                      <th class="text-left py-3 px-4">Number</th>
                      <th class="text-left py-3 px-4">Amount</th>
                      <th class="text-left py-3 px-4">Status</th>
                      <th class="text-right py-3 px-4">Download</th>
                    </tr>
                  </thead>
                  <tbody>
                    {#each billingDocuments as document (`${document.kind}:${document.id}`)}
                      <tr class="border-b border-border/30">
                        <td class="py-3 px-4">{billingDocumentLabel(document.kind)}</td>
                        <td class="py-3 px-4 font-mono">{document.document_number}</td>
                        <td class="py-3 px-4">
                          {formatCurrency(document.amount_cents / 100, document.currency)}
                          {#if document.eur_amount_cents != null && formatEcbRate(document.currency, document.units_per_eur, document.fx_reference_date)}
                            <p class="text-xs text-muted-foreground">
                              {formatCurrency(document.eur_amount_cents / 100, "EUR")} at {formatEcbRate(
                                document.currency,
                                document.units_per_eur,
                                document.fx_reference_date
                              )}
                            </p>
                          {/if}
                        </td>
                        <td class="py-3 px-4">
                          <span class="px-2 py-1 text-xs {getStatusColor(document.status)}">
                            {document.status}
                          </span>
                        </td>
                        <td class="py-3 px-4 text-right">
                          <Button size="sm" variant="outline" href={billingDocumentURL(document)}>
                            Download
                          </Button>
                        </td>
                      </tr>
                    {/each}
                  </tbody>
                </table>
              </div>
            </div>
          {/if}

          <!-- Recent Invoices Slab -->
          {#if invoices.length > 0}
            <div class="slab col-span-full" id="invoices">
              <div class="slab-header">
                <div class="flex items-center gap-2">
                  <ReceiptIcon class="w-4 h-4 text-info" />
                  <h3>Invoices</h3>
                </div>
              </div>
              <div class="slab-body--flush overflow-x-auto">
                <table class="w-full text-sm">
                  <thead>
                    <tr class="border-b border-border/50 text-muted-foreground">
                      <th class="text-left py-3 px-4 w-8"></th>
                      <th class="text-left py-3 px-4">Invoice ID</th>
                      <th class="text-left py-3 px-4">Amount</th>
                      <th class="text-left py-3 px-4">Status</th>
                      <th class="text-left py-3 px-4">Due Date</th>
                      <th class="text-left py-3 px-4">Created</th>
                      <th class="text-right py-3 px-4">Payment</th>
                    </tr>
                  </thead>
                  <tbody>
                    {#each invoices as invoice (invoice.id)}
                      {@const charge = invoiceChargeDisplay(invoice)}
                      <tr
                        id={`invoice-${invoice.id}`}
                        class="border-b border-border/30 cursor-pointer hover:bg-muted/20 transition-colors"
                        onclick={() => toggleInvoiceExpand(invoice.id)}
                      >
                        <td class="py-3 px-4 text-center">
                          <span
                            class="text-muted-foreground text-xs transition-transform inline-block {expandedInvoiceId ===
                            invoice.id
                              ? 'rotate-90'
                              : ''}">▶</span
                          >
                        </td>
                        <td class="py-3 px-4 font-mono">{invoice.id}</td>
                        <td class="py-3 px-4">
                          {charge.charged}
                          {#if charge.eurNote}
                            <p class="text-xs text-muted-foreground">{charge.eurNote}</p>
                          {/if}
                        </td>
                        <td class="py-3 px-4">
                          <span class="px-2 py-1 text-xs {getStatusColor(invoice.status)}"
                            >{invoice.status}</span
                          >
                        </td>
                        <td class="py-3 px-4">{formatDate(invoice.dueDate)}</td>
                        <td class="py-3 px-4">{formatDate(invoice.createdAt)}</td>
                        <td class="py-3 px-4">
                          {#if invoice.status === "PENDING" || invoice.status === "OVERDUE"}
                            <div class="flex justify-end gap-2">
                              {#if paymentMethodAvailable(PaymentMethod.CARD)}
                                <Button
                                  size="sm"
                                  disabled={paymentLoadingInvoiceId !== null}
                                  onclick={(event) => {
                                    event.stopPropagation();
                                    createPayment(invoice.id, PaymentMethod.CARD);
                                  }}
                                >
                                  {paymentLoadingInvoiceId === invoice.id
                                    ? "Opening..."
                                    : "Pay by card"}
                                </Button>
                              {/if}
                              {#if paymentMethodAvailable(PaymentMethod.CRYPTO_USDC)}
                                <Button
                                  size="sm"
                                  variant="outline"
                                  disabled={paymentLoadingInvoiceId !== null}
                                  onclick={(event) => {
                                    event.stopPropagation();
                                    createPayment(invoice.id, PaymentMethod.CRYPTO_USDC);
                                  }}>USDC</Button
                                >
                              {/if}
                              {#if paymentMethodAvailable(PaymentMethod.CRYPTO_ETH)}
                                <Button
                                  size="sm"
                                  variant="outline"
                                  disabled={paymentLoadingInvoiceId !== null}
                                  onclick={(event) => {
                                    event.stopPropagation();
                                    createPayment(invoice.id, PaymentMethod.CRYPTO_ETH);
                                  }}>ETH</Button
                                >
                              {/if}
                            </div>
                          {/if}
                        </td>
                      </tr>
                      {#if expandedInvoiceId === invoice.id && invoice.lineItems?.length}
                        <tr class="bg-muted/10">
                          <td colspan="7" class="py-4 px-8">
                            <p
                              class="text-xs font-semibold text-muted-foreground uppercase tracking-wide mb-3"
                            >
                              Charges
                            </p>
                            {#each groupLineItems(invoice.lineItems) as group (`${invoice.id}-${group.key}`)}
                              <div class="mb-4 last:mb-0">
                                <div class="flex items-center gap-2 mb-2">
                                  <span class="text-sm font-semibold">{group.label}</span>
                                  {#if group.kind === "platform_official"}
                                    <span
                                      class="px-2 py-0.5 text-[10px] font-medium rounded-full bg-blue-50 text-blue-700"
                                      >Platform</span
                                    >
                                  {:else if group.kind === "tenant_private"}
                                    <span
                                      class="px-2 py-0.5 text-[10px] font-medium rounded-full bg-emerald-50 text-emerald-700"
                                      >Self-hosted</span
                                    >
                                  {:else if group.kind === "third_party_marketplace"}
                                    <span
                                      class="px-2 py-0.5 text-[10px] font-medium rounded-full bg-purple-50 text-purple-700"
                                      >Marketplace</span
                                    >
                                  {/if}
                                </div>
                                <table class="w-full text-sm">
                                  <thead>
                                    <tr class="text-xs text-muted-foreground">
                                      <th class="text-left py-1">Item</th>
                                      <th class="text-right py-1">Qty</th>
                                      <th class="text-right py-1">Unit Price</th>
                                      <th class="text-right py-1">Total</th>
                                    </tr>
                                  </thead>
                                  <tbody>
                                    {#each group.items as item (`${invoice.id}-${item.lineKey}`)}
                                      {@const amountDisplay = invoiceLineAmountDisplay(
                                        moneyNumber(item.total),
                                        item.pricingSource
                                      )}
                                      <tr
                                        class="border-t border-border/20"
                                        class:text-muted-foreground={moneyNumber(item.total) === 0}
                                      >
                                        <td class="py-2">
                                          <div>{item.description}</div>
                                          {#if lineItemDimensions(item.dimensions).length}
                                            <div class="text-[10px] text-muted-foreground">
                                              {lineItemDimensions(item.dimensions).join(" · ")}
                                            </div>
                                          {/if}
                                          {#if item.pricingLabel}
                                            <div class="text-[10px] text-muted-foreground">
                                              {item.pricingLabel}
                                            </div>
                                          {/if}
                                        </td>
                                        <td class="py-2 text-right font-mono">
                                          {item.quantity}{item.unit ? ` ${item.unit}` : ""}
                                        </td>
                                        <td class="py-2 text-right font-mono"
                                          >{formatUnitPrice(
                                            item.unitPrice,
                                            item.currency || invoice.currency
                                          )}</td
                                        >
                                        <td class="py-2 text-right font-mono font-semibold">
                                          {#if amountDisplay.kind === "included"}
                                            <span
                                              class="px-2 py-0.5 text-[10px] font-medium rounded-full bg-emerald-50 text-emerald-700"
                                              >{amountDisplay.badge}</span
                                            >
                                          {:else if amountDisplay.kind === "waived"}
                                            <span
                                              class="px-2 py-0.5 text-[10px] font-medium rounded-full bg-muted text-foreground"
                                              title={amountDisplay.title}
                                              >{amountDisplay.badge}</span
                                            >
                                          {:else}
                                            {formatCurrency(
                                              item.total,
                                              item.currency || invoice.currency
                                            )}
                                          {/if}
                                        </td>
                                      </tr>
                                    {/each}
                                  </tbody>
                                </table>
                              </div>
                            {/each}
                            {#if moneyNumber(invoice.prepaidCreditApplied) > 0}
                              <table class="w-full text-sm border-t border-border/40 mt-2 pt-2">
                                <tbody>
                                  <tr>
                                    <td class="py-2">Prepaid credit applied</td>
                                    <td class="py-2 text-right font-mono"
                                      >-{formatCurrency(
                                        invoice.prepaidCreditApplied,
                                        invoice.currency
                                      )}</td
                                    >
                                  </tr>
                                </tbody>
                              </table>
                            {/if}
                            {#if moneyNumber(invoice.grossMeteredAmount) > 0 && moneyNumber(invoice.meteredAmount) === 0}
                              <div
                                class="mt-2 pt-2 border-t border-border/40 text-xs text-emerald-700"
                              >
                                Metered usage would have cost {formatCurrency(
                                  invoice.grossMeteredAmount,
                                  invoice.currency
                                )}; usage charges were waived. Metered total: {formatCurrency(
                                  0,
                                  invoice.currency
                                )}.
                              </div>
                            {/if}
                          </td>
                        </tr>
                      {/if}
                    {/each}
                  </tbody>
                </table>
              </div>
            </div>
          {:else}
            <div class="slab col-span-full">
              <div class="slab-body--padded">
                <EmptyState
                  iconName="Receipt"
                  title="No invoices yet"
                  description="Your invoices and payment history will appear here once you have billing activity."
                />
              </div>
            </div>
          {/if}

          {#if recentPayments.length > 0}
            <div class="slab col-span-full">
              <div class="slab-header">
                <div class="flex items-center gap-2">
                  <CreditCardIcon class="w-4 h-4 text-info" />
                  <h3>Payment History</h3>
                </div>
              </div>
              <div class="slab-body--flush overflow-x-auto">
                <table class="w-full text-sm">
                  <thead>
                    <tr class="border-b border-border/50 text-muted-foreground">
                      <th class="text-left py-3 px-4">Created</th>
                      <th class="text-left py-3 px-4">Invoice</th>
                      <th class="text-left py-3 px-4">Method</th>
                      <th class="text-right py-3 px-4">Amount</th>
                      <th class="text-left py-3 px-4">Status</th>
                      <th class="text-right py-3 px-4">Action</th>
                    </tr>
                  </thead>
                  <tbody>
                    {#each recentPayments as payment (payment.id)}
                      <tr class="border-b border-border/30">
                        <td class="py-3 px-4">{formatDate(payment.createdAt)}</td>
                        <td class="py-3 px-4">
                          <button
                            type="button"
                            class="font-mono text-left hover:text-primary"
                            onclick={() => {
                              expandedInvoiceId = payment.invoiceId;
                              document
                                .getElementById(`invoice-${payment.invoiceId}`)
                                ?.scrollIntoView({ block: "center" });
                            }}
                          >
                            {payment.invoiceId}
                          </button>
                        </td>
                        <td class="py-3 px-4 uppercase">{payment.method.replaceAll("_", " ")}</td>
                        <td class="py-3 px-4 text-right font-mono">
                          {formatCurrency(payment.amount, payment.currency)}
                          {#if formatEurConversion(payment.conversion)}
                            <p class="text-xs text-muted-foreground font-sans">
                              {formatEurConversion(payment.conversion)}
                            </p>
                          {/if}
                        </td>
                        <td class="py-3 px-4">
                          <span class="px-2 py-1 text-xs {getStatusColor(payment.status)}">
                            {payment.status}
                          </span>
                        </td>
                        <td class="py-3 px-4 text-right">
                          {#if payment.status.toLowerCase() === "failed" && invoiceIsPayable(payment.invoiceId)}
                            <Button
                              size="sm"
                              variant="outline"
                              disabled={paymentLoadingInvoiceId !== null}
                              onclick={() => retryPayment(payment.invoiceId, payment.method)}
                            >
                              Retry
                            </Button>
                          {:else if payment.status.toLowerCase() === "pending"}
                            <span class="text-xs text-muted-foreground">Processing</span>
                          {:else}
                            <span class="text-xs text-muted-foreground">—</span>
                          {/if}
                        </td>
                      </tr>
                    {/each}
                  </tbody>
                </table>
              </div>
            </div>
          {/if}
        </div>
      </div>
    {/if}
  </div>
</div>

<Dialog
  open={tierDialog !== null}
  onOpenChange={(value) => {
    if (!value) tierDialog = null;
  }}
>
  <DialogContent
    class="max-w-lg rounded-none border-[hsl(var(--tn-fg-gutter)/0.3)] bg-background p-0 gap-0 overflow-hidden"
  >
    {#if tierDialog && tierDialogFacts}
      <DialogHeader class="slab-header text-left space-y-1">
        <DialogTitle class="uppercase tracking-wide text-sm font-semibold text-muted-foreground">
          {tierDialogFacts.isDowngrade
            ? tierDialogFacts.toFree
              ? "Move to Free"
              : `Move to ${tierDialog.displayName}`
            : `Upgrade to ${tierDialog.displayName}`}
        </DialogTitle>
        <DialogDescription class="text-xs text-muted-foreground/70">
          From {currentTier?.displayName} at {tierDialogFacts.currentFee} a month.
        </DialogDescription>
      </DialogHeader>
      <div class="slab-body--padded">
        <dl class="space-y-3 text-sm">
          {#if tierDialogFacts.isDowngrade}
            {#if tierDialogFacts.toFree}
              {#if cancellationReviewLoading}<p role="status">
                  Preparing your cancellation review…
                </p>{/if}
              {#if cancellationReviewError}<p role="alert" class="text-destructive">
                  {cancellationReviewError}
                </p>{/if}
              {#if cancellationReview}
                <div>
                  <dt class="font-medium">Due now · cash refund · wallet credit</dt>
                  <dd>
                    {formatCents(cancellationReview.dueNowMinor, cancellationReview.currency)} · {formatCents(
                      cancellationReview.refundNowMinor,
                      cancellationReview.currency
                    )} · {formatCents(
                      cancellationReview.walletCreditNowMinor,
                      cancellationReview.currency
                    )}
                  </dd>
                </div>
                <p class="text-muted-foreground">{cancellationReview.futureUsageMessage}</p>
                <p class="text-xs text-muted-foreground">
                  Effective {formatDate(cancellationReview.effectiveAt)}. This review expires {formatDate(
                    cancellationReview.expiresAt
                  )}. If billing changes, review again before confirming.
                </p>
              {/if}
            {/if}
            <div>
              <dt class="font-medium">When</dt>
              <dd class="text-muted-foreground">
                {tierDialogFacts.effectiveAt
                  ? formatDate(tierDialogFacts.effectiveAt)
                  : "At the end of the current billing period"}. You keep {currentTier?.displayName} and
                its limits until then.
              </dd>
            </div>
            <div>
              <dt class="font-medium">New monthly fee</dt>
              <dd class="text-muted-foreground">{tierDialogFacts.newFee} from that date.</dd>
            </div>
            <div>
              <dt class="font-medium">Changing your mind</dt>
              <dd class="text-muted-foreground">
                {#if tierDialogFacts.finalAt}
                  Choose {currentTier?.displayName} again before {formatDate(
                    tierDialogFacts.finalAt
                  )}
                  to keep it. After that your payment subscription is cancelled and the move is final.
                {:else}
                  Choose {currentTier?.displayName} again before the move to keep it.
                {/if}
              </dd>
            </div>
            {#if tierDialogFacts.toFree}
              <div data-testid="free-to-payg-steps">
                <dt class="font-medium">Using PAYG instead</dt>
                <dd class="text-muted-foreground">
                  Choosing Free turns off automatic PAYG. Your wallet credit stays in your account,
                  but Free limits apply even if you add more. After the move to Free, choose Use
                  balance for PAYG on this page. Existing credit can pay for usage, so you don't
                  need another payment if you have enough. Free limits apply until billing shows
                  PAYG.
                </dd>
              </div>
            {/if}
          {:else}
            <div>
              <dt class="font-medium">When</dt>
              <dd class="text-muted-foreground">
                Today. A new monthly billing period starts with the upgrade.
              </dd>
            </div>
            <div>
              <dt class="font-medium">New monthly fee</dt>
              <dd class="text-muted-foreground">
                {tierDialogFacts.newFee}, collected now through your payment provider.
                {#if currentMonthlyFee > 0}
                  The unused part of the {tierDialogFacts.currentFee} you already paid this period reduces
                  it; it is never refunded as cash or added to your balance.
                {/if}
              </dd>
            </div>
            <div>
              <dt class="font-medium">Usage so far</dt>
              <dd class="text-muted-foreground">
                Billed on its own invoice at {currentTier?.displayName} rates.
              </dd>
            </div>
          {/if}
        </dl>
      </div>
      <DialogFooter class="slab-actions slab-actions--row gap-0">
        <Button
          type="button"
          variant="ghost"
          class="rounded-none h-12 flex-1 border-r border-[hsl(var(--tn-fg-gutter)/0.3)] text-muted-foreground hover:text-foreground"
          onclick={() => (tierDialog = null)}
        >
          Cancel
        </Button>
        <Button
          type="button"
          variant="ghost"
          class="rounded-none h-12 flex-1 text-primary hover:text-primary/80"
          onclick={confirmTierChange}
          disabled={tierDialogFacts.toFree &&
            tierDialogFacts.isDowngrade &&
            (cancellationReviewLoading || !cancellationReview)}
        >
          {tierDialogFacts.isDowngrade
            ? tierDialogFacts.toFree
              ? "Move to Free"
              : "Schedule change"
            : "Upgrade now"}
        </Button>
      </DialogFooter>
    {/if}
  </DialogContent>
</Dialog>
