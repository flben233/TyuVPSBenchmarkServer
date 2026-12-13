from typing import Annotated, Literal

from pydantic import AwareDatetime, BaseModel, Field


URL = Annotated[str, Field(max_length=4096)]
ShortText = Annotated[str, Field(max_length=160)]
Price = Annotated[str, Field(pattern=r"^[0-9]{1,9}(\.[0-9]{1,4})?$")]
Currency = Annotated[str, Field(pattern=r"^[A-Z]{3}$")]
Months = Annotated[int, Field(ge=0, le=120)]


class Document(BaseModel):
    url: URL
    text: str = Field(max_length=16000)
    images: list[Annotated[str, Field(max_length=2800000, pattern=r"^data:image/(png|jpeg|webp|gif);base64,[A-Za-z0-9+/=]+$")]] = Field(default_factory=list, max_length=3)
    labels: dict[URL, ShortText] = Field(default_factory=dict, max_length=100)
    view: ShortText = ""
    parent: URL = ""
    links: list[URL] = Field(default_factory=list, max_length=100)
    official: bool = False
    published_at: AwareDatetime | None = None


class Offer(BaseModel):
    evidence_id: ShortText = ""
    campaign: ShortText = ""
    edition: ShortText = ""
    official_url: URL = ""
    public_promotion: bool = False
    image: int = Field(default=0, ge=0, le=3)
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
    quote: str = Field(
        min_length=1, max_length=1000,
        description="One exact substring of the evidence. Copy just the price line or coupon sentence. "
                    "Never splice excerpts with ... or translate.",
    )


class OptionReview(BaseModel):
    id: int
    availability: Literal["unknown", "available", "sold_out"] = "unknown"
    price: Price | None = None
    quote: str = Field(max_length=1000)


class CouponVerification(BaseModel):
    option_id: int = Field(gt=0)
    status: Literal["applied", "expired", "invalid", "ineligible", "not_applicable", "minimum_not_met",
                    "login_required", "sold_out", "unavailable", "unknown"]
    coupon: ShortText
    currency: Currency | None = None
    billing_months: Months | None = None
    region: ShortText = ""
    price_before: Price | None = None
    price_after: Price | None = None
    discount: Price | None = None
    before_evidence_id: ShortText = ""
    after_evidence_id: ShortText = ""
    before_quote: str = Field(default="", max_length=1000)
    after_quote: str = Field(default="", max_length=1000)


class Review(BaseModel):
    evidence_id: ShortText = ""
    coupons: list[CouponVerification] = Field(default_factory=list, max_length=100)
    image: int = Field(default=0, ge=0, le=3)
    verdict: Literal["valid", "invalid", "sold_out", "unknown"]
    reason: str = Field(max_length=400)
    url: URL = ""
    quote: str = Field(default="", max_length=1000)
    options: list[OptionReview] = Field(default_factory=list, max_length=100)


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


class WorkItem(BaseModel):
    id: ShortText
    title: str = Field(max_length=1000)
    version: ShortText
    document: Document | None = None
    urls: list[URL] = Field(default_factory=list, max_length=16)
    options: list[dict] = Field(default_factory=list, max_length=100)
    first_seen: AwareDatetime | None = None


class Batch(BaseModel):
    task_id: str = Field(pattern=r"^[a-f0-9]{32}$")
    reasoning_effort: Literal["", "none", "minimal", "low", "medium", "high", "xhigh", "max"] = ""
    type: Literal["extract", "discover", "review"]
    as_of: AwareDatetime
    source: ShortText
    workflow: str = Field(max_length=16000)
    selector: str = Field(default="", max_length=2000)
    hosts: list[ShortText]
    merchant: ShortText = ""
    browser: bool = False
    cart: bool = False
    email: bool = False
    max_fetch: int = Field(default=4, ge=1, le=40)
    items: list[WorkItem] = Field(min_length=1, max_length=10)


class Decision(BaseModel):
    item_id: ShortText
    status: Literal["accepted", "skipped", "retry", "failed"]
    reason: str = Field(default="", max_length=400)
    offers: list[Offer] = Field(default_factory=list, max_length=48)
    review: Review | None = None


class BatchResult(BaseModel):
    results: list[Decision] = Field(max_length=10)
