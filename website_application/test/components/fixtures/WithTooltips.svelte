<script lang="ts">
  import type { Component } from "svelte";
  import { Tooltip } from "bits-ui";

  let { page: Page }: { page: Component } = $props();
</script>

<Tooltip.Provider><Page /></Tooltip.Provider>
