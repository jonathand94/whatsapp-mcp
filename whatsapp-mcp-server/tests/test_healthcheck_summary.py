"""The short healthcheck says why the bridge is down, not only that it is.

On 2026-12-07 WhatsApp refused the bridge as outdated for 14 hours, and this
answer said "connected": false and nothing more; the reason was in a log on
the machine. The bridge now reports it in /api/status, and the summary has to
pass it on without growing back into the full report.
"""

from __future__ import annotations

from main import _healthcheck_summary

STATUS_DOWN = {
    "connected": False,
    "authenticated": True,
    "auth_state": "paired",
    "device_jid": "15551234567:3@s.whatsapp.net",
    "send_budget": {"sent_this_hour": 0},
    "disconnected_seconds": 3600,
    "last_disconnect_reason": (
        "client_outdated: WhatsApp refused WhatsApp Web 2.3000.1 as outdated (405); "
        "looking for a later version"
    ),
    "last_disconnect_at": 1796000000,
    "whisper_backend": "none",
    "vault_crm_enabled": False,
}

OUTAGE_KEYS = ("disconnected_seconds", "last_disconnect_reason", "last_disconnect_at")


def test_an_outage_says_why_and_for_how_long():
    s = _healthcheck_summary(STATUS_DOWN)
    assert s["connected"] is False
    assert s["disconnected_seconds"] == 3600
    assert s["last_disconnect_reason"].startswith("client_outdated: ")
    assert s["last_disconnect_at"] == 1796000000


def test_the_reason_stays_once_the_connection_is_back():
    status = {k: v for k, v in STATUS_DOWN.items() if k != "disconnected_seconds"}
    status["connected"] = True
    s = _healthcheck_summary(status)
    assert "disconnected_seconds" not in s
    assert s["last_disconnect_reason"].startswith("client_outdated: ")


def test_a_bridge_that_reports_no_outage_gets_no_outage_fields():
    status = {k: v for k, v in STATUS_DOWN.items() if k not in OUTAGE_KEYS}
    status["connected"] = True
    s = _healthcheck_summary(status)
    for key in OUTAGE_KEYS:
        assert key not in s


def test_the_summary_stays_short():
    s = _healthcheck_summary(STATUS_DOWN)
    assert "whisper_backend" not in s, "the full report is what detail=true is for"
    assert "vault_crm_enabled" not in s
    assert list(s)[-1] == "hint"
