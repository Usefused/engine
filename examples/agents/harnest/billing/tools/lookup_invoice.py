"""Expose a read-only fictional invoice catalogue to the Billing model."""

from harnest.agent import tool

INVOICES = {
    "INV-1001": {
        "invoice_id": "INV-1001",
        "amount": "49.00",
        "currency": "GBP",
        "status": "paid",
    },
    "INV-1002": {
        "invoice_id": "INV-1002",
        "amount": "125.00",
        "currency": "GBP",
        "status": "awaiting_payment",
    },
}


@tool
def lookup_invoice(invoice_id: str) -> dict:
    """Look up one fictional invoice without taking payment or changing any data."""
    invoice = INVOICES.get(invoice_id.strip().upper())
    # Unknown IDs must not produce fabricated financial facts.
    if invoice is None:
        return {"found": False, "demo_data": True}
    return {"found": True, "demo_data": True, **invoice}
