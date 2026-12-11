"""Verify the Billing tool's read-only fixture behavior through Harnest discovery."""


def test_invoice_lookup_is_normalized_and_does_not_share_mutable_state(tools):
    """Callers may format IDs freely but cannot mutate the shared catalogue."""
    first = tools["lookup_invoice"](" inv-1001 ")
    assert first["status"] == "paid"
    assert first["demo_data"] is True
    first["status"] = "tampered"
    assert tools["lookup_invoice"]("INV-1001")["status"] == "paid"


def test_unknown_invoice_is_not_invented(tools):
    """Unknown IDs return a miss without synthetic payment details."""
    assert tools["lookup_invoice"]("INV-9999") == {"found": False, "demo_data": True}
