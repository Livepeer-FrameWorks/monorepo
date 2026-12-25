from pydantic import Field

from .base_model import BaseModel
from .fragments import AccountVerificationDefault


class GetAccountVerification(BaseModel):
    """Root Query type - the entry point for all read operations.

    List and object fields are nullable per GraphQL best practices,
    enabling graceful degradation when individual services are unavailable.
    Most connection fields are non-null, but some may be nullable when upstream data is optional."""

    account_verification: "GetAccountVerificationAccountVerification" = Field(
        alias="accountVerification",
        description="The signed-in tenant's trust level. Until it is verified, its streams play only as the owner's preview, and restreaming, pull sources and video imports from a URL are off.",
    )
    "The signed-in tenant's trust level. Until it is verified, its streams play only as the owner's preview, and restreaming, pull sources and video imports from a URL are off."


class GetAccountVerificationAccountVerification(AccountVerificationDefault):
    """A tenant's trust level. An unverified account ingests, and its owner previews
    its streams; public playback, restreaming, pull sources, video imports from a
    URL and the full free tier start once it is verified by a saved card (no
    charge), any payment or top-up, or a platform operator."""

    pass


GetAccountVerification.model_rebuild()
