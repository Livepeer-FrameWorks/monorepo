import { useCallback, useState } from "react";
import { Link, useNavigate } from "react-router";
import { NetworkExplorer } from "../../src/components/marketing/network/NetworkExplorer";
import { networkExplorerActions } from "../../../packages/map-core/network-explorer";
import "../../../packages/map-core/network-explorer.css";
import config from "../../src/config";
import { signupUrl } from "../../src/lib/siteLinks";
import { baseMeta } from "../seo";

export function meta() {
  return baseMeta("network");
}

const explorerActions = networkExplorerActions({
  startStreaming: signupUrl(config.appUrl, "network-explorer"),
  docsURL: config.docsUrl,
  showcase: "/showcase",
});

export default function NetworkPage() {
  const navigate = useNavigate();
  const [viewport] = useState(() => ({}));
  const onQueryChange = useCallback(
    (query) => {
      const search = query.toString();
      navigate(search ? `/network?${search}` : "/network", {
        replace: true,
        preventScrollReset: true,
      });
    },
    [navigate]
  );
  return (
    <div className="network-explorer">
      <header className="fw-explorer-heading">
        <h1>Network explorer</h1>
        <p>Infrastructure, compute and the paths between them.</p>
      </header>
      <NetworkExplorer viewport={viewport} onQueryChange={onQueryChange} />
      <nav aria-label="Next steps" className="fw-explorer-actions">
        {explorerActions.map((action) =>
          action.href.startsWith("/") ? (
            <Link key={action.id} to={action.href} className="fw-explorer-action">
              {action.label}
            </Link>
          ) : (
            <a key={action.id} href={action.href} className="fw-explorer-action">
              {action.label}
            </a>
          )
        )}
      </nav>
    </div>
  );
}
