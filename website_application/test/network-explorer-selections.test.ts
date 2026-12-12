import { describe, expect, it } from "vitest";
import publicExplorer from "../$houdini/artifacts/GetLivepeerNetwork";
import diagnosticsExplorer from "../$houdini/artifacts/GetLivepeerNetworkDiagnostics";
import type { QueryArtifact, SubscriptionSelection } from "../$houdini/runtime/lib/types";

describe("Livepeer explorer queries expose their fields through Houdini", () => {
  it.each([
    { artifact: publicExplorer, root: ["livepeerNetwork"] },
    { artifact: diagnosticsExplorer, root: ["livepeerNetworkDiagnostics", "network"] },
  ])("$artifact.name", ({ artifact, root }) => {
    // Houdini exposes the runtime document as a default export in JavaScript and as a named type in its declarations.
    const document = artifact as unknown as Pick<QueryArtifact, "selection">;
    for (const path of [
      ["inventory", "endpoints", "resource", "uri"],
      ["inventory", "endpoints", "location", "latitude"],
      ["inventory", "endpoints", "price", "currency"],
      ["inventory", "resources", "economics", "totalStake"],
      ["inventory", "observers", "location", "longitude"],
      ["history", "summaries", "resourceId"],
      ["history", "work", "summaries", "serviceCharge", "currency"],
    ]) {
      let selection: SubscriptionSelection | undefined = document.selection;
      const fieldPath = [...root, ...path];
      for (const [index, name] of fieldPath.entries()) {
        const field: NonNullable<SubscriptionSelection["fields"]>[string] | undefined =
          selection?.fields?.[name];
        expect(field?.visible, fieldPath.slice(0, index + 1).join(".")).toBe(true);
        selection = field?.selection;
      }
    }
  });
});
