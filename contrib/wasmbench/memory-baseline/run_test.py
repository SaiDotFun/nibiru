"""Run with `python3 -m pytest run_test.py`, or `python3 run_test.py`."""

from run import from_rust, spread, table


def test_spread_uses_percentiles_of_the_samples():
    assert spread([5.0, 1.0, 2.0, 3.0, 100.0]) == "3.00 (1.00 to 100.00)"
    assert spread([float(n) for n in range(11)]) == "5.00 (1.00 to 9.00)"


def test_table_takes_totals_from_untimed_and_parts_from_timed_runs():
    parts = {"wall_ns": 9e6, "contract_ns": 5e6, "json_ns": 0, "get_ns": 1e6, "write_ns": 0,
             "iterate_ns": 0, "query_ns": 0, "api_ns": 0, "crossings": 7}
    text = table([
        {"variant": "rust-memory", "samples": [from_rust(parts | {"wall_ns": 4e6, "contract_ns": 0})]},
        {"variant": "rust-memory+timer", "samples": [from_rust(parts)]},
    ])
    row = text.splitlines()[-1].split(" | ")
    assert row[:5] == ["| rust-memory", "4.00 (4.00 to 4.00)", "none", "5.00", "0.00"]
    assert row[5] == "1.00" and row[-1] == "7 |"


if __name__ == "__main__":
    test_spread_uses_percentiles_of_the_samples()
    test_table_takes_totals_from_untimed_and_parts_from_timed_runs()
    print("ok")
