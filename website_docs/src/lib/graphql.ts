import { createClient, type Client } from "graphql-ws";
import { publicConfig } from "./public-config";

let wsClient: Client | null = null;

export function getSubscriptionClient(): Client {
  if (!wsClient) {
    wsClient = createClient({
      url: publicConfig.graphqlWsUrl,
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
