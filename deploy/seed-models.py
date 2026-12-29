#!/usr/bin/env python3
"""Seed a fresh new-api SQLite DB with the JoySort gateway metadata.

Inserts vendors, the 16 public models, one channel per model, and the
pricing options (ModelPrice / ModelRatio / CompletionRatio / CacheRatio)
from playbook gateway-redesign-v2 §2/§3.1 (QuotaPerUnit = 500000).

Catalog source: ``~/gateway/catalog.yaml`` when it exists (parsed with
PyYAML if available). When the catalog is not ready yet, the embedded
PLAYBOOK_MODELS table below is used instead and a warning is printed —
the embedded table mirrors the playbook exactly, so the seed works
before catalog.yaml is finalized. Re-running the script is idempotent
(upserts by name / model_name / channel name).

Usage:
    python3 deploy/seed-models.py [--catalog PATH] [--db PATH]
        [--quota-per-unit 500000]

The target DB is created with only the tables this script writes
(vendors, models, channels, abilities, options); run it against a
fresh DB, then let the new-api binary migrate the rest on startup.
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3
import sys
import time

# Public name -> (vendor, channel_type, base_url, queue_model, plugin,
#                 endpoints, tags, icon, description,
#                 pricing)
# pricing: ("token", prompt_usd_per_1m, completion_usd_per_1m, cache_ratio)
#       or ("price", model_price_usd)  or ("video", {480p: ..., 768p: ...})
# Channel type 1 = OpenAI-compatible direct; 61 = task plugin.
PLAYBOOK_MODELS = [
    ("DeepSeek-V4.1-Flash-1214", "DeepSeek", 1, "http://172.30.3.175:8300", None, None,
     ["/v1/chat/completions"], "chat", "DeepSeek",
     "DeepSeek V4.1 Flash on the GB10 ring (TP4).",
     ("token", 0.02, 0.10, 0.9)),
    ("Qwen4-35B-A3B-NVFP4", "Alibaba/Qwen", 1, "http://172.30.3.207:8000", None, None,
     ["/v1/chat/completions"], "chat", "Qwen",
     "Qwen4 35B-A3B NVFP4 on V100 CT101.",
     ("token", 0.02, 0.15, None)),
    ("Muse-Glimmer-1.5-30B-NVFP4", "Meta", 1, "http://172.30.3.144:18000", None, None,
     ["/v1/chat/completions"], "chat", "Meta",
     "Muse Glimmer 1.5 30B NVFP4 on V100 CT109.",
     ("token", 0.30, 1.20, 0.1333)),
    ("gemma-4-12b-uncensored", "Google", 1, "http://172.30.3.110:8010", None, None,
     ["/v1/chat/completions"], "chat", "Gemma",
     "Gemma 4 12B uncensored, local deployment. Price is estimated.",
     ("token", 0.14, 0.40, None)),
    ("qwen-image-2.1", "Alibaba/Qwen", 61, "http://172.30.3.164:8290", "joysort-qwen-image", "qwen-image-2.1",
     ["/v1/images/generations", "/v1/images/edits"], "image", "Qwen",
     "Qwen Image 2.1 via qwen-central (workers w110-0, w110-1, w202-0).",
     ("price", 0.0058)),
    ("minimax-h3-image", "MiniMax", 61, "http://172.30.3.164:8290", "joysort-h3-image", "minimax-h3-image",
     ["/v1/images/generations", "/v1/images/edits"], "image", "MiniMax",
     "MiniMax H3 Image via qwen-central (worker w24-0).",
     ("price", 0.0115)),
    ("unlimited-svg", "JoySort", 61, "http://172.30.3.164:8290", "joysort-svg", "unlimited-svg",
     ["/v1/images/generations"], "image", "JoySort",
     "Unlimited SVG generation via qwen-central (worker w250-0). Price is estimated.",
     ("price", 0.01)),
    ("v100-qwen-image-2.1", "Alibaba/Qwen", 61, "http://172.30.3.128:8293", "joysort-qwen-image", "qwen-image-2.1",
     ["/v1/images/generations", "/v1/images/edits"], "image", "Qwen",
     "Qwen Image 2.1 on V100 CT104 GPU4 via v100-image-queue.",
     ("price", 0.0058)),
    ("v100-h3-image", "MiniMax", 61, "http://172.30.3.128:8293", "joysort-h3-image", "h3-image",
     ["/v1/images/generations", "/v1/images/edits"], "image", "MiniMax",
     "H3 Image on V100 CT104 GPU5 via v100-image-queue.",
     ("price", 0.0115)),
    ("minimax-h3-video", "MiniMax", 61, "http://172.30.3.164:8291", "joysort-h3-video", "minimax-h3",
     ["/v1/videos"], "video", "MiniMax",
     "MiniMax H3 video via h3-central (worker w102-0).",
     ("video", {"480p": 0.05, "768p": 0.08})),
    ("v100-h3-video", "MiniMax", 61, "http://172.30.3.128:8292", "joysort-h3-video", "h3-video",
     ["/v1/videos"], "video", "MiniMax",
     "H3 video on V100 CT104 GPU6 via v100-video-queue.",
     ("video", {"480p": 0.05, "768p": 0.08})),
    ("hi3d", "Tencent", 61, "http://172.30.3.102:8199", "joysort-hi3d", "hi3d",
     ["/v1/tasks/joysort-hi3d"], "3d", "Tencent",
     "Hi3D (Hunyuan3D + Hi3D refine) on 172.30.3.102:8199.",
     ("price", 0.50)),
    ("qwen3-asr-1.7b", "Alibaba/Qwen", 1, "http://172.30.3.250:8000", None, None,
     ["/v1/audio/transcriptions"], "asr", "Qwen",
     "Qwen3-ASR 1.7B on 172.30.3.250.",
     ("price", 0.0043)),
    ("dictate-polish", "JoySort", 1, "http://172.30.3.164:8305", None, None,
     ["/v1/audio/transcriptions"], "asr", "JoySort",
     "Dictation gateway: ASR + LLM polish on 172.30.3.164:8305. Billed per audio minute only.",
     ("price", 0.0043)),
    ("voxcpm2", "JoySort", 1, "http://172.30.3.164:8299", None, None,
     ["/v1/audio/speech"], "tts", "JoySort",
     "VoxCPM2 TTS via standard-api shim to 172.30.3.202.",
     ("price", 0.00006)),
    ("cosyvoice3", "Alibaba/Qwen", 1, "http://172.30.3.164:8299", None, None,
     ["/v1/audio/speech"], "tts", "Qwen",
     "CosyVoice3 TTS via standard-api shim to 172.30.3.202.",
     ("price", 0.00006)),
]

SCHEMA = """
CREATE TABLE IF NOT EXISTS vendors (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, description TEXT,
  icon TEXT, status INTEGER DEFAULT 1, created_time INTEGER, updated_time INTEGER,
  deleted_at DATETIME);
CREATE TABLE IF NOT EXISTS models (
  id INTEGER PRIMARY KEY AUTOINCREMENT, model_name TEXT NOT NULL UNIQUE, description TEXT,
  icon TEXT, tags TEXT, vendor_id INTEGER, endpoints TEXT, status INTEGER DEFAULT 1,
  sync_official INTEGER DEFAULT 1, created_time INTEGER, updated_time INTEGER,
  deleted_at DATETIME, name_rule INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS channels (
  id INTEGER PRIMARY KEY AUTOINCREMENT, type INTEGER DEFAULT 0, key TEXT NOT NULL,
  openai_organization TEXT, test_model TEXT, status INTEGER DEFAULT 1, name TEXT,
  weight INTEGER DEFAULT 0, created_time INTEGER, test_time INTEGER,
  response_time INTEGER, base_url TEXT DEFAULT '', other TEXT, balance REAL,
  balance_updated_time INTEGER, models TEXT, "group" TEXT DEFAULT 'default',
  used_quota INTEGER DEFAULT 0, model_mapping TEXT, status_code_mapping TEXT,
  priority INTEGER DEFAULT 0, auto_ban INTEGER DEFAULT 1, other_info TEXT,
  tag TEXT, setting TEXT, param_override TEXT, header_override TEXT, remark TEXT,
  channel_info TEXT);
CREATE TABLE IF NOT EXISTS abilities (
  "group" TEXT NOT NULL, model TEXT NOT NULL, channel_id INTEGER NOT NULL,
  enabled NUMERIC, priority INTEGER DEFAULT 0, weight INTEGER DEFAULT 0, tag TEXT,
  PRIMARY KEY ("group", model, channel_id));
CREATE TABLE IF NOT EXISTS options (key TEXT PRIMARY KEY, value TEXT);
"""


def load_catalog(path: str | None) -> list[tuple]:
    """Return PLAYBOOK_MODELS, or the catalog.yaml rows when usable."""
    if path is None:
        path = os.path.expanduser("~/gateway/catalog.yaml")
    if not os.path.exists(path):
        print(f"warning: catalog not found at {path}; using embedded playbook table", file=sys.stderr)
        return PLAYBOOK_MODELS
    try:
        import yaml  # type: ignore
    except ImportError:
        print("warning: PyYAML unavailable; using embedded playbook table", file=sys.stderr)
        return PLAYBOOK_MODELS
    with open(path) as fh:
        data = yaml.safe_load(fh)
    rows = data.get("models", []) if isinstance(data, dict) else []
    if not rows:
        print(f"warning: no models in {path}; using embedded playbook table", file=sys.stderr)
        return PLAYBOOK_MODELS
    converted = []
    for m in rows:
        pricing = m.get("pricing", {})
        kind = pricing.get("mode", pricing.get("unit", "price"))
        if kind == "per-1M" or kind == "token":
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("channel_type", 1),
                m.get("upstream_address", ""), m.get("plugin"), m.get("queue_submit_model"),
                m.get("endpoints", []), ",".join(m.get("tags", []) or []), m.get("icon", ""),
                m.get("description", ""),
                ("token", pricing["prompt_usd"], pricing["completion_usd"],
                 pricing.get("cache_ratio")),
            ))
            continue
        if kind == "per-second" or kind == "video":
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("channel_type", 61),
                m.get("queue_address", ""), m.get("plugin"), m.get("queue_submit_model"),
                m.get("endpoints", []), ",".join(m.get("tags", []) or []), m.get("icon", ""),
                m.get("description", ""),
                ("video", pricing.get("tiers", {m.get("name", ""): pricing.get("usd_per_second", pricing.get("price_usd", 0))})),
            ))
            continue
        if kind in ("per-image", "per-minute", "per-char", "per-once"):
            usd = pricing.get("usd", pricing.get("price_usd", pricing.get("usd_per_unit", 0)))
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("channel_type", 61),
                m.get("queue_address") or m.get("upstream_address", ""), m.get("plugin"), m.get("queue_submit_model"),
                m.get("endpoints", []), ",".join(m.get("tags", []) or []), m.get("icon", ""),
                m.get("description", ""),
                ("price", usd),
            ))
            continue
        if kind == "token":
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("type", 1),
                m.get("base_url", ""), m.get("plugin"), m.get("queue_model"),
                m.get("endpoints", []), m.get("tags", ""), m.get("icon", ""),
                m.get("description", ""),
                ("token", pricing["prompt_usd_per_1m"], pricing["completion_usd_per_1m"],
                 pricing.get("cache_ratio")),
            ))
        elif kind == "video":
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("type", 61),
                m.get("base_url", ""), m.get("plugin"), m.get("queue_model"),
                m.get("endpoints", []), m.get("tags", ""), m.get("icon", ""),
                m.get("description", ""),
                ("video", pricing["tiers"]),
            ))
        else:
            converted.append((
                m["name"], m.get("vendor", "JoySort"), m.get("type", 1),
                m.get("base_url", ""), m.get("plugin"), m.get("queue_model"),
                m.get("endpoints", []), m.get("tags", ""), m.get("icon", ""),
                m.get("description", ""),
                ("price", pricing["usd"]),
            ))
    return converted


def pricing_maps(rows: list[tuple]) -> dict[str, dict[str, float]]:
    model_price: dict[str, float] = {}
    model_ratio: dict[str, float] = {}
    completion_ratio: dict[str, float] = {}
    cache_ratio: dict[str, float] = {}
    for row in rows:
        name, pricing = row[0], row[-1]
        if pricing[0] == "token":
            _, prompt, completion, cache = pricing
            # ModelRatio = prompt $/1M / 2 (QuotaPerUnit 500000 => 1M tokens = 500000 quota at ratio 1... see playbook §1.1)
            model_ratio[name] = prompt / 2
            if prompt:
                completion_ratio[name] = completion / prompt
            if cache is not None:
                cache_ratio[name] = cache
        elif pricing[0] == "video":
            for tier, price in pricing[1].items():
                model_price[f"{name}@{tier}"] = price
        else:
            model_price[name] = pricing[1]
    return {
        "ModelPrice": model_price,
        "ModelRatio": model_ratio,
        "CompletionRatio": completion_ratio,
        "CacheRatio": cache_ratio,
    }


def seed(db_path: str, rows: list[tuple], quota_per_unit: float) -> None:
    now = int(time.time())
    conn = sqlite3.connect(db_path)
    try:
        conn.executescript(SCHEMA)
        vendor_ids: dict[str, int] = {}
        for name, vendor, ctype, base_url, plugin, queue_model, endpoints, tags, icon, desc, _pricing in rows:
            if vendor not in vendor_ids:
                row = conn.execute("SELECT id FROM vendors WHERE name=?", (vendor,)).fetchone()
                if row:
                    vendor_ids[vendor] = row[0]
                else:
                    cur = conn.execute(
                        "INSERT INTO vendors (name, icon, status, created_time, updated_time) VALUES (?,?,1,?,?)",
                        (vendor, vendor, now, now))
                    vendor_ids[vendor] = cur.lastrowid
            conn.execute(
                """INSERT INTO models (model_name, description, icon, tags, vendor_id, endpoints,
                       status, sync_official, created_time, updated_time)
                   VALUES (?,?,?,?,?,?,1,1,?,?)
                   ON CONFLICT(model_name) DO UPDATE SET description=excluded.description,
                       icon=excluded.icon, tags=excluded.tags, vendor_id=excluded.vendor_id,
                       endpoints=excluded.endpoints, updated_time=excluded.updated_time""",
                (name, desc, icon, tags, vendor_ids[vendor], json.dumps(endpoints), now, now))
            setting = None
            if plugin:
                setting = json.dumps({
                    "task_plugin_key": plugin,
                    "plugin_config": {
                        "queue": base_url,
                        "queue_model": queue_model,
                        "public_model": name,
                    },
                })
            channel_name = f"joysort-{name}"
            row = conn.execute("SELECT id FROM channels WHERE name=?", (channel_name,)).fetchone()
            if row:
                channel_id = row[0]
                conn.execute(
                    "UPDATE channels SET type=?, base_url=?, models=?, setting=?, status=1 WHERE id=?",
                    (ctype, base_url, name, setting, channel_id))
            else:
                cur = conn.execute(
                    """INSERT INTO channels (type, key, status, name, base_url, models, "group",
                       setting, created_time) VALUES (?,?,1,?,?,?,'default',?,?)""",
                    (ctype, "seed-placeholder", channel_name, base_url, name, setting, now))
                channel_id = cur.lastrowid
            conn.execute(
                'INSERT OR REPLACE INTO abilities ("group", model, channel_id, enabled, priority, weight) VALUES (\'default\', ?, ?, 1, 0, 0)',
                (name, channel_id))
        for key, value in pricing_maps(rows).items():
            conn.execute("INSERT INTO options (key, value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
                         (key, json.dumps(value)))
        conn.execute("INSERT INTO options (key, value) VALUES ('QuotaPerUnit',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
                     (repr(float(quota_per_unit)),))
        conn.commit()
    finally:
        conn.close()


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--catalog", help="catalog.yaml path (default ~/gateway/catalog.yaml)")
    parser.add_argument("--db", default="new-api-seed.db", help="SQLite DB to populate")
    parser.add_argument("--quota-per-unit", type=float, default=500000.0)
    args = parser.parse_args()
    rows = load_catalog(args.catalog)
    seed(args.db, rows, args.quota_per_unit)
    print(f"seeded {args.db}: {len(rows)} models, {len(rows)} channels")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
