"""Run with `python3 -m pytest run_test.py`, or `python3 run_test.py`."""

from run import parts_table, spread, steps_table, table


def sample(block: float, commit: float | None = None, **parts: float) -> dict:
    ms = lambda v: {"Wall": v * 1e6, "CPU": 2 * v * 1e6}
    return {"Block": ms(block), "Commit": commit and ms(commit),
            "Parts": {k: v * 1e6 for k, v in parts.items()} | {"Crossings": 7}}


ROWS = [
    {"variant": "memory", "samples": [sample(10, 1), sample(30, 1), sample(20, 1)]},
    {"variant": "rust-memory", "samples": [sample(5), sample(22), sample(14)]},
    {"variant": "memory+timer", "samples": [sample(99, 1, Contract=8, Get=1)] * 3},
]


def test_totals_use_the_untimed_runs():
    assert spread([5.0, 1.0, 2.0]) == "2.0 (1.0 to 5.0)"
    assert table(ROWS).splitlines()[2:] == [
        "| memory | 20.0 (10.0 to 30.0) | 40.0 (20.0 to 60.0) | 1.0 (1.0 to 1.0) | 2.0 (2.0 to 2.0) |",
        "| rust-memory | 14.0 (5.0 to 22.0) | 28.0 (10.0 to 44.0) | none | none |",
    ]


def test_steps_pair_the_runs_of_a_round():
    assert steps_table(ROWS).splitlines()[2:] == [
        "| Go around the Wasm calls | 7.0 (6.0 to 9.0) | 14.0 (12.0 to 18.0) |",
    ]


def test_parts_use_the_timed_runs():
    assert parts_table(ROWS).splitlines()[2:] == [
        "| memory | 8.0 | 0.0 | 1.0 | 0.0 | 0.0 | 0.0 | 0.0 | 0.0 | 7 |",
    ]
    assert parts_table(ROWS[:2]) == ""


if __name__ == "__main__":
    test_totals_use_the_untimed_runs()
    test_steps_pair_the_runs_of_a_round()
    test_parts_use_the_timed_runs()
    print("ok")
