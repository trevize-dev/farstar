"""JSON helpers: typed accessors, durations and timestamps in proto3 JSON form."""

from __future__ import annotations

import json
import math
import re
from datetime import datetime, timedelta, timezone
from typing import Dict, List, Mapping, Optional, Sequence, Union

from .errors import FarstarError

JSONValue = Union[None, bool, int, float, str, Sequence["JSONValue"], Mapping[str, "JSONValue"]]
JSONObject = Mapping[str, JSONValue]

#: Seconds as a number, a timedelta, or a string such as "90s", "30m" or "1h30m".
Duration = Union[int, float, timedelta, str]

_UNITS = {"ms": 0.001, "s": 1.0, "m": 60.0, "h": 3600.0, "d": 86400.0}
_DURATION_PART = re.compile(r"(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)")
_TIMESTAMP = re.compile(
    r"^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?([Zz]|[+-]\d{2}:\d{2})$"
)


def loads(data: Union[bytes, str]) -> JSONValue:
    value: JSONValue = json.loads(data)
    return value


def loads_object(data: Union[bytes, str]) -> JSONObject:
    """Parses a JSON object; anything else (including invalid JSON) is empty."""
    try:
        value = loads(data)
    except ValueError:
        return {}
    return value if isinstance(value, Mapping) else {}


def dumps(value: JSONValue) -> bytes:
    return json.dumps(value, separators=(",", ":")).encode()


# -- accessors ---------------------------------------------------------------


def get_str(obj: JSONObject, key: str) -> str:
    value = obj.get(key)
    return value if isinstance(value, str) else ""


def get_bool(obj: JSONObject, key: str) -> bool:
    return obj.get(key) is True


def get_float(obj: JSONObject, key: str) -> float:
    value = obj.get(key)
    if isinstance(value, bool):
        return 0.0
    if isinstance(value, (int, float)):
        return float(value)
    if isinstance(value, str):  # proto3 JSON allows numbers as strings
        try:
            return float(value)
        except ValueError:
            return 0.0
    return 0.0


def get_int(obj: JSONObject, key: str) -> int:
    """An integer field; int64 values arrive as strings and keep every digit."""
    value = obj.get(key)
    if isinstance(value, bool):
        return 0
    if isinstance(value, int):
        return value
    if isinstance(value, str):
        try:
            return int(value)
        except ValueError:
            pass
    number = get_float(obj, key)
    if math.isnan(number) or math.isinf(number):
        return 0
    return int(number)


def get_object(obj: JSONObject, key: str) -> Optional[JSONObject]:
    value = obj.get(key)
    return value if isinstance(value, Mapping) else None


def require_object(obj: JSONObject, key: str) -> JSONObject:
    """Like get_object, but a missing field raises instead of reading as empty."""
    value = get_object(obj, key)
    if value is None:
        raise FarstarError(f"the server returned no {key}")
    return value


def get_objects(obj: JSONObject, key: str) -> List[JSONObject]:
    return objects(obj.get(key))


def objects(value: JSONValue) -> List[JSONObject]:
    if isinstance(value, str) or not isinstance(value, Sequence):
        return []
    return [item for item in value if isinstance(item, Mapping)]


def get_strs(obj: JSONObject, key: str) -> List[str]:
    value = obj.get(key)
    if isinstance(value, str) or not isinstance(value, Sequence):
        return []
    return [item for item in value if isinstance(item, str)]


def get_str_map(obj: JSONObject, key: str) -> Dict[str, str]:
    value = obj.get(key)
    if not isinstance(value, Mapping):
        return {}
    return {k: v for k, v in value.items() if isinstance(v, str)}


def get_timestamp(obj: JSONObject, key: str) -> Optional[datetime]:
    value = obj.get(key)
    return parse_timestamp(value) if isinstance(value, str) else None


def get_duration(obj: JSONObject, key: str) -> Optional[timedelta]:
    value = obj.get(key)
    if not isinstance(value, str) or not value.endswith("s"):
        return None
    try:
        return timedelta(seconds=float(value[:-1]))
    except (ValueError, OverflowError):
        # Not a number, NaN, or longer than a timedelta can hold.
        return None


# -- timestamps --------------------------------------------------------------


def parse_timestamp(value: str) -> Optional[datetime]:
    """Parses RFC 3339, including "Z" and nanosecond fractions; None if invalid."""
    match = _TIMESTAMP.match(value)
    if match is None:
        return None
    year, month, day, hour, minute, second, fraction, zone = match.groups()
    micros = int((fraction or "0")[:6].ljust(6, "0"))
    try:
        if zone in ("Z", "z"):
            tz = timezone.utc
        else:
            # timezone() refuses offsets of 24 hours or more.
            sign = -1 if zone[0] == "-" else 1
            tz = timezone(sign * timedelta(hours=int(zone[1:3]), minutes=int(zone[4:6])))
        return datetime(
            int(year), int(month), int(day), int(hour), int(minute), int(second), micros, tz
        )
    except ValueError:
        return None


def timestamp_to_proto(value: datetime) -> str:
    """Formats a datetime as proto3 JSON: RFC 3339 in UTC.

    A naive datetime is taken as local time, as the standard library does.
    """
    utc = value.astimezone(timezone.utc)
    fraction = f".{utc.microsecond:06d}" if utc.microsecond else ""
    return f"{utc:%Y-%m-%dT%H:%M:%S}{fraction}Z"


def optional_timestamp_to_proto(value: Optional[datetime]) -> Optional[str]:
    return None if value is None else timestamp_to_proto(value)


# -- durations ---------------------------------------------------------------


def duration_seconds(value: Duration) -> float:
    """Converts a duration to seconds.

    Accepts a number of seconds, a ``timedelta``, or a string made of
    ``<number><unit>`` parts with units ms, s, m, h and d: "45s", "30m",
    "1h30m", "1.5h". A bare numeric string is seconds.
    """
    if isinstance(value, bool):
        raise TypeError("a duration must be a number of seconds, a timedelta or a string")
    if isinstance(value, timedelta):
        seconds = value.total_seconds()
    elif isinstance(value, (int, float)):
        seconds = float(value)
    elif isinstance(value, str):
        seconds = _parse_duration_string(value)
    else:
        raise TypeError("a duration must be a number of seconds, a timedelta or a string")
    if math.isnan(seconds) or math.isinf(seconds) or seconds < 0:
        raise ValueError(f"invalid duration: {value!r}")
    return seconds


def _parse_duration_string(value: str) -> float:
    text = value.strip().lower()
    if not text:
        raise ValueError("invalid duration: empty string")
    try:
        return float(text)
    except ValueError:
        pass
    total = 0.0
    position = 0
    for match in _DURATION_PART.finditer(text):
        if text[position : match.start()].strip():
            break
        total += float(match.group(1)) * _UNITS[match.group(2)]
        position = match.end()
    if position == 0 or text[position:].strip():
        raise ValueError(
            f"invalid duration: {value!r} (use seconds or a string such as '90s', '30m', '1h30m')"
        )
    return total


#: The largest google.protobuf.Duration: about 10,000 years.
_MAX_PROTO_SECONDS = 315_576_000_000


def duration_to_proto(value: Duration) -> str:
    """Formats a duration as proto3 JSON: seconds with up to 9 decimals and "s"."""
    seconds = duration_seconds(value)
    if seconds > _MAX_PROTO_SECONDS:
        raise ValueError(f"invalid duration: {value!r} is longer than 10,000 years")
    text = f"{seconds:.9f}".rstrip("0").rstrip(".")
    return f"{text}s"


def optional_duration_to_proto(value: Optional[Duration]) -> Optional[str]:
    return None if value is None else duration_to_proto(value)
