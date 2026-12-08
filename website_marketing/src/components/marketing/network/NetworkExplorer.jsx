import { useEffect, useRef } from "react";
import { networkAPIURL } from "../../../../../packages/map-core/network-explorer";
import config from "../../../config";
import timezoneCoordinates from "../../../data/timezone-coordinates.json";
import { browserTimeZone, frameClusters, timezoneOrigin } from "../../../lib/mapFraming";
import "maplibre-gl/dist/maplibre-gl.css";

// The map opens on the clusters nearest the visitor's timezone; a camera the page kept takes precedence.
function frame(clusters) {
  return frameClusters(clusters, timezoneOrigin(browserTimeZone(), timezoneCoordinates));
}

// NetworkExplorer mounts the shared network map of packages/map-core. The teaser is the homepage preview: the map
// with live counters, which never writes the page query.
export function NetworkExplorer({ viewport, onQueryChange, teaser = false }) {
  const container = useRef(null);
  useEffect(() => {
    let disposed = false;
    let stop;
    Promise.all([
      import("../../../../../packages/map-core/network-map"),
      import("../../../../../packages/map-core/network-leaderboard"),
    ]).then(([{ mountNetworkExplorer }, { livepeerLeaderboardModule }]) => {
      if (disposed || !container.current) return;
      const origin = window.location.origin;
      stop = mountNetworkExplorer(container.current, {
        graphqlURL: new URL(config.gatewayUrl || "/graphql", origin).toString(),
        summaryURL: networkAPIURL("/v1/network/summary", config.gatewayUrl, origin),
        livepeer: teaser
          ? undefined
          : {
              apiURL: networkAPIURL("/v1/network/livepeer", config.gatewayUrl, origin),
              livepeerExplorerURL: config.livepeerExplorerUrl,
              modules: [livepeerLeaderboardModule],
            },
        viewport,
        onQueryChange,
        frame,
        teaser,
      });
    });
    return () => {
      disposed = true;
      stop?.();
    };
  }, [viewport, onQueryChange, teaser]);
  return <div ref={container} />;
}
