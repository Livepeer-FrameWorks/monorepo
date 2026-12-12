<script lang="ts">
  import { onMount } from "svelte";
  import { resolve } from "$app/paths";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { getMarketingSiteUrl } from "$lib/config";
  import {
    issueComponents,
    issueImpacts,
    issueKinds,
    issueRegions,
    issueStates,
    platformIssueRequest,
    type IssueContent,
    type IssuePage,
    type PlatformIssue,
  } from "$lib/platform-issues";

  const deliveryLabels: Record<string, string> = {
    queued: "Queued",
    sending: "Sending",
    published: "Published",
    uncertain: "Needs reconciliation",
    failed: "Failed",
    manual: "Announced manually",
    disabled: "Disabled",
  };

  function blank(): IssueContent {
    return {
      kind: "incident",
      status: "investigating",
      title: "",
      message: "",
      impactSummary: "",
      workaround: "",
      scope: [],
    };
  }

  let issues = $state<PlatformIssue[]>([]);
  let nextBefore = $state("");
  let selected = $state<PlatformIssue>();
  let draft = $state<IssueContent>(blank());
  let linked = $state("");
  let owner = $state("");
  let reference = $state("");
  let affectedFrom = $state("");
  let affectedTo = $state("");
  let nextUpdate = $state("");
  let announced = $state(false);
  let preview = $state(false);
  let busy = $state(false);
  let loaded = $state(false);
  let error = $state("");
  let feedback = $state("");
  let confirmWithdraw = $state(false);
  let reconcileRevision = $state<number>();
  let discordMessageID = $state("");
  let pending: { payload: string; id: string } | undefined;

  function pick(issue?: PlatformIssue) {
    selected = issue;
    draft = issue ? structuredClone($state.snapshot(issue.draft)) : blank();
    linked = issue?.linkedIncidentIds.join(", ") ?? "";
    owner = issue?.ownerId ?? "";
    reference = issue?.internalReference ?? "";
    affectedFrom = issue?.draft.affectedFrom?.slice(0, 16) ?? "";
    affectedTo = issue?.draft.affectedTo?.slice(0, 16) ?? "";
    nextUpdate = issue?.draft.nextUpdateAt?.slice(0, 16) ?? "";
    announced = false;
    preview = false;
    confirmWithdraw = false;
    reconcileRevision = undefined;
    discordMessageID = "";
    feedback = "";
    error = "";
    pending = undefined;
  }

  async function load(more = false) {
    busy = true;
    error = "";
    try {
      const page = await platformIssueRequest<IssuePage>({ before: more ? nextBefore : undefined });
      issues = more ? [...issues, ...page.issues] : page.issues;
      nextBefore = page.nextBeforeId;
      if (!more && selected) pick(issues.find((issue) => issue.id === selected?.id));
      loaded = true;
    } catch (cause) {
      error = String(cause instanceof Error ? cause.message : cause);
    } finally {
      busy = false;
    }
  }

  function utc(value: string) {
    return value ? new Date(value + "Z").toISOString() : undefined;
  }

  async function mutate(payload: object, success: string, action = false) {
    busy = true;
    error = "";
    feedback = "";
    try {
      const serialized = JSON.stringify(payload);
      if (pending?.payload !== serialized)
        pending = { payload: serialized, id: crypto.randomUUID() };
      const issue = await platformIssueRequest<PlatformIssue>({
        action,
        body: { ...payload, requestId: pending.id },
      });
      issues = issues.some((item) => item.id === issue.id)
        ? issues.map((item) => (item.id === issue.id ? issue : item))
        : [issue, ...issues];
      pick(issue);
      feedback = success;
    } catch (cause) {
      error = String(cause instanceof Error ? cause.message : cause);
    } finally {
      busy = false;
    }
  }

  function save(publish: boolean) {
    return mutate(
      {
        id: selected?.id,
        expectedVersion: selected?.version ?? 0,
        content: {
          ...$state.snapshot(draft),
          affectedFrom: utc(affectedFrom),
          affectedTo: utc(affectedTo),
          nextUpdateAt: utc(nextUpdate),
        },
        linkedIncidentIds: linked.split(/[\s,]+/).filter(Boolean),
        ownerId: owner.trim(),
        internalReference: reference.trim(),
        publish,
        alreadyAnnounced: publish && announced,
      },
      publish ? "Published to the status feed." : "Draft saved."
    );
  }

  function act(action: string, revision?: number) {
    if (!selected) return;
    return mutate(
      {
        id: selected.id,
        expectedVersion: selected.version,
        action,
        revision,
        discordMessageId: action === "adopt" ? discordMessageID.trim() : undefined,
      },
      action === "withdraw" ? "Withdrawn from the status feed." : "Discord delivery updated.",
      true
    );
  }

  onMount(() => void load());
</script>

<svelte:head>
  <title>Platform issues | FrameWorks</title>
</svelte:head>

<div class="slab">
  <div class="slab-header flex flex-wrap items-center justify-between gap-3">
    <h3>Platform issues</h3>
    <div class="flex flex-wrap gap-2">
      <Button variant="outline" href={resolve("/admin/incidents")}>Alert incidents</Button>
      <Button variant="outline" onclick={() => load()} disabled={busy}>Refresh</Button>
      <Button onclick={() => pick()} disabled={busy || !loaded}>New issue</Button>
    </div>
  </div>
  {#if error}<p role="alert" class="px-4 py-2 text-error">{error}</p>{/if}
  {#if feedback}<p role="status" class="px-4 py-2 text-success">{feedback}</p>{/if}
  {#if !loaded && busy}<p class="p-4 text-muted">Loading platform issues…</p>{/if}
  {#if loaded}
    <div class="grid gap-6 p-4 xl:grid-cols-[minmax(13rem,1fr)_minmax(0,3fr)]">
      <div class="space-y-2">
        {#if !issues.length}<p class="text-sm text-muted">No platform issues yet.</p>{/if}
        {#each issues as issue (issue.id)}
          <button
            type="button"
            class="block w-full rounded-md border p-3 text-left hover:bg-accent"
            aria-pressed={selected?.id === issue.id}
            disabled={busy}
            onclick={() => pick(issue)}
          >
            <strong class="block break-words">{issue.draft.title}</strong>
            <span class="text-sm text-muted">
              {issue.withdrawn
                ? "Withdrawn"
                : issue.publishedStatus
                  ? issueStates[issue.publishedStatus]
                  : "Draft"}
            </span>
          </button>
        {/each}
        {#if nextBefore}
          <Button variant="outline" onclick={() => load(true)} disabled={busy}>Load older</Button>
        {/if}
      </div>
      <section class="min-w-0 space-y-4">
        {#if selected?.publishedRevision && !selected.withdrawn}
          <Button
            variant="link"
            href={`${getMarketingSiteUrl().replace(/\/$/, "")}/status#issue-${selected.publicId}`}
            target="_blank"
            rel="noopener noreferrer"
            class="px-0">Public status entry</Button
          >
        {/if}
        {#if !selected?.withdrawn}
          <form
            class="space-y-4"
            oninput={() => (preview = false)}
            onsubmit={(event) => {
              event.preventDefault();
              void save(false);
            }}
          >
            <div class="grid gap-3 sm:grid-cols-2">
              <label class="grid gap-1">
                Kind
                <select class="rounded-md border bg-background p-2" bind:value={draft.kind}>
                  {#each Object.entries(issueKinds) as [value, label] (value)}
                    <option {value}>{label}</option>
                  {/each}
                </select>
              </label>
              <label class="grid gap-1">
                Status
                <select class="rounded-md border bg-background p-2" bind:value={draft.status}>
                  {#each Object.entries(issueStates) as [value, label] (value)}
                    <option {value} disabled={value === "resolved" && !selected?.publishedRevision}
                      >{label}</option
                    >
                  {/each}
                </select>
              </label>
            </div>
            <label class="grid gap-1">
              Public title
              <Input bind:value={draft.title} required maxlength={160} />
            </label>
            <label class="grid gap-1">
              Customer impact
              <textarea
                class="rounded-md border bg-background p-2"
                rows="2"
                maxlength="1600"
                bind:value={draft.impactSummary}
              ></textarea>
            </label>
            <label class="grid gap-1">
              Public update
              <textarea
                class="rounded-md border bg-background p-2"
                rows="3"
                maxlength="1300"
                bind:value={draft.message}
              ></textarea>
            </label>
            <label class="grid gap-1">
              Workaround or customer action
              <textarea
                class="rounded-md border bg-background p-2"
                rows="2"
                maxlength="500"
                bind:value={draft.workaround}
              ></textarea>
            </label>
            <div class="grid gap-3 lg:grid-cols-3">
              <label class="grid gap-1"
                >Affected from (UTC)<Input type="datetime-local" bind:value={affectedFrom} /></label
              >
              <label class="grid gap-1"
                >Affected until (UTC)<Input type="datetime-local" bind:value={affectedTo} /></label
              >
              <label class="grid gap-1"
                >Next update (UTC)<Input type="datetime-local" bind:value={nextUpdate} /></label
              >
            </div>
            <fieldset class="space-y-2 rounded-md border p-3">
              <legend class="px-1">Affected components</legend>
              {#each draft.scope as impact, index (index)}
                <div class="flex flex-wrap gap-2">
                  <select
                    class="rounded-md border bg-background p-2"
                    aria-label="Component"
                    bind:value={impact.component}
                  >
                    {#each Object.entries(issueComponents) as [value, label] (value)}<option {value}
                        >{label}</option
                      >{/each}
                  </select>
                  <select
                    class="rounded-md border bg-background p-2"
                    aria-label="Region"
                    bind:value={impact.region}
                  >
                    {#each Object.entries(issueRegions) as [value, label] (value)}<option {value}
                        >{label}</option
                      >{/each}
                  </select>
                  <select
                    class="rounded-md border bg-background p-2"
                    aria-label="Impact"
                    bind:value={impact.impact}
                  >
                    {#each Object.entries(issueImpacts) as [value, label] (value)}<option {value}
                        >{label}</option
                      >{/each}
                  </select>
                  <Button
                    variant="ghost"
                    onclick={() => {
                      draft.scope.splice(index, 1);
                      preview = false;
                    }}>Remove</Button
                  >
                </div>
              {/each}
              <Button
                variant="outline"
                disabled={draft.scope.length >= 12}
                onclick={() => {
                  draft.scope.push({ component: "dvr", region: "unknown", impact: "degraded" });
                  preview = false;
                }}>Add component</Button
              >
            </fieldset>
            <details class="space-y-2 rounded-md border p-3">
              <summary class="cursor-pointer">Private details</summary>
              <label class="grid gap-1"
                >Linked alert incident IDs (comma-separated)<Input bind:value={linked} /></label
              >
              <label class="grid gap-1">Owner user ID<Input bind:value={owner} /></label>
              <label class="grid gap-1"
                >Internal issue or runbook<Input bind:value={reference} maxlength={500} /></label
              >
            </details>
            <label class="flex items-center gap-2">
              <input type="checkbox" bind:checked={announced} />
              This update was already announced on Discord
            </label>
            <div class="flex flex-wrap gap-2">
              <Button type="submit" variant="outline" disabled={busy}>Save draft</Button>
              <Button
                onclick={() => (preview = true)}
                disabled={busy ||
                  !draft.title.trim() ||
                  !draft.message.trim() ||
                  !draft.impactSummary.trim() ||
                  !draft.scope.length}>Preview publication</Button
              >
            </div>
          </form>
        {/if}

        {#if preview}
          <section aria-label="Public preview" class="space-y-2 rounded-md border p-4">
            <p class="text-sm">{issueKinds[draft.kind]} · {issueStates[draft.status]}</p>
            <h4 class="font-semibold">{draft.title}</h4>
            <p class="whitespace-pre-wrap">{draft.impactSummary}</p>
            <p class="whitespace-pre-wrap">{draft.message}</p>
            {#each draft.scope as scope, index (index)}
              <p class="text-sm">
                {issueComponents[scope.component]} · {issueRegions[scope.region]} · {issueImpacts[
                  scope.impact
                ]}
              </p>
            {/each}
            {#if affectedFrom || affectedTo}
              <p class="text-sm">
                Affected window (UTC) · {affectedFrom.replace("T", " ") || "Unknown"} to {affectedTo.replace(
                  "T",
                  " "
                ) || "Ongoing"}
              </p>
            {/if}
            {#if nextUpdate}<p class="text-sm">
                Next update (UTC) · {nextUpdate.replace("T", " ")}
              </p>{/if}
            {#if draft.workaround}<p class="whitespace-pre-wrap">{draft.workaround}</p>{/if}
            <Button disabled={busy} onclick={() => save(true)}
              >{draft.status === "resolved" ? "Publish resolution" : "Publish update"}</Button
            >
          </section>
        {/if}

        {#if selected?.publishedRevision}
          <section aria-label="Discord delivery" class="space-y-2 rounded-md border p-3">
            <h4 class="font-semibold">Discord delivery</h4>
            {#each selected.deliveries as delivery (delivery.revision)}
              <div class="space-y-2">
                <p class="text-sm">
                  Update {delivery.revision} · {deliveryLabels[delivery.state] ??
                    delivery.state}{delivery.lastError ? ` · ${delivery.lastError}` : ""}
                </p>
                {#if delivery.state === "failed"}
                  <Button
                    variant="outline"
                    disabled={busy}
                    onclick={() => act("retry", delivery.revision)}>Retry</Button
                  >
                  <Button
                    variant="ghost"
                    disabled={busy}
                    onclick={() => act("already_announced", delivery.revision)}
                    >Mark manually announced</Button
                  >
                {:else if delivery.state === "uncertain"}
                  {#if reconcileRevision === delivery.revision}
                    <label class="grid gap-1"
                      >Existing webhook message ID<Input bind:value={discordMessageID} /></label
                    >
                    <div class="flex flex-wrap gap-2">
                      <Button
                        variant="outline"
                        disabled={busy || !discordMessageID.trim()}
                        onclick={() => act("adopt", delivery.revision)}>Adopt message</Button
                      >
                      <Button
                        variant="outline"
                        disabled={busy}
                        onclick={() => act("confirm_absent", delivery.revision)}
                        >Confirm no message was posted</Button
                      >
                      <Button
                        variant="ghost"
                        disabled={busy}
                        onclick={() => act("already_announced", delivery.revision)}
                        >Mark manually announced</Button
                      >
                    </div>
                  {:else}
                    <Button
                      variant="outline"
                      disabled={busy}
                      onclick={() => {
                        reconcileRevision = delivery.revision;
                        discordMessageID = "";
                      }}>Reconcile</Button
                    >
                  {/if}
                {/if}
              </div>
            {/each}
          </section>
          {#if !selected.withdrawn}
            {#if confirmWithdraw}
              <div class="flex flex-wrap items-center gap-2">
                <p class="text-sm">Remove this issue and its updates from public status?</p>
                <Button variant="destructive" disabled={busy} onclick={() => act("withdraw")}
                  >Confirm withdrawal</Button
                >
                <Button variant="outline" onclick={() => (confirmWithdraw = false)}>Cancel</Button>
              </div>
            {:else}
              <Button variant="outline" disabled={busy} onclick={() => (confirmWithdraw = true)}
                >Withdraw public issue</Button
              >
            {/if}
          {/if}
        {/if}
      </section>
    </div>
  {/if}
</div>
