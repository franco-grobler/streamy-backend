#!/usr/bin/env python3
"""Where one architecture becomes cheaper than another to run.

Reads levels.csv files (export_runs.py, PROFILE=levels runs of each build)
and, per architecture, fits cost per hour against the request rate served,
over the levels that met every budget:

    cost(rps) = fixed + marginal * rps

fixed is what the build costs before it serves anything (its pods at rest),
marginal what each further request per second adds. Two builds' costs are
equal where the lines cross:

    rps* = (fixed_b - fixed_a) / (marginal_a - marginal_b)

Below rps* the build with the smaller fixed cost is cheaper; above it, the one
with the smaller marginal cost. The autoscaler adds whole pods, so real cost
is a staircase around the line; compare.csv sets the measured levels side by
side, without the fit.

Writes to OUT_DIR:

  fits.csv       per architecture: fixed and marginal cost, fit quality,
                 and the range of request rates it was measured over
  crossover.csv  per pair of architectures: the crossover rate, which is
                 cheaper on each side, and whether it lies inside what was
                 measured or is extrapolated
  compare.csv    per level measured for more than one architecture: each
                 one's cost, and the cheaper

Usage: crossover.py OUT_DIR LEVELS_CSV [LEVELS_CSV ...]
"""

import csv
import itertools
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

    fits = {}
    for arch, levels in sorted(by_arch.items()):
        good = [(float(r[RATE]), float(r[COST])) for r in levels if r["Budgets met"] == "yes"]
        if len(good) < 2:
            print(f"{arch}: {len(good)} level(s) met every budget; need two for a line",
                  file=sys.stderr)
            continue
        intercept, slope, r2 = fit(good)
        fits[arch] = {
            "Architecture": arch, "Fixed (USD/h)": intercept,
            "Marginal (USD/h per req/s)": slope, "R squared": r2,
            "Levels fitted": len(good),
            "From (req/s)": min(x for x, _ in good), "To (req/s)": max(x for x, _ in good),
            "Highest level meeting budgets (req/s)": max(x for x, _ in good),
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


def main(out, paths):
    fits, crossovers, compare = analyse(load(paths))
    write(f"{out}/fits.csv", fmt(fits))
    write(f"{out}/crossover.csv", fmt(crossovers))
    write(f"{out}/compare.csv", fmt(compare))
    for f in fmt(fits):
        print(f'{f["Architecture"]}: {f["Fixed (USD/h)"]} USD/h fixed + '
              f'{f["Marginal (USD/h per req/s)"]} USD/h per req/s '
              f'(R squared {f["R squared"]}, {f["From (req/s)"]}-{f["To (req/s)"]} req/s)')
    for c in fmt(crossovers):
        print(f'{c["Architectures"]}: {c["Crossover (req/s)"] or "no"} req/s '
              f'({c["Crossover is"]}); {c["Cheaper below"]} below, {c["Cheaper above"]} above')


if __name__ == "__main__":
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2:])
