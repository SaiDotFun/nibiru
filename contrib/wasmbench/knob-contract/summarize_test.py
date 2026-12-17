from summarize import paired_delta, threshold


def test_threshold_does_not_extrapolate():
    points = [(0, 0), (20, 0.1), (40, 0.15)]
    assert threshold(points, 0.05) == 10
    assert threshold(points, 0.2) is None


def test_delta_uses_sample_pairs():
    a = {"samples": [5, 8, 10]}
    b = {"samples": [2, 7, 3]}
    assert paired_delta(a, b) == 3


def test_scan_savings_excludes_range_setup(capsys):
    from summarize import comparisons

    rows = []
    for size in (1, 32, 1024, 16384):
        for variant in ("go-read", "go-has"):
            rows.append(
                dict(
                    workload="existence",
                    variant=variant,
                    seed_value_bytes=size,
                    storage_crossings=1,
                    median=1,
                    samples=[1],
                )
            )
    for variant, setup, step in (
        ("go-next", 0.010, 0.003),
        ("go-next-key", 0.008, 0.004),
    ):
        for steps in (0, 1):
            cost = setup + step * steps
            rows.append(
                dict(
                    workload="range",
                    variant=variant,
                    seed_value_bytes=32,
                    knobs=dict(ranges=1, steps=steps),
                    median=cost,
                    samples=[cost],
                )
            )
    comparisons(rows)
    assert "32 | 1 | 3.000 | 4.000 | -1.000 | 0.000" in capsys.readouterr().out
