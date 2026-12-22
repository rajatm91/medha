#!/usr/bin/env python3
"""Benchmark sizing for run-benchmarks.sh: profile sizes + one measured rate -> job plan -> filled-in rules.

  bench.py plan --suite SUITE.json --files "a b c" [--set price|weights|compare] [--repeats N] [job ...]
  bench.py render --job NAME --vars JSON < template > filled
  bench.py knee REPORT_DIR                       BENCH_CHAT_RATE from the stage reports of a gp-chat-sweep run
  bench.py fit RESULTS_DIR --gpus N [--check shape-AxB,...]     w and c from the results of the weights set
  bench.py                                       self-check
Inputs come from B_* environment variables (run-benchmarks.sh sets them).

Design: docs/superpowers/specs/2026-12-18-generic-benchmark-loads-design.md
"""
import ast, json, math, os, re, sys, zlib
from fractions import Fraction

REQUEST_TOKENS = 4256          # prefix-hit request: 4,000 in + 256 out = the cache one request displaces
MARGIN = 64                    # tokens kept free in a shape cell: BOS and re-tokenisation drift
# Load is sized from one measured number, the gp-chat rate at the knee (BENCH_CHAT_RATE), scaled to each job by
# request cost in input-token equivalents. The weights are the price list's current assumptions (token-pricing
# design: w = 4, c = 0.1); a wrong weight moves a job's knee inside the ladder, it does not break the run.
OUTPUT_WEIGHT = 4              # one output token costs this many uncached input tokens
CACHED_WEIGHT = 0.1            # one cached input token
CHAT_IN, CHAT_OUT = 1500, 300  # gp-chat's mean request: what BENCH_CHAT_RATE was measured with
RATE_LADDER = (0.5, 0.7, 0.85, 1.0, 1.15, 1.4)
USER_LADDER = (0.1, 0.25, 0.5, 0.75, 1.0, 1.25, 1.5)
SESSION_LADDER = (0.25, 0.5, 0.75, 1.0, 1.25)
RULE = re.compile(r"\$\{\{(.+?)\}\}")
MIN_OK = 30                    # answered requests a stage needs before its p90 is read: under that it is noise

# input -> (environment variable, what to do when it is missing; None = optional)
INPUTS = {
    "ctx": ("B_CTX", "no --max-model-len in the profile's modelserver.args: add it"),
    "pods": ("B_PODS", "no replica count: set modelserver.replicas in the profile"),
    "kv_tokens": ("B_KV_TOKENS", "no modelserver.kvCache.gpuTokens in the profile: deploy it, then copy the line "
                                 "'./deploy.sh <profile> --kv-cache' prints"),
    "kv_bytes": ("B_KV_BYTES", None),
    "cpu_bytes": ("B_CPU_BYTES", None),
    "workload_ctx": ("B_WORKLOAD_CTX", None),
    "chat_rate": ("B_CHAT_RATE", None),
    "chat_e2e": ("B_CHAT_E2E", None),
}


class Refuse(Exception):
    pass


def pow2_floor(x):
    return 1 << max(0, int(math.floor(math.log2(x)))) if x >= 1 else 1


def pow2_ceil(x):
    return 1 << max(0, int(math.ceil(math.log2(x)))) if x > 1 else 1


def sig3(x):
    return float(f"{x:.3g}")


# ---- inputs ---------------------------------------------------------------------------------------------------
def read_inputs(env):
    inp = {}
    for name, (var, fix) in INPUTS.items():
        v = env.get(var, "").strip()
        if not v:
            if fix:
                raise Refuse(fix)
            inp[name] = 0
            continue
        if not re.fullmatch(r"[0-9]+(\.[0-9]+)?", v) or float(v) <= 0:
            raise Refuse(f"{var}={v!r} is not a positive number")
        inp[name] = float(v) if "." in v else int(v)
    if inp["cpu_bytes"] and not inp["kv_bytes"]:
        raise Refuse("the deployment has a CPU KV tier but the profile has no modelserver.kvCache.bytesPerToken: "
                     "copy it from './deploy.sh <profile> --kv-cache'")
    inp["workload_ctx"] = inp["workload_ctx"] or inp["ctx"]
    inp["chat_e2e"] = inp["chat_e2e"] or 6             # seconds per gp-chat request at the knee, when not given
    return derive(inp)


def derive(inp):
    cap = dict(inp)
    cap["cpu_tokens"] = int(inp["cpu_bytes"] // inp["kv_bytes"]) if inp["cpu_bytes"] else 0
    cap["prefix_groups_hbm"] = inp["pods"] * pow2_floor(inp["kv_tokens"] / (8 * REQUEST_TOKENS))
    cap["prefix_groups_cpu"] = (inp["pods"] * pow2_floor((inp["kv_tokens"] + cap["cpu_tokens"] / 2) / REQUEST_TOKENS)
                                if cap["cpu_tokens"] else 0)
    cap["shared_prefix_len"] = min(10000, inp["ctx"] // 4)         # an app's system prompt: gp-shared-prefix, gp-multiturn
    cap["shared_prefix_groups"] = pow2_ceil(1.5 * inp["kv_tokens"] / cap["shared_prefix_len"])
    return cap


def job_load(cap, ctx_in, new_in, out):
    """(req/s at the knee, seconds per request there), scaled from the measured gp-chat rate by request cost"""
    if not cap["chat_rate"]:
        raise Refuse("BENCH_CHAT_RATE is not set. Run the job gp-chat-sweep once on this deployment, read the highest "
                     "rate that met the latency limits from its report, and set BENCH_CHAT_RATE to it (req/s)")
    ratio = (new_in + CACHED_WEIGHT * (ctx_in - new_in) + OUTPUT_WEIGHT * out) / (CHAT_IN + OUTPUT_WEIGHT * CHAT_OUT)
    return cap["chat_rate"] / ratio, cap["chat_e2e"] * ratio


# ---- job plan -------------------------------------------------------------------------------------------------
def shape_cells(cap, pairs):
    """[[fraction, output], ...] -> [(job name, input, output)], cells that do not fit the context dropped"""
    cells = []
    for frac, out in pairs:
        i = int(cap["ctx"] * Fraction(str(frac)))
        if i < 16 or i + int(out) + MARGIN > cap["ctx"]:
            print(f"bench: shape cell {frac} x {out} does not fit a context of {cap['ctx']}: skipped", file=sys.stderr)
            continue
        cells.append((f"shape-{i}x{out}", i, int(out)))
    return cells


def shape_vars(cap, job, i, o, repeat):
    # A stage lasts five replies end to end (180 s at least), so most requests start and finish inside it and the
    # percentiles describe a steady load. A reply is taken to cost gp-chat's time per output token at the knee.
    # shortcut: prefill time is left out, a few seconds even for the longest input; add it if stages get shorter
    return {"input": i, "output": o, "stage_duration": max(180, 60 * math.ceil(5 * cap["chat_e2e"] * o / CHAT_OUT / 60)),
            "seed": zlib.crc32(f"{job}:{repeat}".encode()) % 2**31}


def plan(cap, suite, files, set_name, repeats, named):
    """-> [(job, template, repeat, cold, vars)]"""
    shape = suite.get("shape", {})
    fit, check = shape_cells(cap, shape.get("fit", [])), shape_cells(cap, shape.get("check", []))
    cold = suite.get("cold", [])
    need = suite.get("min_context", {})
    small = [f for f in files if any(cap["ctx"] < n and (f == k or f.startswith(k + "-")) for k, n in need.items())]
    if small:
        print(f"bench: left out, the context of {cap['ctx']} is too short for them: {' '.join(small)}", file=sys.stderr)
    usable = [f for f in files if f != "shape" and f not in small
              and not (f.endswith("-cpu") and f.startswith("prefix-hit") and not cap["cpu_tokens"])]

    def is_cold(job):
        return int(job in cold or any(job.startswith(g + "-") for g in cold))

    def expand(entry):
        if entry == "shape":
            return [(j, "shape", i, o) for j, i, o in fit + check]
        if entry in usable:
            return [(entry, entry, None, None)]
        group = [(f, f, None, None) for f in usable if f.startswith(entry + "-")]
        if not group and entry not in files:
            raise Refuse(f"suite.yaml names '{entry}', but there is no {entry}.yaml or {entry}-*.yaml in the folder")
        return group

    runs = []

    def add(job, tpl, i, o, rep):
        v = shape_vars(cap, job, i, o, rep) if tpl == "shape" else {"seed": zlib.crc32(f"{job}:{rep}".encode()) % 2**31}
        runs.append((job, tpl, rep, is_cold(job), v))

    if named:
        for n in named:
            m = re.fullmatch(r"shape-(\d+)x(\d+)", n)
            if m and "shape" in files:
                i, o = int(m[1]), int(m[2])
                if i + o + MARGIN > cap["ctx"]:
                    raise Refuse(f"{n}: {i} + {o} tokens do not fit the context of {cap['ctx']}")
                jobs = [(n, "shape", i, o)]
            elif n in files and n != "shape":
                if n not in usable:
                    raise Refuse(f"{n} cannot run here: it needs a CPU KV tier or a longer context (suite.yaml min_context)")
                jobs = [(n, n, None, None)]
            else:
                raise Refuse(f"no job '{n}': not a file of the folder, and not shape-<input>x<output>")
            for rep in range(1, repeats + 1):
                for j in jobs:
                    add(*j, rep)
        return runs
    sets = suite.get("sets", {})
    if set_name not in sets:
        raise Refuse(f"no job set '{set_name}' in suite.yaml (it has: {', '.join(sets) or 'none'})")
    jobs = [j for entry in sets[set_name] for j in expand(entry)]
    for rep in range(1, (repeats if set_name in suite.get("repeat", []) else 1) + 1):    # a whole pass, then the next
        for j in jobs:
            add(*j, rep)
    return runs


# ---- rules ----------------------------------------------------------------------------------------------------
ALLOWED = (ast.Expression, ast.BinOp, ast.UnaryOp, ast.Call, ast.Name, ast.Load, ast.Constant, ast.keyword, ast.List,
           ast.Tuple, ast.IfExp, ast.Compare, ast.operator, ast.unaryop, ast.cmpop)
if sys.version_info < (3, 8):   # older Python parses a number as ast.Num, not ast.Constant
    ALLOWED += (ast.Num,)


def fmt(v):
    if isinstance(v, (list, tuple)):
        return "[" + ", ".join(fmt(x) for x in v) + "]"
    if isinstance(v, dict):
        return "{" + ", ".join(f"{k}: {fmt(x)}" for k, x in v.items()) + "}"
    if isinstance(v, float):
        return str(int(v)) if v == int(v) else f"{v:.6g}"
    return str(v)


def render(text, cap, job_vars, where="<template>"):
    biggest = {"requests": 0, "level": 0}

    def rate_stages(input, output, cached=0, duration=180):
        rate, _ = job_load(cap, input, input * (1 - cached), output)
        rates = []
        for f in RATE_LADDER:
            r = max(sig3(rate * f), 0.001)
            if r not in rates:
                rates.append(r)
        stages = [{"rate": sig3(min(0.2, rates[0] / 2)), "duration": 120}] + [{"rate": r, "duration": duration} for r in rates]
        biggest["requests"] = max(biggest["requests"], math.ceil(max(s["rate"] * s["duration"] for s in stages)))
        return stages

    def levels(ctx_in, new_in, output, think, ladder, base, fractions):
        rate, e2e = job_load(cap, ctx_in, new_in, output)
        users = rate * (e2e + think)
        out = list(base or [])
        for f in (fractions or ladder):
            n = max(1, round(users * f))
            if n not in out and (not base or n > max(base)):
                out.append(n)
        biggest["level"] = max(biggest["level"], max(out))
        return sorted(out)

    def user_stages(ctx_in, new_in, output, think, per_user, base=None, fractions=None):
        lv = levels(ctx_in, new_in, output, think, USER_LADDER, base, fractions)
        biggest["requests"] = max(biggest["requests"], per_user * max(lv))
        return [{"concurrency_level": n, "num_requests": per_user * n} for n in lv]

    def session_stages(ctx_in, new_in, output, think, duration=600):
        return [{"concurrent_sessions": n, "duration": duration}
                for n in levels(ctx_in, new_in, output, think, SESSION_LADDER, None, None)]

    names = dict(cap, **job_vars, rate_stages=rate_stages, user_stages=user_stages, session_stages=session_stages,
                 pow2_floor=pow2_floor, pow2_ceil=pow2_ceil, ceil=math.ceil, floor=math.floor, min=min, max=max, round=round)

    def evaluate(expr, line):
        try:
            tree = ast.parse(expr.strip(), mode="eval")
            for node in ast.walk(tree):
                if not isinstance(node, ALLOWED) or (isinstance(node, ast.Call) and not isinstance(node.func, ast.Name)):
                    raise Refuse(f"'{type(node).__name__}' is not allowed in a rule")
                if isinstance(node, ast.Name) and node.id not in names and node.id not in ("max_stage_requests", "max_level"):
                    raise Refuse(f"unknown name '{node.id}'")
            # eval is safe here: the tree was just checked against ALLOWED (arithmetic, names from `names`, calls
            # of those names; no attributes, subscripts, strings-as-code or builtins), and rules come from repo files.
            scope = dict(names, max_stage_requests=biggest["requests"], max_level=biggest["level"])
            return fmt(eval(compile(tree, where, "eval"), {"__builtins__": {}}, scope))
        except Refuse as e:
            raise Refuse(f"{where}:{line}: ${{{{{expr}}}}}: {e}")
        except Exception as e:                           # syntax error, wrong arguments, division by zero
            raise Refuse(f"{where}:{line}: ${{{{{expr}}}}}: {type(e).__name__}: {e}")

    lines = text.split("\n")
    # stage helpers first: they set max_stage_requests / max_level for the other rules of the file
    for stages_pass in (True, False):
        for n, line in enumerate(lines):
            if line.lstrip().startswith("#"):
                continue
            lines[n] = RULE.sub(lambda m: evaluate(m[1], n + 1) if ("_stages(" in m[1]) == stages_pass else m[0], line)
    return "\n".join(lines)


# ---- knee ---------------------------------------------------------------------------------------------------
def read_stages(folder, ttft_max=3.0, tpot_max=0.5):
    """The stages of an inference-perf report folder against the Standard tier's limits (p90 TTFT <= 3 s,
    p90 TPOT <= 500 ms, failures <= 1%, the rate asked for reached, at least MIN_OK answers)."""
    import glob
    num = lambda f: int(re.findall(r"stage_(\d+)_", f)[-1])
    files = sorted(glob.glob(os.path.join(folder, "stage_*_lifecycle_metrics.json")), key=num)
    if not files:
        raise Refuse(f"no stage_*_lifecycle_metrics.json in {folder}: copy the report folder of the run there first")
    rows = []
    for f in files:
        d = json.load(open(f))
        s, good, bad = d["load_summary"], d["successes"], d["failures"]["count"]
        lat, ok, asked, got = good.get("latency") or {}, good["count"], s["requested_rate"], s["achieved_rate"]
        ttft, tpot = ((lat.get(k) or {}).get("p90") or math.inf for k in ("time_to_first_token", "time_per_output_token"))
        # each limit as a ratio: over 1 = broken
        used = (ttft / ttft_max, tpot / tpot_max, bad / (0.01 * (ok + bad) or 1), 0.95 * asked / got if got else math.inf)
        rows.append({"stage": num(f), "asked": asked, "got": got, "failed": bad, "ttft": ttft, "tpot": tpot, "used": used,
                     "e2e": (lat.get("request_latency") or {}).get("mean") or 0, "successes": good,
                     "mark": "few" if ok < MIN_OK else "ok" if max(used) <= 1 else "over"})
    return rows


def find_knee(rows):
    """-> (req/s at the knee, the knee stage, the stage after it). The knee is the last stage that passes before the
    first one that does not; the rate lies between those two, where the first limit is crossed on a straight line
    between them. Latency bends upward near the knee, so that line crosses the limit before the deployment does:
    the rate is on the low side of the real knee, never above it."""
    best = after = None
    for r in sorted(rows, key=lambda r: r["asked"]):
        if r["mark"] == "ok":
            best = r
        elif best:                     # a stage that passes after one that did not is not the knee: stop here
            after = r
            break
    if not best:
        return None, None, None
    rate = best["asked"]
    if after and after["mark"] == "over":
        rate += (after["asked"] - rate) * min((1 - a) / (b - a) for a, b in zip(best["used"], after["used"]) if b > 1)
    return rate, best, after


def knee(folder):
    """Prints each stage of a report folder against the limits, and the knee as BENCH_CHAT_RATE."""
    rows = read_stages(folder)
    print("%-6s %8s %8s %7s %9s %9s %8s" % ("stage", "asked", "got", "failed", "p90 TTFT", "p90 TPOT", "mean s"))
    for r in rows:
        print("%-6d %8.1f %8.1f %7d %9.2f %9.3f %8.1f  %s" % tuple(r[k] for k in ("stage", "asked", "got", "failed", "ttft", "tpot", "e2e", "mark")))
    rate, best, after = find_knee(rows)
    if not best:
        return print("no stage met the limits")
    if after and after["mark"] == "over":
        print(f"the knee is between {best['asked']:.3g} and {after['asked']:.3g} req/s: {rate:.3g} is where the first "
              f"limit is crossed on a straight line between the two stages", file=sys.stderr)
    elif not after:
        print("the last stage still meets the limits: the real knee is higher than this", file=sys.stderr)
    print("BENCH_CHAT_RATE=%.3g\nBENCH_CHAT_E2E=%.2g" % (rate, best["e2e"]))


# ---- fit ------------------------------------------------------------------------------------------------------
FAR = 0.10                     # a cell this far from the fitted plane is flagged


def read_cell(job_dir, gpus):
    """A job's results folder -> what its knee costs: GPU-s per request, tokens per request, cached share.
    "why" is set when the knee is not inside the stages: the cell is then left out of the fit."""
    import glob
    runs = sorted(d for d in glob.glob(os.path.join(job_dir, "*", "")) if glob.glob(d + "stage_*_lifecycle_metrics.json"))
    cell = {"job": os.path.basename(job_dir.rstrip("/")), "why": None}
    if not runs:
        return dict(cell, why="no report")
    # shortcut: the latest report only, earlier runs of the job are not read; take the median when cells are repeated
    rate, best, after = find_knee(read_stages(runs[-1]))
    if not best:
        return dict(cell, why="no stage meets the limits")
    tokens, out = best["successes"]["prompt_tokens"], best["successes"]["output_tokens"]
    if not tokens.get("total"):
        return dict(cell, why="no token counts in the report")
    cell.update(rate=rate, gpu_s=gpus / rate, input=tokens["mean"], output=out["mean"], hit=(tokens.get("cached") or 0) / tokens["total"])
    return dict(cell, why=None if after else "the last stage still meets the limits")


def solve(m, v):
    """m x = v, by Gaussian elimination with partial pivoting"""
    n, a = len(v), [row[:] + [v[k]] for k, row in enumerate(m)]
    for c in range(n):
        p = max(range(c, n), key=lambda r: abs(a[r][c]))
        if abs(a[p][c]) <= 1e-9 * max(abs(row[c]) for row in m):
            raise Refuse("the cells do not vary enough in input and output to separate the two costs")
        a[c], a[p] = a[p], a[c]
        for r in range(n):
            if r != c:
                f = a[r][c] / a[c][c]
                a[r] = [x - f * y for x, y in zip(a[r], a[c])]
    return [a[k][n] / a[k][k] for k in range(n)]


def fit_plane(cells):
    """GPU-s per request = a x input + b x output + g over the cells, least squares on the relative error, so a
    cell that costs 100 times another does not count 10,000 times as much."""
    x = [(c["input"] / c["gpu_s"], c["output"] / c["gpu_s"], 1 / c["gpu_s"]) for c in cells]
    return solve([[sum(r[i] * r[j] for r in x) for j in range(3)] for i in range(3)], [sum(r[i] for r in x) for i in range(3)])


def fit_c(cells, a):
    """Cells of one request shape at several cached shares -> c. GPU-s per request falls by a x input x (1 - c)
    for each unit of cached share, so c = 1 + slope / (a x input). None when the shares do not differ."""
    n, inp, h, y = len(cells), sum(c["input"] for c in cells) / len(cells), [c["hit"] for c in cells], [c["gpu_s"] for c in cells]
    if any(abs(c["input"] - inp) > 0.05 * inp for c in cells):
        raise Refuse("the prefix-hit runs do not send the same input length: " + ", ".join(f"{c['job']} {c['input']:.0f}" for c in cells))
    if n < 2 or max(h) - min(h) < 0.05:
        return None
    hm, ym = sum(h) / n, sum(y) / n
    return 1 + sum((p - hm) * (q - ym) for p, q in zip(h, y)) / sum((p - hm) ** 2 for p in h) / (a * inp)


def fit(folder, gpus, check=()):
    """Prints w and c from a results folder of the weights set (one folder per job, as in the bucket), -> dict"""
    import glob
    cells = [read_cell(d, gpus) for d in sorted(glob.glob(os.path.join(folder, "*", ""))) if not os.path.basename(d.rstrip("/")).startswith("_")]
    shape = sorted((c for c in cells if c["job"].startswith("shape-")), key=lambda c: [int(x) for x in re.findall(r"\d+", c["job"])])
    for n in check:
        if n not in {c["job"] for c in shape}:
            raise Refuse(f"--check {n}: no such folder in {folder}")
    used = [c for c in shape if not c["why"] and c["job"] not in check]
    if len(used) < 4:
        raise Refuse(f"{len(used)} shape cells with a knee inside their stages in {folder}: the fit needs 4 or more")
    a, b, g = fit_plane(used)
    print("%-22s %9s %8s %8s %10s  %-5s %s" % ("cell", "req/s", "input", "output", "GPU-s/req", "role", "off the fit"))
    for c in shape:
        if "gpu_s" not in c:
            print("%-22s %s: left out" % (c["job"], c["why"])); continue
        c["off"] = (a * c["input"] + b * c["output"] + g) / c["gpu_s"] - 1
        role = "out" if c["why"] else "check" if c["job"] in check else "fit"
        print("%-22s %9.3g %8.0f %8.0f %10.4g  %-5s %+.1f%%%s" % (c["job"], c["rate"], c["input"], c["output"], c["gpu_s"], role, 100 * c["off"],
              f"  left out: {c['why']}" if c["why"] else "  FAR" if abs(c["off"]) > FAR else ""))
    print(f"\nGPU-s per request = a x input + b x output + g:  a = {a:.4g}  b = {b:.4g}  g = {g:.4g}")
    if a <= 0 or b <= 0:
        raise Refuse("the fit gives a cost of zero or less per token: these cells do not give a w")
    res = {"a": a, "b": b, "g": g, "w": b / a, "far": [c["job"] for c in shape if abs(c.get("off", 0)) > FAR and not c["why"]]}
    print(f"w = {res['w']:.3g}   one output token costs this many uncached input tokens")
    if res["far"]:
        print(f"more than {FAR:.0%} off the fit: {', '.join(res['far'])}. Rerun them by name; if they stay off, cost is not "
              "linear in input and output and one w does not describe the model")
    hits = [c for c in cells if c["job"].startswith("prefix-hit-") and "gpu_s" in c and not c["why"]]
    for c in cells:
        if c["job"].startswith("prefix-hit-") and c not in hits:
            print(f"{c['job']}: {c['why']}: left out")
    for tier, label in (("cpu", "c"), ("hbm", "c_hbm")):       # the price list uses the CPU-tier value: many tenants spill
        runs = [c for c in hits if c["job"].endswith(("-none", "-" + tier))]
        if not [c for c in runs if c["job"].endswith("-" + tier)]:
            continue
        res[label] = fit_c(runs, a)
        shares = ", ".join(f"{c['job']} {c['hit']:.0%}" for c in runs)
        if res[label] is None:
            print(f"{label}: not measured, the cached shares do not differ ({shares}). A share of 0% on every run means "
                  "vLLM did not report cached tokens (--enable-prompt-tokens-details)")
        else:
            print(f"{label} = {res[label]:.3g}   one cached input token, in uncached input tokens ({shares})"
                  + ("" if 0 < res[label] <= 1 else "   OUTSIDE 0 to 1: do not use it"))
    return res


# ---- command line ---------------------------------------------------------------------------------------------
def opts(argv, flags=()):
    o, rest, i = {}, [], 0
    while i < len(argv):
        a = argv[i]
        if a in flags:
            o[a[2:]] = True
        elif a.startswith("--"):
            o[a[2:]] = argv[i + 1]; i += 1
        else:
            rest.append(a)
        i += 1
    return o, rest


def main(argv):
    if not argv:
        return self_check()
    cmd, (o, rest) = argv[0], opts(argv[1:])
    try:
        if cmd == "knee":
            return knee(rest[0] if rest else ".")
        if cmd == "fit":
            if not o.get("gpus", "").isdigit() or int(o["gpus"]) < 1:
                raise Refuse("fit needs --gpus N: the GPUs of the deployment the cells ran on, all pods together")
            return fit(rest[0] if rest else ".", int(o["gpus"]), [n for n in o.get("check", "").split(",") if n]) and None
        cap = read_inputs(os.environ)
        if cmd == "plan":
            runs = plan(cap, json.load(open(o["suite"])), o.get("files", "").split(),
                        o.get("set", "price"), int(o.get("repeats", 1)), rest)
            for job, tpl, rep, cold, v in runs:
                print("\t".join([job, tpl, str(rep), str(cold), json.dumps(v)]))
        elif cmd == "render":
            sys.stdout.write(render(sys.stdin.read(), cap, json.loads(o.get("vars", "{}")), o.get("job", "<template>")))
        else:
            raise Refuse(f"unknown command '{cmd}'")
    except Refuse as e:
        print(f"bench: {e}", file=sys.stderr)
        sys.exit(1)


# ---- self-check -----------------------------------------------------------------------------------------------
def self_check():
    near = lambda got, want, tol=0.01: abs(got - want) <= tol * want
    qwen_env = {"B_CTX": "65536", "B_PODS": "8", "B_KV_TOKENS": "841183", "B_KV_BYTES": "35511",
                "B_CPU_BYTES": "107374182400", "B_CHAT_RATE": "75"}
    qwen = read_inputs(qwen_env)
    assert (qwen["prefix_groups_hbm"], qwen["prefix_groups_cpu"], qwen["shared_prefix_groups"]) == (128, 4096, 128), qwen
    assert qwen["cpu_tokens"] == 3023687, qwen["cpu_tokens"]
    suite = {"shape": {"fit": [[f, o] for f in ("1/128", "1/16", "1/4", "3/4") for o in (128, 512, 1024)],
                       "check": [["1/32", 1024], ["1/8", 2048], ["3/8", 256]]},
             "sets": {"price": ["gp-chat", "gp-heavy-tail", "gp-multiturn", "agentic-replay"],
                      "weights": ["shape", "prefix-hit-0-none", "prefix-hit-50-cpu", "prefix-hit-90-cpu"],
                      "compare": ["gp-chat", "gp-heavy-tail", "gp-multiturn", "gp-shared-prefix", "agentic-replay",
                                  "voicebot-replay"]},
             "cold": ["agentic-replay", "prefix-hit"],
             "repeat": ["price"]}
    files = ["agentic-replay", "gp-chat", "gp-chat-sweep", "gp-heavy-tail", "gp-multiturn", "gp-shared-prefix",
             "prefix-hit-0-none", "prefix-hit-50-cpu", "prefix-hit-50-hbm", "prefix-hit-90-cpu", "prefix-hit-90-hbm",
             "shape", "voicebot-replay"]
    grid = [int(65536 * Fraction(f)) for f in ("1/128", "1/64", "1/32", "1/16", "1/8", "1/4", "3/8", "3/4")]
    assert grid == [512, 1024, 2048, 4096, 8192, 16384, 24576, 49152], grid

    # job plan: the price set as three whole passes, one reset in each (agentic-replay); the weights set once
    runs = plan(qwen, suite, files, "price", 3, [])
    assert [(r[0], r[2], r[3]) for r in runs[:5]] == [("gp-chat", 1, 0), ("gp-heavy-tail", 1, 0), ("gp-multiturn", 1, 0),
                                                      ("agentic-replay", 1, 1), ("gp-chat", 2, 0)], runs[:5]
    assert len(runs) == 12 and len({r[4]["seed"] for r in runs}) == 12, runs       # every run sends its own prompts
    weights = plan(qwen, suite, files, "weights", 3, [])
    assert len(weights) == 18 and sum(r[3] for r in weights) == 3 and {r[2] for r in weights} == {1}, weights
    assert [r[0] for r in weights][:3] == ["shape-512x128", "shape-512x512", "shape-512x1024"]
    assert len(plan(qwen, suite, files, "compare", 3, [])) == 6
    assert "gp-chat-sweep" not in {r[0] for r in runs + weights}
    seconds = {r[0]: r[4]["stage_duration"] for r in weights if r[1] == "shape"}   # five replies, 180 s at least
    assert (seconds["shape-512x128"], seconds["shape-49152x1024"], seconds["shape-8192x2048"]) == (180, 180, 240), seconds
    slow_chat = read_inputs(dict(qwen_env, B_CHAT_E2E="11"))
    assert shape_vars(slow_chat, "x", 512, 2048, 1)["stage_duration"] == 420
    assert [r[0] for r in plan(qwen, suite, files, "price", 1, ["shape-1024x256", "gp-chat"])] == ["shape-1024x256", "gp-chat"]

    # load: gp-chat gets the measured rate back; other jobs scale by request cost; cached input is cheap
    assert near(job_load(qwen, 1500, 1500, 300)[0], 75) and near(job_load(qwen, 1500, 1500, 300)[1], 6)
    assert near(job_load(qwen, 49152, 49152, 128)[0], 75 * 2700 / (49152 + 4 * 128))
    assert job_load(qwen, 4000, 400, 256)[0] > 2 * job_load(qwen, 4000, 4000, 256)[0]
    stages = render("${{ rate_stages(1500, 300) }}", qwen, {})
    assert "{rate: 75, duration: 180}" in stages and "{rate: 37.5, " in stages and "{rate: 105, " in stages, stages
    users = [int(x) for x in re.findall(r"concurrency_level: (\d+)", render("${{ user_stages(ctx_in=4500, new_in=600, output=400, think=9, per_user=20) }}", qwen, {}))]
    assert users == sorted(users) and len(users) == 7 and near(users[4], 75 * 6 + 75 * 2700 / 2590 * 9, 0.02), users
    # no measured rate: sizes still fill in, a stage rule names what to do
    no_rate = read_inputs({k: v for k, v in qwen_env.items() if k != "B_CHAT_RATE"})
    assert render("a: ${{ min(10000, ctx // 2) }}", no_rate, {}) == "a: 10000"
    try:
        render("${{ rate_stages(1500, 300) }}", no_rate, {}); raise AssertionError("no rate")
    except Refuse as e:
        assert "gp-chat-sweep" in str(e), e

    # rules
    out = render("a: ${{ prefix_groups_cpu }}\nb: ${{ ceil(max_stage_requests / prefix_groups_cpu) }}\n"
                 "# c: ${{ nonsense }}\nstages: ${{ rate_stages(4000, 256, cached=0.5) }}\n", qwen, {})
    assert out.startswith("a: 4096\nb: ") and "# c: ${{ nonsense }}" in out and "stages: [{rate: " in out, out
    assert int(out.split("\n")[1][3:]) >= 1
    for bad in ("${{ nonsense + 1 }}", "${{ ctx.__class__ }}", "${{ ctx + }}", "${{ __import__('os') }}", "${{ ctx / 0 }}"):
        try:
            render("x: 1\ny: " + bad, qwen, {}, where="t.yaml"); raise AssertionError(bad)
        except Refuse as e:
            assert "t.yaml:2" in str(e), e
    # Review Focus 3: a slow deployment still gets positive, distinct rates
    slow = read_inputs(dict(qwen_env, B_CHAT_RATE="0.01"))
    rates = re.findall(r"rate: ([0-9.e-]+)", render("${{ rate_stages(49152, 2048) }}", slow, {}))
    assert len(rates) == len(set(rates)) and all(float(x) > 0 for x in rates), rates

    # Review Focus 1: no CPU tier -> no cpu prefix-hit jobs, no division by zero
    no_tier = read_inputs({k: v for k, v in qwen_env.items() if k not in ("B_CPU_BYTES", "B_KV_BYTES")})
    assert no_tier["cpu_tokens"] == 0 and no_tier["prefix_groups_cpu"] == 0
    p = plan(no_tier, suite, files, "weights", 3, [])
    assert not [r for r in p if r[0].endswith("-cpu")] and len(p) == 16, p
    # Review Focus 2: cells that do not fit the context are dropped
    tiny = read_inputs(dict(qwen_env, B_CTX="2048"))
    assert [c[0] for c in shape_cells(tiny, [["1/128", 128], ["3/4", 2048], ["3/4", 128]])] == ["shape-16x128", "shape-1536x128"]
    c8k = read_inputs(dict(qwen_env, B_CTX="8192"))
    assert shape_cells(c8k, [["3/4", 2048]]) == []                                                     # exact fit: no room for BOS
    p8k = {r[0] for name in ("compare", "weights")
           for r in plan(c8k, dict(suite, min_context={"voicebot-replay": 32768, "prefix-hit": 8192}), files, name, 1, [])}
    assert "voicebot-replay" not in p8k and "prefix-hit-0-none" in p8k and "gp-chat" in p8k, p8k
    # missing inputs name the fix
    for var in ("B_CTX", "B_PODS", "B_KV_TOKENS"):
        try:
            read_inputs({k: v for k, v in qwen_env.items() if k != var}); raise AssertionError(var)
        except Refuse as e:
            assert "profile" in str(e), e
    import contextlib, io, tempfile

    def report(d, stages, tokens=(1500, 300, 0)):          # stages: (rate asked, rate reached, answered, failed, p90 TTFT)
        os.makedirs(d)
        for n, (asked, got, ok, bad, ttft) in enumerate(stages):
            lat = {"time_to_first_token": {"p90": ttft}, "time_per_output_token": {"p90": 0.1}, "request_latency": {"mean": 5}}
            good = {"count": ok, "latency": lat, "output_tokens": {"mean": tokens[1]},
                    "prompt_tokens": {"mean": tokens[0], "total": tokens[0] * ok, "cached": tokens[2] * tokens[0] * ok}}
            with open(f"{d}/stage_{n}_lifecycle_metrics.json", "w") as f:
                json.dump({"load_summary": {"requested_rate": asked, "achieved_rate": got}, "failures": {"count": bad}, "successes": good}, f)

    def quiet(fn, *args):
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            return fn(*args), out.getvalue()

    def knee_of(*stages):              # TPOT always fine
        with tempfile.TemporaryDirectory() as d:
            report(d + "/r", stages)
            return quiet(knee, d + "/r")[1]
    # 20 passes, 30 breaks TTFT (2 s -> 4 s, limit 3 s: halfway), the pass at 40 comes after a failure: not counted
    assert "BENCH_CHAT_RATE=25\n" in knee_of((10, 10, 500, 0, 1), (20, 20, 500, 0, 2), (30, 30, 500, 0, 4), (40, 40, 500, 0, 1))
    assert "BENCH_CHAT_RATE=20\n" in knee_of((10, 10, 500, 0, 1), (20, 20, 500, 0, 2))             # last stage passes
    assert "BENCH_CHAT_RATE=10\n" in knee_of((10, 10, 500, 0, 1), (20, 0, 500, 0, 1))              # nothing sent: no line to draw
    assert "BENCH_CHAT_RATE=10.5\n" in knee_of((10, 10, 500, 0, 1), (20, 20, 400, 100, 1), (30, 30, 500, 0, 1))  # 0% -> 20% failed, limit 1%
    assert "no stage met the limits" in knee_of((10, 10, MIN_OK - 1, 0, 1), (20, 20, 500, 0, 9))  # too few answers

    # fit: cells that cost 2e-5 GPU-s per input token, 8e-5 per output token and 0.02 per request, on 8 GPUs
    cost = lambda i, o, hit=0.0: 2e-5 * i * (1 - hit) + 0.1 * 2e-5 * i * hit + 8e-5 * o + 0.02

    def results(d, extra=(), last_passes=()):
        cells = [(f"shape-{i}x{o}", i, o, 0.0, 1) for i in (512, 4096, 16384, 49152) for o in (128, 512, 1024)]
        cells += [(f"prefix-hit-{n}", 4000, 256, h, 1) for n, h in (("0-none", 0.0), ("50-cpu", 0.5), ("90-cpu", 0.9))] + list(extra)
        for job, i, o, h, off in cells:
            r = 8 / (cost(i, o, h) * off)                  # 0.8 r passes with a TTFT of 2 s, 1.2 r breaks it with 4 s: the knee is r
            report(f"{d}/{job}/20260101-000000", [(0.8 * r, 0.8 * r, 500, 0, 2)] + ([] if job in last_passes else [(1.2 * r, 1.2 * r, 500, 0, 4)]),
                   (i, o, h))
        os.makedirs(f"{d}/_run")                           # the runner's own folder: not a job
    with tempfile.TemporaryDirectory() as d:
        results(d, extra=[("shape-8192x2048", 8192, 2048, 0.0, 1), ("shape-2048x256", 2048, 256, 0.0, 1.25)], last_passes=["shape-512x128"])
        res, out = quiet(fit, d, 8, ["shape-8192x2048", "shape-2048x256"])
        assert near(res["w"], 4, 1e-6) and near(res["c"], 0.1, 1e-6) and near(res["g"], 0.02, 1e-6) and "c_hbm" not in res, res
        assert res["far"] == ["shape-2048x256"] and "shape-512x128" in out and "left out: the last stage" in out, out
        try:
            quiet(fit, d, 8, ["shape-1x1"]); raise AssertionError("unknown check cell")
        except Refuse as e:
            assert "shape-1x1" in str(e), e
    with tempfile.TemporaryDirectory() as d:               # cached tokens not reported: no c, and the output says why
        results(d, extra=[("prefix-hit-50-hbm", 4000, 256, 0.0, 1)])
        for job in ("prefix-hit-50-cpu", "prefix-hit-90-cpu"):
            f = f"{d}/{job}/20260101-000000/stage_0_lifecycle_metrics.json"
            s = json.load(open(f)); s["successes"]["prompt_tokens"]["cached"] = 0.0; json.dump(s, open(f, "w"))
        res, out = quiet(fit, d, 8, [])
        assert res["c"] is None and res["c_hbm"] is None and "--enable-prompt-tokens-details" in out, (res, out)
    print("bench.py self-check ok")


if __name__ == "__main__":
    main(sys.argv[1:])
