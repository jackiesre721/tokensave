#!/usr/bin/env python3
"""Trace-replay LLM answer-quality gate.

Takes real tool outputs stored by tokensave (sources/chunks in the local SQLite
DB), derives deterministic fact questions from each output, and asks the same
LLM (via `claude --bare`, no tools) to answer under three contexts:

  * raw         - the full original output
  * compressed  - what the OpenCode hook returns today (digest replace)
  * recovery    - compressed digest + one `ts_search` retrieval for the fact

Pass criterion: `recovery` accuracy must not fall below `raw` accuracy
(default tolerance 0pp). This is the gate for changing digest algorithms or
budgets: do not compress more unless real-LLM answer accuracy holds.

Usage:
  python3 evals/trace_quality_eval.py                  # current digest (38%)
  python3 evals/trace_quality_eval.py --digest-pct 30  # experiment with budget
  python3 evals/trace_quality_eval.py --dry-run        # generate questions only
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import sqlite3
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
sys.path.insert(0, str(HERE))

import quality_eval as qe  # noqa: E402

BIN = ROOT / "bin" / "tokensave"
WORK = Path("/tmp/tokensave-trace-eval")

NUM_RE = re.compile(r"^\s*(\d+)[\t:| ]\s?(.*)$")
FACT_PATTERNS = [
    ("fn", re.compile(
        r"\b(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s+"
        r"([A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\(([^)]{2,100})\)"
    )),
    ("const", re.compile(
        r"\b(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*"
        r"(?::[^=\n]+)?=\s*([^\n;]{3,70})"
    )),
    ("key", re.compile(r"^\s*(?:-\s*)?([A-Za-z_$][\w$]*)\s*:\s*([^,\n]{3,70}),?\s*$")),
]
BAD_VALUES = {"true", "false", "null", "undefined", "return", "void 0", "NaN", "Infinity",
              "boolean", "string", "number", "any", "unknown", "object", "void", "never",
              "bigint", "symbol", "Date", "Promise"}
GENERIC_KEYS = {"last", "first", "next", "prev", "i", "j", "k", "e", "t", "v", "x", "y"}
PRIORITY = {"fn": 3, "const": 2, "key": 1}


def norm_value(v: str) -> str:
    v = v.strip().rstrip(";").strip(",").strip()
    if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
        v = v[1:-1]
    return v.strip()


def value_ok(v: str, kind: str) -> bool:
    if len(v) < 3 or len(v) > 70:
        return False
    # Complex initialisers (calls, arrows, JSX) have many equivalent renderings;
    # asking for "the exact value" becomes a formatting test rather than a
    # reading-comprehension test. Keep literals/member expressions/params.
    if kind != "fn":
        if any(ch in v for ch in "()/+?&|=<>[]"):
            return False
        if v.startswith(("await ", "new ", "return ", "async ")):
            return False
    if v in BAD_VALUES:
        return False
    if any(ch in v for ch in "`{}") or "=>" in v or "//" in v:
        return False
    if v[0] in "([<$" or v.endswith("("):
        return False
    if not re.search(r"[A-Za-z0-9]", v):
        return False
    return True


def extract_facts(text: str) -> list[dict]:
    """Extract unambiguous key/value facts from a raw tool output."""
    facts = []
    seen = set()
    for raw in text.split("\n"):
        num = None
        content = raw
        m = NUM_RE.match(raw)
        if m:
            num = int(m.group(1))
            content = m.group(2)
        for kind, rx in FACT_PATTERNS:
            for m in rx.finditer(content):
                key = m.group(1).strip()
                val = norm_value(m.group(2))
                if len(key) < 3 or key in GENERIC_KEYS or key in seen:
                    continue
                if not value_ok(val, kind):
                    continue
                # Key and value must be unambiguous inside this output.
                if len(re.findall(r"(?<![\w$])" + re.escape(key) + r"(?![\w$])", text)) != 1:
                    continue
                if text.count(val) != 1:
                    continue
                seen.add(key)
                facts.append({
                    "kind": kind, "key": key, "value": val, "line": num,
                    "priority": PRIORITY[kind],
                })
    if not facts:
        # Log-style outputs: key=value pairs with unique key and value.
        for m in re.finditer(r"\b([A-Za-z_][\w-]{2,})=([A-Za-z0-9_.:/-]{2,60})", text):
            key, val = m.group(1), m.group(2)
            if key in GENERIC_KEYS or key in seen or not value_ok(val, "key"):
                continue
            if len(re.findall(r"(?<![\w$])" + re.escape(key) + r"(?![\w$])", text)) != 1:
                continue
            if text.count(val) != 1:
                continue
            seen.add(key)
            facts.append({"kind": "key", "key": key, "value": val, "line": None, "priority": 0})
    facts.sort(key=lambda f: (-f["priority"], -min(len(f["value"]), 40)))
    return facts


def flex_pattern(value: str) -> str:
    parts = [re.escape(p) for p in value.split()]
    return r"\s*".join(parts)


def make_question(fact: dict) -> tuple[str, list[str]]:
    key, val = fact["key"], fact["value"]
    if fact["kind"] == "fn":
        q = f"What is the parameter list of `{key}`? Reply with the parameter list only."
    elif fact["kind"] == "const":
        q = f"What is the exact value assigned to `{key}`? Reply with the value only."
    else:
        q = f"What is the exact value of `{key}`? Reply with the value only."
    return q, [flex_pattern(val)]


def load_sources(db_path: Path, project: str, min_bytes: int) -> list[dict]:
    if not db_path.exists():
        raise SystemExit(f"trace DB not found: {db_path}")
    con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    q = "SELECT id, project, label, bytes FROM sources WHERE bytes>=?"
    args: list = [min_bytes]
    if project != "all":
        q += " AND project=?"
        args.append(project)
    q += " ORDER BY id"
    out = []
    for sid, proj, label, nbytes in con.execute(q, args):
        chunks = [r[0] for r in con.execute(
            "SELECT body FROM chunks_fts WHERE source_id=? ORDER BY ord", (sid,))]
        text = "".join(chunks)
        if len(text) < min_bytes:
            continue
        out.append({"id": sid, "project": proj, "label": label or "", "bytes": len(text), "text": text})
    con.close()
    return out


def classify_text(text: str) -> str:
    st = text.strip()
    if st[:1] in "{[":
        try:
            json.loads(st)
            return "json"
        except Exception:
            pass
    lines = [l for l in text.split("\n") if l.strip()]
    log_re = re.compile(
        r"\b(?:INFO|WARN|ERROR|DEBUG|TRACE|level=|severity|timestamp)\b"
        r"|^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}|^\[\d{2}:\d{2}:\d{2}\]"
    )
    if lines:
        like = sum(1 for l in lines if log_re.search(l))
        if like / len(lines) > 0.4:
            return "log"
    return "code"


def load_opencode_sources(db_path: Path, trace_db: Path, min_bytes: int, max_bytes: int,
                          since_ms: int | None = None, text_class: str = "all") -> list[dict]:
    """Collect raw tool outputs from OpenCode's local DB for small-output tests.

    Sessions that tokensave already traced are skipped: their stored outputs may
    already be hook digests, which would test digest-of-digest instead of real
    raw output.
    """
    if not db_path.exists():
        raise SystemExit(f"OpenCode DB not found: {db_path}")
    traced = set()
    if trace_db.exists():
        try:
            tc = sqlite3.connect(f"file:{trace_db}?mode=ro", uri=True)
            traced = {r[0] for r in tc.execute("SELECT DISTINCT session FROM traces WHERE session<>''")}
            tc.close()
        except Exception:
            traced = set()
    con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    dirs = dict(con.execute("SELECT id, directory FROM session_v2"))
    q = "SELECT session_id, time_created, data FROM session_part WHERE json_extract(data,'$.type')='tool' ORDER BY time_created"
    seen = set()
    out = []
    for sid, tc, data in con.execute(q):
        if sid in traced or (since_ms and tc and tc < since_ms):
            continue
        try:
            d = json.loads(data)
        except Exception:
            continue
        st = d.get("state") or {}
        if st.get("status") != "completed":
            continue
        parts = st.get("content") or []
        text = "".join(c.get("text") or "" for c in parts
                       if isinstance(c, dict) and c.get("type") == "text")
        nbytes = len(text.encode())
        if nbytes < min_bytes or nbytes > max_bytes:
            continue
        if text_class != "all" and classify_text(text) != text_class:
            continue
        h = hashlib.sha1(text.encode()).hexdigest()
        if h in seen:
            continue
        seen.add(h)
        inp = st.get("input") or {}
        label = ""
        for k in ("command", "path", "filePath", "file_path", "url"):
            if isinstance(inp.get(k), str) and inp.get(k):
                label = inp[k]
                break
        if not label:
            label = d.get("name") or "output"
        directory = dirs.get(sid, "")
        out.append({
            "id": len(out) + 1,
            "project": os.path.basename(directory.rstrip("/")) if directory else "opencode",
            "label": label[:400],
            "bytes": nbytes,
            "text": text,
        })
    con.close()
    return out


def pick_questions(sources: list[dict], want: int, max_per_source: int = 2) -> tuple[list[dict], list[dict]]:
    eligible = []
    for s in sources:
        facts = extract_facts(s["text"])
        if facts:
            eligible.append((s, facts))
    picked_sources, questions = [], []
    if not eligible:
        return picked_sources, questions
    n = len(eligible)
    # Spread evenly across the eligible corpus (ordered by source id => time).
    order = []
    if n <= 1:
        order = [0]
    else:
        for i in range(n):
            order.append(round(i * (n - 1) / (n - 1)))
    seen = set()
    for idx in order:
        if idx in seen:
            continue
        seen.add(idx)
        s, facts = eligible[idx]
        if len(questions) >= want:
            break
        picked = facts[:max_per_source]
        picked_sources.append({
            "id": s["id"], "project": s["project"], "label": s["label"], "bytes": s["bytes"],
            "facts": len(facts),
        })
        for f in picked:
            if len(questions) >= want:
                break
            q, patterns = make_question(f)
            questions.append({
                "source_id": s["id"], "project": s["project"], "label": s["label"],
                "kind": f["kind"], "key": f["key"], "value": f["value"],
                "question": q, "patterns": patterns,
            })
    return picked_sources, questions


def compress_with_hook(text: str, label: str, proj_dir: Path, data_dir: Path,
                       call_id: str, digest_pct: int | None,
                       post_bytes: int | None = None,
                       min_budget: int | None = None) -> tuple[str, str]:
    env = qe.BASE_ENV.copy()
    env["TOKENSAVE_DATA_DIR"] = str(data_dir)
    if digest_pct is not None:
        env["TOKENSAVE_DIGEST_PCT"] = str(digest_pct)
    if post_bytes is not None:
        env["TOKENSAVE_POST_BYTES"] = str(post_bytes)
    if min_budget is not None:
        env["TOKENSAVE_MIN_BUDGET"] = str(min_budget)
    payload = {
        "event": "after", "tool": "shell", "session": "trace-eval", "callID": call_id,
        "agent": "opencode", "directory": str(proj_dir),
        "args": {"command": label or "cat output", "workdir": str(proj_dir)},
        "output": {"output": text},
    }
    p = qe.run([str(BIN), "hook", "opencode", "after"], cwd=proj_dir, env=env,
               input_text=json.dumps(payload), timeout=120)
    if p.returncode != 0:
        raise SystemExit(f"hook failed: {p.stderr[-400:]}")
    try:
        res = json.loads(p.stdout)
    except Exception:
        res = {}
    out = res.get("output") or res.get("context") or ""
    sid = ""
    m = re.search(r"source (s\d+)", out)
    if m:
        sid = m.group(1)
    if res.get("action") != "replace" or not out:
        return text, sid
    return out, sid


def search_recovery(query: str, sid: str, proj_dir: Path, data_dir: Path) -> str:
    env = qe.BASE_ENV.copy()
    env["TOKENSAVE_DATA_DIR"] = str(data_dir)
    argv = [str(BIN), "search", "--project", "-n", "1"]
    if sid:
        argv += ["--source", sid]
    argv.append(query)
    p = qe.run(argv, cwd=proj_dir, env=env, timeout=60)
    out = (p.stdout or "").strip()
    if not out or out.startswith("no hits"):
        return ""
    return out


def summarize(records: list[dict]) -> dict:
    n = len(records)
    passed = sum(1 for r in records if r["pass"])
    inp = sum(r["usage"].get("total_input_tokens", 0) for r in records)
    out = sum(r["usage"].get("output_tokens", 0) for r in records)
    cost = sum(r.get("total_cost_usd", 0) for r in records)
    ctx = sum(r.get("context_bytes", 0) for r in records)
    return {
        "questions": n,
        "passed": passed,
        "accuracy_pct": round(100.0 * passed / n, 1) if n else 0.0,
        "context_bytes_total": ctx,
        "input_tokens_total": inp,
        "output_tokens_total": out,
        "cost_usd": round(cost, 6),
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", default=os.path.expanduser("~/.tokensave/tokensave.db"))
    ap.add_argument("--project", default="openidea")
    ap.add_argument("--sources", type=int, default=16, help="max sources to sample")
    ap.add_argument("--questions", type=int, default=30, help="max generated questions")
    ap.add_argument("--corpus", choices=["sources", "opencode"], default="sources",
                    help="sources: indexed tokensave outputs; opencode: raw tool outputs from OpenCode DB")
    ap.add_argument("--opencode-db", default=os.environ.get(
        "TOKENSAVE_OPENCODE_DB", os.path.expanduser("~/.local/share/opencode/opencode.db")))
    ap.add_argument("--min-bytes", type=int, default=2500)
    ap.add_argument("--max-bytes", type=int, default=10_000_000)
    ap.add_argument("--since-hours", type=float, default=0)
    ap.add_argument("--text-class", choices=["all", "code", "log", "json"], default="all",
                    help="filter OpenCode corpus by content class")
    ap.add_argument("--digest-pct", type=int, default=None, help="override hook digest budget percent")
    ap.add_argument("--post-bytes", type=int, default=None, help="override hook index threshold bytes")
    ap.add_argument("--min-budget", type=int, default=None, help="override hook minimum digest budget bytes")
    ap.add_argument("--workers", type=int, default=8)
    ap.add_argument("--tolerance", type=float, default=0.0,
                    help="allowed recovery accuracy drop vs raw (pp)")
    ap.add_argument("--fresh", action="store_true", help="ignore cached LLM answers")
    ap.add_argument("--dry-run", action="store_true", help="generate questions + contexts without LLM calls")
    ap.add_argument("--out", default=str(HERE / "reports" / "trace_quality_eval.json"))
    args = ap.parse_args()

    qe.BIN = BIN
    qe.NO_CACHE = args.fresh
    qe.ensure_binary()

    if args.corpus == "opencode":
        since = int((time.time() - args.since_hours * 3600) * 1000) if args.since_hours > 0 else None
        sources = load_opencode_sources(Path(args.opencode_db), Path(args.db),
                                        args.min_bytes, args.max_bytes, since, args.text_class)
    else:
        sources = load_sources(Path(args.db), args.project, args.min_bytes)
    picked_sources, questions = pick_questions(sources, args.questions)
    if not questions:
        raise SystemExit(f"no questions could be generated from {len(sources)} sources")

    if WORK.exists():
        shutil.rmtree(WORK, ignore_errors=True)
    data_dir = WORK / "data"
    proj_dir = WORK / "proj" / "openidea"
    proj_dir.mkdir(parents=True, exist_ok=True)

    by_source: dict[int, dict] = {s["id"]: s for s in sources}
    # Compress every picked source once, in the same order the questions use.
    compressed: dict[int, dict] = {}
    for i, pid in enumerate(dict.fromkeys(q["source_id"] for q in questions)):
        s = by_source[pid]
        out, sid = compress_with_hook(s["text"], s["label"], proj_dir, data_dir,
                                      f"call_{i}", args.digest_pct, args.post_bytes, args.min_budget)
        compressed[pid] = {"text": out, "sid": sid}

    # Build tasks for the 3 conditions.
    tasks = []
    for q in questions:
        s = by_source[q["source_id"]]
        comp = compressed[q["source_id"]]
        recovered = search_recovery(q["key"], comp["sid"], proj_dir, data_dir)
        rec_ctx = comp["text"]
        if recovered:
            rec_ctx += "\n\n[tokensave ts_search result]\n" + recovered
        qid = f"s{q['source_id']}-{q['key']}"
        for cond, ctx in (("raw", s["text"]), ("compressed", comp["text"]), ("recovery", rec_ctx)):
            tasks.append({
                "exp": "trace", "cond": cond, "qid": qid,
                "question": q["question"], "format": "A single value or INSUFFICIENT_INFO.",
                "context": ctx, "patterns": q["patterns"],
            })
        q["sid"] = comp["sid"]
        q["compressed_bytes"] = len(comp["text"].encode())
        q["raw_bytes"] = len(s["text"].encode())
        q["recovery_hit"] = bool(recovered)
        q["recovery_bytes"] = len(rec_ctx.encode())

    if args.dry_run:
        print(f"sources={len(sources)} picked={len(picked_sources)} questions={len(questions)}")
        for s in picked_sources:
            c = compressed[s["id"]]
            print(f"  s{s['id']} raw={s['bytes']} -> compressed={len(c['text'].encode())} "
                  f"({100.0 * len(c['text'].encode()) / s['bytes']:.0f}%) | {s['label'][:70]}")
        for q in questions:
            print(f"  {q['sid']} {q['kind']:5} {q['key']} = {q['value'][:40]!r} "
                  f"recovery_hit={q['recovery_hit']} | {q['label'][:60]}")
        return 0

    t0 = time.time()
    records = qe.map_tasks(tasks, args.workers)
    elapsed = time.time() - t0

    by_cond = {cond: summarize([r for r in records if r["cond"] == cond])
               for cond in ("raw", "compressed", "recovery")}
    q_by_id = {f"s{q['source_id']}-{q['key']}": q for q in questions}
    fails = []
    failures_by_cond = {"raw": [], "compressed": [], "recovery": []}
    for r in records:
        if r["pass"]:
            continue
        q = q_by_id[r["qid"]]
        item = {
            "qid": r["qid"], "question": r["question"], "key": q["key"],
            "value": q["value"], "recovery_hit": q["recovery_hit"],
            "answer": r["answer"][:300], "source_id": q["source_id"],
            "label": q["label"],
        }
        failures_by_cond[r["cond"]].append(item)
        if r["cond"] == "recovery":
            raw_rec = next(x for x in records if x["cond"] == "raw" and x["qid"] == r["qid"])
            if raw_rec["pass"]:
                fails.append(item)
    raw_acc = by_cond["raw"]["accuracy_pct"]
    rec_acc = by_cond["recovery"]["accuracy_pct"]
    comp_acc = by_cond["compressed"]["accuracy_pct"]
    drop = round(raw_acc - rec_acc, 1)
    passed = rec_acc >= raw_acc - args.tolerance

    compressed_bytes = sum(q["compressed_bytes"] for q in questions)
    raw_bytes = sum(q["raw_bytes"] for q in questions)
    recovery_bytes = sum(q["recovery_bytes"] for q in questions)
    result = {
        "schemaVersion": 1,
        "evaluatedAt": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "benchmark": "evals/trace_quality_eval.py",
        "project": args.project,
        "model_requested": qe.MODEL,
        "digestPct": args.digest_pct if args.digest_pct is not None else 38,
        "questions": len(questions),
        "sources": picked_sources,
        "conditions": by_cond,
        "keptPct": {
            "compressed": round(100.0 * compressed_bytes / max(1, raw_bytes), 1),
            "recovery": round(100.0 * recovery_bytes / max(1, raw_bytes), 1),
        },
        "recoveryHitsPct": round(100.0 * sum(1 for q in questions if q["recovery_hit"]) / len(questions), 1),
        "rawMinusRecoveryPp": drop,
        "gate": {"tolerancePp": args.tolerance, "passed": passed},
        "notRestoredQuestions": fails,
        "failuresByCondition": failures_by_cond,
        "elapsedS": round(elapsed, 1),
        "notes": (
            "Trace replay: facts auto-extracted from real tokensave sources; same model "
            "(claude --bare, no tools) answers raw / compressed / compressed+ts_search. "
            "Deterministic regex grading. Gate fails if recovery accuracy drops below raw."
        ),
    }
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(result, ensure_ascii=False, indent=2))

    print(f"project={args.project} sources={len(picked_sources)} questions={len(questions)} "
          f"digest_pct={result['digestPct']} kept={result['keptPct']['compressed']}%")
    for cond in ("raw", "compressed", "recovery"):
        c = by_cond[cond]
        print(f"  {cond:10} {c['passed']:>2}/{c['questions']}  acc={c['accuracy_pct']:5.1f}%  "
              f"ctx={c['context_bytes_total']:>8} B  in_tok={c['input_tokens_total']:>6}")
    print(f"gate: raw {raw_acc}% vs recovery {rec_acc}% (delta -{drop}pp) -> "
          f"{'PASS' if passed else 'FAIL'}")
    for f in fails:
        print(f"  not restored: {f['qid']} {f['key']}={f['value']!r} recovery_hit={f['recovery_hit']}")
    print(f"JSON: {out_path}")
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
