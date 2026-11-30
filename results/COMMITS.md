# Commit hashes in raw results

On 2026-11-30, before the repository was published, the git history was rewritten to drop
a private notes file. Every commit kept its tree, author, date and message, but got a new
hash. The raw files under `results/` (`ENV.txt`, `chunk-*.env`) record the hash of the
build as it was when the run happened, so they show the old hashes. This table maps them:

| recorded hash | commit in this repository |
|---|---|
| `530504e` | `e03bd74` |
| `5e54ac4` | `007d26b` |
| `4a1fb86` | `35bb401` |
| `b288b10` | `7290e50` |
| `d135bd7` | `fde72c1` |
| `d0c2a3f` | `f562fae` |
| `a34bf75` | `e9a7eb1` |

`results/latency-2026-11-29/ENV.txt` records `530504e`, the HEAD when that matrix was last
restarted. Its binaries were built earlier, from `5e54ac4` (`007d26b` here), as that
directory's README says.
