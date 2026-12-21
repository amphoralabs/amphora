# Benchmarks

## Proxy overhead

The proxy is in the path of every request, so it must add little latency: the target is **p99 < 15ms**
added on the warm path. `make bench-proxy`
measures the latency the proxy *adds* (a request through the proxy minus the same request sent
straight to the upstream, at the same concurrency, over keep-alive loopback connections):

| Scenario | Clients | Added p50 | Added p99 |
|---|---|---|---|
| Plain HTTP | 4 / 16 | ~45 / ~100 µs | ~0.3 / ~0.4-0.7 ms |
| Client mTLS at the proxy (tenant from the certificate) | 4 / 16 | ~50 / ~95 µs | ~0.3 / ~0.45 ms |
| Mutual TLS to the upstream (the TLS-sidecar path) | 4 / 16 | ~45 / ~85 µs | ~0.3 / ~0.4 ms |

⚠️ These are single 20,000-request runs on a shared 22-core development machine where the load
generator, proxy and upstream all share the CPU, so treat them as an order of magnitude, not a
guarantee (the p99 varies between runs: plain HTTP at 16 clients was 0.4-0.7 ms across six). They
exclude the sidecar's own loopback hop, model time, and any real network between nodes. They are
nonetheless two orders of magnitude inside the target.

With the audit record on (every request recorded, flushed to a local directory in the background;
`BenchmarkWarmPathAudit`), the added latency stayed within run-to-run noise of the same run without it
(p50 0-30 µs higher at 4 and 16 clients).

Measuring this found a real defect: Go's default transport keeps only 2 idle connections per
host, so with more than 2 concurrent requests per model the proxy opened a new upstream connection
for 20-46% of requests (a full mutual-TLS handshake each on the sidecar path). The proxy now keeps
a properly sized pool, and a regression test pins the reuse.

## Controller reconcile time

The controller should handle each change to a deployment quickly: the target is **p99 < 200ms** per
reconcile. `make test-soak` reads the reconcile time histogram the manager exports
(`controller_runtime_reconcile_time_seconds`) from the leader before and after the soak, and writes the
difference to `bin/reconcile-report.tsv`: per controller, the number of reconciles, the share that took
200ms or less, and the histogram bound the 99th percentile falls under.

One 30-minute soak with a release every 5 minutes (`DEPLOY_SOAK_RELEASE_EVERY=5m make test-soak
SOAK_DURATION=30m`): 21 models (the test model and 20 more on a second node, each released 4 times) and a
pause pool of 4, while requests went through the proxy every 200ms:

| Controller | Reconciles | Within 200ms | p99 at most |
|---|---|---|---|
| `modeldeployment` | 1302 | 99.39% | 150ms |
| `pausepool` | 85 | 100% | 50ms |

⚠️ This is one run on kind on a shared development machine, with a stub model server. It had no image
signature checks, canary prompts or external checker: those run inside a reconcile and wait on the
registry, the model server and the checker (up to their own timeouts), so with them on a reconcile takes
as long as they do. The number measures the controller's own work: placement, creating pods, the health
probe, releases and status updates.
