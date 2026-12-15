<script lang="ts">
  import { resolve } from "$app/paths";
  import { ResolvePlaybackFormatsStore } from "$houdini";
  import {
    edgePlaybackEndpoints,
    getContentDeliveryUrls,
    type ContentType,
    type EdgePlaybackEndpoint,
  } from "$lib/config";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { toast } from "$lib/stores/toast";
  import { getIconComponent } from "$lib/iconUtils";

  interface Props {
    contentId: string;
    contentType: ContentType;
    showPrimary?: boolean;
    showAdditional?: boolean;
    docsUrl?: string;
  }

  let {
    contentId,
    contentType,
    showPrimary = true,
    showAdditional = true,
    docsUrl = "/docs/playback",
  }: Props = $props();

  // Foghorn /play links, one per format served over HTTP.
  let urls = $derived(contentId ? getContentDeliveryUrls(contentId, contentType) : null);
  let primaryLinks = $derived(
    showPrimary ? (urls?.links.filter((link) => link.primary) ?? []) : []
  );
  let additionalLinks = $derived(
    showAdditional ? (urls?.links.filter((link) => !link.primary) ?? []) : []
  );

  let showAdvanced = $state(false);

  // WebSocket and direct formats have no /play redirect; their edge URLs come
  // from the API once the advanced list is opened.
  const formatsStore = new ResolvePlaybackFormatsStore();
  let edgeEndpoints = $state<EdgePlaybackEndpoint[]>([]);
  let edgeState = $state<"idle" | "loading" | "ready" | "unavailable">("idle");

  $effect(() => {
    const id = contentId;
    const open = showAdvanced && showAdditional;
    edgeEndpoints = [];
    edgeState = "idle";
    if (!id || !open || contentType === "dvr") return;
    let active = true;
    edgeState = "loading";
    async function load() {
      try {
        const result = await formatsStore.fetch({
          policy: "NetworkOnly",
          variables: { contentId: id },
        });
        if (!active) return;
        const formats = result.data?.resolveViewerEndpoint?.primary?.formats ?? [];
        edgeEndpoints = edgePlaybackEndpoints(formats);
        edgeState =
          result.errors?.length || !result.data?.resolveViewerEndpoint ? "unavailable" : "ready";
      } catch {
        if (active) edgeState = "unavailable";
      }
    }
    void load();
    return () => {
      active = false;
    };
  });

  let copiedField = $state<string | null>(null);

  async function copyToClipboard(text: string, field: string) {
    try {
      await navigator.clipboard.writeText(text);
      copiedField = field;
      toast.success("Copied to clipboard");
      setTimeout(() => {
        if (copiedField === field) copiedField = null;
      }, 2000);
    } catch {
      toast.error("Failed to copy");
    }
  }

  const CopyIcon = getIconComponent("Copy");
  const CheckCircleIcon = getIconComponent("CheckCircle");
  const ExternalLinkIcon = getIconComponent("ExternalLink");
  const ChevronDownIcon = getIconComponent("ChevronDown");
  const ChevronUpIcon = getIconComponent("ChevronUp");

  function linkHref(href: string) {
    return /^[a-z][a-z0-9+.-]*:/i.test(href) ? href : resolve(href as "/");
  }
</script>

{#snippet urlRow(key: string, label: string, description: string, url: string, muted: boolean)}
  <div class="flex items-center gap-2">
    <div class="flex flex-col w-24 shrink-0">
      <span class="text-xs font-medium {muted ? 'text-muted-foreground' : 'text-foreground'}"
        >{label}</span
      >
      <span class="text-[10px] text-muted-foreground/70 truncate" title={description}>
        {description}
      </span>
    </div>
    <Input
      type="text"
      value={url}
      readonly
      class="flex-1 font-mono text-xs h-8 {muted
        ? 'bg-muted/10 text-muted-foreground'
        : 'bg-muted/30'}"
    />
    <Button
      variant="ghost"
      size="sm"
      onclick={() => copyToClipboard(url, `${key}-${contentId}`)}
      class="border border-border/30 h-8 w-8 p-0 {muted ? 'text-muted-foreground' : ''}"
      title="Copy URL"
    >
      {#if copiedField === `${key}-${contentId}`}
        <CheckCircleIcon class="w-3.5 h-3.5 text-success" />
      {:else}
        <CopyIcon class="w-3.5 h-3.5" />
      {/if}
    </Button>
  </div>
{/snippet}

{#if urls && urls.links.length > 0}
  <div class="space-y-3">
    <div class="flex items-center justify-between">
      <p class="text-xs text-muted-foreground">
        Playback URLs for this {contentType === "dvr" ? "recording" : contentType}.
      </p>
      <!-- eslint-disable svelte/no-navigation-without-resolve -->
      <a
        href={linkHref(docsUrl)}
        target="_blank"
        rel="noopener noreferrer"
        class="text-xs text-info hover:underline inline-flex items-center gap-1"
      >
        Protocol docs <ExternalLinkIcon class="w-3 h-3" />
      </a>
      <!-- eslint-enable svelte/no-navigation-without-resolve -->
    </div>

    <div class="space-y-2">
      {#each primaryLinks as link (link.format)}
        {@render urlRow(link.format, link.label, link.description, link.url, false)}
      {/each}
    </div>

    {#if showAdditional && additionalLinks.length > 0}
      <div class="pt-1">
        {#if showAdvanced}
          <div
            class="space-y-2 mb-2 pt-2 border-t border-border/40 animate-in slide-in-from-top-2 duration-200"
          >
            {#each additionalLinks as link (link.format)}
              {@render urlRow(link.format, link.label, link.description, link.url, true)}
            {/each}

            <div class="pt-2 border-t border-border/40 space-y-2">
              <p class="text-[10px] uppercase tracking-wide text-muted-foreground">
                WebSocket and direct protocols (edge URLs)
              </p>
              {#if edgeState === "loading"}
                <p class="text-xs text-muted-foreground">Resolving an edge…</p>
              {:else if edgeState === "unavailable"}
                <p class="text-xs text-muted-foreground">
                  No edge serves this {contentType} right now. Edge URLs appear once it can be played.
                </p>
              {:else if edgeState === "ready" && edgeEndpoints.length === 0}
                <p class="text-xs text-muted-foreground">
                  The selected edge serves no WebSocket or direct protocol for this {contentType}.
                </p>
              {:else}
                {#each edgeEndpoints as endpoint (endpoint.format)}
                  {@render urlRow(
                    endpoint.format,
                    endpoint.label,
                    endpoint.description,
                    endpoint.url,
                    true
                  )}
                {/each}
              {/if}
            </div>
          </div>
        {/if}

        <Button
          variant="ghost"
          size="sm"
          class="w-full h-6 text-xs text-muted-foreground hover:text-foreground gap-1"
          onclick={() => (showAdvanced = !showAdvanced)}
        >
          {#if showAdvanced}
            Hide Advanced Protocols <ChevronUpIcon class="w-3 h-3" />
          {:else}
            Show Advanced Protocols <ChevronDownIcon class="w-3 h-3" />
          {/if}
        </Button>
      </div>
    {/if}
  </div>
{/if}
