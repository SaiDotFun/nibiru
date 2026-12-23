"""Ends of epochs, where epochs and mint are contracts. The epochs last seconds
from genesis on, and inflation is on."""

from common import height, next_block, wait

SECONDS = {"30 min": 3, "day": 6, "week": 12, "month": 24}


def genesis(app):
    for epoch in app["epochs"]["epochs"]:
        epoch["duration"] = f"{SECONDS[epoch['identifier']]}s"
    app["inflation"]["params"].update(inflation_enabled=True, has_inflation_started=True)


def scenario(c):
    node0 = c.address()

    def day():
        infos = c.query("epochs", "epoch-infos")["epochs"]
        return int(next(e for e in infos if e["identifier"] == "day")["current_epoch"])

    def supply():
        coins = c.query("bank", "total")["supply"]
        return int(next(x for x in coins if x["denom"] == "unibi")["amount"])

    def ends(what, count, mints):
        for _ in range(count):
            now, before = day(), supply()
            wait(f"the end of day {now}", lambda: day() > now)
            next_block()
            minted = supply() - before
            print(f"height {height()}: {what}: day {now} is over, minted {minted}", flush=True)
            assert (minted > 0) == mints, minted

    def do(what, name, **fields):
        c.do(what, {"@type": f"/nibiru.inflation.v1.{name}", "sender": node0, **fields})

    ends("inflation on", 3, True)
    do("inflation off", "MsgToggleInflation", enable=False)
    ends("inflation off", 1, False)
    do("inflation on", "MsgToggleInflation", enable=True)
    ends("inflation on again", 1, True)
    split = {"staking_rewards": "0.31", "community_pool": "0.47", "strategic_reserves": "0.22"}
    do(
        "new parameters",
        "MsgEditInflationParams",
        inflation_enabled=False,
        inflation_distribution=split,
        polynomial_factors=["0", "0", "0", "0", "-1000.5", "17000000.25"],
        epochs_per_period="2",
        periods_per_year="3",
    )
    ends("new parameters", 3, True)
