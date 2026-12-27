#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""AnimeShot2 public gallery downloader (Python 3.9+).

Install: python -m pip install requests beautifulsoup4 tqdm
Run:     python animeshot_downloader.py --max-pages 3
Storage: pictures/YYYY/M, metadata/YYYY/M/map.json, ids.comma
Update:  python animeshot_downloader.py --incremental
Source:  https://github.com/bitinn/animeshot2
"""

import argparse
import json
import os
import random
import re
import sys
import time
from contextlib import contextmanager
from collections import defaultdict
from dataclasses import dataclass
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from pathlib import Path
from urllib.parse import urljoin, urlsplit
from urllib.robotparser import RobotFileParser

import requests
from bs4 import BeautifulSoup
from tqdm import tqdm

BASE = "https://as2.bitinn.net"
USER_AGENT = "AnimeShotArchive/1.0"
SHOT_RE = re.compile(r"/shot/([a-zA-Z0-9_-]{2,100})/?")
PAGE_RE = re.compile(r"/recent/(\d+)/?")
CUID_RE = re.compile(r"c[0-9a-z]{24}")


class CrawlError(Exception):
    """Stop the crawl without discarding completed downloads."""


@dataclass(frozen=True)
class Shot:
    id: str
    subtitle: str
    legacy: bool

    @property
    def filename(self):
        suffix = "1200" if self.legacy else "1080p"
        return f"{self.id}.{suffix}.jpg"

    @property
    def image_url(self):
        root = "/uploads/legacy/" if self.legacy else "/uploads/"
        return f"{BASE}{root}{self.id[-2:]}/{self.filename}"

    @property
    def detail_url(self):
        return f"{BASE}/shot/{self.id}"

    def metadata(self):
        return {
            "id": self.id,
            "uploaded_at": cuid_time(self.id),
            "subtitle": self.subtitle,
            "detail_url": self.detail_url,
            "image_url": self.image_url,
            "resolution": "legacy_1200" if self.legacy else "1080p",
        }


def cuid_time(image_id):
    """CUID v1 creation time, not necessarily the database created time."""
    if not CUID_RE.fullmatch(image_id):
        return None
    try:
        milliseconds = int(image_id[1:9], 36)
        dt = datetime.fromtimestamp(milliseconds / 1000, tz=timezone.utc)
        return dt.isoformat(timespec="milliseconds").replace("+00:00", "Z")
    except (ValueError, OverflowError, OSError):
        return None


def same_site_path(value):
    url = urlsplit(urljoin(BASE + "/", value))
    if url.scheme != "https" or url.netloc != urlsplit(BASE).netloc:
        return None
    return url.path


def parse_recent(html):
    """Parse the public listing without visiting individual detail pages."""
    soup = BeautifulSoup(html, "html.parser")
    shots = []
    for card in soup.select(".card"):
        link = card.select_one('.card-footer a[href^="/shot/"]')
        img = card.select_one(".card-image img")
        if link is None and img is None:
            continue
        if link is None or img is None:
            raise CrawlError("Incomplete image card; listing layout may have changed.")

        match = SHOT_RE.fullmatch(same_site_path(link["href"]) or "")
        if match is None:
            raise CrawlError(f"Unexpected detail URL: {link['href']}")
        image_id = match.group(1)
        src = same_site_path(img.get("src", ""))
        folder = image_id[-2:]

        if src == f"/uploads/{folder}/{image_id}.720p.jpg":
            legacy = False
        elif src == f"/uploads/legacy/{folder}/{image_id}.1200.jpg":
            legacy = True
        else:
            raise CrawlError(f"Unrecognized image path: {src}")

        subtitle = img.get("alt")
        if subtitle is None:
            paragraph = card.select_one(".card-body p")
            if paragraph is None:
                raise CrawlError(f"Subtitle field missing: {image_id}")
            subtitle = paragraph.get_text()

        shots.append(Shot(image_id, subtitle, legacy))

    page_numbers = []
    for anchor in soup.select(".pagination a[href]"):
        match = PAGE_RE.fullmatch(same_site_path(anchor["href"]) or "")
        if match:
            page_numbers.append(int(match.group(1)))

    if not shots or not page_numbers:
        raise CrawlError("No image cards or pagination found; refusing to assume completion.")
    return shots, max(page_numbers)


def retry_after(value):
    """Return Retry-After in seconds, accepting seconds or HTTP dates."""
    if not value:
        return 0
    try:
        return max(0, float(value))
    except ValueError:
        try:
            return max(0, (
                parsedate_to_datetime(value) - datetime.now(timezone.utc)
            ).total_seconds())
        except (ValueError, TypeError, OverflowError):
            return 0


class Client:
    def __init__(self, delay_min, delay_max):
        self.session = requests.Session()
        self.session.headers.update({"User-Agent": USER_AGENT})
        self.delay_min = delay_min
        self.delay_max = delay_max
        self.site_delay = 0
        self.last_finished = None
        self.robots = None

    def close(self):
        self.session.close()

    def _pause(self):
        if self.last_finished is not None:
            interval = max(
                random.uniform(self.delay_min, self.delay_max),
                self.site_delay,
            )
            time.sleep(max(0, interval - (time.monotonic() - self.last_finished)))

    def get(self, url, allow_missing=False):
        """All listing/image requests and retries share a single rate limiter."""
        if self.robots is not None and not self.robots.can_fetch(USER_AGENT, url):
            raise CrawlError(f"robots.txt disallows: {url}")

        for attempt in range(3):
            self._pause()
            try:
                # No hidden follow-up requests through automatic redirects.
                response = self.session.get(
                    url, timeout=(10, 45), allow_redirects=False
                )
            except requests.RequestException as exc:
                self.last_finished = time.monotonic()
                if attempt == 2:
                    raise CrawlError(f"Network error: {url}: {exc}") from exc
                wait = 10 * (2 ** attempt)
                tqdm.write(f"Network error; retry in {wait}s: {url}")
                time.sleep(wait)
                continue

            self.last_finished = time.monotonic()
            status = response.status_code
            if status == 200:
                return response
            if allow_missing and status in (404, 410):
                return response

            hint = response.headers.get("Retry-After")
            response.close()
            if status in (401, 403, 429):
                suffix = f"; Retry-After: {hint}" if hint else ""
                raise CrawlError(f"HTTP {status}{suffix}; stopping: {url}")

            if status == 408 or 500 <= status < 600:
                if attempt == 2:
                    raise CrawlError(f"HTTP {status} after retries: {url}")
                wait = max(10 * (2 ** attempt), retry_after(hint))
                if wait > 300:
                    raise CrawlError(f"Server requested a long delay ({wait:.0f}s); stopping.")
                tqdm.write(f"HTTP {status}; retry in {wait:.0f}s: {url}")
                time.sleep(wait)
                continue

            raise CrawlError(f"Unexpected HTTP {status}: {url}")

        raise CrawlError(f"Request failed: {url}")

    def check_robots(self):
        url = BASE + "/robots.txt"
        with self.get(url, allow_missing=True) as response:
            if response.status_code in (404, 410):
                return  # No robots.txt published at this URL.
            parser = RobotFileParser(url)
            parser.parse(response.content.decode("utf-8-sig", errors="replace").splitlines())

        self.robots = parser
        self.site_delay = parser.crawl_delay(USER_AGENT) or 0
        rate = parser.request_rate(USER_AGENT)
        if rate and rate.requests > 0:
            self.site_delay = max(self.site_delay, rate.seconds / rate.requests)
        if not parser.can_fetch(USER_AGENT, BASE + "/recent"):
            raise CrawlError("robots.txt disallows the recent gallery.")


def good_jpeg(path):
    """Lightweight check for a completed JPEG (not a full image decode)."""
    try:
        with path.open("rb") as f:
            if path.stat().st_size < 100 or f.read(2) != b"\xff\xd8":
                return False
            f.seek(-2, os.SEEK_END)
            return f.read(2) == b"\xff\xd9"
    except (OSError, ValueError):
        return False



ID_RE = re.compile(r"[a-zA-Z0-9_-]{2,100}")
NAME_RE = re.compile(r"([a-zA-Z0-9_-]{2,100})\.(1080p|1200)\.jpg")
PENDING_STATE = ".incremental-state.jsonl"
INDEX_JOURNAL = ".ids-commit.json"
BATCH_SIZE = 100


def atomic_bytes(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + (".part" if path.suffix == ".jpg" else ".tmp"))
    with tmp.open("wb") as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def atomic_json(path, data):
    atomic_bytes(path, (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8"))


def load_map(path):
    if not path.exists():
        return {}
    with path.open("r", encoding="utf-8") as f:
        data = json.load(f)
    if not isinstance(data, dict):
        raise CrawlError(f"Expected a JSON object: {path}")
    return data


def normalize_time(value, image_id):
    """Return ISO UTC timestamp, falling back to the timestamp in the ID."""
    if isinstance(value, str) and value:
        try:
            dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
            if dt.tzinfo is None:
                dt = dt.replace(tzinfo=timezone.utc)
            return dt.astimezone(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
        except (ValueError, OverflowError):
            pass
    return cuid_time(image_id)


def month_key(uploaded_at):
    if uploaded_at is None:
        return ("unknown", "unknown")
    dt = datetime.fromisoformat(uploaded_at.replace("Z", "+00:00")).astimezone(timezone.utc)
    return (str(dt.year), str(dt.month))


@contextmanager
def archive_lock(root):
    """Prevent concurrent writers on POSIX and Windows; OS releases on exit."""
    root.mkdir(parents=True, exist_ok=True)
    with (root / ".archive.lock").open("a+b") as f:
        if os.name == "nt":
            import msvcrt
            if f.seek(0, os.SEEK_END) == 0:
                f.write(b"\0")
                f.flush()
            f.seek(0)
            try:
                msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)
            except OSError as exc:
                raise CrawlError("Archive is locked by another process.") from exc
        else:
            import fcntl
            try:
                fcntl.flock(f.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as exc:
                raise CrawlError("Archive is locked by another process.") from exc
        try:
            yield
        finally:
            if os.name == "nt":
                f.seek(0)
                msvcrt.locking(f.fileno(), msvcrt.LK_UNLCK, 1)
            else:
                fcntl.flock(f.fileno(), fcntl.LOCK_UN)


class IdIndex:
    """One in-memory set and append-only CSV commits.

    A small redo journal makes a partially written index append recoverable.
    All corresponding image files and monthly maps must be committed FIRST.
    """
    def __init__(self, root):
        self.path = root / "ids.comma"
        self.journal = root / INDEX_JOURNAL
        if self.journal.exists():
            self._recover()
        if not self.path.exists():
            atomic_bytes(self.path, b"")
        raw = self.path.read_text(encoding="ascii")
        values = raw.split(",") if raw else []
        if any(not ID_RE.fullmatch(i) for i in values):
            raise CrawlError("Invalid ids.comma; use migrate.py --rebuild-index to repair it.")
        self.ids = set(values)

    def _recover(self):
        state = load_map(self.journal)
        offset = state.get("offset")
        items = state.get("ids")
        if (type(offset) is not int or offset < 0 or
                not isinstance(items, list) or not items or
                not all(isinstance(i, str) and ID_RE.fullmatch(i) for i in items)):
            raise CrawlError("Invalid ID commit journal.")
        if not self.path.exists() and offset != 0:
            raise CrawlError("ids.comma missing during commit recovery.")
        mode = "r+b" if self.path.exists() else "w+b"
        payload = (("," if offset else "") + ",".join(items)).encode("ascii")
        with self.path.open(mode) as f:
            size = f.seek(0, os.SEEK_END)
            if size < offset or size > offset + len(payload):
                raise CrawlError("ids.comma changed outside the interrupted commit.")
            f.seek(offset)
            # A partial append must match the prefix of the intended append.
            actual = f.read()
            if not payload.startswith(actual):
                raise CrawlError("ids.comma conflicts with its commit journal.")
            f.seek(offset)
            f.write(payload)
            f.truncate()
            f.flush()
            os.fsync(f.fileno())
        self.journal.unlink()

    def add_many(self, items):
        items = list(dict.fromkeys(i for i in items if i not in self.ids))
        if not items:
            return
        if self.journal.exists():
            raise CrawlError("An ID commit is already pending; restart to recover it.")
        atomic_json(self.journal, {"offset": self.path.stat().st_size, "ids": items})
        self._recover()
        self.ids.update(items)


def read_pending(path, repair_tail=False):
    """Read a version-2 incremental intent log."""
    with path.open("r+b" if repair_tail else "rb") as f:
        header = f.readline()
        if not header.endswith(b"\n"):
            raise CrawlError(f"Incomplete checkpoint header: {path}")
        state = json.loads(header)
        if (not isinstance(state, dict) or state.get("version") != 2
                or not isinstance(state.get("strict_1080p"), bool)):
            raise CrawlError(f"Invalid incremental checkpoint: {path}")
        pending = set()
        while True:
            offset = f.tell()
            line = f.readline()
            if not line:
                break
            if not line.endswith(b"\n"):
                if repair_tail:
                    f.truncate(offset)
                    f.flush()
                    os.fsync(f.fileno())
                break
            image_id = json.loads(line)
            if not isinstance(image_id, str) or not ID_RE.fullmatch(image_id):
                raise CrawlError(f"Invalid ID in checkpoint: {path}")
            pending.add(image_id)
    return state["strict_1080p"], pending


class IncrementalCheckpoint:
    """Record only new IDs, before downloading, to resume without early stopping."""
    def __init__(self, root, strict_1080p):
        self.path = root / PENDING_STATE
        self.strict = strict_1080p
        self.pending = set()
        self.resumed = self.path.exists()
        if self.resumed:
            strict, self.pending = read_pending(self.path, repair_tail=True)
            if strict != self.strict:
                raise CrawlError("Resume incremental update with the original --strict-1080p setting.")

    def before_download(self, image_id):
        if image_id in self.pending:
            return
        if not self.path.exists():
            atomic_bytes(self.path, (json.dumps({
                "version": 2, "strict_1080p": self.strict
            }) + "\n").encode("utf-8"))
        with self.path.open("a", encoding="utf-8", newline="\n") as f:
            f.write(json.dumps(image_id) + "\n")
            f.flush()
            os.fsync(f.fileno())
        self.pending.add(image_id)

    def finish(self):
        self.path.unlink(missing_ok=True)


class Archive:
    """Load monthly maps only when committing changed records."""
    def __init__(self, root):
        self.root = root
        self.index = IdIndex(root)
        self.staged = defaultdict(dict)
        self.staged_ids = set()
        self.root.joinpath("pictures").mkdir(exist_ok=True)
        self.root.joinpath("metadata").mkdir(exist_ok=True)

    def contains(self, image_id):
        return image_id in self.index.ids or image_id in self.staged_ids

    def stage(self, shot, metadata):
        key = month_key(metadata["uploaded_at"])
        self.staged[key][shot.filename] = metadata
        self.staged_ids.add(shot.id)
        if len(self.staged_ids) >= BATCH_SIZE:
            self.flush()

    def flush(self):
        if not self.staged_ids:
            return
        # If a previous flush failed during index append, leave the durable
        # journal for recovery on the next invocation, not a second append.
        if self.index.journal.exists():
            raise CrawlError("ID commit interrupted; restart to recover.")
        for (year, month), changes in self.staged.items():
            path = self.root / "metadata" / year / month / "map.json"
            records = load_map(path)
            records.update(changes)
            atomic_json(path, records)
        # Images already exist, and all affected maps have been committed.
        self.index.add_many(record["id"] for group in self.staged.values()
                            for record in group.values())
        self.staged.clear()
        self.staged_ids.clear()

    def fetch(self, client, shot):
        record = shot.metadata()
        year, month = month_key(record["uploaded_at"])
        destination = self.root / "pictures" / year / month / shot.filename
        # Only unindexed IDs reach this method. Recover an image left by a
        # previous interruption without downloading it again.
        if good_jpeg(destination):
            result = "recovered"
        else:
            with client.get(shot.image_url, allow_missing=True) as response:
                if response.status_code in (404, 410):
                    return "missing"
                data = response.content
            if (len(data) < 100 or not data.startswith(b"\xff\xd8")
                    or not data.endswith(b"\xff\xd9")):
                raise CrawlError(f"Response is not a complete JPEG: {shot.image_url}")
            atomic_bytes(destination, data)
            result = "downloaded"
        self.stage(shot, record)
        return result


def page_url(page):
    return BASE + "/recent" + (f"/{page}" if page > 1 else "")


def crawl(args, client, archive, checkpoint=None):
    counts = dict(downloaded=0, recovered=0, skipped=0, missing=0, legacy_skipped=0)
    page = args.start_page
    last_page = site_last_page = boundary_id = None
    incremental = checkpoint is not None
    try:
        with tqdm(unit="page", desc="AnimeShot update" if incremental else "AnimeShot",
                  dynamic_ncols=True) as bar:
            while last_page is None or page <= last_page:
                with client.get(page_url(page)) as response:
                    shots, site_last_page = parse_recent(response.content)
                if site_last_page < page:
                    raise CrawlError("Page range changed; restart from the latest listing.")
                if last_page is None:
                    last_page = site_last_page
                    if args.max_pages is not None:
                        last_page = min(last_page, page + args.max_pages - 1)
                else:
                    last_page = min(last_page, site_last_page)
                if not incremental or args.max_pages is not None:
                    bar.total = last_page - args.start_page + 1
                for shot in shots:
                    if shot.legacy and args.strict_1080p:
                        counts["legacy_skipped"] += 1
                    elif archive.contains(shot.id):
                        counts["skipped"] += 1
                        if incremental and shot.id not in checkpoint.pending:
                            boundary_id = shot.id
                    else:
                        if incremental:
                            checkpoint.before_download(shot.id)
                        result = archive.fetch(client, shot)
                        counts[result] += 1
                        if result == "missing":
                            tqdm.write(f"Image unavailable: {shot.image_url}")
                    bar.set_postfix(page=page, new=counts["downloaded"],
                                    recovered=counts["recovered"], skip=counts["skipped"],
                                    missing=counts["missing"], legacy_skip=counts["legacy_skipped"])
                    if boundary_id is not None:
                        break
                if boundary_id is not None:
                    bar.total = bar.n + 1
                    bar.update(1)
                    tqdm.write(f"Reached an indexed image: {boundary_id}")
                    break
                if incremental and page == last_page:
                    bar.total = bar.n + 1
                bar.update(1)
                page += 1
    finally:
        # Ctrl+C and normal errors commit only this run's changed months.
        archive.flush()

    if incremental:
        counts["boundary_id"] = boundary_id
        counts["incremental_complete"] = (boundary_id is not None or
            (site_last_page is not None and page > site_last_page))
    return counts


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("."),
                        help="Project directory containing pictures/, metadata/, ids.comma.")
    parser.add_argument("--incremental", action="store_true",
                        help="Stop at the first indexed ID from before this update.")
    parser.add_argument("--start-page", type=int, default=1)
    parser.add_argument("--max-pages", type=int, default=None)
    parser.add_argument("--delay-min", type=float, default=1.0)
    parser.add_argument("--delay-max", type=float, default=2.0)
    parser.add_argument("--strict-1080p", action="store_true")
    args = parser.parse_args()
    if args.start_page < 1 or (args.max_pages is not None and args.max_pages < 1):
        parser.error("Page numbers and limits must be positive.")
    if args.incremental and args.start_page != 1:
        parser.error("--incremental must start from page 1.")
    if not (1 <= args.delay_min <= args.delay_max < float("inf")):
        parser.error("Require 1 <= delay-min <= delay-max < infinity.")
    root = args.root.resolve()
    print(f"Starting {'incremental update' if args.incremental else 'full scan'}: {root}", flush=True)
    client = Client(args.delay_min, args.delay_max)
    try:
        with archive_lock(root):
            # Layout guard only: all migration operations live in migrate.py.
            if (root / "pictures" / "map.json").exists():
                raise CrawlError("Old layout detected. Run migrate.py first.")
            print("Loading ids.comma...", flush=True)
            archive = Archive(root)
            print(f"Indexed IDs: {len(archive.index.ids):,}. No historical file or map scan.", flush=True)
            checkpoint = IncrementalCheckpoint(root, args.strict_1080p) if args.incremental else None
            if checkpoint is not None and checkpoint.resumed:
                print(f"Resuming incremental update: {len(checkpoint.pending):,} pending IDs.", flush=True)
            elif checkpoint is None and (root / PENDING_STATE).exists():
                raise CrawlError("An incremental update is unfinished; resume it with --incremental first.")
            print("Checking robots.txt...", flush=True)
            client.check_robots()
            print(f"Fetching recent page {args.start_page}...", flush=True)
            counts = crawl(args, client, archive, checkpoint)
            if checkpoint is not None:
                if counts["incremental_complete"] and not counts["missing"]:
                    checkpoint.finish()
                    print("Incremental update complete.", flush=True)
                else:
                    print("Incremental update incomplete; run --incremental again.", flush=True)
            print(f"Finished: {counts}; indexed IDs: {len(archive.index.ids):,}")
            return 1 if counts["missing"] else 0
    except KeyboardInterrupt:
        print("\nInterrupted. Run the same command to resume.")
        return 130
    except (CrawlError, OSError, ValueError) as exc:
        print(f"\nStopped: {exc}", file=sys.stderr)
        return 1
    finally:
        client.close()


if __name__ == "__main__":
    sys.exit(main())
