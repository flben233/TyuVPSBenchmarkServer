from datetime import datetime, timezone
from typing import Annotated, Literal

from pydantic import AwareDatetime, BaseModel, Field


URL = Annotated[str, Field(max_length=4096)]
ShortText = Annotated[str, Field(max_length=160)]
Price = Annotated[str, Field(pattern=r"^[0-9]{1,9}(\.[0-9]{1,4})?$")]
Currency = Annotated[str, Field(pattern=r"^[A-Z]{3}$")]
Months = Annotated[int, Field(ge=0, le=120)]


class Document(BaseModel):
    url: URL
    text: str = Field(min_length=1, max_length=16000)
    links: list[URL] = Field(default_factory=list, max_length=100)
    official: bool = False
    published_at: AwareDatetime | None = None


class ExtractionRequest(BaseModel):
    as_of: AwareDatetime = Field(default_factory=lambda: datetime.now(timezone.utc))
    documents: list[Document] = Field(min_length=1, max_length=3)
    verification_links: list[URL] = Field(default_factory=list, max_length=100)
    merchant_hint: ShortText = ""


class Offer(BaseModel):
    merchant: ShortText
    plan: ShortText
    sku: ShortText = ""
    region: ShortText = ""
    configuration: str = Field(default="", max_length=400)
    price: Price | None = None
    currency: Currency | None = None
    billing_months: Months | None = None
    renewal_price: Price | None = None
    renewal_currency: Currency | None = None
    renewal_months: Months | None = None
    coupon: Annotated[str, Field(max_length=80)] = ""
    conditions: str = Field(default="", max_length=400)
    eligibility: Literal["", "new", "existing", "all"] = ""
    expires_at: Annotated[str, Field(max_length=40)] | None = None
    availability: Literal["unknown", "available", "sold_out", "expired"] = "unknown"
    purchase_url: URL = ""
    evidence_url: URL
    quote: str = Field(min_length=1, max_length=1000)


class Extraction(BaseModel):
    offers: list[Offer] = Field(max_length=24)
    verify_links: list[URL] = Field(default_factory=list, max_length=2)


class AffiliateExample(BaseModel):
    example_product: URL
    example_result: URL


class AffiliateFormat(BaseModel):
    parameter: ShortText
    value: ShortText
    product_param: ShortText = ""
    product_path: ShortText = ""
    target_path: ShortText = ""
    wrapper_url: URL = ""
    target_parameter: ShortText = ""
    example_product: URL
    example_result: URL


class AffiliateSuggestion(BaseModel):
    rule: AffiliateFormat | None = None
