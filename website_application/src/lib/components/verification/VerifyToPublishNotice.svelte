<script lang="ts">
  import { resolve } from "$app/paths";
  import { Lock as LockIcon } from "lucide-svelte";
  import { VERIFICATION_COPY, VERIFY_PATH } from "$lib/verification";

  // Stands in for a section an unverified account cannot use yet.
  let { section }: { section: string } = $props();
</script>

<div
  data-testid="verify-to-publish"
  data-section={section}
  aria-disabled="true"
  class="flex flex-col items-center gap-3 p-8 text-center"
>
  <LockIcon class="h-6 w-6 text-muted-foreground" />
  <p class="text-sm font-medium text-foreground">{section}</p>
  <p class="text-sm text-muted-foreground">{VERIFICATION_COPY.sectionHeld}</p>
  <a
    href={resolve(VERIFY_PATH)}
    class="inline-flex items-center justify-center bg-primary px-3 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90"
  >
    {VERIFICATION_COPY.sectionAction}
  </a>
</div>
