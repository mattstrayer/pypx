import argparse
import http.client
import json
import os
import re
import sqlite3
from contextlib import closing


EDGE_FAMILIES = (
    ("pkg:", r"[A-Za-z0-9_%-]*", "pypx.app/api/packages/"),
    ("popular:", r"[0-9_%]*", "pypx.app/api/popular"),
)


def edge_prefixes(prefix):
    if not re.fullmatch(r"[A-Za-z0-9:_%-]{1,64}", prefix):
        raise ValueError(
            "Invalid cache key prefix: expected 1–64 letters, digits, or :_%-."
        )

    # Match possible keys, not resident rows: the edge can outlive SQLite.
    pattern = prefix + "%"
    splits = [(pattern[:end], pattern[end:]) for end in range(1, len(pattern) + 1)]
    with closing(sqlite3.connect(":memory:")) as db:
        return [
            url
            for family, suffix_pattern, url in EDGE_FAMILIES
            if any(
                re.fullmatch(suffix_pattern, tail)
                and db.execute("SELECT ? LIKE ?", (family, head)).fetchone()[0]
                for head, tail in splits
            )
        ]


def purge_prefixes(connection, zone_id, token, prefixes):
    # Do not print the response body or exception text: neither is trusted to omit credentials.
    with closing(connection):
        try:
            connection.request(
                "POST",
                f"/client/v4/zones/{zone_id}/purge_cache",
                body=json.dumps({"prefixes": prefixes}),
                headers={
                    "Authorization": f"Bearer {token}",
                    "Content-Type": "application/json",
                },
            )
            response = connection.getresponse()
            if not 200 <= response.status < 300:
                raise ValueError(
                    f"Cloudflare cache purge failed (HTTP {response.status})."
                )
            body = response.read(65537)
        except (OSError, http.client.HTTPException):
            raise ValueError("Cloudflare cache purge request failed.") from None

    if len(body) > 65536:
        raise ValueError("Cloudflare cache purge response exceeded 64 KiB.")
    try:
        result = json.loads(body)
    except ValueError:
        raise ValueError("Cloudflare cache purge returned invalid JSON.") from None
    if not isinstance(result, dict) or result.get("success") is not True:
        raise ValueError("Cloudflare did not confirm the cache purge.")


def run(prefix, zone_id, token, *, check_only, connect=http.client.HTTPSConnection):
    prefixes = edge_prefixes(prefix)
    if not prefixes:
        return "No Cloudflare-cached API routes match this cache key prefix."
    if not re.fullmatch(r"[a-fA-F0-9]{32}", zone_id):
        raise ValueError(
            "Set repository variable CLOUDFLARE_ZONE_ID to the 32-digit hex zone ID."
        )
    if not re.fullmatch(r"[!-~]+", token):
        raise ValueError(
            "Set repository secret CLOUDFLARE_CACHE_PURGE_TOKEN to a zone-scoped Cache Purge token."
        )
    if check_only:
        return "Cloudflare cache purge settings are present."

    purge_prefixes(connect("api.cloudflare.com", timeout=20), zone_id, token, prefixes)
    return "Purged Cloudflare cache for: " + ", ".join(prefixes)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--check", action="store_true", help="Check settings without sending a purge"
    )
    args = parser.parse_args()
    try:
        print(
            run(
                os.environ.get("PREFIX", ""),
                os.environ.get("CLOUDFLARE_ZONE_ID", ""),
                os.environ.get("CLOUDFLARE_CACHE_PURGE_TOKEN", ""),
                check_only=args.check,
            )
        )
    except ValueError as exc:
        raise SystemExit(f"::error::{exc}") from None


if __name__ == "__main__":
    main()
