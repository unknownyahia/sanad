#!/usr/bin/env python3
"""Checks the numbers of M5 with small examples whose answers are known, and the limits with the protocol.

    lab/venv/bin/python -B tests/m5/test_figures.py          # `make check` runs it
"""
import csv
import json
import math
import pathlib
import re
import sys
import tempfile
import unittest

sys.path[:0] = [str(pathlib.Path(__file__).resolve().parent)]

import figures                                                      # noqa: E402
import resources                                                    # noqa: E402
import results                                                      # noqa: E402

PROTOCOL = (pathlib.Path(__file__).resolve().parents[2] / "docs" / "measurement-protocol.md").read_text()


def cells(begin):
    """The cells of the only line of the protocol that begins like this."""
    [line] = [line for line in PROTOCOL.splitlines() if line.startswith(f"| {begin}")]
    return [cell.strip() for cell in line.strip("|").split("|")]


def first_number(text):
    return float(re.search(r"[\d,]+(?:\.\d+)?", text)[0].replace(",", ""))


class Limits(unittest.TestCase):
    """What a script accepts is what the protocol says."""

    def test_updates(self):
        for cohort, begin, p95 in (("warm-platform", "Warm update through the platform", 120), ("cold-platform", "Cold update through the platform", 240)):
            _, attempts, limit = cells(begin)
            found = figures.LIMITS[cohort]
            self.assertEqual((found["attempts"], found["correct"], found["p95"]), (first_number(attempts), first_number(attempts), p95))
            self.assertIn(f"p95 at most {p95} s", limit)
            self.assertIn("ll correct", limit)
        for cohort in ("warm-native", "cold-native"):
            self.assertEqual(figures.LIMITS[cohort], {"attempts": first_number(cells("Warm and cold update with plain Kubernetes")[1])})
        self.assertEqual(figures.LIMITS["create-platform"], {"attempts": first_number(cells("Create through the platform")[1])})

    def test_answers(self):
        _, load, limit = cells("Status read | 20")
        rate, minutes = (float(n) for n in re.findall(r"\d+", load)[:2])
        self.assertEqual(figures.LIMITS["status-read"], {"attempts": rate * minutes * 60, "p95": first_number(limit.split("at most")[1]) / 1000})
        _, load, limit = cells("Durable acceptance | 5")
        clients, rounds = (float(n) for n in re.findall(r"\d+", load)[:2])
        self.assertEqual(figures.LIMITS["acceptance"], {"attempts": clients * rounds, "p95": first_number(limit.split("at most")[1]) / 1000})
        cases, times, _ = cells("Races and repeated calls")
        self.assertTrue(cases.endswith("and a request sent twice") and times.endswith("each"), (cases, times))
        self.assertEqual(figures.LIMITS["twice"], {"attempts": first_number(times), "correct": first_number(times)})
        updates = sum(figures.LIMITS[c]["attempts"] for c in ("warm-platform", "cold-platform"))
        self.assertEqual(figures.LIMITS["reconcile"], {"attempts": updates, "p95": first_number(cells("Reconcile")[2].split("at most")[1])})

    def test_recoveries(self):
        self.assertIn("Each case runs five times, and the loss of a worker three times", PROTOCOL)
        for case, begin, times in (("leader", "The leading controller is killed", 5), ("pod", "A Pod of the test service is deleted", 5), ("worker", "A worker stops", 3), ("load", "Load for five replicas", 5)):
            self.assertEqual(figures.LIMITS[case], {"attempts": times, "each": first_number(cells(begin)[-1])})

    def test_night(self):
        for cohort, begin in (("night-status", "Status read | Every second"), ("night-service", "Test service | Every second"), ("night-acceptance", "Durable acceptance | Every minute")):
            share, count = re.search(r"([\d.]+)% of ([\d,]+)", cells(begin)[-1]).groups()
            self.assertEqual(figures.LIMITS[cohort], {"attempts": int(count.replace(",", "")), "good": round(float(share) / 100, 6)})
            bad = re.search(r"at most (\d+) are bad", cells(begin)[-1])
            allowed = int(bad[1]) if bad else 0
            count = figures.LIMITS[cohort]["attempts"]
            for failed, kept in ((allowed, True), (allowed + 1, False)):
                found = {"cohort": cohort, "attempts": count, "correct": count - failed, "failed": failed}
                self.assertEqual(figures.judged(found)["kept"], kept, (cohort, failed))

    def test_what_happens_once(self):
        """The restore and the upgrade, whose limits stand in the text of section 7."""
        restore, upgrade = " ".join(cells("Loss of the platform")), " ".join(cells("Upgrade from the version before"))
        limits = {what: limit / 60 for what, (_, _, limit) in figures.SPANS.items()}
        self.assertEqual(limits, {"restore: work that could be lost": float(re.search(r"at most (\d+) minutes lie between the recovery point and the failure", restore)[1]),
                                  "restore: until a new change is Ready": float(re.search(r"Restored within (\d+) minutes", restore)[1]),
                                  "upgrade: no new requests": float(re.search(r"Writes are paused for at most (\d+) minutes", upgrade)[1])})

    def test_seed(self):
        self.assertIn(f"Seed {figures.SEED}", PROTOCOL)


class Numbers(unittest.TestCase):
    def test_spans(self):
        """The monotonic clock counts where both marks have it. A report has only the time of day."""
        line = lambda mark, clock, seconds="": {"mark": mark, "time": f"2026-12-24T{clock}+00:00", "seconds": seconds}
        lines = [line("the recovery point", "09:58:30"), line("the loss", "10:00:00", "100"), line("the restore begins", "10:05:00", "400"), line("the new change is Ready", "09:00:00", "2200")]
        lost, back = figures.spans(lines)
        self.assertEqual((lost["seconds"], lost["kept"], back["seconds"], back["kept"]), (90, True, 1800, True))
        lines[-1]["seconds"], lines[0]["time"] = "4001", "2026-12-24T09:44:59+00:00"
        self.assertEqual([s["kept"] for s in figures.spans(lines)], [False, False])
        self.assertEqual(figures.spans(lines[:1]), [])

    def test_nearest_rank(self):
        """The protocol's own example: the p95 of 100 values is the 95th smallest."""
        self.assertEqual(figures.nearest_rank(list(range(100, 0, -1)), 0.95), 95)
        self.assertEqual(figures.nearest_rank(list(range(1, 31)), 0.95), 29)
        self.assertEqual(figures.nearest_rank([7], 0.95), 7)
        self.assertEqual(figures.nearest_rank([1, 2, 3, 4], 0.5), 2)

    def test_a_failed_attempt_is_slower_than_every_other(self):
        found = figures.summary("warm-platform", [10.0] * 28 + [None, None])
        self.assertEqual((found["attempts"], found["correct"], found["failed"], found["p95"], found["max"]), (30, 28, 2, math.inf, math.inf))
        self.assertEqual(found["mean_of_correct"], 10)
        self.assertFalse(figures.judged(found)["kept"])
        one = figures.summary("warm-platform", [10.0] * 29 + [None])
        self.assertEqual(one["p95"], 10)                            # the p95 alone would hide it
        self.assertEqual(figures.judged(one)["broken"], ["1 are not correct"])

    def test_limits_hold_and_break(self):
        self.assertTrue(figures.judged(figures.summary("warm-platform", [120.0] * 30))["kept"])
        self.assertFalse(figures.judged(figures.summary("warm-platform", [120.0] * 28 + [120.1] * 2))["kept"])
        self.assertFalse(figures.judged(figures.summary("warm-platform", [1.0] * 29))["kept"])
        self.assertTrue(figures.judged(figures.summary("warm-platform", [1.0] * 3), trial=True)["kept"])
        self.assertTrue(figures.judged(figures.summary("leader", [1, 2, 3, 4, 60]))["kept"])
        self.assertFalse(figures.judged(figures.summary("leader", [1, 2, 3, 4, 60.5]))["kept"])

    def test_interval(self):
        low, high = figures.interval([float(n) for n in range(1, 31)])
        self.assertTrue(20 < low <= 29 <= high <= 30, (low, high))
        self.assertEqual(figures.interval([5.0] * 30), (5.0, 5.0))
        self.assertEqual(figures.interval([1.0, 2.0, 9.0]), figures.interval([1.0, 2.0, 9.0]))

    def test_the_reconcile_time_comes_from_the_platforms_updates(self):
        lines = [{"cohort": "warm-platform", "seconds": "30", "correct": "yes", "reconcile": "2"}, {"cohort": "cold-platform", "seconds": "50", "correct": "yes", "reconcile": "4"},
                 {"cohort": "warm-native", "seconds": "9", "correct": "yes", "reconcile": ""}, {"cohort": "cold-platform", "seconds": "", "correct": "no", "reconcile": ""}]
        found = {s["cohort"]: s for s in figures.updates(lines)}
        self.assertEqual((found["reconcile"]["attempts"], found["reconcile"]["median"], found["reconcile"]["max"]), (3, 4, math.inf))
        self.assertEqual((found["warm-native"]["attempts"], found["warm-native"]["p95"]), (1, 9))

    def test_a_missing_probe_is_bad(self):
        lines = [{"cohort": "night-status", "seconds": "0.1", "correct": "yes"}] * 8 + [{"cohort": "night-status", "seconds": "1.4", "correct": "no"}]
        [found] = figures.night(lines, {"night-status": 10})
        self.assertEqual((found["attempts"], found["correct"], found["failed"], found["missing"], found["share"]), (10, 8, 2, 1, 0.8))

    def test_refusals_because_of_the_rate_are_listed_by_themselves(self):
        line = lambda status, seconds, correct, counted="yes": {"cohort": "status-read", "status": status, "seconds": seconds, "correct": correct, "counted": counted}
        [found] = figures.answers([line("200", "0.1", "yes"), line("429", "0.1", "no"), line("0", "5.0", "no"), line("200", "9", "yes", counted="no")])
        self.assertEqual((found["attempts"], found["correct"], found["failed"], found["rate_limited"]), (2, 1, 1, 1))

    def test_what_a_user_notices(self):
        answers = [(0, 0.1, True), (1, 1.1, True), (2, 4.0, False), (3, 5.0, False), (4, 5.5, True), (5, 5.1, True)]
        found = figures.gaps(answers)
        self.assertEqual((found["requests"], found["failed"], found["slow"], found["longest_without"]), (6, 2, 1, 4.0))
        self.assertEqual(figures.gaps([(0, 0.1, True), (1, 3.0, False), (9, 9.2, False)])["longest_without"], 8.9)
        self.assertEqual(figures.gaps([])["requests"], 0)

    def test_five_good_probes_in_a_row(self):
        good = lambda *found: [(n, bool(g)) for n, g in enumerate(found)]
        self.assertEqual(figures.first_of_five(good(1, 1, 0, 1, 1, 1, 1, 1)), 3)
        self.assertEqual(figures.first_of_five(good(1, 1, 1, 1, 1)), 0)
        self.assertIsNone(figures.first_of_five(good(1, 1, 1, 1, 0, 1, 1, 1, 1)))


class Resources(unittest.TestCase):
    def test_a_node_without_the_pods_that_are_counted_elsewhere(self):
        mb, line = resources.MB, lambda at, name, cpu, memory: {"at": at, "name": name, "cpu": cpu, "memory": memory}
        found = resources.summary([line(0, "node/sanad-worker", 10, 500 * mb), line(10, "node/sanad-worker", 20, 500 * mb), line(0, "pod/argocd/x", 1, 100 * mb), line(10, "pod/argocd/x", 3, 100 * mb),
                                   line(0, "pod/kube-system/y", 1, 50 * mb), line(10, "pod/kube-system/y", 2, 50 * mb), line(0, "process/api/7", 0, 10 * mb), line(10, "process/api/7", 1, 30 * mb),
                                   line(0, "process/portal/8", 0, 10 * mb), line(10, "process/portal/8", 1, 10 * mb), line(0, "computer", 0, 3000 * mb), line(10, "computer", 40, 2900 * mb)])
        self.assertEqual(found["Argo CD"], {"cores": 0.2, "cores_highest": 0.2, "memory_mb": 100, "memory_mb_highest": 100})
        self.assertEqual((found["rest of Kubernetes"]["cores"], found["rest of Kubernetes"]["memory_mb"]), (0.8, 400))
        self.assertEqual((found["platform's six processes"]["cores"], found["platform's six processes"]["memory_mb_highest"]), (0.2, 40))
        self.assertEqual((found["whole computer"]["cores"], found["whole computer"]["least_free_mb"]), (4, 2900))

    def test_every_name_belongs_to_one_part(self):
        """The names are those of the lab: a namespace for each tenant, and one for the updates with plain Kubernetes."""
        for name, part in (("pod/team-alpha/web-5d", "apps"), ("pod/native/bench-1", "apps"), ("pod/platform-system/application-controller-1", "application controller"), ("pod/argocd/argocd-repo-server-1", "Argo CD"),
                           ("process/portal/7", "platform's six processes"), ("sanad-monitoring-grafana-1", "Prometheus and Grafana"), ("sanad-monitoring-alertmanager-1", "other monitoring"), ("sanad-forge", "forge")):
            line = lambda at: {"at": at, "name": name, "cpu": at, "memory": 1}
            self.assertEqual(list(resources.summary([line(0), line(1)]))[0], part, name)

    def test_a_process_that_started_again_costs_nothing_negative(self):
        line = lambda at, cpu: {"at": at, "name": "sanad-forge", "cpu": cpu, "memory": 1}
        self.assertEqual(resources.summary([line(0, 100), line(10, 101), line(20, 1)])["forge"]["cores"], 0.05)


class Page(unittest.TestCase):
    """docs/results.md shows what the raw files say, and only of runs that count."""

    def setUp(self):
        self.root = tempfile.TemporaryDirectory()
        self.addCleanup(self.root.cleanup)

    def run_of(self, name, first, count=30, **about):
        """A run with updates that take first, first + 1, ... seconds."""
        folder = pathlib.Path(self.root.name) / "5.5" / name
        folder.mkdir(parents=True)
        (folder / "run.json").write_text(json.dumps({"check": "5.5", "purpose": "campaign", "result": "passed", "started_at": "2026-12-24T05:00:00Z", **about}))
        with open(folder / "updates.csv", "w", newline="") as file:
            table = csv.DictWriter(file, ("cohort", "argo", "spec", "applied", "pods", "ready", "reconcile", "seconds", "correct"))
            table.writeheader()
            for n in range(count):
                table.writerow({"cohort": "warm-platform", "argo": 4, "spec": 5, "applied": 6, "pods": first + n - 1, "ready": first + n, "reconcile": 1, "seconds": first + n, "correct": "yes"})
                table.writerow({"cohort": "warm-native", "pods": first + n - 9, "seconds": first + n - 8, "correct": "yes"})
        return folder

    def row(self, text, begin):
        [line] = [line for line in text.splitlines() if line.startswith(f"| {begin}")]
        return [cell.strip() for cell in line.strip("|").split("|")]

    def test_a_make_check_is_no_measurement(self):
        folder = self.run_of("1", 10)
        checks = folder.parents[1] / "M5-checkpoint" / "2"
        checks.mkdir(parents=True)
        (checks / "run.json").write_text(json.dumps({"check": "M5-checkpoint", "purpose": "campaign", "result": "passed", "started_at": "2026-12-24T18:00:00Z"}))
        self.assertEqual(results.page([folder, checks], link="x"), results.page([folder], link="x"))

    def test_a_program_is_no_part_of_itself(self):
        folder = self.run_of("1", 10).parents[1] / "5.1" / "2"
        (folder / "parts").mkdir(parents=True)
        (folder / "run.json").write_text(json.dumps({"check": "5.1", "purpose": "campaign", "result": "passed", "started_at": "2026-12-24T06:00:00Z"}))
        (folder / "findings.json").write_text("{}")
        for name in ("portal", "sanad", "image-of-portal"):
            (folder / "parts" / f"{name}.spdx.json").write_text(json.dumps({"packages": [{"name": name, "versionInfo": "0a54955"}, {"name": "stdlib", "versionInfo": "go1"}, {"name": f"only-in-{name}"}]}))
        self.assertIn("the parts of 2 programs and of the controller's image, 4 in all,", results.page([folder])[0])

    def test_only_the_portal_may_have_changed_since_the_runs(self):
        self.assertEqual(results.beside_the_portal(["internal/portal/chain.go", "internal/portal/static/style.css", "internal/api/api_test.go", "cmd/fixture-service/main.go"]), [])
        self.assertEqual(results.beside_the_portal(["internal/portal/chain.go", "internal/api/api.go", "go.mod"]), ["go.mod", "internal/api/api.go"])
        self.assertIn("used the old look of the portal", results.page([self.run_of("1", 10)])[0])

    def test_the_numbers_come_from_the_newest_run_that_has_passed(self):
        folders = [self.run_of("1", 10), self.run_of("2", 20), self.run_of("3", 30, result="failed"), self.run_of("4", 40, purpose="trial")]
        text, chart = results.page(folders, link="x")
        self.assertEqual(self.row(text, results.COHORTS["warm-platform"])[1:5], ["30", "30", "34.0 s", "48.0 s"])
        self.assertIn("the platform takes 8.0 s longer", text)
        self.assertIn("Argo CD needs 4.0 s", text)
        self.assertEqual([self.row(text, f"[{n}]")[2] for n in "123"], ["passed", "passed", "failed"])
        self.assertNotIn("[4]", text)
        self.assertTrue("34.0 s" in chart and "26.0 s" in chart)

    def test_what_the_platform_said_about_a_lost_worker_gets_onto_the_page(self):
        lost = [("sanad-worker", 1, [], 41.2, 347.9, ""), ("sanad-worker2", 2, ["argocd-redis-1", "argocd-repo-server-1"], 28.3, 353.7, ""),
                ("sanad-worker3", 1, ["argocd-application-controller-0"], 30.1, None, "Unknown observation_stale 2 of 3")]
        said = [figures.told(*one) for one in lost]
        self.assertEqual([figures.heard(words) for words in said], [(347.9, None), (353.7, "other"), (None, "controller")])
        self.assertIn("sanad-worker2 with 2 Pods of the app, and with argocd-redis-1, argocd-repo-server-1. The platform stopped calling it Ready after 28.3 s, and called it Ready again after 353.7 s", said)
        folder = self.run_of("1", 10)
        (folder / "updates.csv").unlink()
        with open(folder / "recoveries.csv", "w", newline="") as file:
            table = csv.DictWriter(file, ("case", "number", "seconds", "correct", "requests", "failed", "slow", "longest_without", "detail"))
            table.writeheader()
            for number, words in enumerate(said, 1):
                table.writerow({"case": "worker", "number": number, "seconds": 340 + number, "correct": "yes", "requests": 4000, "failed": 100 * number, "slow": 0, "longest_without": 1.3, "detail": words})
        text, _ = results.page([folder])
        self.assertEqual(self.row(text, results.CASES["worker"])[1:6], ["3", "5.7 min", "5.7 min", "7 min, kept", "600 of 12,000"])
        for sentence in ("called it Ready again after 5.9 min at most", "In 1 of the 3 runs, Argo CD's only controller was on the lost worker", "In 1 of the 3 runs, the lost worker had another part of Argo CD"):
            self.assertIn(sentence, text)

    def test_the_times_come_in_steps(self):
        self.assertIn("With the image already there, 15 of 30 updates took at most 24.0 s, and each of the others at least 25.0 s.", results.page([self.run_of("1", 10)])[0])
        self.assertEqual(results.steps([{"cohort": "warm-platform", "seconds": "7.5"}] * 3), "")

    def test_each_fault_names_the_test_that_caused_it(self):
        folder = pathlib.Path(self.root.name) / "5.2" / "1"
        folder.mkdir(parents=True)
        (folder / "run.json").write_text(json.dumps({"check": "5.2", "purpose": "campaign", "result": "passed", "started_at": "2026-12-24T06:00:00Z"}))
        full, foreign = "4.5: the monitoring runs, and a full disk is noticed", "2.6: after a change outside the platform nothing merges, until main has its recorded content again"
        (folder / "faults.json").write_text(json.dumps({"F17": {"what": "Two changes", "checks": {"5.2: two people": "", foreign: ""}}, "F19": {"what": "The disk is full", "checks": {full: ""}}}))
        text, _ = results.page([folder])
        self.assertEqual(self.row(text, "F17")[2:], ["two people<br>" + foreign[5:], "[m5_02_faults](../tests/m5/m5_02_faults.py)<br>[m2_06_merge_service](../tests/m2/m2_06_merge_service.py)"])
        self.assertEqual(self.row(text, "F19")[1:], ["There is hardly any room on a disk", results.WORDS[full[5:]], "[m4_05_backups](../tests/m4/m4_05_backups.py)"])
        with self.assertRaisesRegex(LookupError, "no test has the check: nobody"):
            results.test_of("2.6: nobody wrote this check")

    def test_requests_that_are_sent_twice(self):
        both = []
        for name, file, cohorts in (("1", "answers.csv", ("status-read", "acceptance")), ("2", "twice.csv", ("twice",))):
            folder = pathlib.Path(self.root.name) / "5.5" / name
            folder.mkdir(parents=True)
            (folder / "run.json").write_text(json.dumps({"check": "5.5", "purpose": "campaign", "result": "passed", "started_at": f"2026-12-24T0{name}:00:00Z"}))
            with open(folder / file, "w", newline="") as out:
                table = csv.DictWriter(out, ("cohort", "number", "seconds", "status", "correct", "counted"))
                table.writeheader()
                for cohort in cohorts:
                    for number in range(100):
                        table.writerow({"cohort": cohort, "number": number, "seconds": 0.01, "status": "200 202 200", "correct": "yes" if number else "no", "counted": "yes"})
            both.append(folder)
        text, _ = results.page(both, link="x")
        self.assertIn("100 other requests were sent twice at the same moment, with the same key, and once more after they had been withdrawn. In 99 of 100 cases, all three got the same operation", text)
        self.assertIn("The test with the requests that are sent twice came after that.", text)
        self.assertEqual(self.row(text, "[2]")[1:], ["Requests that are sent twice", "passed"])
        self.assertFalse(figures.report(both[1])["twice"][0]["kept"], "one of 100 may not fail")

    def test_every_failed_run_has_its_reason(self):
        folders = [self.run_of("1", 10), self.run_of("2026-12-24T17-35-46Z", 20, result="failed"), self.run_of("3", 30, result="failed")]
        text, _ = results.page(folders, link="x")
        self.assertIn("- **2026-12-24T17-35-46Z:** `F08` takes the cluster's API away.", text)
        self.assertIn("- **3:** Nobody has written that down yet.", text)
        self.assertNotIn("Why the ones that failed", results.page(folders[:1], link="x")[0])

    def test_a_short_run_does_not_look_like_a_full_one(self):
        text, _ = results.page([self.run_of("1", 10, count=3)])
        self.assertIn("not kept: only 3 of 30 attempts", self.row(text, results.COHORTS["warm-platform"])[-1])

    def test_a_trial_says_that_it_counts_for_nothing(self):
        trial = [self.run_of("1", 10, purpose="trial")]
        self.assertNotIn("From the approval", results.page(trial)[0])
        self.assertIn("count for nothing", results.page(trial, trials=True)[0])


if __name__ == "__main__":
    unittest.main()
