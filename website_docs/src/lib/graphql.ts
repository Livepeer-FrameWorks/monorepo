import { createClient, type Client } from "graphql-ws";

const API_URL = (import.meta.env.PUBLIC_API_URL || import.meta.env.VITE_GATEWAY_URL || "").replace(
  /\/$/,
  ""
);

let wsClient: Client | null = null;

export function getSubscriptionClient(): Client {
  if (!wsClient) {
    const wsUrl = API_URL
      ? API_URL.replace(/^http/, "ws") + "/graphql/ws"
      : `${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}/graphql/ws`;

    wsClient = createClient({
      url: wsUrl,
      connectionParams: () => ({}), // Auth via cookie on HTTP upgrade
    });
  }
  return wsClient;
}

export function disposeSubscriptionClient() {
  if (wsClient) {
    wsClient.dispose();
    wsClient = null;
  }
}
