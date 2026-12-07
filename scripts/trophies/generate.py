#!/usr/bin/env python3
"""Generate TROPHIES.md and assets/trophies.svg from verified OSS JSON records.

Uses Python 3 standard library only. Optionally computes deterministic bug ages
from git blame at each project's recorded head_sha (falling back cleanly to an
age-free layout if git/network fails or total runtime exceeds 10 minutes).
"""

from __future__ import annotations

import argparse
import html
import json
import math
import re
import subprocess
import sys
import time
from dataclasses import dataclass
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
DEFAULT_REPO_CACHE = Path("/tmp/kavach-trophies-repos")
AGE_BUDGET_SECONDS = 600.0
SUBPROCESS_TIMEOUT_SECONDS = 90.0

# Ordered keyword rules classifying each bug strictly from its JSON title + impact.
FAILURE_CLASSES: list[tuple[str, str, tuple[str, ...]]] = [
    (
        "retry/duplicate",
        "fam-0",
        (
            "retry",
            "retrying",
            "duplicate",
            "twice",
            "double-credit",
            "double-charge",
            "double-spend",
            "double-emit",
            "double_",
            "doubling",
            "re-appl",
        ),
    ),
    (
        "numeric precision",
        "fam-1",
        (
            "ieee-754",
            "float",
            "decimal",
            "truncat",
            "underflow",
            "overflow",
            "microsecond",
            "date_trunc",
            "1ms",
            "drift",
            "scaling",
        ),
    ),
    (
        "validation bypass",
        "fam-2",
        (
            "bypass",
            "validat",
            "omits",
            "skips",
            "inverts",
            "non-compliant",
            "unliquidated",
            "over-allocation",
            "over-debits",
        ),
    ),
    (
        "partial commit/state leak",
        "fam-3",
        (
            "partial",
            "rollback",
            "leak",
            "overwrite",
            "orphan",
            "strand",
            "drop",
            "reset",
            "under-sizing",
            "anchor",
        ),
    ),
]


@dataclass
class BugRecord:
    """One verified bug entry parsed from an oss-verified JSON file."""

    bug_id: str
    title: str
    impact: str
    code_ref: str
    path: str
    start_line: int
    end_line: int
    variants_passing: int
    variants_total: int
    regressions_passing: int
    regressions_total: int
    verdict: str
    failure_class: str
    fam_css: str
    age_years: float | None = None
    oldest_iso: str | None = None


@dataclass
class ProjectRecord:
    """One open-source project parsed from an oss-verified JSON file."""

    owner: str
    repo: str
    title: str
    language: str
    subpath: str
    head_sha: str
    stars: int
    bugs: list[BugRecord]
    since_year: int | None = None
    project_years: float | None = None
    head_iso: str | None = None


def resolve_default_web_dir() -> Path:
    """Locate the sibling web checkout across main and swarm worktree layouts."""
    candidates = [
        REPO_ROOT.parent / "web",
        REPO_ROOT.parent.parent / "web",
        Path("/Users/koustav/code/kavach-labs/web"),
    ]
    for cand in candidates:
        if (cand / "content" / "oss-verified").is_dir():
            return cand
    return candidates[0]


def parse_site_url(site_ts: Path) -> str:
    """Read SITE_URL from web/lib/site.ts."""
    text = site_ts.read_text(encoding="utf-8")
    match = re.search(r'export\s+const\s+SITE_URL\s*=\s*"([^"]+)"', text)
    if not match:
        raise ValueError(f"could not find SITE_URL in {site_ts}")
    return match.group(1).rstrip("/")


def classify_failure(title: str, impact: str) -> tuple[str, str]:
    """Classify a bug into one of the four failure classes using keywords."""
    haystack = f"{title} {impact}".lower()
    for label, css_cls, keywords in FAILURE_CLASSES:
        if any(kw in haystack for kw in keywords):
            return label, css_cls
    return FAILURE_CLASSES[-1][0], FAILURE_CLASSES[-1][1]


def parse_code_ref(code_ref: str) -> tuple[str, int, int]:
    """Split '<path>:<a>' or '<path>:<a>-<b>' into (path, start, end)."""
    path, line_part = code_ref.rsplit(":", 1)
    if "-" in line_part:
        a_str, b_str = line_part.split("-", 1)
        return path, int(a_str), int(b_str)
    line_num = int(line_part)
    return path, line_num, line_num


def github_blob_url(owner: str, repo: str, head_sha: str, bug: BugRecord) -> str:
    """Build an exact GitHub blob line-range URL pinned at head_sha."""
    anchor = (
        f"L{bug.start_line}"
        if bug.start_line == bug.end_line
        else f"L{bug.start_line}-L{bug.end_line}"
    )
    return f"https://github.com/{owner}/{repo}/blob/{head_sha}/{bug.path}#{anchor}"


def load_projects(input_dir: Path) -> list[ProjectRecord]:
    """Load and validate all oss-verified JSON files in deterministic order."""
    json_files = sorted(input_dir.glob("*.json"))
    if not json_files:
        raise FileNotFoundError(f"no *.json files found in {input_dir}")

    projects: list[ProjectRecord] = []
    for path in json_files:
        raw = json.loads(path.read_text(encoding="utf-8"))
        bugs: list[BugRecord] = []
        for b in raw.get("bugs", []):
            file_path, start_line, end_line = parse_code_ref(b["code_ref"])
            failure_class, fam_css = classify_failure(b["title"], b["impact"])
            bugs.append(
                BugRecord(
                    bug_id=str(b["id"]),
                    title=str(b["title"]),
                    impact=str(b["impact"]),
                    code_ref=str(b["code_ref"]),
                    path=file_path,
                    start_line=start_line,
                    end_line=end_line,
                    variants_passing=int(b["variants_passing"]),
                    variants_total=int(b["variants_total"]),
                    regressions_passing=int(b["regressions_passing"]),
                    regressions_total=int(b["regressions_total"]),
                    verdict=str(b["verdict"]),
                    failure_class=failure_class,
                    fam_css=fam_css,
                )
            )
        projects.append(
            ProjectRecord(
                owner=str(raw["owner"]),
                repo=str(raw["repo"]),
                title=str(raw["title"]),
                language=str(raw["language"]),
                subpath=str(raw.get("subpath") or ""),
                head_sha=str(raw["head_sha"]),
                stars=int(raw["stars"]),
                bugs=bugs,
            )
        )
    return projects


def _run_git(args: list[str], deadline: float) -> str:
    """Run a git subprocess bounded by the remaining overall age budget."""
    remaining = deadline - time.monotonic()
    if remaining <= 1.0:
        raise TimeoutError("overall 10-minute age computation budget exceeded")
    timeout = min(SUBPROCESS_TIMEOUT_SECONDS, remaining)
    proc = subprocess.run(
        args,
        check=True,
        text=True,
        capture_output=True,
        timeout=timeout,
    )
    return proc.stdout


def populate_bug_ages(projects: list[ProjectRecord], cache_dir: Path) -> bool:
    """Populate deterministic bug ages via partial git clones and git blame.

    Returns True only if every project and bug age resolved within budget.
    On any error or timeout, clears partial age fields and returns False.
    """
    cache_dir.mkdir(parents=True, exist_ok=True)
    deadline = time.monotonic() + AGE_BUDGET_SECONDS

    try:
        for proj in projects:
            dest = cache_dir / f"{proj.owner}__{proj.repo}"
            if not dest.exists():
                _run_git(
                    [
                        "git",
                        "clone",
                        "--quiet",
                        "--filter=blob:none",
                        "--no-checkout",
                        f"https://github.com/{proj.owner}/{proj.repo}.git",
                        str(dest),
                    ],
                    deadline,
                )

            try:
                head_ts_raw = _run_git(
                    ["git", "-C", str(dest), "show", "-s", "--format=%ct", proj.head_sha],
                    deadline,
                ).strip()
            except subprocess.CalledProcessError:
                _run_git(
                    [
                        "git",
                        "-C",
                        str(dest),
                        "fetch",
                        "--quiet",
                        "--filter=blob:none",
                        "origin",
                        proj.head_sha,
                    ],
                    deadline,
                )
                head_ts_raw = _run_git(
                    ["git", "-C", str(dest), "show", "-s", "--format=%ct", proj.head_sha],
                    deadline,
                ).strip()
            head_ts = int(head_ts_raw)

            roots_raw = _run_git(
                ["git", "-C", str(dest), "rev-list", "--max-parents=0", "--format=%ct", proj.head_sha],
                deadline,
            ).splitlines()
            first_ts = min(int(line) for line in roots_raw if line.isdigit())
            proj.since_year = time.gmtime(first_ts).tm_year
            proj.project_years = max(0.0, (head_ts - first_ts) / (365.25 * 86400.0))
            proj.head_iso = time.strftime("%Y-%m-%d", time.gmtime(head_ts))

            # Best-effort batch blob prefetch avoids slow serial HTTPS fetches during blame.
            paths = sorted({bug.path for bug in proj.bugs})
            blobs: set[str] = set()
            for file_path in paths:
                raw_log = _run_git(
                    [
                        "git",
                        "-C",
                        str(dest),
                        "log",
                        "--no-renames",
                        "--raw",
                        "--no-abbrev",
                        "--format=",
                        proj.head_sha,
                        "--",
                        file_path,
                    ],
                    deadline,
                )
                for line in raw_log.splitlines():
                    if line.startswith(":100"):
                        parts = line.split()
                        if len(parts) >= 4 and parts[3] != "0" * 40:
                            blobs.add(parts[3])
            if blobs:
                check_proc = subprocess.run(
                    ["git", "--no-lazy-fetch", "-C", str(dest), "cat-file", "--batch-check"],
                    input="\n".join(sorted(blobs)) + "\n",
                    text=True,
                    capture_output=True,
                    timeout=30,
                )
                missing_blobs = [
                    line.split()[0]
                    for line in check_proc.stdout.splitlines()
                    if line.endswith(" missing")
                ]
                for idx in range(0, len(missing_blobs), 200):
                    try:
                        _run_git(
                            ["git", "-C", str(dest), "fetch", "--quiet", "origin"]
                            + missing_blobs[idx : idx + 200],
                            deadline,
                        )
                    except (subprocess.SubprocessError, TimeoutError):
                        break

            for bug in proj.bugs:
                blame_out = _run_git(
                    [
                        "git",
                        "-C",
                        str(dest),
                        "blame",
                        "--porcelain",
                        f"-L{bug.start_line},{bug.end_line}",
                        proj.head_sha,
                        "--",
                        bug.path,
                    ],
                    deadline,
                )
                author_times = [
                    int(line.split()[1])
                    for line in blame_out.splitlines()
                    if line.startswith("author-time ")
                ]
                if not author_times:
                    raise ValueError(f"no author-time found in blame for {proj.owner}/{proj.repo} {bug.code_ref}")
                oldest_ts = min(author_times)
                bug.age_years = max(0.0, (head_ts - oldest_ts) / (365.25 * 86400.0))
                bug.oldest_iso = time.strftime("%Y-%m-%d", time.gmtime(oldest_ts))
    except Exception as exc:
        print(f"note: rendering without git-blame bug ages ({exc})", file=sys.stderr)
        for proj in projects:
            proj.since_year = None
            proj.project_years = None
            proj.head_iso = None
            for bug in proj.bugs:
                bug.age_years = None
                bug.oldest_iso = None
        return False

    return True


def format_age(years: float) -> str:
    """Render a compact human-readable duration from fractional years."""
    days = years * 365.25
    if days < 45:
        d = max(1, round(days))
        return f"{d} day" if d == 1 else f"{d} days"
    months = years * 12.0
    if months < 11.5:
        m = max(1, round(months))
        return f"{m} month" if m == 1 else f"{m} months"
    return f"{years:.1f} years"


def render_trophies_md(projects: list[ProjectRecord], site_url: str) -> str:
    """Render TROPHIES.md strictly from the loaded JSON records."""
    total_bugs = sum(len(p.bugs) for p in projects)
    total_projects = len(projects)

    lines: list[str] = [
        "# Trophies — Found with Kavach",
        "",
        (
            f"{total_bugs} bugs in {total_projects} open-source backends, each reproduced from a "
            "`.kavach` capsule and fix-verified locally with `kavach diff` (`verdict: fixed`). "
            "Not yet reported upstream; maintainers have not confirmed them."
        ),
        "",
        f"![Found with Kavach — {total_bugs} bugs in {total_projects} open-source backends](assets/trophies.svg)",
        "",
    ]

    ordered = sorted(projects, key=lambda p: (-p.stars, p.owner, p.repo))
    for proj in ordered:
        repo_url = f"https://github.com/{proj.owner}/{proj.repo}"
        atlas_url = f"{site_url}/oss/{proj.owner}/{proj.repo}"
        subpath_text = f"`{proj.subpath}`" if proj.subpath else "`/` (repo root)"
        lines.extend(
            [
                f"## [{proj.owner}/{proj.repo}]({repo_url}) — {proj.title}",
                "",
                (
                    f"- **Stars:** {proj.stars:,} · **Language:** `{proj.language}` · "
                    f"**Subpath:** {subpath_text} · "
                    f"**Commit:** [`{proj.head_sha[:12]}`]({repo_url}/tree/{proj.head_sha}) · "
                    f"**Atlas:** [{proj.owner}/{proj.repo}]({atlas_url})"
                ),
                "",
                "| ID | Bug | Class | Impact | Code Ref | Variants Passed |",
                "| --- | --- | --- | --- | --- | --- |",
            ]
        )
        for bug in proj.bugs:
            blob_url = github_blob_url(proj.owner, proj.repo, proj.head_sha, bug)
            variants_str = (
                f"{bug.variants_passing}/{bug.variants_total} variants, "
                f"{bug.regressions_passing}/{bug.regressions_total} regressions (`{bug.verdict}`)"
            )
            lines.append(
                f"| `{bug.bug_id}` | {bug.title} | `{bug.failure_class}` | {bug.impact} | "
                f"[`{bug.code_ref}`]({blob_url}) | {variants_str} |"
            )
        lines.append("")

    return "\n".join(lines).rstrip() + "\n"


def render_trophies_svg(projects: list[ProjectRecord], site_url: str, with_ages: bool) -> str:
    """Render an Ephyra-style light/dark SVG chart of verified bugs by project."""
    total_bugs = sum(len(p.bugs) for p in projects)
    total_projects = len(projects)

    if with_ages:
        ordered = sorted(
            projects,
            key=lambda p: (
                p.since_year if p.since_year is not None else 9999,
                -p.stars,
                p.owner,
                p.repo,
            ),
        )
    else:
        ordered = sorted(projects, key=lambda p: (-p.stars, p.owner, p.repo))

    width = 760
    row_step = 34
    grid_top = 98
    grid_bottom = grid_top + len(ordered) * row_step + 12
    height = grid_bottom + 84

    plot_x0 = 214.0
    plot_x1 = 696.0
    plot_w = plot_x1 - plot_x0
    label_x = 202.0
    count_x = 744.0

    svg_title = (
        f"Found with Kavach: {total_bugs} bugs in {total_projects} open-source backends "
        "(fix-verified locally with kavach diff; not yet reported upstream)"
    )

    parts: list[str] = [
        (
            f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" '
            f'width="{width}" height="{height}" role="img">'
        ),
        f"<title>{html.escape(svg_title)}</title>",
        "<style>",
        (
            "svg { --paper: #f6f7f9; --panel: #ffffff; --ink: #15171c; --graphite: #5a606b; "
            "--muted: #636974; --rule: #e2e5ea; --rule-strong: #c6ccd5; --well: #eef0f3; "
            "--fam-0: #2a78d6; --fam-1: #1baf7a; --fam-2: #eda100; --fam-3: #e87ba4; "
            'font-family: "IBM Plex Sans", system-ui, -apple-system, "Segoe UI", sans-serif; '
            "font-size: 13px; }"
        ),
        (
            "@media (prefers-color-scheme: dark) { svg { --paper: #1b1e24; --panel: #131519; "
            "--ink: #e6e8ec; --graphite: #b4bac3; --muted: #9aa1ab; --rule: #2a2e35; "
            "--rule-strong: #3d434c; --well: #23262c; "
            "--fam-0: #3987e5; --fam-1: #199e70; --fam-2: #c98500; --fam-3: #d55181; } }"
        ),
        (
            '#light:target, #light-still:target, svg[data-theme="light"] { '
            "--paper: #f6f7f9; --panel: #ffffff; --ink: #15171c; --graphite: #5a606b; "
            "--muted: #636974; --rule: #e2e5ea; --rule-strong: #c6ccd5; "
            "--fam-0: #2a78d6; --fam-1: #1baf7a; --fam-2: #eda100; --fam-3: #e87ba4; }"
        ),
        (
            '#dark:target, #dark-still:target, svg[data-theme="dark"] { '
            "--paper: #1b1e24; --panel: #131519; --ink: #e6e8ec; --graphite: #b4bac3; "
            "--muted: #9aa1ab; --rule: #2a2e35; --rule-strong: #3d434c; "
            "--fam-0: #3987e5; --fam-1: #199e70; --fam-2: #c98500; --fam-3: #d55181; }"
        ),
        ".background { fill: var(--panel); }",
        "text { fill: var(--ink); }",
        ".title { font-size: 14px; font-weight: 600; fill: var(--ink); }",
        ".subtitle { font-size: 11.5px; fill: var(--muted); }",
        ".label { fill: var(--muted); font-size: 12px; }",
        ".footnote { fill: var(--muted); font-size: 11px; }",
        ".fam-0 { fill: var(--fam-0); stroke: var(--fam-0); }",
        ".fam-1 { fill: var(--fam-1); stroke: var(--fam-1); }",
        ".fam-2 { fill: var(--fam-2); stroke: var(--fam-2); }",
        ".fam-3 { fill: var(--fam-3); stroke: var(--fam-3); }",
        ".grid { stroke: var(--rule); }",
        ".row-name { font-size: 12px; fill: var(--ink); }",
        ".count { font-size: 11px; fill: var(--muted); font-variant-numeric: tabular-nums; }",
        ".life { fill: var(--rule); }",
        ".dot { stroke-width: 1.5; fill-opacity: 0.88; }",
        "a:hover .dot { fill-opacity: 1; stroke-width: 2.2; }",
        ".end { text-anchor: end; }",
        ".middle { text-anchor: middle; }",
        "</style>",
        '<g id="still"><g id="light-still"><g id="dark-still"><g id="light"><g id="dark">',
        f'<rect class="background" width="{width}" height="{height}"/>',
        (
            f'<text x="380" y="28" class="title middle">Found with Kavach — '
            f"{total_bugs} bugs in {total_projects} open-source backends</text>"
        ),
        (
            '<text x="380" y="46" class="subtitle middle">'
            "Fix-verified locally with kavach diff (verdict: fixed) · not yet reported upstream</text>"
        ),
    ]

    legend_items = [
        (82.0, "fam-0", "retry / duplicate"),
        (232.0, "fam-1", "numeric precision"),
        (386.0, "fam-2", "validation bypass"),
        (542.0, "fam-3", "partial commit / state leak"),
    ]
    for lx, fam_cls, label in legend_items:
        parts.append(f'<circle cx="{lx:.1f}" cy="69" r="5" class="{fam_cls}"/>')
        parts.append(f'<text x="{lx + 10:.1f}" y="73" class="label">{html.escape(label)}</text>')

    parts.append(f'<text x="{count_x:.0f}" y="93" class="count end">bugs</text>')

    if with_ages:
        max_proj_years = max(
            [p.project_years or 0.0 for p in ordered]
            + [b.age_years or 0.0 for p in ordered for b in p.bugs]
            + [4.0]
        )
        max_axis_years = max(4, int(math.ceil(max_proj_years)))
        if max_axis_years % 2 == 1:
            max_axis_years += 1
        tick_step = 2 if max_axis_years <= 12 else 5

        def x_for_year(y: float) -> float:
            return plot_x0 + (y / float(max_axis_years)) * plot_w

        for yr in range(0, max_axis_years + 1, tick_step):
            tx = x_for_year(float(yr))
            parts.append(f'<line x1="{tx:.2f}" y1="{grid_top}" x2="{tx:.2f}" y2="{grid_bottom}" class="grid"/>')
            parts.append(f'<text x="{tx:.2f}" y="{grid_bottom + 16}" class="label middle">{yr}</text>')

        parts.append(
            f'<text x="{(plot_x0 + plot_x1) / 2:.1f}" y="{grid_bottom + 34}" '
            'class="label middle">age of the bug at head_sha (years)</text>'
        )
    else:
        max_slots = max((len(p.bugs) for p in ordered), default=3)

        def x_for_slot(idx: int, count: int) -> float:
            if count <= 1:
                return (plot_x0 + plot_x1) / 2.0
            span = min(plot_w * 0.72, 110.0 * (count - 1))
            start = plot_x0 + 48.0
            return start + (idx / float(max(1, count - 1))) * span

        for s in range(1, max_slots + 1):
            tx = x_for_slot(s - 1, max_slots)
            parts.append(f'<line x1="{tx:.2f}" y1="{grid_top}" x2="{tx:.2f}" y2="{grid_bottom}" class="grid"/>')
            parts.append(f'<text x="{tx:.2f}" y="{grid_bottom + 16}" class="label middle">#{s}</text>')
        parts.append(
            f'<text x="{(plot_x0 + plot_x1) / 2:.1f}" y="{grid_bottom + 34}" '
            'class="label middle">project lifetime unavailable (ordered by bug slot)</text>'
        )

    for r_idx, proj in enumerate(ordered):
        y_mid = grid_top + 22 + r_idx * row_step
        repo_label = f"{proj.owner}/{proj.repo}"
        site_href = f"{site_url}/oss/{proj.owner}/{proj.repo}"

        parts.append(f'<text x="{count_x:.0f}" y="{y_mid + 4:.1f}" class="count end">{len(proj.bugs)}</text>')
        parts.append(
            f'<a href="{html.escape(site_href)}" target="_blank" rel="noopener">'
            f'<text x="{label_x:.0f}" y="{y_mid + 4:.1f}" class="row-name end">{html.escape(repo_label)}</text>'
            "</a>"
        )

        if with_ages and proj.project_years is not None and proj.since_year is not None:
            bar_start = plot_x0 - 7.0
            bar_end = x_for_year(proj.project_years) + 7.0
            bar_w = max(18.0, bar_end - bar_start)
            parts.append(
                f'<rect x="{bar_start:.1f}" y="{y_mid - 9:.1f}" width="{bar_w:.1f}" '
                'height="18" rx="9" class="life"/>'
            )
            since_x = min(bar_start + bar_w + 5.0, count_x - 66.0)
            parts.append(
                f'<text x="{since_x:.1f}" y="{y_mid + 4:.1f}" class="count">since {proj.since_year}</text>'
            )
        else:
            parts.append(
                f'<rect x="{plot_x0 - 7.0:.1f}" y="{y_mid - 9:.1f}" width="{plot_w * 0.72 + 14.0:.1f}" '
                'height="18" rx="9" class="life"/>'
            )

        if with_ages:
            bug_points = sorted(
                proj.bugs,
                key=lambda b: (b.age_years if b.age_years is not None else 0.0, b.bug_id),
            )
            xs = [x_for_year(b.age_years or 0.0) for b in bug_points]
        else:
            bug_points = proj.bugs
            xs = [x_for_slot(idx, len(bug_points)) for idx in range(len(bug_points))]

        # Stagger vertically whenever two dots on the same project row sit close together.
        offsets = [0.0, -5.0, 5.0]
        placed: list[tuple[float, float]] = []
        for idx, (bug, cx) in enumerate(zip(bug_points, xs)):
            cy = float(y_mid)
            for off in offsets:
                cand_y = y_mid + off
                if all(abs(cx - px) >= 11.0 or abs(cand_y - py) >= 4.0 for px, py in placed):
                    cy = cand_y
                    break
            else:
                cy = y_mid + offsets[idx % len(offsets)]
            placed.append((cx, cy))

            age_note = f" · {format_age(bug.age_years)}" if bug.age_years is not None else ""
            tip = (
                f"{repo_label}: {bug.bug_id} — {bug.title} ({bug.failure_class}{age_note}) · "
                f"{bug.variants_passing}/{bug.variants_total} variants {bug.verdict} locally"
            )
            parts.append(
                f'<a href="{html.escape(site_href)}" target="_blank" rel="noopener">'
                f'<circle cx="{cx:.1f}" cy="{cy:.1f}" r="4.8" class="dot {bug.fam_css}">'
                f"<title>{html.escape(tip)}</title></circle></a>"
            )

    if with_ages:
        footnote_lines = (
            "Bug age = oldest line in code_ref (git blame at head_sha) to head_sha commit date.",
            "Not yet reported upstream; maintainers have not confirmed them.",
        )
    else:
        footnote_lines = (
            "Project lifetime and git-blame ages unavailable (clone/blame skipped or timed out).",
            "Not yet reported upstream; maintainers have not confirmed them.",
        )
    parts.append(
        f'<text x="380" y="{grid_bottom + 54}" class="footnote middle">{html.escape(footnote_lines[0])}</text>'
    )
    parts.append(
        f'<text x="380" y="{grid_bottom + 70}" class="footnote middle">{html.escape(footnote_lines[1])}</text>'
    )
    parts.append("</g></g></g></g></g></svg>\n")
    return "\n".join(parts)


def main(argv: list[str] | None = None) -> int:
    default_web = resolve_default_web_dir()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--input-dir",
        type=Path,
        default=default_web / "content" / "oss-verified",
        help="directory containing oss-verified *.json files",
    )
    parser.add_argument(
        "--site-ts",
        type=Path,
        default=default_web / "lib" / "site.ts",
        help="path to web/lib/site.ts defining SITE_URL",
    )
    parser.add_argument(
        "--md-out",
        type=Path,
        default=REPO_ROOT / "TROPHIES.md",
        help="output path for TROPHIES.md",
    )
    parser.add_argument(
        "--svg-out",
        type=Path,
        default=REPO_ROOT / "assets" / "trophies.svg",
        help="output path for assets/trophies.svg",
    )
    parser.add_argument(
        "--repo-cache",
        type=Path,
        default=DEFAULT_REPO_CACHE,
        help="cache directory under /tmp for partial git clones",
    )
    parser.add_argument(
        "--no-ages",
        action="store_true",
        help="skip git clone/blame and render without bug ages",
    )
    args = parser.parse_args(argv)

    site_url = parse_site_url(args.site_ts)
    projects = load_projects(args.input_dir)

    with_ages = False
    if not args.no_ages:
        with_ages = populate_bug_ages(projects, args.repo_cache)

    args.md_out.parent.mkdir(parents=True, exist_ok=True)
    args.svg_out.parent.mkdir(parents=True, exist_ok=True)

    md_text = render_trophies_md(projects, site_url)
    svg_text = render_trophies_svg(projects, site_url, with_ages=with_ages)

    args.md_out.write_text(md_text, encoding="utf-8")
    args.svg_out.write_text(svg_text, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
