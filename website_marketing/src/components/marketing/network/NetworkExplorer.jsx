import { useEffect, useRef } from "react";
import config from "../../../config";
import timezoneCoordinates from "../../../data/timezone-coordinates.json";
import { browserTimeZone, frameClusters, timezoneOrigin } from "../../../lib/mapFraming";
import { networkSource } from "../../../lib/networkSource";
import "maplibre-gl/dist/maplibre-gl.css";

// The map opens on the clusters nearest the visitor's timezone; a camera the page kept takes precedence.
function frame(clusters) {
  return frameClusters(clusters, timezoneOrigin(browserTimeZone(), timezoneCoordinates));
}

// NetworkExplorer mounts the shared network map of @frameworks/map-core. The teaser is the homepage preview: the map
// with live counters, which never writes the page query.
export function NetworkExplorer({ viewport, onQueryChange, teaser = false }) {
  const container = useRef(null);
  useEffect(() => {
    let disposed = false;
    let stop;
    Promise.all([
      import("@frameworks/map-core/network-map"),
      import("@frameworks/map-core/network-leaderboard"),
    ]).then(([{ mountNetworkExplorer }, { livepeerLeaderboardModule }]) => {
      if (disposed || !container.current) return;
      const origin = window.location.origin;
      stop = mountNetworkExplorer(container.current, {
        source: networkSource(new URL(config.gatewayUrl || "/graphql", origin).toString()),
        livepeer: teaser
          ? undefined
          : {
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
