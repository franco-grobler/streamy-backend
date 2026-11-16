"""Tests for export_runs.py and crossover.py.

    python3 -m unittest discover -s loadtest/analysis
"""

import csv
import gzip
import io
import os
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout

import crossover
import export_runs as ex

HEADER = ["metric_name", "timestamp", "metric_value", "check", "error", "error_code",
          "expected_response", "group", "method", "name", "proto", "scenario", "service",
          "status", "subproto", "tls_version", "url", "extra_tags", "metadata"]


def raw_row(metric, t, value, name="", expected="", tags=""):
    row = dict.fromkeys(HEADER, "")
    row.update(metric_name=metric, timestamp=str(t), metric_value=str(value), name=name,
               expected_response=expected, extra_tags=tags)
    return [row[h] for h in HEADER]


class Quantiles(unittest.TestCase):
    def test_interpolates_between_ranks(self):
        self.assertEqual(ex.quantile([1, 2, 3, 4], 0.5), 2.5)
        self.assertAlmostEqual(ex.quantile([10, 20], 0.95), 19.5)

    def test_single_value_is_every_quantile(self):
        self.assertEqual(ex.quantile([7], 0.99), 7)

    def test_no_values_is_an_error(self):
        with self.assertRaises(ValueError):
            ex.quantile([], 0.5)

    def test_trend_sorts_and_counts(self):
        t = ex.trend([3, 1, 2])
        self.assertEqual((t["count"], t["med"], t["max"], t["avg"]), (3, 2, 3, 2))


class Parsing(unittest.TestCase):
    def test_budgets_from_the_real_profiles(self):
        budgets = ex.parse_budgets(ex.read(ex.PROFILES_JS))
        self.assertEqual(budgets["POST /playback/sessions/{id}/heartbeat"],
                         [("p(95)", 50.0), ("p(99)", 150.0)])
        self.assertIn("POST /auth/token", budgets)

    def test_budgets_need_the_table(self):
        with self.assertRaises(ValueError):
            ex.parse_budgets("const OTHER = {};")

    def test_settings_over_defaults(self):
        s = ex.parse_settings("-e PROFILE=levels -e LEVELS=40,80")
        self.assertEqual((s["PROFILE"], s["LEVELS"], s["VUS"]), ("levels", "40,80", "50"))

    def test_settings_ignore_bare_words(self):
        self.assertEqual(ex.parse_settings("--quiet")["PROFILE"], "smoke")

    def test_empty_settings_are_the_defaults(self):
        self.assertEqual(ex.parse_settings(""), ex.DEFAULTS)

    def test_durations(self):
        self.assertEqual(ex.duration_s("15m"), 900)
        self.assertEqual(ex.duration_s("1h30m"), 5400)
        self.assertEqual(ex.duration_s("1m30s"), 90)
        self.assertEqual(ex.duration_s("500ms"), 0.5)

    def test_bad_durations(self):
        for text in ("", "15", "m", "15x", "1m oops"):
            with self.assertRaises(ValueError):
                ex.duration_s(text)

    def test_tags(self):
        self.assertEqual(ex.parse_tags("level=40&phase=steady"), {"level": "40", "phase": "steady"})
        self.assertEqual(ex.parse_tags(""), {})
        self.assertEqual(ex.parse_tags("odd"), {})


class Judging(unittest.TestCase):
    budgets = {"GET /x": [("p(95)", 50.0)], "GET /y": [("p(95)", 10.0)]}

    def endpoint(self, p95, count=100):
        return {"p(95)": p95, "count": count}

    def test_within_every_budget(self):
        ok, missed = ex.judge({"GET /x": self.endpoint(40)}, self.budgets, 0.0)
        self.assertTrue(ok)
        self.assertEqual(missed, [])

    def test_a_latency_budget_missed(self):
        ok, missed = ex.judge({"GET /x": self.endpoint(50)}, self.budgets, 0.0)
        self.assertFalse(ok)
        self.assertEqual(missed, ["GET /x p(95) 50>=50"])

    def test_too_few_samples_are_not_judged(self):
        ok, _ = ex.judge({"GET /y": self.endpoint(999, count=ex.MIN_SAMPLES - 1)}, self.budgets, 0.0)
        self.assertTrue(ok)

    def test_the_error_budget(self):
        ok, missed = ex.judge({}, self.budgets, ex.ERROR_BUDGET)
        self.assertFalse(ok)
        self.assertIn("failed", missed[0])

    def test_cost_per_hour(self):
        self.assertAlmostEqual(ex.cost_per_hour(2, 4),
                               2 * ex.PRICE_VCPU_HOUR + 4 * ex.PRICE_GIB_HOUR)
        self.assertEqual(ex.cost_per_hour(0, 0), 0)


class RawOutput(unittest.TestCase):
    def write(self, rows):
        fd, path = tempfile.mkstemp(suffix=".csv.gz")
        os.close(fd)
        self.addCleanup(os.remove, path)
        with gzip.open(path, "wt", newline="") as f:
            w = csv.writer(f)
            w.writerow(HEADER)
            w.writerows(rows)
        return path

    def test_whole_run_and_steady_levels(self):
        steady = "level=40&phase=steady"
        path = self.write([
            raw_row("http_req_duration", 100, 5, "GET /x", tags="level=40&phase=ramp"),
            raw_row("http_reqs", 100, 1, "GET /x", "true", "level=40&phase=ramp"),
            raw_row("http_req_duration", 110, 10, "GET /x", tags=steady),
            raw_row("http_reqs", 110, 1, "GET /x", "true", steady),
            raw_row("http_req_duration", 120, 20, "GET /x", tags=steady),
            raw_row("http_reqs", 120, 1, "GET /x", "false", steady),
            raw_row("dropped_iterations", 121, 2, tags=steady),
            raw_row("data_sent", 121, 300, tags=steady),
            raw_row("http_req_duration", 125, 1, "", tags=steady),
        ])
        whole, levels = ex.read_raw(path)
        self.assertEqual(whole[("http_req_duration", "GET /x")]["count"], 3)
        lv = levels[40.0]
        self.assertEqual((lv["first"], lv["last"]), (110, 120))
        self.assertEqual((lv["requests"], lv["failed"], lv["dropped"]), (2, 1, 2))
        self.assertEqual(lv["trends"][("http_req_duration", "GET /x")]["max"], 20)

    def test_no_levels_without_tags(self):
        path = self.write([raw_row("http_req_duration", 1, 3, "GET /x")])
        whole, levels = ex.read_raw(path)
        self.assertEqual(levels, {})
        self.assertEqual(whole[("http_req_duration", "GET /x")]["med"], 3)


def level_row(arch, level, rps, cost, met="yes"):
    return {"Architecture": arch, "Level (req/s)": str(level), crossover.RATE: str(rps),
            crossover.COST: str(cost), "Budgets met": met}


class Fitting(unittest.TestCase):
    def test_exact_line(self):
        a, b, r2 = crossover.fit([(0, 1), (10, 3), (20, 5)])
        self.assertAlmostEqual(a, 1)
        self.assertAlmostEqual(b, 0.2)
        self.assertAlmostEqual(r2, 1)

    def test_flat_cost_fits_perfectly(self):
        self.assertEqual(crossover.fit([(1, 2), (3, 2)])[2], 1.0)

    def test_needs_two_distinct_rates(self):
        with self.assertRaises(ValueError):
            crossover.fit([(1, 1)])
        with self.assertRaises(ValueError):
            crossover.fit([(1, 1), (1, 2)])

    def test_crossing(self):
        self.assertAlmostEqual(crossover.crossing((1, 0.01), (2, 0.005)), 200)
        self.assertIsNone(crossover.crossing((1, 0.01), (2, 0.01)))


class Crossover(unittest.TestCase):
    def rows(self, micro_fixed):
        # monolith: 1 + 0.01x; microservices: micro_fixed + 0.005x
        out = []
        for x in (40, 80, 120, 160):
            out.append(level_row("monolith", x, x, 1 + 0.01 * x))
            out.append(level_row("microservices", x, x, micro_fixed + 0.005 * x))
        return out

    def test_crossover_inside_the_measured_range(self):
        fits, crossovers, compare = crossover.analyse(self.rows(1.5))
        c = crossovers[0]
        self.assertAlmostEqual(c["Crossover (req/s)"], 100)
        self.assertEqual((c["Cheaper below"], c["Cheaper above"]), ("monolith", "microservices"))
        self.assertEqual(c["Crossover is"], "inside the measured range")
        self.assertEqual(len(fits), 2)
        self.assertEqual(compare[0]["Cheaper meeting budgets"], "monolith")
        self.assertEqual(compare[-1]["Cheaper meeting budgets"], "microservices")

    def test_crossover_extrapolated(self):
        _, crossovers, _ = crossover.analyse(self.rows(3))
        self.assertAlmostEqual(crossovers[0]["Crossover (req/s)"], 400)
        self.assertEqual(crossovers[0]["Crossover is"], "extrapolated beyond the measured range")

    def test_never_crosses(self):
        _, crossovers, _ = crossover.analyse(self.rows(0.5))
        c = crossovers[0]
        self.assertEqual(c["Crossover (req/s)"], "")
        self.assertEqual(c["Cheaper below"], "microservices")
        self.assertEqual(c["Crossover is"], "never: one is cheaper at every rate")

    def test_parallel_lines(self):
        rows = [level_row("a", x, x, 1 + 0.01 * x) for x in (40, 80)] + \
               [level_row("b", x, x, 2 + 0.01 * x) for x in (40, 80)]
        _, crossovers, _ = crossover.analyse(rows)
        self.assertEqual(crossovers[0]["Cheaper below"], "a")

    def test_levels_missing_budgets_are_left_out(self):
        rows = [level_row("monolith", 40, 40, 1), level_row("monolith", 80, 80, 9, met="no")]
        err = io.StringIO()
        with redirect_stderr(err):
            fits, crossovers, compare = crossover.analyse(rows)
        self.assertEqual((fits, crossovers, compare), ([], [], []))
        self.assertIn("need two", err.getvalue())

    def test_no_level_meets_budgets_at_a_shared_level(self):
        rows = [level_row("a", 40, 40, 1, "no"), level_row("b", 40, 40, 2, "no")]
        with redirect_stderr(io.StringIO()):
            _, _, compare = crossover.analyse(rows)
        self.assertEqual(compare[0]["Cheaper meeting budgets"], "none")

    def test_main_writes_the_tables(self):
        with tempfile.TemporaryDirectory() as d:
            src = os.path.join(d, "levels.csv")
            rows = self.rows(1.5)
            with open(src, "w", newline="") as f:
                w = csv.DictWriter(f, fieldnames=list(rows[0]))
                w.writeheader()
                w.writerows(rows)
            out = io.StringIO()
            with redirect_stdout(out):
                crossover.main(d, [src])
            self.assertIn("100 req/s", out.getvalue())
            for name in ("fits.csv", "crossover.csv", "compare.csv"):
                self.assertTrue(os.path.exists(os.path.join(d, name)))

    def test_write_skips_empty_tables(self):
        with tempfile.TemporaryDirectory() as d:
            crossover.write(os.path.join(d, "x.csv"), [])
            self.assertFalse(os.path.exists(os.path.join(d, "x.csv")))


if __name__ == "__main__":
    unittest.main()
