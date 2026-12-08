# Test plan: st_1m9a7jc7t5d6egjxh36nae

## A standing hold defers the daily scheduled swap

Three checks, run as one command:

- `TestRebuildAtSwapsWhenNoHoldStands` — with no hold, the rebuildAt slot still starts the build, and the watcher consulted the hold store to know that (the count is asserted, so a shortcut that never asks cannot pass).
- `TestHeldSlotDoesNotSwap` — with a hold standing, the slot arrives: drift is surveyed and reported, no build starts, and a second CheckDue inside the window starts nothing.
- `TestHoldExpiresAndNextSlotSwaps` — a hold with an expiry; once the clock passes it, the next day's slot builds.
- `TestManualBuildIsNeverHeld` — the manual path stays hold-agnostic.
- `TestRebuildAtWaitsForItsDailySlot` — the slot mechanics this change sits inside are unchanged.

```sh produces=toolchain-hold.log inputs=internal/toolchain/watch.go,internal/toolchain/job.go,internal/toolchain/watch_hold_test.go
set -eu
go test ./internal/toolchain/ -run 'TestRebuildAtSwapsWhenNoHoldStands|TestHeldSlotDoesNotSwap|TestHoldExpiresAndNextSlotSwaps|TestManualBuildIsNeverHeld|TestRebuildAtWaitsForItsDailySlot' -count=1 -v 2>&1 | tee $OUT/toolchain-hold.log
grep -c -- '--- PASS' $OUT/toolchain-hold.log
```
