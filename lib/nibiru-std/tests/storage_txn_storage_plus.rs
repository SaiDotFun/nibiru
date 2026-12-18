#![cfg(feature = "contract")]

use nibiru_std::storage_txn::StorageTransaction;
use nibiru_std::cw::{Order, Record, Storage};
use nibiru_std::cw::testing::MockStorage;
use nibiru_std::cw_state::{
    Bound as SpBound, Index, IndexList, IndexedMap, Item, Map,
    MultiIndex,
};
use serde::{Deserialize, Serialize};

#[derive(Serialize, Deserialize, Clone, Debug, PartialEq, Eq)]
struct Trade {
    market: u32,
    size: u64,
}

struct TradeIndexes<'a> {
    market: MultiIndex<'a, u32, Trade, (&'a str, u64)>,
}

impl<'a> IndexList<Trade> for TradeIndexes<'a> {
    fn get_indexes(
        &'_ self,
    ) -> Box<dyn Iterator<Item = &'_ dyn Index<Trade>> + '_>
    {
        let v: Vec<&dyn Index<Trade>> = vec![&self.market];
        Box::new(v.into_iter())
    }
}

fn trades<'a>() -> IndexedMap<'a, (&'a str, u64), Trade, TradeIndexes<'a>>
{
    IndexedMap::new(
        "trades",
        TradeIndexes {
            market: MultiIndex::new(
                |_pk, t: &Trade| t.market,
                "trades",
                "trades__market",
            ),
        },
    )
}

const CONFIG: Item<u64> = Item::new("config");
const TOTALS: Map<u32, u64> = Map::new("totals");

fn seeded() -> MockStorage {
    let mut base = MockStorage::new();
    CONFIG.save(&mut base, &7).unwrap();
    for (user, idx, market, size) in [
        ("alice", 0, 1, 10),
        ("alice", 1, 2, 20),
        ("bob", 0, 1, 30),
        ("carol", 0, 1, 40),
    ] {
        trades()
            .save(&mut base, (user, idx), &Trade { market, size })
            .unwrap();
    }
    TOTALS.save(&mut base, 1, &80).unwrap();
    TOTALS.save(&mut base, 2, &20).unwrap();
    base
}

fn market_keys(
    store: &dyn Storage,
    market: u32,
    order: Order,
) -> Vec<(String, u64)> {
    trades()
        .idx
        .market
        .prefix(market)
        .keys(store, None, None, order)
        .map(|k| {
            let (u, i) = k.unwrap();
            (u, i)
        })
        .collect()
}

#[test]
fn item_and_map_reads_see_pending_writes() {
    let base = seeded();
    let mut txn = StorageTransaction::new(&base);
    CONFIG.save(&mut txn, &8).unwrap();
    TOTALS.remove(&mut txn, 2);
    TOTALS.save(&mut txn, 3, &5).unwrap();

    assert_eq!(CONFIG.load(&txn).unwrap(), 8);
    let totals: Vec<(u32, u64)> = TOTALS
        .range(&txn, None, None, Order::Ascending)
        .map(Result::unwrap)
        .collect();
    assert_eq!(totals, vec![(1, 80), (3, 5)]);
    let desc: Vec<u32> = TOTALS
        .keys(&txn, None, None, Order::Descending)
        .map(Result::unwrap)
        .collect();
    assert_eq!(desc, vec![3, 1]);

    assert_eq!(CONFIG.load(&base).unwrap(), 7);
    assert_eq!(TOTALS.load(&base, 2).unwrap(), 20);
}

#[test]
fn indexed_map_multi_index_follows_pending_changes() {
    /// Moves bob to market 2, closes carol, and opens dave on market 1.
    fn mutate(store: &mut dyn Storage) {
        let t = |market, size| Trade { market, size };
        trades().save(store, ("bob", 0), &t(2, 30)).unwrap();
        trades().remove(store, ("carol", 0)).unwrap();
        trades().save(store, ("dave", 0), &t(1, 50)).unwrap();
    }

    // Oracle: the same writes applied directly to plain storage.
    let mut expected = seeded();
    mutate(&mut expected);

    let base = seeded();
    let before = snapshot(&base);
    let mut txn = StorageTransaction::new(&base);
    mutate(&mut txn);

    for order in [Order::Ascending, Order::Descending] {
        for market in [1, 2] {
            assert_eq!(
                market_keys(&txn, market, order),
                market_keys(&expected, market, order),
                "market {market} ascending={}",
                matches!(order, Order::Ascending)
            );
        }
    }
    assert_eq!(snapshot(&txn), snapshot(&expected));

    let mut m1 = market_keys(&txn, 1, Order::Ascending);
    m1.sort();
    assert_eq!(
        m1,
        vec![("alice".to_string(), 0), ("dave".to_string(), 0)]
    );
    assert_eq!(market_keys(&base, 1, Order::Ascending).len(), 3);
    drop(txn);
    assert_eq!(snapshot(&base), before);
}

#[test]
fn prefix_range_with_bounds_merges_both_sources() {
    let base = seeded();
    let mut txn = StorageTransaction::new(&base);
    trades()
        .save(&mut txn, ("alice", 2), &Trade { market: 1, size: 1 })
        .unwrap();
    trades().remove(&mut txn, ("alice", 0)).unwrap();

    let alice: Vec<u64> = trades()
        .prefix("alice")
        .keys(
            &txn,
            Some(SpBound::inclusive(1u64)),
            None,
            Order::Ascending,
        )
        .map(Result::unwrap)
        .collect();
    assert_eq!(alice, vec![1, 2]);

    let alice_desc: Vec<u64> = trades()
        .prefix("alice")
        .keys(&txn, None, None, Order::Descending)
        .map(Result::unwrap)
        .collect();
    assert_eq!(alice_desc, vec![2, 1]);
}

fn snapshot(store: &dyn Storage) -> Vec<Record> {
    store.range(None, None, Order::Ascending).collect()
}
