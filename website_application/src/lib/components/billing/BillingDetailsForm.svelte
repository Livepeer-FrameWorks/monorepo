<script module lang="ts">
  export interface BillingDetailsState {
    customerType: string;
    email: string;
    name: string;
    company: string;
    vatNumber: string;
    street: string;
    city: string;
    state: string;
    postalCode: string;
    country: string;
    isComplete: boolean;
    // Derived by Purser from the billing country; not editable here.
    presentmentCurrency: string;
  }
</script>

<script lang="ts">
  import { onMount } from "svelte";
  import { GetBillingDetailsStore, UpdateBillingDetailsStore } from "$houdini";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { Select, SelectTrigger, SelectContent, SelectItem } from "$lib/components/ui/select";
  import { countryNames } from "$lib/utils/country-names";

  let {
    saveLabel = "Save Billing Details",
    idPrefix = "billing",
    requireComplete = false,
    busy = false,
    onLoaded,
    onSaved,
  }: {
    saveLabel?: string;
    /** Keeps the field ids apart where a page shows the form more than once. */
    idPrefix?: string;
    /** Refuses to save until the details are enough for an invoice. */
    requireComplete?: boolean;
    /** The page is continuing with what the saved details were needed for. */
    busy?: boolean;
    onLoaded?: (details: BillingDetailsState) => void;
    onSaved?: (details: BillingDetailsState) => void | Promise<void>;
  } = $props();

  const query = new GetBillingDetailsStore();
  const mutation = new UpdateBillingDetailsStore();

  let details = $state<BillingDetailsState>(toState(null));
  let loading = $state(true);
  let loadFailed = $state(false);
  let saving = $state(false);
  let error = $state("");

  const countryOptions = Object.entries(countryNames)
    .map(([code, name]) => ({ code, name }))
    .sort((a, b) => a.name.localeCompare(b.name));

  type SavedDetails = {
    customerType?: string | null;
    email?: string | null;
    name?: string | null;
    company?: string | null;
    vatNumber?: string | null;
    address?: {
      street?: string | null;
      city?: string | null;
      state?: string | null;
      postalCode?: string | null;
      country?: string | null;
    } | null;
    isComplete?: boolean;
    presentmentCurrency?: string | null;
  };

  function toState(saved: SavedDetails | null): BillingDetailsState {
    return {
      customerType: saved?.customerType || "unspecified",
      email: saved?.email || "",
      name: saved?.name || "",
      company: saved?.company || "",
      vatNumber: saved?.vatNumber || "",
      street: saved?.address?.street || "",
      city: saved?.address?.city || "",
      state: saved?.address?.state || "",
      postalCode: saved?.address?.postalCode || "",
      country: saved?.address?.country || "",
      isComplete: saved?.isComplete ?? false,
      presentmentCurrency: saved?.presentmentCurrency || "",
    };
  }

  onMount(() => {
    void load();
  });

  async function load() {
    loading = true;
    loadFailed = false;
    try {
      const result = await query.fetch();
      if (result.errors?.length) throw new Error(result.errors[0].message);
      details = toState(result.data?.billingDetails ?? null);
      onLoaded?.($state.snapshot(details));
    } catch {
      loadFailed = true;
    } finally {
      loading = false;
    }
  }

  function missingFields(): string[] {
    const required: [string, string][] = [
      ["name", details.name],
      ["billing email", details.email],
      ["country", details.country],
      ["street address", details.street],
      ["city", details.city],
      ["postal code", details.postalCode],
    ];
    return required.filter(([, value]) => !value.trim()).map(([label]) => label);
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving || busy) return;
    error = "";
    if (!["consumer", "business"].includes(details.customerType)) {
      error = "Choose personal or business billing.";
      return;
    }
    const missing = requireComplete ? missingFields() : [];
    if (missing.length > 0) {
      error = `Still needed: ${missing.join(", ")}.`;
      return;
    }
    saving = true;
    try {
      const consumer = details.customerType === "consumer";
      const result = await mutation.mutate({
        input: {
          customerType: details.customerType,
          email: details.email || null,
          name: details.name || null,
          company: consumer ? "" : details.company,
          vatNumber: consumer ? "" : details.vatNumber,
          address:
            details.street && details.country
              ? {
                  street: details.street,
                  city: details.city || "",
                  state: details.state || null,
                  postalCode: details.postalCode || "",
                  country: details.country,
                }
              : null,
        },
      });
      if (result.errors?.length) throw new Error(result.errors[0].message);
      if (!result.data?.updateBillingDetails) throw new Error("Failed to save billing details");
      details = toState(result.data.updateBillingDetails);
      await onSaved?.($state.snapshot(details));
    } catch (e) {
      error = e instanceof Error ? e.message : "Failed to save billing details";
    } finally {
      saving = false;
    }
  }
</script>

{#if loading}
  <p class="text-sm text-muted-foreground">Loading billing details...</p>
{:else if loadFailed}
  <div class="flex flex-wrap items-center gap-3" role="alert">
    <p class="text-sm text-destructive">Your billing details could not be loaded.</p>
    <Button variant="outline" size="sm" onclick={() => void load()}>Try again</Button>
  </div>
{:else}
  <form class="space-y-4" novalidate onsubmit={save}>
    <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
      <div class="md:col-span-2">
        <label for="{idPrefix}CustomerType" class="text-sm font-medium text-muted-foreground"
          >Billing as</label
        >
        <Select
          type="single"
          value={details.customerType === "unspecified" ? "" : details.customerType}
          onValueChange={(v) => {
            details.customerType = v || "unspecified";
            if (v === "consumer") {
              details.company = "";
              details.vatNumber = "";
            }
          }}
        >
          <SelectTrigger id="{idPrefix}CustomerType" class="w-full">
            <span
              >{details.customerType === "consumer"
                ? "Personal"
                : details.customerType === "business"
                  ? "Business"
                  : "Choose personal or business billing"}</span
            >
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="consumer">Personal</SelectItem>
            <SelectItem value="business">Business</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <div>
        <label for="{idPrefix}Name" class="text-sm font-medium text-muted-foreground"
          >Legal / Customer Name</label
        >
        <Input
          id="{idPrefix}Name"
          type="text"
          bind:value={details.name}
          placeholder="Jane Doe or Acme B.V."
        />
      </div>
      <div>
        <label for="{idPrefix}Email" class="text-sm font-medium text-muted-foreground"
          >Billing Email</label
        >
        <Input
          id="{idPrefix}Email"
          type="email"
          bind:value={details.email}
          placeholder="billing@company.com"
        />
      </div>
      {#if details.customerType === "business"}
        <div>
          <label for="{idPrefix}Company" class="text-sm font-medium text-muted-foreground"
            >Company Name</label
          >
          <Input
            id="{idPrefix}Company"
            type="text"
            bind:value={details.company}
            placeholder="Acme Inc."
          />
        </div>
        <div>
          <label for="{idPrefix}Vat" class="text-sm font-medium text-muted-foreground"
            >VAT / Tax Identifier (optional)</label
          >
          <Input
            id="{idPrefix}Vat"
            type="text"
            bind:value={details.vatNumber}
            placeholder="DE123456789"
          />
          <p class="mt-1 text-xs text-muted-foreground">
            Leave blank if you are not VAT registered.
          </p>
        </div>
      {/if}
      <div>
        <label for="{idPrefix}Country" class="text-sm font-medium text-muted-foreground"
          >Country</label
        >
        <Select
          type="single"
          value={details.country}
          onValueChange={(v) => (details.country = v ?? "")}
        >
          <SelectTrigger id="{idPrefix}Country" class="w-full">
            <span class={!details.country ? "text-muted-foreground opacity-60" : ""}>
              {details.country
                ? countryNames[details.country] || details.country
                : "Select country..."}
            </span>
          </SelectTrigger>
          <SelectContent class="max-h-[300px]">
            {#each countryOptions as { code, name } (code)}
              <SelectItem value={code}>{name}</SelectItem>
            {/each}
          </SelectContent>
        </Select>
      </div>
      <div class="md:col-span-2">
        <label for="{idPrefix}Street" class="text-sm font-medium text-muted-foreground"
          >Street Address</label
        >
        <Input
          id="{idPrefix}Street"
          type="text"
          bind:value={details.street}
          placeholder="123 Main Street"
        />
      </div>
      <div>
        <label for="{idPrefix}City" class="text-sm font-medium text-muted-foreground">City</label>
        <Input id="{idPrefix}City" type="text" bind:value={details.city} placeholder="Berlin" />
      </div>
      <div>
        <label for="{idPrefix}Postal" class="text-sm font-medium text-muted-foreground"
          >Postal Code</label
        >
        <Input
          id="{idPrefix}Postal"
          type="text"
          bind:value={details.postalCode}
          placeholder="10115"
        />
      </div>
      <div>
        <label for="{idPrefix}Currency" class="text-sm font-medium text-muted-foreground"
          >Billing Currency</label
        >
        <Input
          id="{idPrefix}Currency"
          type="text"
          value={details.presentmentCurrency || "Set by billing country"}
          readonly
          disabled
        />
        <p class="mt-1 text-xs text-muted-foreground">
          Follows your billing country: EUR in the EEA, GBP in the United Kingdom, USD elsewhere. It
          cannot change while a provider subscription, an open invoice, or a card first payment
          started in the last day exists. Prices and your prepaid balance are in EUR; charges
          convert at the ECB reference rate.
        </p>
      </div>
    </div>
    {#if error}<p role="alert" class="text-sm text-destructive">{error}</p>{/if}
    <Button type="submit" disabled={saving || busy}>
      {saving ? "Saving..." : busy ? "Continuing..." : saveLabel}
    </Button>
  </form>
{/if}
