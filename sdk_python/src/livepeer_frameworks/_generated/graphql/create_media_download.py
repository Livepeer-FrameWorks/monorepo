from typing import Annotated, Literal, Union

from pydantic import Field

from ..._forward import OpenUnion, UnknownMember
from .base_model import BaseModel
from .fragments import (
    AuthErrorDefault,
    MediaDownloadDefault,
    NotFoundErrorDefault,
    ValidationErrorDefault,
)


class CreateMediaDownload(BaseModel):
    """Root Mutation type - the entry point for all write operations.

    All mutations return union types with explicit error states per GraphQL best practices.
    Check the result type to handle success/error cases appropriately."""

    create_media_download: Annotated[
        Union[
            "CreateMediaDownloadCreateMediaDownloadMediaDownload",
            "CreateMediaDownloadCreateMediaDownloadValidationError",
            "CreateMediaDownloadCreateMediaDownloadNotFoundError",
            "CreateMediaDownloadCreateMediaDownloadAuthError",
            UnknownMember,
        ],
        OpenUnion(),
    ] = Field(
        alias="createMediaDownload",
        description="Issue a free, owner-authenticated download URL for a saved recording chapter, a clip, or a processed VOD,\nvalid for 15 minutes. `id` is the artifact hash, its catalog global ID, or a chapter's playback ID. The file is\nthe stored media, independent of playback access rules and not counted as viewing. Shares the original-download\nlimit of 20 per minute, burst 5.",
    )
    "Issue a free, owner-authenticated download URL for a saved recording chapter, a clip, or a processed VOD,\nvalid for 15 minutes. `id` is the artifact hash, its catalog global ID, or a chapter's playback ID. The file is\nthe stored media, independent of playback access rules and not counted as viewing. Shares the original-download\nlimit of 20 per minute, burst 5."


class CreateMediaDownloadCreateMediaDownloadMediaDownload(MediaDownloadDefault):
    typename__: Literal["MediaDownload"] = Field(alias="__typename")


class CreateMediaDownloadCreateMediaDownloadValidationError(ValidationErrorDefault):
    typename__: Literal["ValidationError"] = Field(alias="__typename")


class CreateMediaDownloadCreateMediaDownloadNotFoundError(NotFoundErrorDefault):
    typename__: Literal["NotFoundError"] = Field(alias="__typename")


class CreateMediaDownloadCreateMediaDownloadAuthError(AuthErrorDefault):
    typename__: Literal["AuthError"] = Field(alias="__typename")


CreateMediaDownload.model_rebuild()
