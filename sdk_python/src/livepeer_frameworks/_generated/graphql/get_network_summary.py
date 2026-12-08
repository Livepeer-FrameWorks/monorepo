from pydantic import Field

from .base_model import BaseModel
from .fragments import (  # noqa: F401
    PublicNetworkSummaryDefault,
    PublicNetworkSummaryDefaultClusters,
    PublicNetworkSummaryDefaultCountries,
    PublicNetworkSummaryDefaultLive,
    PublicNetworkSummaryDefaultRegions,
    PublicNetworkSummaryDefaultSeries,
    PublicNetworkSummaryDefaultTotals,
    PublicNetworkSummaryDefaultWindow,
)


class GetNetworkSummary(BaseModel):
    """Root Query type - the entry point for all read operations.

    List and object fields are nullable per GraphQL best practices,
    enabling graceful degradation when individual services are unavailable.
    Most connection fields are non-null, but some may be nullable when upstream data is optional."""

    network_summary: "GetNetworkSummaryNetworkSummary" = Field(
        alias="networkSummary",
        description="Public platform summary: live load, activity totals, a time series and\nviewer countries of the platform's public-topology clusters, aggregated\nacross every account and never naming one. Part of public allowlist.\nBridge caches the live part for 15 seconds and each window's history for\n60 seconds, so values move at most that often.",
    )
    "Public platform summary: live load, activity totals, a time series and\nviewer countries of the platform's public-topology clusters, aggregated\nacross every account and never naming one. Part of public allowlist.\nBridge caches the live part for 15 seconds and each window's history for\n60 seconds, so values move at most that often."


class GetNetworkSummaryNetworkSummary(PublicNetworkSummaryDefault):
    """Public platform summary of the public-topology clusters. Only those clusters
    contribute and no account appears. A value the platform cannot source
    truthfully is null, never zero."""

    pass


GetNetworkSummary.model_rebuild()
