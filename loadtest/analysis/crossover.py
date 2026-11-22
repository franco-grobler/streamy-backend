#!/usr/bin/env python3
"""Where one architecture becomes cheaper than another to run.

Reads levels.csv files (export_runs.py, PROFILE=levels runs of each build)
and, per architecture, fits cost per hour against the request rate served,
over the levels at which every architecture met every budget:

    cost(rps) = fixed + marginal * rps

fixed is what the build costs before it serves anything (its pods at rest),
marginal what each further request per second adds. Two builds' costs are
equal where the lines cross:

    rps* = (fixed_b - fixed_a) / (marginal_a - marginal_b)

Below rps* the build with the smaller fixed cost is cheaper; above it, the one
with the smaller marginal cost. The autoscaler adds whole pods, so real cost
is a staircase around the line; compare.csv sets the measured levels side by
side, without the fit.

Every build is fitted over the same levels, the shared range. Fitted over its
own levels instead, a build that met its budgets at more levels would have its
line shaped by load the other was never measured at (an autoscaler step at the
top, say), and the two lines' slopes, and so the crossover, would compare
different ranges. A build's own highest level within budget is still given.

Writes to OUT_DIR:

  fits.csv       per architecture: fixed and marginal cost, fit quality,
                 and the range of request rates it was measured over
  crossover.csv  per pair of architectures: the crossover rate, which is
                 cheaper on each side, and whether it lies inside what was
                 measured or is extrapolated
  compare.csv    per level measured for more than one architecture: each
                 one's cost, and the cheaper

With several runs of each build (--pooled, export_runs.py's
pooled_levels.csv), a level meets the budgets when it met every budget on the
runs' requests pooled, and only the valid runs it lists count. The line goes
through each level's median cost and rate across runs, and the crossover gets
an interval: whole runs are resampled with replacement, each build's on its
own, the lines fitted again and the crossover found again, DRAWS times
(10,000). crossover.csv then gives the median and the 2.5th and 97.5th
percentiles of those crossovers, and the share of draws in which the lines
did not cross at a positive rate. Which levels are fitted is decided once,
on all the runs, not again in each draw.

Usage: crossover.py OUT_DIR LEVELS_CSV [LEVELS_CSV ...]
           [--pooled POOLED_LEVELS_CSV] [--draws N] [--seed N]
"""

import csv
import itertools
import random
import statistics
import sys

RATE = "Achieved (req/s)"
COST = "Cost (USD/h)"


def fit(points):
    """Least-squares line through (x, y): (intercept, slope, r squared)."""
    n = len(points)
    if n < 2:
        raise ValueError("a line needs at least two levels")
    mx = sum(x for x, _ in points) / n
    my = sum(y for _, y in points) / n
    sxx = sum((x - mx) ** 2 for x, _ in points)
    if sxx == 0:
        raise ValueError("levels must differ in request rate")
    slope = sum((x - mx) * (y - my) for x, y in points) / sxx
    intercept = my - slope * mx
    ss_tot = sum((y - my) ** 2 for _, y in points)
    ss_res = sum((y - (intercept + slope * x)) ** 2 for x, y in points)
    r2 = 1.0 if ss_tot == 0 else 1 - ss_res / ss_tot
    return intercept, slope, r2


def crossing(a, b):
    """The request rate where lines a and b, (intercept, slope), give the
    same cost, or None when they are parallel."""
    if a[1] == b[1]:
        return None
    return (b[0] - a[0]) / (a[1] - b[1])


def shared_levels(met):
    """The levels at which every architecture met every budget, from
    {arch: set of levels that met them}."""
    return set.intersection(*met.values()) if met else set()


def too_few(shared):
    print(f"{len(shared)} level(s) met every budget in every build; need two for a line",
          file=sys.stderr)


def load(paths):
    rows = []
    for path in paths:
        with open(path, newline="") as f:
            rows.extend(csv.DictReader(f))
    return rows


def analyse(rows):
    by_arch = {}
    for r in rows:
        by_arch.setdefault(r["Architecture"], []).append(r)

    met = {arch: {float(r["Level (req/s)"]) for r in levels if r["Budgets met"] == "yes"}
           for arch, levels in by_arch.items()}
    shared = shared_levels(met)
    fits = {}
    if len(shared) < 2:
        too_few(shared)
    else:
        for arch, levels in sorted(by_arch.items()):
            good = [(float(r[RATE]), float(r[COST])) for r in levels
                    if float(r["Level (req/s)"]) in shared]
            intercept, slope, r2 = fit(good)
            fits[arch] = {
                "Architecture": arch, "Fixed (USD/h)": intercept,
                "Marginal (USD/h per req/s)": slope, "R squared": r2,
                "Levels fitted": len(good),
                "From (req/s)": min(x for x, _ in good), "To (req/s)": max(x for x, _ in good),
                "Highest level meeting budgets (req/s)": max(met[arch]),
            }

    crossovers = []
    for a, b in itertools.combinations(sorted(fits), 2):
        fa, fb = fits[a], fits[b]
        la = (fa["Fixed (USD/h)"], fa["Marginal (USD/h per req/s)"])
        lb = (fb["Fixed (USD/h)"], fb["Marginal (USD/h per req/s)"])
        x = crossing(la, lb)
        cheaper_low = a if la[0] < lb[0] else b
        cheaper_high = a if la[1] < lb[1] else b
        lo = max(fa["From (req/s)"], fb["From (req/s)"])
        hi = min(fa["To (req/s)"], fb["To (req/s)"])
        if x is None or x <= 0:
            where = "never: one is cheaper at every rate"
            cheaper_low = cheaper_high = a if la[0] + la[1] < lb[0] + lb[1] else b
        elif lo <= x <= hi:
            where = "inside the measured range"
        else:
            where = "extrapolated beyond the measured range"
        crossovers.append({
            "Architectures": f"{a} vs {b}",
            "Crossover (req/s)": "" if x is None or x <= 0 else x,
            "Cheaper below": cheaper_low, "Cheaper above": cheaper_high,
            "Crossover is": where,
        })

    compare = []
    levels = sorted({float(r["Level (req/s)"]) for r in rows})
    for level in levels:
        at = {r["Architecture"]: r for r in rows if float(r["Level (req/s)"]) == level}
        if len(at) < 2:
            continue
        row = {"Level (req/s)": f"{level:g}"}
        for arch in sorted(at):
            row[f"{arch} cost (USD/h)"] = at[arch][COST]
            row[f"{arch} budgets met"] = at[arch]["Budgets met"]
        met = {a: float(r[COST]) for a, r in at.items() if r["Budgets met"] == "yes"}
        row["Cheaper meeting budgets"] = min(met, key=met.get) if met else "none"
        compare.append(row)

    return list(fits.values()), crossovers, compare


def series_met(pooled):
    """Per architecture, the levels that met every budget pooled."""
    met = {}
    for p in pooled:
        lv = met.setdefault(p["Architecture"], set())
        if p["Budgets met"] == "yes":
            lv.add(float(p["Level (req/s)"]))
    return met


def series_points(rows, pooled):
    """Per architecture, its valid runs and, for each level of the shared
    range, each run's (rate, cost): {arch: {run: {level: (x, y)}}}."""
    valid = {}
    for p in pooled:
        valid.setdefault(p["Architecture"], set()).update(p["Run IDs"].split())
    shared = shared_levels(series_met(pooled))
    points = {}
    for r in rows:
        arch, level = r["Architecture"], float(r["Level (req/s)"])
        if r["Run"] in valid.get(arch, ()) and level in shared:
            points.setdefault(arch, {}).setdefault(r["Run"], {})[level] = (float(r[RATE]), float(r[COST]))
    return points


def median_line(runs):
    """The line through each level's median rate and cost over runs, or
    None with fewer than two distinct levels."""
    by_level = {}
    for levels in runs:
        for level, xy in levels.items():
            by_level.setdefault(level, []).append(xy)
    pts = [(statistics.median(x for x, _ in v), statistics.median(y for _, y in v))
           for v in by_level.values()]
    if len({x for x, _ in pts}) < 2:
        return None
    return fit(pts)


def bootstrap(points, draws, seed):
    """Per pair of architectures, the crossovers of draws resampled lines."""
    rng = random.Random(seed)
    out = {}
    archs = sorted(points)
    for a, b in itertools.combinations(archs, 2):
        xs, none = [], 0
        ra, rb = list(points[a].values()), list(points[b].values())
        for _ in range(draws):
            la = median_line(rng.choices(ra, k=len(ra)))
            lb = median_line(rng.choices(rb, k=len(rb)))
            x = crossing(la, lb) if la and lb else None
            if x is None or x <= 0:
                none += 1
            else:
                xs.append(x)
        out[(a, b)] = (sorted(xs), none)
    return out


def analyse_series(rows, pooled, draws=10000, seed=1):
    met = series_met(pooled)
    points = series_points(rows, pooled)
    fits = {}
    for arch in sorted(points):
        line = median_line(points[arch].values())
        if line is None:
            continue
        xs = [x for levels in points[arch].values() for x, _ in levels.values()]
        fits[arch] = {
            "Architecture": arch, "Fixed (USD/h)": line[0],
            "Marginal (USD/h per req/s)": line[1], "R squared": line[2],
            "Levels fitted": len({lv for levels in points[arch].values() for lv in levels}),
            "Runs": len(points[arch]),
            "From (req/s)": min(xs), "To (req/s)": max(xs),
            "Highest level meeting budgets (req/s)": max(met[arch]) if met[arch] else "",
        }
    if not fits:
        too_few(shared_levels(met))
    boot = bootstrap({a: points[a] for a in fits}, draws, seed)
    crossovers = []
    for (a, b), (xs, none) in boot.items():
        fa, fb = fits[a], fits[b]
        la = (fa["Fixed (USD/h)"], fa["Marginal (USD/h per req/s)"])
        lb = (fb["Fixed (USD/h)"], fb["Marginal (USD/h per req/s)"])
        x = crossing(la, lb)
        lo, hi = max(fa["From (req/s)"], fb["From (req/s)"]), min(fa["To (req/s)"], fb["To (req/s)"])
        row = {"Architectures": f"{a} vs {b}",
               "Crossover (req/s)": "" if x is None or x <= 0 else x,
               "Cheaper below": a if la[0] < lb[0] else b,
               "Cheaper above": a if la[1] < lb[1] else b,
               "Crossover is": ("never: one is cheaper at every rate" if x is None or x <= 0 else
                                "inside the measured range" if lo <= x <= hi else
                                "extrapolated beyond the measured range"),
               "Draws": draws, "Draws without a crossing (%)": 100 * none / draws}
        if xs:
            row.update({"Bootstrap median (req/s)": quantile(xs, 0.5),
                        "95% interval from (req/s)": quantile(xs, 0.025),
                        "95% interval to (req/s)": quantile(xs, 0.975)})
        crossovers.append(row)
    compare = []
    by_level = {}
    for p in pooled:
        by_level.setdefault(float(p["Level (req/s)"]), {})[p["Architecture"]] = p
    for level in sorted(by_level):
        at = by_level[level]
        if len(at) < 2:
            continue
        row = {"Level (req/s)": f"{level:g}"}
        for arch in sorted(at):
            row[f"{arch} median cost (USD/h)"] = at[arch]["Cost (USD/h) median"]
            row[f"{arch} budgets met"] = at[arch]["Budgets met"]
        met = {a: float(p["Cost (USD/h) median"]) for a, p in at.items() if p["Budgets met"] == "yes"}
        row["Cheaper meeting budgets"] = min(met, key=met.get) if met else "none"
        compare.append(row)
    return list(fits.values()), crossovers, compare


def quantile(sorted_vals, q):
    """Linear interpolation between closest ranks."""
    pos = (len(sorted_vals) - 1) * q
    lo = int(pos)
    hi = min(lo + 1, len(sorted_vals) - 1)
    return sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * (pos - lo)


def fmt(rows):
    return [{k: (f"{v:.6g}" if isinstance(v, float) else v) for k, v in r.items()} for r in rows]


def write(path, rows):
    if not rows:
        return
    keys = list(dict.fromkeys(k for r in rows for k in r))
    with open(path, "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=keys)
        w.writeheader()
        w.writerows(rows)


def main(out, paths, pooled=None, draws=10000, seed=1):
    if pooled:
        fits, crossovers, compare = analyse_series(load(paths), load([pooled]), draws, seed)
    else:
        fits, crossovers, compare = analyse(load(paths))
    write(f"{out}/fits.csv", fmt(fits))
    write(f"{out}/crossover.csv", fmt(crossovers))
    write(f"{out}/compare.csv", fmt(compare))
    for f in fmt(fits):
        print(f'{f["Architecture"]}: {f["Fixed (USD/h)"]} USD/h fixed + '
              f'{f["Marginal (USD/h per req/s)"]} USD/h per req/s '
              f'(R squared {f["R squared"]}, {f["From (req/s)"]}-{f["To (req/s)"]} req/s)')
    for c in fmt(crossovers):
        crossed = 100 - float(c.get("Draws without a crossing (%)", 0))
        interval = (f', 95% interval {c["95% interval from (req/s)"]}-{c["95% interval to (req/s)"]}'
                    f' over the {crossed:g}% of draws that crossed'
                    if "95% interval from (req/s)" in c else "")
        print(f'{c["Architectures"]}: {c["Crossover (req/s)"] or "no"} req/s '
              f'({c["Crossover is"]}{interval}); {c["Cheaper below"]} below, {c["Cheaper above"]} above')


def parse_args(argv):
    opts, paths, i = {"pooled": None, "draws": 10000, "seed": 1}, [], 0
    while i < len(argv):
        if argv[i] in ("--pooled", "--draws", "--seed") and i + 1 < len(argv):
            key = argv[i][2:]
            opts[key] = argv[i + 1] if key == "pooled" else int(argv[i + 1])
            i += 2
        else:
            paths.append(argv[i])
            i += 1
    return paths, opts


if __name__ == "__main__":
    args, options = parse_args(sys.argv[1:])
    if len(args) < 2:
        sys.exit(__doc__)
    main(args[0], args[1:], **options)
