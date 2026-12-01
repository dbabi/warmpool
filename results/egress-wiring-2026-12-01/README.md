# W3 checks (#6): egress wiring, off and on

W3's done-when from `docs/design/egress.md` (section 11, step 9), run on x86_64 nested KVM in CI. The workflow is `.github/workflows/experiment.yml`, run 46571369764: https://github.com/dbabi/warmpool/actions/runs/46571369764. The outputs are in `ci-x86_64/`. The runner was an Intel Xeon 6975P-C, 4 vCPUs, 15.7 GB, under KVM, with kernel 7.0.0-1018-aws (`ci-x86_64/runner.txt`).

The Lima VM was not used: it died within minutes under prewarm that day (#10, `results/bimodal-2026-12-01/`). `run.sh` is the Lima recipe for the same checks.

| Check | Result |
|---|---|
| Isolation, egress off (`warmpool isolation -n 8`, as `scripts/isolation-run.sh`) | `overall: pass=true` (`ci-x86_64/isolation-off.txt`) |
| A/B, egress off, `warm-best`, n = 50 per arm, interleaved | Ready to first exec p50 2.719 ms (A, 8249d3d) and 2.721 ms (B, cc697f0). B − A = +0.003 ms, 95% bootstrap [−0.086, 0.082] ms. All 100 claims were warm. |
| Egress on, with a gateway that lacks every feature but `admin` | 7 of 7 checks pass (`ci-x86_64/flag-on.txt`) |

## A/B

`ab.sh` ran 5 rounds, with the arms' order alternating, and one daemon per chunk of 10 claims. Both arms were built on the runner the same way (`ci-x86_64/binaries.txt`).

| Arm | ready p50 | p90 | p99 | create p50 | first exec p50 | destroy p50 |
|---|---|---|---|---|---|---|
| A, main before W3 | 2.719 | 2.973 | 3.162 | 1.254 | 1.447 | 18.427 |
| B, W3, egress off | 2.721 | 3.017 | 3.361 | 1.256 | 1.444 | 19.083 |

All values are in ms. The other differences are noise:
- create: B − A = +0.004 ms, 95% bootstrap [−0.030, 0.035];
- destroy: B − A = +0.619 ms, 95% bootstrap [−0.509, 1.923], and the chunk p50s overlap (A 17.18-20.62, B 17.72-20.31).

## Egress on

`flag-on.sh` started warmpoold with `-egress-gateway /run/warmpool-gw`. Its stand-in admin socket (`standin-admin.py`) ran as `warmpool-gw` and listed only `admin`.
- Only `hello` reached the stand-in: 6 of them, one per reconnect. warmpoold sent no `session.list` and no `session.add`.
- The guest's `CONNECT` to 172.16.0.1:18151 got `HTTP/1.1 503` with `X-Warmpool-Denial: gateway_unavailable` after 2044 ms, which is the 2 s ready wait.
- `/v1/stats` shows:
  - `"error": "the gateway lacks session_sockets, deny_bounds, body_shares, own_addrs"`;
  - one endpoint armed, one `gateway_unavailable` refusal, and one ready wait of about 2 s;
  - nothing armed after the delete.
- The create recorded the phases `egress-bind` (0.06 ms) and `egress` (0.05 ms).
- The exec env has the proxy, base URLs and keys of section 5.4 (`ci-x86_64/flag-on/env.txt`). The key is replaced by `[key]` before it is written.

An earlier run, 46570872550, gave the same A/B: B − A = +0.034 ms, 95% bootstrap [−0.144, 0.162]. But `sudo` dropped `OUTDIR` from its isolation step, so that step wrote its files to `/`. Only this rerun is kept.
