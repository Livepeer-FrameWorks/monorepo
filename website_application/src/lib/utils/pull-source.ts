export type PullSourcePlacementClass = "public" | "private";

const PRIVATE_UNICAST_HOST =
  /^[a-z][a-z0-9+.-]*:\/\/(?:[^@/]+@)?(?:10\.|172\.(?:1[6-9]|2[0-9]|3[01])\.|192\.168\.|\[?f[cd][0-9a-f]{2}:)/i;

function decodeParameter(value: string): string | null {
  try {
    return decodeURIComponent(value.replaceAll("+", " "));
  } catch {
    return null;
  }
}

/** Reports whether an SRT source may be anything but a plain caller. */
function srtMayListen(uri: string): boolean {
  const authority = uri.slice("srt://".length).split(/[/?#]/, 1)[0];
  if (authority.split("@").length > 2) return true;
  const query = uri.split("#", 1)[0].split("?").slice(1).join("?");
  return query.split("&").some((parameter) => {
    const separator = parameter.indexOf("=");
    const name = decodeParameter(separator < 0 ? parameter : parameter.slice(0, separator));
    const rawValue = separator < 0 ? "" : parameter.slice(separator + 1);
    if (name === null) return true;
    switch (name.trim().toLowerCase()) {
      case "mode":
        return !["caller", "client", "default"].includes(decodeParameter(rawValue) ?? "");
      case "adapter":
        return rawValue !== "";
      default:
        return false;
    }
  });
}

/** Reports whether a source may open a port on the edge that runs it. */
function mayOpenPort(uri: string): boolean {
  const scheme = uri.split("://", 1)[0].toLowerCase();
  if (scheme === "tsudp") return true;
  if (scheme === "srt") return srtMayListen(uri);
  // The server accepts "@" only as the first character and refuses a path or fragment.
  if (scheme === "rist") return /[@/#]/.test(uri.slice("rist://".length).split("?", 1)[0]);
  return false;
}

/**
 * Gives the form an early hint when the server will require explicit source
 * cluster pins. The backend classifier remains authoritative for supported
 * schemes, blocked ranges, and cluster capability checks.
 */
export function pullSourcePlacementClass(rawURI: string): PullSourcePlacementClass {
  const uri = rawURI.trim();
  return PRIVATE_UNICAST_HOST.test(uri) || mayOpenPort(uri) ? "private" : "public";
}
