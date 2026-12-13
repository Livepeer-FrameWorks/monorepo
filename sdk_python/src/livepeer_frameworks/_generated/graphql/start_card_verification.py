from pydantic import Field

from .base_model import BaseModel
from .fragments import CardVerificationCheckoutDefault


class StartCardVerification(BaseModel):
    """Root Mutation type - the entry point for all write operations.

    All mutations return union types with explicit error states per GraphQL best practices.
    Check the result type to handle success/error cases appropriately."""

    start_card_verification: "StartCardVerificationStartCardVerification" = Field(
        alias="startCardVerification",
        description="Start verifying the account by saving a card in Stripe Checkout. Nothing is\ncharged. successUrl and cancelUrl are root-relative paths or absolute URLs on\nthe web application; they default to the verification page.",
    )
    "Start verifying the account by saving a card in Stripe Checkout. Nothing is\ncharged. successUrl and cancelUrl are root-relative paths or absolute URLs on\nthe web application; they default to the verification page."


class StartCardVerificationStartCardVerification(CardVerificationCheckoutDefault):
    """A Stripe Checkout session that saves a card without charging it."""

    pass


StartCardVerification.model_rebuild()
