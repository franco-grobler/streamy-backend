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
from unittest import mock

import crossover
import export_runs as ex
import calibration
import hot_services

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

    def test_service_budgets_are_a_table_of_their_own(self):
        text = ex.read(ex.PROFILES_JS)
        service = ex.parse_budgets(text, "SERVICE_LATENCY")
        self.assertEqual(service["GET /notifications"], [("p(95)", 300.0)])
        self.assertNotIn("GET /notifications", ex.parse_budgets(text))

    def test_routes_from_the_gateway(self):
        routes = ex.parse_routes(ex.read(ex.ROUTES_GO))
        self.assertEqual(routes["POST /playback/sessions/{id}/heartbeat"], "playback")
        self.assertEqual(routes["GET /feed/home"], "feed")

    def test_service_of_a_name(self):
        routes = {"GET /videos": "video", "GET /videos/{id}/stats": "engagement"}
        self.assertEqual(ex.service_of("GET /videos/{id}/stats", routes), "engagement")
        self.assertEqual(ex.service_of("GET /videos?channelId", routes), "video")
        self.assertEqual(ex.service_of("GET hls manifest", routes), "object store")
        self.assertEqual(ex.service_of("GET /nowhere", routes), "unrouted")
        self.assertEqual(ex.service_shares({"GET /videos": 3, "GET /videos?channelId": 2,
                                            "GET /videos/{id}/stats": 5}, routes),
                         {"video": 5, "engagement": 5})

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

    def test_the_drop_budget(self):
        ok, missed = ex.judge({}, self.budgets, 0.0, ex.DROP_BUDGET)
        self.assertFalse(ok)
        self.assertIn("dropped", missed[0])

    def test_collateral_damage_is_judged_apart_from_the_hot_service(self):
        routes = {"GET /x": "auth", "GET /y": "playback"}
        c = ex.collateral({"GET /x": self.endpoint(60), "GET /y": self.endpoint(15)}, self.budgets,
                          routes, "auth", {"GET /x": 90, "GET /y": 10}, {"GET /x": 9, "GET /y": 1})
        self.assertEqual(c["hot_missed"], ["GET /x p(95) 60>=50"])
        self.assertEqual(c["cold_missed"], ["GET /y p(95) 15>=10"])
        self.assertEqual(c["worst"], (1.5, "GET /y p(95)"))
        self.assertAlmostEqual(c["cold_failed_ratio"], 0.1)

    def test_collateral_columns(self):
        c = ex.collateral({"GET /y": self.endpoint(5)}, self.budgets, {"GET /y": "playback"}, "auth",
                          {"GET /y": 10})
        cols = ex.collateral_columns(c, ex.HOST_BUSY)
        self.assertEqual((cols["Cold misses"], cols["Worst cold / budget"], cols["Cold failed (%)"],
                          cols["Lab saturated"]), (0, "0.50", "0.000", "yes"))
        cols = ex.collateral_columns(None, 50.0)
        self.assertEqual((cols["Cold misses"], cols["Lab saturated"]), ("", ""))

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
            raw_row("data_received", 121, 900, tags=steady),
            raw_row("http_req_connecting", 110, 1.5, "GET /x", tags=steady),
            raw_row("http_req_connecting", 120, 0, "GET /x", tags=steady),
            raw_row("http_req_duration", 125, 1, "", tags=steady),
        ])
        whole, levels = ex.read_raw(path)
        self.assertEqual(whole[("http_req_duration", "GET /x")]["count"], 3)
        lv = levels[40.0]
        self.assertEqual((lv["first"], lv["last"]), (110, 120))
        self.assertEqual((lv["requests"], lv["failed"], lv["dropped"]), (2, 1, 2))
        self.assertEqual(lv["trends"][("http_req_duration", "GET /x")]["max"], 20)
        self.assertEqual((lv["sent"], lv["received"], lv["connections"]), (300, 900, 1))
        self.assertEqual(lv["failed_names"], {"GET /x": 1})

    def test_untagged_drops_count_against_the_steady_window_they_fall_in(self):
        # k6 counts dropped iterations against the scenario, without the
        # level tags a VU sets.
        steady = "level=40&phase=steady"
        path = self.write([
            raw_row("http_reqs", 110, 1, "GET /x", "true", steady),
            raw_row("iterations", 110, 1, tags=steady),
            raw_row("dropped_iterations", 115, 3),
            raw_row("http_reqs", 120, 1, "GET /x", "true", steady),
            raw_row("iterations", 120, 1, tags=steady),
            raw_row("dropped_iterations", 105, 5),
            raw_row("dropped_iterations", 125, 7),
        ])
        _, levels = ex.read_raw(path)
        self.assertEqual((levels[40.0]["iterations"], levels[40.0]["dropped"]), (2, 3))

    def test_no_levels_without_tags(self):
        path = self.write([raw_row("http_req_duration", 1, 3, "GET /x")])
        whole, levels = ex.read_raw(path)
        self.assertEqual(levels, {})
        self.assertEqual(whole[("http_req_duration", "GET /x")]["med"], 3)


class Bill(unittest.TestCase):
    def test_fargate_rounds_up_to_a_size(self):
        self.assertEqual(ex.fargate_size(0.1, 0.125), (0.25, 0.5))
        self.assertEqual(ex.fargate_size(0.5, 0.25), (0.5, 1))
        self.assertEqual(ex.fargate_size(0.5, 1), (0.5, 2))
        self.assertEqual(ex.fargate_size(1, 1), (1, 2))
        # More memory than the smallest vCPU size can have moves up a size.
        self.assertEqual(ex.fargate_size(0.25, 4), (1, 5))
        self.assertEqual(ex.fargate_size(0, 0), (0.25, 0.5))

    def test_fargate_has_a_largest_size(self):
        with self.assertRaises(ValueError):
            ex.fargate_size(32, 1)

    def test_components_from_pod_names(self):
        self.assertEqual(ex.component_of("streamy-monolith-84ddf6c558-2v4x8"), "monolith")
        self.assertEqual(ex.component_of("streamy-key-replacer-74dcc8567f-7ks9k"), "key-replacer")
        self.assertEqual(ex.component_of("streamy-postgresql-0"), "postgresql")
        self.assertEqual(ex.component_of("other"), "other")

    def test_lcus_are_the_largest_dimension(self):
        self.assertEqual(ex.alb_lcus(50, 0.5), 2)
        self.assertEqual(ex.alb_lcus(1, 0.5), 0.5)

    def test_s3_requests_by_price(self):
        cost = ex.s3_request_cost({"PutObject": 1000, "GetObject": 1000, "DeleteObject": 5000}, 1000)
        self.assertAlmostEqual(cost, ex.PRICE_S3_WRITE_1000 + 2 * ex.PRICE_S3_READ_1000)

    def measured(self):
        gib = 1.0
        return {
            # Two steps: the app at one then two pods, the database at one.
            "pods": {"app": [[(0.5, 0.25)], [(0.5, 0.25), (0.5, 0.25)]],
                     "db": [[(1, gib)], [(1, gib)]],
                     "garage": [[(0.1, 0.1)], [(0.1, 0.1)]]},
            "volumes": {"db": [(10, "gp3")], "garage": [(30, "gp3")], "keys": [(1, "nfs-sam")]},
            "received": {"app": 3e9, "db": 1e9, "garage": 5e8},
            "sent": {"garage": 6e8},
            "from_ingress": {"app": 1e9}, "to_ingress": {"garage": 2e8},
            "store_readers": ["app"],
            "stored_bytes": 73e9, "s3_requests": {"PutObject": 2000}, "s3_web_reads": 0,
            "k6_sent": 1e9, "k6_received": 2e9, "k6_connections": 0,
        }

    def test_the_bill(self):
        rows, shared, totals, extra = ex.bill(self.measured(), 3600)
        app, db, store = rows["app"], rows["db"], rows["garage"]
        self.assertEqual((app["pods"], app["vcpu"], app["gb"]), (1.5, 0.75, 1.5))
        self.assertAlmostEqual(app["compute"], 0.75 * ex.PRICE_VCPU_HOUR + 1.5 * ex.PRICE_GIB_HOUR)
        self.assertEqual((db["vcpu"], db["gb"]), (1, 2))
        self.assertAlmostEqual(db["volume"], 10 * ex.PRICE_EBS_GB_MONTH / ex.HOURS_A_MONTH)
        self.assertAlmostEqual(rows["keys"]["volume"], ex.PRICE_EFS_GB_MONTH / ex.HOURS_A_MONTH)
        # Received, less the Gateway's, less what the store sent the app.
        self.assertAlmostEqual(app["internal_gb_h"], 3 - 1 - 0.4)
        self.assertAlmostEqual(app["cross_zone"], 1.6 * (ex.ZONES - 1) / ex.ZONES * 2 * ex.PRICE_CROSS_ZONE_GB)
        self.assertAlmostEqual(db["internal_gb_h"], 1)
        # The store is S3: no pod, no volume, no traffic.
        self.assertEqual((store["compute"], store["volume"], store["cross_zone"]), (0, 0, 0))
        self.assertAlmostEqual(store["s3"], 73 * ex.PRICE_S3_GB_MONTH / ex.HOURS_A_MONTH
                               + 2 * ex.PRICE_S3_WRITE_1000)
        self.assertAlmostEqual(extra["lcus"], 3)
        self.assertAlmostEqual(shared["load balancer"], ex.PRICE_ALB_HOUR + 3 * ex.PRICE_LCU_HOUR)
        self.assertAlmostEqual(shared["internet egress"], 2 * ex.PRICE_EGRESS_GB)
        self.assertAlmostEqual(sum(totals.values()),
                               sum(r["total"] for r in rows.values()) + sum(shared.values()))

    def test_the_bill_without_fargate_sizing(self):
        # The app requests 0.75 cores and 0.375 GiB on average; Fargate bills
        # it 0.75 vCPU and 1.5 GB, its overhead and smallest size.
        rows, _, totals, extra = ex.bill(self.measured(), 3600)
        app = rows["app"]
        self.assertAlmostEqual(app["compute_unsized"], 0.75 * ex.PRICE_VCPU_HOUR + 0.375 * ex.PRICE_GIB_HOUR)
        self.assertLess(app["compute_unsized"], app["compute"])
        self.assertAlmostEqual(app["total_unsized"] - app["compute_unsized"], app["total"] - app["compute"])
        self.assertEqual(rows["garage"]["compute_unsized"], 0, "the store is S3")
        self.assertAlmostEqual(extra["compute_unsized"], sum(r["compute_unsized"] for r in rows.values()))

    def test_prices_list_every_setting(self):
        listed = {r["Setting"] for r in ex.prices()}
        self.assertTrue({k for k in vars(ex) if k.startswith("PRICE_")} <= listed)
        self.assertIn("FARGATE_SIZES", listed)

    def test_the_bill_scales_to_an_hour(self):
        _, _, half, _ = ex.bill(self.measured(), 1800)
        _, _, whole, _ = ex.bill(self.measured(), 3600)
        self.assertAlmostEqual(half["Internet egress"], 2 * whole["Internet egress"])
        self.assertAlmostEqual(half["Compute"], whole["Compute"])


class Data(unittest.TestCase):
    def snap(self, taken, rows, objects, size):
        return {"taken": taken, "architecture": "monolith",
                "tables": {"video.videos": rows, "video.outbox": 3},
                "databases": {"streamy_monolith": 100}, "buckets": {"streamy": {"objects": objects, "bytes": size}},
                "valkey": {"keys": 0, "used_memory": 10}, "nats": None}

    def test_stored_bytes_between_snapshots(self):
        snaps = [self.snap("2026-01-01T00:00:00Z", 1, 1, 100), self.snap("2026-01-01T01:00:00Z", 1, 1, 300)]
        t0 = ex.ts("2026-01-01T00:00:00Z").timestamp()
        self.assertEqual(ex.stored_at(snaps, t0 + 1800), 200)
        self.assertEqual(ex.stored_at(snaps, t0 - 10), 100)
        self.assertEqual(ex.stored_at(snaps, t0 + 9999), 300)
        self.assertEqual(ex.stored_at([], t0), 0)

    def test_rows_before_and_after(self):
        rows = ex.data_rows("r", self.snap("2026-01-01T00:00:00Z", 10, 2, 100),
                            self.snap("2026-01-01T01:00:00Z", 15, 3, 150))
        by = {(r["Kind"], r["Name"], r["Measure"]): r for r in rows}
        videos = by[("table", "video.videos", "rows")]
        self.assertEqual((videos["Start"], videos["End"], videos["Change"], videos["Bookkeeping"]),
                         (10, 15, 5, "no"))
        self.assertEqual(by[("table", "video.outbox", "rows")]["Bookkeeping"], "yes")
        self.assertEqual(by[("bucket", "streamy", "bytes")]["Change"], 50)
        self.assertEqual(by[("nats", "nats", "messages")]["Start"], "")

    def test_no_snapshots_no_rows(self):
        self.assertEqual(ex.data_rows("r", None, None), [])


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

    def test_every_build_fitted_over_the_shared_range(self):
        # The monolith meets its budgets up to 160 but steepens above 80;
        # micro-services meets them only up to 80.
        rows = []
        for x in (40, 80, 120, 160):
            rows.append(level_row("monolith", x, x, 1 + 0.01 * x + (0.05 * (x - 80) if x > 80 else 0)))
            rows.append(level_row("microservices", x, x, 1.5 + 0.005 * x, "yes" if x <= 80 else "no"))
        fits, _, _ = crossover.analyse(rows)
        by = {f["Architecture"]: f for f in fits}
        self.assertAlmostEqual(by["monolith"]["Marginal (USD/h per req/s)"], 0.01)
        self.assertEqual({(f["From (req/s)"], f["To (req/s)"], f["Levels fitted"]) for f in fits},
                         {(40.0, 80.0, 2)})
        self.assertEqual(by["monolith"]["Highest level meeting budgets (req/s)"], 160)
        self.assertEqual(by["microservices"]["Highest level meeting budgets (req/s)"], 80)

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


class Validity(unittest.TestCase):
    def test_a_clean_run_is_valid(self):
        self.assertEqual(ex.validity(0, 0, {40.0: 0.0, 80.0: 0.005}), [])

    def test_every_reason_is_reported(self):
        jwks = ({"keys": [{"kid": "a"}]}, {"keys": [{"kid": "a"}, {"kid": "b"}]})
        reasons = ex.validity(1, 2, {320.0: ex.DROP_BUDGET}, jwks, {"failed": "content seed"},
                              ["video.videos: 1000 rows, now 999"])
        self.assertEqual(len(reasons), 6)
        self.assertIn("level 320 dropped", reasons[2])

    def test_a_hot_service_under_its_share(self):
        self.assertEqual(ex.validity(0, 0, {}, hot=("auth", {200.0: 0.9})), [])
        reasons = ex.validity(0, 0, {}, hot=("auth", {200.0: 0.5}))
        self.assertEqual(reasons, ["level 200: auth took 50.0% of requests, under 85%"])

    def test_key_sets_in_another_order_are_the_same(self):
        jwks = ({"keys": [{"kid": "a"}, {"kid": "b"}]}, {"keys": [{"kid": "b"}, {"kid": "a"}]})
        self.assertEqual(ex.validity(0, 0, {}, jwks), [])

    def test_start_data_differences(self):
        import data
        ref = {"tables": {"video.videos": 1000, "video.outbox": 3}, "buckets": {"streamy": {"objects": 9}}}
        same = {"tables": {"video.videos": 1000, "video.outbox": 7}, "buckets": {"streamy": {"objects": 9}}}
        other = {"tables": {"video.videos": 999}, "buckets": {"streamy": {"objects": 8}}}
        self.assertEqual(data.differences(ref, same), [], "bookkeeping tables are not compared")
        self.assertEqual(len(data.differences(ref, other)), 2)

    def test_start_data_across_builds(self):
        # The monolith's one schema of migrations against a database per
        # service, and affinities before and after a decay job: neither is a
        # difference in the data.
        import data
        monolith = {"tables": {"video.videos": 1000, "monolith.schema_migrations": 1,
                               "recommendation.affinities": 2921}, "buckets": {}}
        services = {"tables": {"video.videos": 1000, "public.schema_migrations": 14,
                               "recommendation.affinities": 2652}, "buckets": {}}
        self.assertEqual(data.differences(monolith, services), [])

    def test_rollup_windows_follow_the_clock(self):
        # A seed that crosses an hour touches one rollup window more.
        import data
        ref = {"tables": {"analytics.rollup_windows": 2}, "buckets": {}}
        later = {"tables": {"analytics.rollup_windows": 3}, "buckets": {}}
        self.assertEqual(data.differences(ref, later), [])

    def test_scheduled_projections_follow_their_jobs(self):
        # cal-1: trending rebuilt in the reference, not yet at a run's start,
        # and the analytics rollup the other way round; the sources agree.
        import data
        ref = {"tables": {"recommendation.trending": 200, "analytics.channel_daily": 0,
                          "analytics.video_daily": 0, "recommendation.views": 50}, "buckets": {}}
        now = {"tables": {"recommendation.trending": 0, "analytics.channel_daily": 198,
                          "analytics.video_daily": 948, "recommendation.views": 50}, "buckets": {}}
        self.assertEqual(data.differences(ref, now), [])
        now["tables"]["recommendation.views"] = 49
        self.assertEqual(data.differences(ref, now), ["recommendation.views: 50 rows, now 49"])


class HpaAtMax(unittest.TestCase):
    def test_saved_rows_stand_in_for_prometheus(self):
        with tempfile.TemporaryDirectory() as d:
            path = f"{d}/hpa.csv"
            with open(path, "w", newline="") as f:
                w = csv.writer(f)
                w.writerow(["Run", "HPA", "Steady from", "Steady to", "Fraction at max",
                            "Max replicas", "Peak replicas"])
                w.writerow(["r-1", "streamy-feed", "2026-11-26T02:30:00Z", "2026-11-26T02:50:00Z",
                            "0.25", "45", "45"])
            saved = ex.read_hpa_max(path)
        first = ex.ts("2026-11-26T02:30:20Z").timestamp()
        with mock.patch.object(ex, "hpa_at_max", side_effect=AssertionError("queried Prometheus")):
            self.assertEqual(ex.level_hpas(saved, "r-1", first, "", 1200), {"feed": (0.25, 45.0, 45.0)})
        with mock.patch.object(ex, "hpa_at_max", return_value={"feed": (0.0, 45.0, 10.0)}) as q:
            self.assertEqual(ex.level_hpas(saved, "r-2", first, "end", 1200), {"feed": (0.0, 45.0, 10.0)})
            self.assertEqual(ex.level_hpas(saved, "r-1", first + 3600, "end", 1200)["feed"][2], 10.0,
                             "another level of the run")
            self.assertEqual(q.call_count, 2)

    def test_no_file_no_rows(self):
        self.assertEqual(ex.read_hpa_max(""), {})

    def test_from_prometheus(self):
        def prom(path, params):
            q = params["query"]
            value = "0.5" if q.startswith("avg_over_time") else "9"
            return [{"metric": {"horizontalpodautoscaler": "streamy-monolith"}, "value": [0, value]}]
        with mock.patch.object(ex, "prom_cluster", prom):
            self.assertEqual(ex.hpa_at_max("end", 600), {"monolith": (0.5, 9.0, 9.0)})


class ReplacePods(unittest.TestCase):
    def test_the_hpa_scaling_down_meanwhile(self):
        # The HPA took a pod away between listing and deleting, and the
        # replicas it wants fell from 3 to 2 while the new pods came up.
        import data
        listings = iter([[("a", True), ("b", True), ("c", True)],
                         [("d", True)],
                         [("d", True), ("e", True)]])
        replicas = iter(["3", "2"])
        calls = []

        def kubectl(*args, stdin=None):
            calls.append(args)
            return next(replicas) if args[:2] == ("get", "deploy") else ""

        with mock.patch.object(data, "kubectl", kubectl), \
                mock.patch.object(data, "pods", lambda d: next(listings)), \
                mock.patch.object(data.time, "sleep", lambda s: None):
            data.replace_pods(["users"])
        self.assertIn(("delete", "pod", "--wait=false", "--ignore-not-found", "a", "b", "c"), calls)


class TranscodeDrain(unittest.TestCase):
    # [queued, finished, state]; the run is 100 to 200.
    jobs = [
        [50, 60, "completed"],      # before the run: not counted
        [110, 150, "completed"],    # finished within the run
        [190, 260, "completed"],    # finished 60 s after the end
        [195, 230, "failed"],       # failed after the end
        [199, None, "queued"],      # never finished
    ]

    def test_drain_after_the_run(self):
        d = ex.transcode_drain(self.jobs, 100, 200)
        self.assertEqual(d, {"jobs": 4, "unfinished_at_end": 3, "never_finished": 1, "drain_s": 60})

    def test_no_drain_when_everything_finished_in_time(self):
        d = ex.transcode_drain([[110, 150, "completed"]], 100, 200)
        self.assertEqual((d["unfinished_at_end"], d["drain_s"]), (0, 0.0))

    def test_turnaround_of_completed_jobs_queued_in_the_window(self):
        self.assertEqual(sorted(ex.turnaround(self.jobs, 100, 200)), [40, 70])

    def test_drain_shared_by_the_jobs_each_level_left(self):
        # Steady windows end at 140 (level 40) and 180 (level 80); the run
        # ends at 200.
        jobs = [
            [50, None, "queued"],       # before the run: no level's
            [120, 150, "completed"],    # finished within the run
            [130, 210, "completed"],    # level 40's
            [150, 220, "completed"],    # in the ramp to level 80: level 80's
            [190, None, "queued"],      # after every window: the last level's
            [195, 230, "failed"],       # likewise
        ]
        self.assertEqual(ex.drain_shares(jobs, 100, 200, {40: 140, 80: 180}), {40: 1, 80: 3})

    def test_no_levels_no_shares(self):
        self.assertEqual(ex.drain_shares(self.jobs, 100, 200, {}), {})


class Pooling(unittest.TestCase):
    budgets = {"GET /x": [("p(95)", 100.0)]}

    def run_level(self, durations, cost, failed=0, dropped=0):
        lv = {"requests": len(durations), "failed": failed, "iterations": len(durations),
              "dropped": dropped, "names": {"GET /x": len(durations)},
              "samples": {("http_req_duration", "GET /x"): durations},
              "trends": {("http_req_duration", "GET /x"): ex.trend(durations)}}
        return {"lv": lv, "cost": cost, "cost_unsized": cost * 0.8, "cpu_used": 1.0, "cpu_requested": 2.0, "pods": 7.0,
                "achieved": 40.0}

    def test_budgets_are_judged_on_pooled_requests(self):
        # One run alone misses p95 < 100 ms; pooled with four clean runs, the
        # level meets it.
        clean = [self.run_level([10.0] * 50, 1.0) for _ in range(4)]
        slow = self.run_level([10.0] * 40 + [500.0] * 10, 1.2)
        self.assertFalse(ex.pool([slow], self.budgets)["ok"])
        p = ex.pool(clean + [slow], self.budgets)
        self.assertTrue(p["ok"])
        self.assertEqual(p["requests"], 250)
        self.assertEqual(p["cost"], (1.0, 1.0, 1.0))
        self.assertEqual(len(p["per_run"]["GET /x"]), 5)

    def test_pooled_drops_miss_the_budget(self):
        p = ex.pool([self.run_level([10.0] * 199, 1.0, dropped=1)], self.budgets)
        self.assertTrue(p["ok"], "1 of 200 scheduled is under 1%")
        p = ex.pool([self.run_level([10.0] * 198, 1.0, dropped=2)], self.budgets)
        self.assertFalse(p["ok"])

    def test_services_pooled(self):
        runs = [self.run_level([10.0] * 50, 1.0), self.run_level([30.0] * 50, 1.0)]
        p = ex.pool(runs, self.budgets, {"GET /x": "auth"})
        self.assertEqual(p["services"]["auth"]["requests"], 100)
        self.assertEqual(p["services"]["auth"]["share"], 1.0)
        self.assertEqual(p["services"]["auth"]["latency"]["count"], 100)
        self.assertEqual(p["pods"], (7.0, 7.0, 7.0))
        self.assertEqual(ex.pool(runs, self.budgets)["services"], {})

    def test_failures_pooled_by_name(self):
        runs = [self.run_level([10.0] * 50, 1.0, failed=2), self.run_level([10.0] * 50, 1.0)]
        runs[0]["lv"]["failed_names"] = {"GET /x": 2}
        p = ex.pool(runs, self.budgets)
        self.assertEqual((p["names"], p["failed_names"]), ({"GET /x": 100}, {"GET /x": 2}))

    def test_spread(self):
        self.assertEqual(ex.spread([1, 2, 3, 4, 5]), (2, 3, 4))


class Series(unittest.TestCase):
    @staticmethod
    def rows(arch, run, fixed, marginal, noise=0.0):
        return [{"Run": run, "Architecture": arch, "Level (req/s)": str(lv),
                 crossover.RATE: str(lv), crossover.COST: str(fixed + marginal * lv + noise)}
                for lv in (40, 80, 120, 160)]

    @staticmethod
    def pooled(arch, runs, met=(40, 80, 120, 160)):
        return [{"Architecture": arch, "Level (req/s)": str(lv), "Run IDs": " ".join(runs),
                 "Budgets met": "yes" if lv in met else "no",
                 "Cost (USD/h) median": "1"} for lv in (40, 80, 120, 160)]

    def series(self, noise):
        rows, pooled = [], []
        for arch, fixed, marginal in (("monolith", 0.25, 0.0036), ("microservices", 0.45, 0.0030)):
            runs = [f"{arch}-{i}" for i in range(5)]
            for i, run in enumerate(runs):
                rows += self.rows(arch, run, fixed, marginal, noise * (i - 2))
            pooled += self.pooled(arch, runs)
        return rows, pooled

    def test_crossover_with_an_interval(self):
        rows, pooled = self.series(noise=0.01)
        with redirect_stderr(io.StringIO()):
            fits, crossovers, compare = crossover.analyse_series(rows, pooled, draws=500)
        self.assertEqual({f["Runs"] for f in fits}, {5})
        c = crossovers[0]
        # (0.45 - 0.25) / (0.0036 - 0.0030)
        self.assertAlmostEqual(c["Crossover (req/s)"], 333.33, places=1)
        self.assertLessEqual(c["95% interval from (req/s)"], c["Bootstrap median (req/s)"])
        self.assertLessEqual(c["Bootstrap median (req/s)"], c["95% interval to (req/s)"])
        self.assertEqual(len(compare), 4)

    def test_without_noise_the_interval_is_a_point(self):
        rows, pooled = self.series(noise=0.0)
        _, crossovers, _ = crossover.analyse_series(rows, pooled, draws=200)
        c = crossovers[0]
        self.assertAlmostEqual(c["95% interval from (req/s)"], c["95% interval to (req/s)"])

    def test_invalid_runs_and_missed_levels_are_left_out(self):
        rows = self.rows("monolith", "good", 0.25, 0.0036) + self.rows("monolith", "bad", 9, 9)
        pooled = self.pooled("monolith", ["good"], met=(40, 80))
        points = crossover.series_points(rows, pooled)
        self.assertEqual(set(points["monolith"]), {"good"})
        self.assertEqual(set(points["monolith"]["good"]), {40.0, 80.0})

    def test_series_fitted_over_the_shared_range(self):
        rows, pooled = self.series(noise=0.0)
        pooled = [dict(p, **{"Budgets met": "no"})
                  if p["Architecture"] == "microservices" and float(p["Level (req/s)"]) > 80 else p
                  for p in pooled]
        points = crossover.series_points(rows, pooled)
        self.assertEqual({lv for runs in points.values() for levels in runs.values() for lv in levels},
                         {40.0, 80.0})
        fits, _, _ = crossover.analyse_series(rows, pooled, draws=50)
        by = {f["Architecture"]: f for f in fits}
        self.assertEqual({f["To (req/s)"] for f in fits}, {80.0})
        self.assertEqual(by["monolith"]["Highest level meeting budgets (req/s)"], 160)

    def test_arguments(self):
        paths, opts = crossover.parse_args(["out", "a.csv", "--pooled", "p.csv", "--draws", "50"])
        self.assertEqual(paths, ["out", "a.csv"])
        self.assertEqual((opts["pooled"], opts["draws"], opts["seed"]), ("p.csv", 50, 1))



class Calibration(unittest.TestCase):
    @staticmethod
    def level(arch, rps, met="yes", partial="", busy="50"):
        run = f"cal-auth-{arch}-1"
        return {"Run": run, "Architecture": arch, "Level (req/s)": rps, "Partial": partial,
                "Achieved (req/s)": rps, "Failed (%)": "0", "Dropped (%)": "0",
                "Hot share (%)": "90", "Hot p95 (ms)": "100", "Hot p99 (ms)": "200",
                "Budgets met": met, "Budgets missed": "", "Pods": "7",
                "CPU used (cores)": "1", "CPU requested (cores)": "4", "Cost (USD/h)": "0.5",
                "Busiest host": "mike", "Busiest host CPU max (%)": busy, "Worker steal max (%)": "5"}

    @staticmethod
    def comp(arch, rps, comp, pods):
        return {"Run": f"cal-auth-{arch}-1", "Level (req/s)": rps, "Component": comp,
                "Pods": pods, "CPU used (cores)": "0.4", "CPU requested (cores)": "0.5"}

    def test_the_hot_component_is_the_service_or_the_monolith(self):
        rows = calibration.rows_for("auth", [self.level("monolith", "200"), self.level("microservices", "200")],
                                    [self.comp("monolith", "200", "monolith", "3.0"),
                                     self.comp("microservices", "200", "auth", "1.0"),
                                     self.comp("microservices", "200", "gateway", "2.0")])
        by_arch = {r["Architecture"]: r for r in rows}
        self.assertEqual(by_arch["monolith"]["Hot pods"], "3.0")
        self.assertEqual(by_arch["microservices"]["Hot component"], "auth")
        self.assertEqual(by_arch["microservices"]["Gateway pods"], "2.0")
        self.assertEqual(by_arch["monolith"]["Cold misses"], "", "an export from before collateral")

    def test_collateral_carried_over(self):
        lv = dict(self.level("microservices", "200"), **{"Cold misses": "1",
                                                         "Worst cold route": "GET /y p(95)"})
        [r] = calibration.rows_for("auth", [lv], [])
        self.assertEqual((r["Cold misses"], r["Worst cold route"]), ("1", "GET /y p(95)"))

    def test_scale_out_budgets_and_the_lab(self):
        levels = [self.level("monolith", "200"), self.level("monolith", "300"),
                  self.level("monolith", "400", busy="95"),
                  self.level("monolith", "500", met="no", partial="yes", busy="99")]
        comps = [self.comp("monolith", "200", "monolith", "3.0"), self.comp("monolith", "300", "monolith", "3.0"),
                 self.comp("monolith", "400", "monolith", "4.5"), self.comp("monolith", "500", "monolith", "6.0")]
        [v] = calibration.verdicts(calibration.rows_for("auth", levels, comps))
        self.assertEqual(v["Scaled out at (req/s)"], "400")
        self.assertEqual(v["Highest level within budgets (req/s)"], "400")
        self.assertEqual(v["Top level reached (req/s)"], "500")
        self.assertEqual(v["Lab saturated at (req/s)"], "400")

    def test_the_hot_component_at_its_ceiling(self):
        comp = dict(self.comp("monolith", "200", "monolith", "9.0"),
                    **{"Max replicas": "9", "Peak replicas": "9", "Time at max replicas (%)": "40.0"})
        [r] = calibration.rows_for("auth", [self.level("monolith", "200")], [comp])
        self.assertEqual((r["Hot peak / max replicas"], r["Hot time at max replicas (%)"]), ("9/9", "40.0"))
        [r] = calibration.rows_for("auth", [self.level("monolith", "200")],
                                   [self.comp("monolith", "200", "monolith", "3.0")])
        self.assertEqual(r["Hot peak / max replicas"], "", "an export from before the column")

    def test_a_partial_level_is_not_within_budgets(self):
        rows = calibration.rows_for("auth", [self.level("monolith", "200"),
                                             self.level("monolith", "300", partial="yes")], [])
        [v] = calibration.verdicts(rows)
        self.assertEqual(v["Highest level within budgets (req/s)"], "200")

    def test_a_campaign_directory(self):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(f"{d}/auth")
            ex.write(f"{d}/auth/levels.csv", [self.level("monolith", "200")])
            ex.write(f"{d}/auth/components.csv", [self.comp("monolith", "200", "monolith", "3.0")])
            with redirect_stdout(io.StringIO()):
                calibration.main(d)
            self.assertTrue(os.path.exists(f"{d}/calibration.csv"))
            self.assertTrue(os.path.exists(f"{d}/calibration_summary.csv"))


if __name__ == "__main__":
    unittest.main()


class HotServices(unittest.TestCase):
    @staticmethod
    def row(arch, cost):
        return {"Architecture": arch, "Level (req/s)": "200", "Runs": "3",
                "Cost (USD/h) median": cost, "Cost (USD/h) Q1": cost, "Cost (USD/h) Q3": cost,
                "CPU requested (cores) median": "4", "CPU used (cores) median": "1",
                "Pods median": "7", "Hot share (%)": "90.1", "Hot p95 (ms)": "9",
                "Hot p99 (ms)": "20", "Failed (%)": "0", "Dropped (%)": "0",
                "Budgets met": "yes", "Budgets missed": ""}

    def test_each_service_against_the_monolith(self):
        rows = hot_services.summarise({"auth": [self.row("microservices", "0.6"),
                                                self.row("monolith", "0.5")]})
        self.assertEqual([r["Architecture"] for r in rows], ["monolith", "microservices"])
        self.assertEqual(rows[1]["Micro-services cost / monolith"], "1.200")

    def test_the_ratio_without_fargate_sizing(self):
        unsized = "Cost without Fargate sizing (USD/h) median"
        rows = hot_services.summarise({"feed": [dict(self.row("monolith", "1.0"), **{unsized: "0.8"}),
                                                dict(self.row("microservices", "1.5"), **{unsized: "0.96"})]})
        self.assertEqual((rows[1]["Micro-services cost / monolith"],
                          rows[1]["Micro-services cost / monolith without Fargate sizing"]), ("1.500", "1.200"))
        rows = hot_services.summarise({"feed": [self.row("monolith", "1.0"), self.row("microservices", "1.5")]})
        self.assertEqual(rows[1]["Micro-services cost / monolith without Fargate sizing"], "",
                         "an export from before the column")

    def test_collateral_carried_over(self):
        row = dict(self.row("microservices", "0.6"), **{"Cold misses": "2", "Lab saturated": "yes"})
        [r] = hot_services.summarise({"auth": [row]})
        self.assertEqual((r["Cold misses"], r["Lab saturated"], r["Worst cold route"]), ("2", "yes", ""))

    def test_each_level_against_its_own(self):
        rows = hot_services.summarise({"feed": [
            self.row("monolith", "0.5"), self.row("microservices", "0.6"),
            dict(self.row("monolith", "0.4"), **{"Level (req/s)": "100"}),
            dict(self.row("microservices", "0.6"), **{"Level (req/s)": "100"})]})
        self.assertEqual([(r["Level (req/s)"], r["Architecture"]) for r in rows],
                         [("100", "monolith"), ("100", "microservices"),
                          ("200", "monolith"), ("200", "microservices")])
        self.assertEqual([rows[1]["Micro-services cost / monolith"], rows[3]["Micro-services cost / monolith"]],
                         ["1.500", "1.200"])

    def test_a_campaign_directory(self):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(f"{d}/auth")
            ex.write(f"{d}/auth/pooled_levels.csv", [self.row("monolith", "0.5")])
            with redirect_stdout(io.StringIO()):
                hot_services.main(d)
            with open(f"{d}/services.csv") as f:
                self.assertEqual(next(csv.DictReader(f))["Service"], "auth")
