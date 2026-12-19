<script lang="ts">
  import { CreateMediaDownloadStore } from "$houdini";
  import { Button } from "$lib/components/ui/button";
  import { getIconComponent } from "$lib/iconUtils";
  import { toast } from "$lib/stores/toast.js";

  // `id` is an artifact hash, catalog ID, or chapter playback ID. The grant is a
  // 15-minute attachment URL of the stored file, so the browser downloads it
  // instead of playing it, whatever the asset's playback access rules are.
  interface Props {
    id: string;
    label?: string;
    title?: string;
    compact?: boolean;
    class?: string;
  }

  let {
    id,
    label = "Download",
    title = "Download",
    compact = false,
    class: className = "",
  }: Props = $props();

  const DownloadIcon = getIconComponent("Download");
  const grant = new CreateMediaDownloadStore();
  let requesting = $state(false);

  async function download(event: MouseEvent) {
    event.stopPropagation();
    if (requesting) return;
    requesting = true;
    try {
      const result = await grant.mutate({ id });
      const data = result.data?.createMediaDownload;
      if (data && "url" in data && data.url) window.location.assign(data.url);
      else if (data && "message" in data) toast.error(String(data.message));
      else toast.error("Download unavailable");
    } catch (error) {
      toast.error(`Download failed: ${(error as Error).message}`);
    } finally {
      requesting = false;
    }
  }
</script>

{#if compact}
  <Button
    variant="ghost"
    size="sm"
    class="h-7 w-7 p-0 text-muted-foreground hover:text-primary {className}"
    {title}
    aria-label={title}
    disabled={requesting}
    onclick={download}
  >
    <DownloadIcon class="w-3.5 h-3.5" />
  </Button>
{:else}
  <Button
    variant="ghost"
    size="sm"
    class="gap-2 border border-border/30 {className}"
    {title}
    disabled={requesting}
    onclick={download}
  >
    <DownloadIcon class="w-4 h-4" />
    {label}
  </Button>
{/if}
