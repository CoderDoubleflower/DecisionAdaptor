#!/usr/bin/env python3
"""Check management CRUD across a real container restart; no audit is sent."""

import argparse
import json
from pathlib import Path

from admin_fixture import ADMIN_KEY, request_json


def state(base):
    snapshot = request_json(base, "/admin/api/state", token=ADMIN_KEY)[0]
    assert snapshot["persistence"]["enabled"] and snapshot["persistence"]["healthy"]
    assert snapshot["totals"]["requests"] == 0, "Management CRUD must not send or record an audit"
    return snapshot


def public_keys(snapshot):
    return [{name: key[name] for name in ("id", "name", "enabled")} for key in snapshot["keys"]]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--phase", choices=("prepare", "verify"), required=True)
    parser.add_argument("--state-file", type=Path, required=True)
    args = parser.parse_args()
    before = state(args.base_url)
    if args.phase == "prepare":
        assert len(before["keys"]) == 2
        added = request_json(args.base_url, "/admin/api/keys", "POST", ADMIN_KEY,
                             {"name": "Container retained key", "key": "fixture-openai-only-container-retained"},
                             expected=201)[0]
        deleted = request_json(args.base_url, "/admin/api/keys", "POST", ADMIN_KEY,
                               {"name": "Container deleted key", "key": "fixture-openai-only-container-deleted"},
                               expected=201)[0]
        request_json(args.base_url, "/admin/api/keys/" + added["id"], "PATCH", ADMIN_KEY, {"enabled": False})
        for key_id in (deleted["id"], before["keys"][0]["id"]):
            request_json(args.base_url, "/admin/api/keys/" + key_id, "DELETE", ADMIN_KEY, expected=204)
        after = state(args.base_url)
        assert len(after["keys"]) == 2
        assert next(key for key in after["keys"] if key["id"] == added["id"])["status"] == "disabled"
        args.state_file.parent.mkdir(parents=True, exist_ok=True)
        args.state_file.write_text(json.dumps(public_keys(after), indent=2), encoding="utf-8")
        print("Container management CRUD persisted; ready for restart.")
    else:
        expected = json.loads(args.state_file.read_text(encoding="utf-8"))
        assert public_keys(before) == expected, "Restart lost changes or reimported a deleted environment key"
        assert sum(not key["enabled"] for key in before["keys"]) == 1
        print("Container restart preserved added/disabled/deleted keys on its private named volume.")


if __name__ == "__main__":
    main()
