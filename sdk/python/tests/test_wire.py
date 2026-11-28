from datetime import datetime, timedelta, timezone

import pytest

from farstar._relay import token_expiry
from farstar._wire import (
    duration_seconds,
    duration_to_proto,
    get_duration,
    parse_timestamp,
)

from .conftest import signed_token


@pytest.mark.parametrize(
    ("value", "seconds"),
    [
        (30, 30.0),
        (1.5, 1.5),
        (0, 0.0),
        (timedelta(minutes=2), 120.0),
        ("90s", 90.0),
        ("30m", 1800.0),
        ("2h", 7200.0),
        ("1h30m", 5400.0),
        ("1h 30m 15s", 5415.0),
        ("1.5h", 5400.0),
        ("500ms", 0.5),
        ("1d", 86400.0),
        ("45", 45.0),
        (" 2H ", 7200.0),
    ],
)
def test_duration_seconds(value, seconds):
    assert duration_seconds(value) == pytest.approx(seconds)


@pytest.mark.parametrize("value", ["", "abc", "10x", "h", "5m garbage", "-5s", -1, float("nan")])
def test_duration_rejects_invalid(value):
    with pytest.raises(ValueError):
        duration_seconds(value)


@pytest.mark.parametrize("value", [True, None, [1]])
def test_duration_rejects_wrong_type(value):
    with pytest.raises(TypeError):
        duration_seconds(value)


@pytest.mark.parametrize(
    ("value", "proto"),
    [("2h", "7200s"), (1.5, "1.5s"), (0, "0s"), ("500ms", "0.5s"), (timedelta(hours=1), "3600s")],
)
def test_duration_to_proto(value, proto):
    assert duration_to_proto(value) == proto


def test_duration_from_proto():
    assert get_duration({"d": "1.500s"}, "d") == timedelta(seconds=1.5)
    assert get_duration({"d": "3600s"}, "d") == timedelta(hours=1)
    assert get_duration({"d": "nope"}, "d") is None
    assert get_duration({}, "d") is None


def test_parse_timestamp():
    utc = timezone.utc
    assert parse_timestamp("2026-01-02T03:04:05Z") == datetime(2026, 1, 2, 3, 4, 5, tzinfo=utc)
    # Nanoseconds are truncated to microseconds.
    assert parse_timestamp("2026-01-02T03:04:05.123456789Z") == datetime(
        2026, 1, 2, 3, 4, 5, 123456, tzinfo=utc
    )
    assert parse_timestamp("2026-01-02T03:04:05.5+01:00") == datetime(
        2026, 1, 2, 2, 4, 5, 500000, tzinfo=utc
    )
    assert parse_timestamp("yesterday") is None
    assert parse_timestamp("2026-13-45T00:00:00Z") is None


def test_token_expiry_is_read_from_the_token():
    assert token_expiry(signed_token(1_900_000_000)) == datetime.fromtimestamp(
        1_900_000_000, timezone.utc
    )
    assert token_expiry("opaque") is None
    assert token_expiry("fst1.!!!.sig") is None
    assert token_expiry("fst1.e30.sig") is None  # claims without exp
