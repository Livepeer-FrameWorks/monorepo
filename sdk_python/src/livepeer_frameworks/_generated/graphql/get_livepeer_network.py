from pydantic import Field

from .base_model import BaseModel
from .fragments import (  # noqa: F401
    LivepeerNetworkDefault,
    LivepeerNetworkDefaultHistory,
    LivepeerNetworkDefaultInventory,
)


class GetLivepeerNetwork(BaseModel):
    """Root Query type - the entry point for all read operations.

    List and object fields are nullable per GraphQL best practices,
    enabling graceful degradation when individual services are unavailable.
    Most connection fields are non-null, but some may be nullable when upstream data is optional."""

    livepeer_network: "GetLivepeerNetworkLivepeerNetwork" = Field(
        alias="livepeerNetwork",
        description="Public Livepeer network observations: the orchestrator inventory with\nchain economics and its measured discovery, transcoding and work history\nacross every published FrameWorks gateway and prober. Part of public\nallowlist. Prober identities, check details and correlation records are\nnever part of it; `livepeerNetworkDiagnostics` carries them for platform\noperators. Responses are cached for 15 seconds and at most eight\nuncached loads run at once.",
    )
    "Public Livepeer network observations: the orchestrator inventory with\nchain economics and its measured discovery, transcoding and work history\nacross every published FrameWorks gateway and prober. Part of public\nallowlist. Prober identities, check details and correlation records are\nnever part of it; `livepeerNetworkDiagnostics` carries them for platform\noperators. Responses are cached for 15 seconds and at most eight\nuncached loads run at once."


class GetLivepeerNetworkLivepeerNetwork(LivepeerNetworkDefault):
    """Public Livepeer network observations."""

    pass


GetLivepeerNetwork.model_rebuild()
