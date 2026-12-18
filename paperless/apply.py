#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11"
# dependencies = ["pyyaml"]
# ///
"""Make Paperless's tags, document types, correspondents and workflows match config.yaml.

Dry run by default; pass --apply to write. Objects are matched by name. Only the
fields config.yaml declares are compared, and nothing absent from it is
deleted: undeclared objects are listed as unmanaged. See README.md.
"""

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path

import yaml

DEFAULT_URL = "https://paperless.tail5f17e.ts.net"

MATCHING = {"none": 0, "any": 1, "all": 2, "literal": 3, "regex": 4, "fuzzy": 5, "auto": 6}
TRIGGER_TYPES = {
    "consumption_started": 1,
    "document_added": 2,
    "document_updated": 3,
    "scheduled": 4,
    "manual": 5,
}
ACTION_TYPES = {
    "assignment": 1,
    "removal": 2,
    "email": 3,
    "webhook": 4,
    "password_removal": 5,
    "move_to_trash": 6,
    "remote_ocr": 7,
    "apply_ai_suggestions": 8,
}
SOURCES = {"consume_folder": 1, "api_upload": 2, "mail_fetch": 3, "web_ui": 4}

SIMPLE_KINDS = [
    ("tags", "tags"),
    ("document_types", "document_types"),
    ("correspondents", "correspondents"),
]


class Client:
    def __init__(self, url: str, token: str):
        self.url = url.rstrip("/")
        self.token = token

    def request(self, method: str, path: str, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(
            f"{self.url}{path}",
            data=data,
            method=method,
            headers={
                "Authorization": f"Token {self.token}",
                "Accept": "application/json",
                "Content-Type": "application/json",
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                raw = resp.read()
                return json.loads(raw) if raw else None
        except urllib.error.HTTPError as e:
            sys.exit(f"{method} {path} failed: {e.code} {e.read().decode(errors='replace')}")

    def list(self, endpoint: str) -> list[dict]:
        results, path = [], f"/api/{endpoint}/?page_size=1000"
        while path:
            page = self.request("GET", path)
            results += page["results"]
            path = page["next"] and page["next"].removeprefix(self.url)
        return results


def normalise_simple(item: dict) -> dict:
    # Workflows act as "no owner" and see only unowned taxonomy; an API-created object is owned by the token's user.
    out = {"owner": None, **item}
    if "matching_algorithm" in out:
        out["matching_algorithm"] = MATCHING[out["matching_algorithm"]]
    return out


TAG_FIELDS = ("filter_has_tags", "filter_has_all_tags", "filter_has_not_tags", "assign_tags", "remove_tags")


def resolve_tags(obj: dict, tag_ids: dict[str, int]) -> dict:
    out = dict(obj)
    for field in TAG_FIELDS:
        if field in out:
            # A tag created in this same run is unknown on a dry run; show its name instead.
            out[field] = sorted(tag_ids.get(n.casefold(), f"<new:{n}>") for n in out[field])
    return out


def normalise_workflow(wf: dict, tag_ids: dict[str, int]) -> dict:
    out = {k: v for k, v in wf.items() if k not in ("triggers", "actions")}
    out["triggers"] = []
    for t in wf.get("triggers", []):
        t = dict(t)
        t["type"] = TRIGGER_TYPES[t["type"]]
        if "sources" in t:
            t["sources"] = sorted(SOURCES[s] for s in t["sources"])
        if "matching_algorithm" in t:
            t["matching_algorithm"] = MATCHING[t["matching_algorithm"]]
        out["triggers"].append(resolve_tags(t, tag_ids))
    out["actions"] = []
    for a in wf.get("actions", []):
        a = dict(a)
        a["type"] = ACTION_TYPES[a["type"]]
        out["actions"].append(resolve_tags(a, tag_ids))
    return out


def differs(desired: dict, live: dict) -> dict:
    """Declared fields whose live value differs, as {field: (live, desired)}."""
    changes = {}
    for key, want in desired.items():
        if key in ("triggers", "actions"):
            have = live.get(key, [])
            if len(have) != len(want) or any(
                differs(w, _canon(h)) for w, h in zip(want, have)
            ):
                changes[key] = ("…", "…")
        elif _canon_value(live.get(key)) != _canon_value(want):
            changes[key] = (live.get(key), want)
    return changes


def _canon(obj: dict) -> dict:
    out = dict(obj)
    if "sources" in out:
        out["sources"] = sorted(int(s) for s in out["sources"])
    return out


def _canon_value(v):
    return sorted(v) if isinstance(v, list) and all(isinstance(x, (int, str)) for x in v) else v


def sync(client: Client, endpoint: str, desired: list[dict], apply: bool, defaults: dict | None = None) -> int:
    objects = client.list(endpoint)
    live = {o["name"].casefold(): o for o in objects}
    for name in sorted({n for n in (o["name"].casefold() for o in objects) if sum(o["name"].casefold() == n for o in objects) > 1}):
        ids = [o["id"] for o in objects if o["name"].casefold() == name]
        print(f"  ! {endpoint}: duplicate name {name!r}, ids {ids}")
    pending = 0
    for item in desired:
        name = item["name"].casefold()
        if name not in live:
            print(f"  + {endpoint}: create {item['name']!r}")
            pending += 1
            if apply:
                client.request("POST", f"/api/{endpoint}/", item)
            continue
        changes = differs(item, live[name])
        if not changes:
            continue
        pending += 1
        for field, (have, want) in changes.items():
            print(f"  ~ {endpoint}: {item['name']!r} {field}: {have!r} -> {want!r}")
        if apply:
            if endpoint == "workflows":
                client.request("PUT", f"/api/{endpoint}/{live[name]['id']}/", item)
            else:
                patch = {k: item[k] for k in changes}
                client.request("PATCH", f"/api/{endpoint}/{live[name]['id']}/", patch)
    unmanaged = sorted(live[n]["name"] for n in set(live) - {i["name"].casefold() for i in desired})
    if unmanaged:
        print(f"  ? {endpoint}: unmanaged {', '.join(map(repr, unmanaged))}")
    for name in unmanaged if defaults else []:
        obj = live[name.casefold()]
        changes = differs(defaults, obj)
        if not changes:
            continue
        pending += 1
        for field, (have, want) in changes.items():
            print(f"  ~ {endpoint}: unmanaged {obj['name']!r} {field}: {have!r} -> {want!r}")
        if apply:
            client.request("PATCH", f"/api/{endpoint}/{obj['id']}/", {k: defaults[k] for k in changes})
    return pending


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--apply", action="store_true", help="write changes (default: dry run)")
    parser.add_argument("--config", type=Path, default=Path(__file__).with_name("config.yaml"))
    parser.add_argument("--url", default=os.environ.get("PAPERLESS_URL", DEFAULT_URL))
    args = parser.parse_args()

    token = os.environ.get("PAPERLESS_TOKEN")
    if not token:
        sys.exit("PAPERLESS_TOKEN is not set; see paperless/README.md")

    config = yaml.safe_load(args.config.read_text())
    client = Client(args.url, token)

    pending = 0
    defaults = config.get("unmanaged_defaults", {})
    for key, endpoint in SIMPLE_KINDS:
        d = defaults.get(key)
        d = d and {k: MATCHING[v] if k == "matching_algorithm" else v for k, v in d.items()}
        pending += sync(client, endpoint, [normalise_simple(i) for i in config.get(key, [])], args.apply, d)
    tag_ids = {t["name"].casefold(): t["id"] for t in client.list("tags")}
    workflows = [normalise_workflow(w, tag_ids) for w in config.get("workflows", [])]
    pending += sync(client, "workflows", workflows, args.apply)

    verb = "applied" if args.apply else "pending (dry run; --apply to write)"
    print(f"{pending} change(s) {verb}")


if __name__ == "__main__":
    main()
