//! The Prometheus metrics, with the names and labels of the Go proxy.

use prometheus::{
    HistogramOpts, HistogramVec, IntCounterVec, IntGaugeVec, Opts, Registry,
    TextEncoder,
};

const BUCKETS: [f64; 16] = [
    0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25,
    0.5, 1.0, 2.5, 5.0, 10.0,
];

pub struct Metrics {
    registry: Registry,
    pub healthy: IntGaugeVec,
    pub evictions: IntCounterVec,
    pub upstream_requests: IntCounterVec,
    pub reloads: IntCounterVec,
}

impl Metrics {
    pub fn new() -> Self {
        let registry = Registry::new();
        let counter = |name, help, labels: &[&str]| {
            let counter = IntCounterVec::new(Opts::new(name, help), labels)
                .expect("the names are valid");
            registry
                .register(Box::new(counter.clone()))
                .expect("the names differ");
            counter
        };
        let evictions = counter(
            "cosmoguard_cache_evictions_total",
            "Entries evicted from the response cache because it hit its \
             byte/item budget (excludes TTL expiry), by cache.",
            &["cache"],
        );
        let upstream_requests = counter(
            "cosmoguard_upstream_requests_total",
            "Upstream fetches, by pool, upstream, and rule. Excludes cache \
             hits and requests that waited for an equal one.",
            &["pool", "upstream", "rule_id"],
        );
        let reloads = counter(
            "cosmoguard_config_reloads_total",
            "Config reload attempts by outcome: applied, restart_required, \
             or invalid.",
            &["outcome"],
        );
        for outcome in ["applied", "restart_required", "invalid"] {
            reloads.with_label_values(&[outcome]);
        }
        let healthy = IntGaugeVec::new(
            Opts::new(
                "cosmoguard_upstream_healthy",
                "1 when the upstream is in the pool's healthy set, 0 \
                 otherwise.",
            ),
            &["pool", "upstream"],
        )
        .expect("the names are valid");
        registry
            .register(Box::new(healthy.clone()))
            .expect("the names differ");
        Self {
            registry,
            healthy,
            evictions,
            upstream_requests,
            reloads,
        }
    }

    /// `<name>_request_duration_seconds`.
    pub fn durations(&self, name: &str, labels: &[&str]) -> HistogramVec {
        let options = HistogramOpts::new(
            format!("{name}_request_duration_seconds"),
            "Histogram of response time for handler in seconds",
        )
        .buckets(BUCKETS.to_vec());
        let histogram =
            HistogramVec::new(options, labels).expect("the names are valid");
        self.registry
            .register(Box::new(histogram.clone()))
            .expect("each proxy asks once");
        histogram
    }

    pub fn text(&self) -> String {
        TextEncoder::new()
            .encode_to_string(&self.registry.gather())
            .unwrap_or_else(|e| format!("# {e}\n"))
    }
}
