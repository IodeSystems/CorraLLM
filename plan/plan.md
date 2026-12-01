# corrallm — design & roadmap

> Corral + LLM. An OpenAI-compatible reverse proxy + model lifecycle manager +
> priority/fairshare scheduler with cost-aware overflow. Successor in spirit to
> llama-swap (clean-room; reuse *patterns* from redline2, not code).

**How this plan works: §0.** Active work: §6. Known gaps: §7. Deployment: §8.
Capacity-parked: §9. Finished trees live in [`plan/done.md`](done.md); deferred opt-in
next-steps in [`plan/icebox.md`](icebox.md); **decisions that need you** in
[`plan/open-questions.md`](open-questions.md).

## Status — 2026-10-06

**In production on `:8111`, fronted at `https://llm.iodesystems.com`, serving from box1** (RTX 5090 +
RTX 3080). The 64 GB MacBook Pro stays enrolled but has served no model since P46.

**What runs — one model per role (P46):**

| Role | Served as | Notes |
|---|---|---|
| chat + vision | `local-Swift-1.5-Qwen3.8-27B-Q6_K_S` | Swift 1.5 Q6_K_S on the 5090, `--reasoning-effort medium`, MTP **n-max 4** (measured optimum, 10-07) with `--spec-draft-sampling probabilistic`, **128k ctx, KV q8_0/q8_0** (10-10: p99 context 67k, max seen 108k in 14 d; KV/slot 5,328 → 4,352 MiB, card 30.6 → 29.2 GiB), `--cache-ram 40960` (10-22, was 57344: OOM loop), `-lv 4`. Aliases `local-Qwen3.8-27B`, `Qwen3.8-27B`, `Qwen3-6-27B-MPT`. Sole `chat` lane member — **no fallback, no warm rollback**. `costEquivalent: anthropic-sonnet`. |
| OCR | `local-chandra-ocr-2` | 3080, loads on demand |
| embedding | `local-nomic-embed-text` | 3080, loads on demand |
| audio | `oidio` extension | stt, stt-diarize, realtime-stt, tts |
| Anthropic proxy | `claude` extension | haiku-* / opus-* / sonnet-* |

Removed in P46: Swift 1.0, Qwen3.8 Stock and both uncensored builds, the Mac's 35B, qwen-image
(no image generation), and the `free` aggregator (groq / openrouter).

**The workload** is one agentic coding caller, `sk-aw4`, reaching Swift through its aliases. First
measured hour on the current setup (P47): decode ~106 tok/s avg, prefill ~1,070 tok/s, cache hit
~79% per request, ~30k context per turn. Request time is ~85% decode and ~80% of generated tokens are
reasoning (P42), which is why effort `medium` (−47% tokens vs `xhigh`) and probabilistic drafting
(+12% decode, P44) were the levers that paid.

**llama.cpp auto-updates (owner's call, not pinned), now GATED (P52):** a new build is kept only if
it passes a start check and a speed benchmark of production on the 5090 against the build it replaces
(≤10% slower; ~1 min of production paused per build). Serving `20261006-191956-abeada33` (CUDA 13.3,
cuBLAS 13.6). Never activate a build older than `1fb7ef3e3` while `--spec-draft-sampling probabilistic`
is in a cmd — it exits on the unknown flag. **2026-10-05/06 regression** (P51): builds linked the
distro's CUDA 12.4 after the OS upgrade; prefill ~1,000 → ~200 for ~34 h until fixed.

**Operating rules learned the hard way:** reload config with `systemctl --user reload corrallm`
(plain `systemctl kill -s HUP` kills the backends — P43); measure VRAM fit under a production pause
BEFORE moving aliases (the P42 Q6_K cutover OOM'd production); a pause answers 429 retry-after-300
until lifted (P41); `ui/dist` is the live web root, so a UI build deploys.

**Shipped before this stretch** (trees in [`done.md`](done.md)): the engine (P0–P8), observability +
control plane, audio surface (P9, backends in oidio P12), PDF conversion (P13), lanes (P14), bench
(P15), pause (P17), token counting (P20), provider credentials (P21a–i), local-as-a-provider (P24),
the toolchain registry with versioned builds (P25/P27/P29), config in SQLite (P26), tickets (P28),
and the question-shaped dashboard (Lenny, 2026-09-04/05). **2026-09-30 → 10-02:** P39 context stats,
P41 pause→429, P42 Swift 1.5 + effort medium, P43 ExecReload, P44 probabilistic MTP, P45 per-model
cost equivalents, P46 housekeeping, P47 speed/cache/heat on Traffic. **10-02 → 10-06:** P48/P49 room
thermal + hourly weather, P50 Home Assistant temperatures (◐), P51 CUDA 12.4 link regression fixed,
P52 library record + benchmark gate on new builds.

**a18fe07 (2026-11-06): agentkit v0.24.0 + shim v0.5.0 — tests green, committed, NOT deployed (owner pushes/deploys); PDFs pass through to Claude natively, others convert, default text (open-questions §6, decided).** **Four decisions need you** — [`open-questions.md`](open-questions.md): agent lease self-reap (§1),
whether an honest wait estimate is wanted (§2), whether aw4 should ride the `chat` lane (§4), the
calls the remap-out may not guess (§5). None blocks current work.

### Next steps — triaged 2026-10-06

Ordered by value to production. Owner actions first, because nothing else unblocks them.

| # | Step | Who | Why now | Effort |
|---|---|---|---|---|
| ✅ 0 | ~~Tuner blind on new llama.cpp (`KV … size` line hidden at default log level)~~ — Swift cmd now has `-lv 4` (2026-10-07, owner OK); perSlotMiB reads 5,328 again. Log ring holds it: 200 of 500 lines in use under traffic. Other llama-server cmds (chandra, nomic) not changed — nomic has no KV cache; chandra on demand. | — | — | — |
| ✅ 1 | ~~Run `sudo bash /tmp/cpu-boost-off.sh`~~ done 12:07 10-06, persistent via tmpfiles.d; cost −2..−3% (noise-sized), CPU 75 → 56–60 °C | owner | — | — |
| ◐ 1a | **Owner's queue (2026-10-07), in order:** (1) ✅ `--spec-draft-n-max 3 → 4`: **+15% decode** (96.5 → 110.6 avg, 97.4 → 111.8 median, 615 vs 258 req; every context bucket +7..+14%; 0 errors) — kept. **n-max 5 A/B running since 15:42:15 10-07** (baseline = the n-max 4 window). (2) ~~EXL3 5.0 bpw h6~~ — **iceboxed 2026-10-07** (predicted KLD 0.0026 vs live 0.0016; no 6 bpw Swift; speed ≈ parity) → [`icebox.md`](icebox.md). (3) **owner OK'd, runs after the n-max 5 A/B:** pin + daemon-build `4ebdf2c7` (gate benches it vs `abeada33`), then unpin and reactivate `abeada33` whatever it shows — staying old is the owner's call. Old ≈ current → toolchain; old faster → code (bisect candidates: #29856 recurrent-state gather, #29994 KV scatter data race; #30020 re-reserve ruled out at runtime — 0 reserves over 6 requests at -lv 4). Gap evidence: live decode is 7–9% below Oct 3–4 in EVERY context bucket; ruled out boost (boost-on Oct 6 = boost-off), power cap (400 W throughout, Prometheus), context mix. | me | owner's picks | A/B ~1.5 h; rest TBD |
| ✅ 1b | **Rejected patch shipped + gate bugs — resolved 2026-10-08.** Blocking-sync patch stayed in the src tree after it was "disabled" (file moved out of `patches/`); dirty tree was built as-is, stamped `patches=none`, pin ignored → production ran it 10-06 12:21 → 10-07 17:01. Fixes, all deployed (`0a20610`): dirty tree fails the build (`0778f97`); benchmark waits for production to EXIT, not just leave the table (`57a0829`); an install never prunes the build it replaced (`0a20610`, which had deleted clean abeada33 seconds before the gate needed it, 10-07 22:51). Unpinned 10-08 17:5x (the temp pin also made the MacBook retry a cmake-less build every 6 h). **Result of the old-vs-new question, live at n-max 4:** clean 4ebdf2c7 (10-07 17:01 → 10-08 17:50, 3,023 req) vs patched abeada33 (291 req): decode 116.7/107.5/99.6/99.3 vs 115.4/111.7/97.3/88.0 by bucket — within ±4% where samples are real (50k+ n=33). **No build-caused gap**; the earlier 7–9% was most likely workload mix. **next:** the next scheduled check builds master clean and gate-benches it vs 4ebdf2c7 with the fixes in. **Draft stats (-lv 4, 10-08 07:05–17:50):** 66% of drafted tokens accepted, mean accepted length 3.64, by position 86% / 71% / 58% / 48% — why 4 beat 3 and 5 lost. **Known, old:** ~1/day aw4 502 "EOF" while queued behind a running request (12 in 14 d, since 09-29; not keep-alive idle) — uninvestigated. | — | — | — |
| ✅ 1c | **Prompt cache 8 → 32 GiB host RAM (`--cache-ram 32768`, live 10-08 18:27:50, owner OK) — RESULT: <50%-cached requests 24.0% → 8.1%, re-processed prompt tokens 24.0% → 8.8%, avg request time 14.8 → 9.9 s (−33%), same avg prompt; evictions 20.6/h → 10.9/h (still fills; 48 GiB = next step if RAM allows, 49 GB available at 32).** Baseline 24 h at 8 GiB: 502 evictions, 684/2,813 requests <50% cached, 24% of prompt tokens re-processed (each miss = 15–50 s re-prefill of 30–50k tokens). Comparison job reports at 600 requests (~3 h). Also 10-08: master `de7fa0a3` (owner: "good cuda fixes") built by the scheduled check at 18:02 and gated vs 4ebdf2c7 with the new fixes — prefill 2,181 → 2,277 (+4%), decode 111.1 → 110.2 (−1%), both within bench noise (±3%); kept. **Experiments queued after:** driver 595.91 → 595.99 (same branch; owner runs apt + reboot; bench before/after), then 615 branch; `--ubatch-size 1024` (fit check first); GPU clock cap for heat. | me | — | ~3 h |
| ✅ 1d | **Driver 595.91 → 595.99** (owner upgraded + rebooted 10-08 21:14): same build de7fa0a3 live before/after — decode by bucket −2/−4/+2/−4%, mixed, within noise. No gain, no harm. Limits and boost-off survived the reboot. | — | — | — |
| ✅ 1e | **Prefill batch size** (10-09 12:13–12:16, Swift paused, uncached /completion): ub 512 → 2,138 / 2,078 tok/s at 16k / 40k, peak 31,264 MiB with a 64k prompt + 2048² image; ub 1024 → 2,120 / 2,094, peak 31,802 (+538 MiB, no gain); ub 2048 → OOM at load. **Kept 512**; ~2,100 tok/s is this model's prefill ceiling on the 5090. | — | — | — |
| ◐ 1f | **Per-request prefill overhead ≈ 0.55 s = context-checkpoint copies** — owner OK'd option (1) 10-09: `~/.corrallm/tools/llama.cpp/patches/0001-keep-restored-checkpoint.patch` keeps a checkpoint THIS task just restored instead of re-saving it (other same-position checkpoints still superseded); building through the gate; measure live by the <500-new-token bucket (before: 0.78 s / 334 tok/s raw, 10-09 12:4x hour). **Verified 10-09 (owner asked):** duplicate save on 591/1,321 restores (45%), not every request — avg saving ~0.13 s/request, ~0.3 s where it hits. Cause = two independent rules (checkpoint before the batch starting the last user message + restore landing on that boundary); #28302 (Sep 8) added superseding purely to dedupe. Upstream: no issue on it; **open PR #30137** (ref-counted checkpoints, no zero-init; 52–76% less cache-update time) targets the copy cost itself → do NOT build the pinned-memory patch; **open PR #30141** (MTP hidden state not saved in checkpoints — stale draft state after restore; may cost acceptance right after a resume). Our patch will stop applying if #30137 lands → build fails loudly, drop/rebase then. Comment for #30137 drafted for the owner to post (public). Also shipped `d88adf0`: Prefill tiles = fused (cache included, 27.9k tok/s) + raw by new-token bucket; the per-request mean (733) misled. (trace, -lv 4, task 183717: 489 new tokens, "990 ms prompt eval" = restore 79 ms + create ckpt 307 ms + compute 277 ms + create ckpt 263 ms; ~330 MiB each at ~1.1 GB/s into pageable host memory). The first save re-creates the checkpoint just restored (upstream `create_checkpoint` "replace an existing checkpoint at the same n_tokens" — `tools/server/server-context.cpp` ~2550): identical data, pure waste. `-ctxcp`/`-cms` do not remove either. ~20% of all prefill time. **Owner decides:** (1) local patch: skip re-saving the just-restored checkpoint (~0.3 s/req, low risk, gated) + (3) upstream issue; (2) pinned-memory copies (~0.25 s more, bigger patch) only if upstream doesn't move. | owner | — | — | **Live result (13:27–14:01, 156 req, 0 errors):** kept 70/144 restores, 0 re-saves; <500-new-token prefill 0.67 → 0.49 s (−27%); other buckets within noise. **Then 10-09 ~14:5x (owner):** PR #30137 (ref-counted checkpoints, unmerged upstream, head d2d35a3d80) as `patches/0001-pr30137-refcounted-checkpoints.patch` + our patch rebased onto it as `0002-…` (checkpoints become shared_ptr<const>; adopting id_task via const_cast — objects are created non-const). Old patch retired to `patches-retired/` AFTER reverting it from the src tree (else the dirty-tree guard refuses). Gate: 2,308/110.9 → 2,285/110.2 (equal). **Live 14:32–15:09, 152 req, 0 errors:** prefill per request vs patch-only — <500 0.50 → 0.47 s, 500–2k 1.15 → 1.01, 2k–8k 2.29 → 1.94, 8k+ 15.4 → 10.7 (n=9); kept 77/147 restores. **Kept both patches.** Remaining ~0.45 s on tiny requests ≈ the end-of-prompt device→host checkpoint copy (pinned staging buffer would be the next lever; nobody has written it). Artifact: https://claude.ai/artifact/Xjn6hn45sbzfrLaR3J9QFn **11-04:** 0001 = PR head c73ed8dbd line-for-line; posted 0002 data + size() over-count confirmation on #30137 (issuecomment-6637179738). No local fix for the over-count. **11-05:** #30137 MERGED upstream (e152332a, 10:02 UTC); live build 20261105-103102-2bc46baa contains it (gate passed; recipe logged 0001 as "already"). 0001 moved to `patches-retired/…merged-e152332a.patch`; 0002 alone applies clean on 2bc46baa and origin/master. Reason for the move: `unapply_patches` reverse-applies EVERY patch that reverses cleanly, including upstreamed ones → the next rebuild would have reverted upstream #30137 code. Recipe fixed (common.sh): apply_patches keeps a copy of each patch it applied in `<git-dir>/corrallm-applied/`; unapply reverts only those (trees without the record fall back to the old rule). Not deployed yet; live is safe without it since 0001 is retired. **11-05 ~05:40 PST (owner): 0002 swapped for PR #30683** (open, approved; ggerganov: rebase onto #30137 first). PR = superset of 0002: keeps ANY same-position checkpoint with equal pos_min/pos_max not from a slot file (0002: only one THIS task restored); safe because update_slots already erases checkpoints with n_tokens > n_prefix (verified in 2bc46baa ~4321). Also fixes `--cache-reuse` restoring a checkpoint over shifted chunks (Swift does not use --cache-reuse). PR branch lacks #30137 → ported (shared_ptr<const> + const_cast, as 0002 did) = `patches/0002-pr30683-reuse-checkpoint.patch` (server-context.cpp only; PR tests dropped); `-fsyntax-only` with the build's flags passes. Old 0002 → `patches-retired/0002-keep-restored-checkpoint.post-30137.patch`, reverted from src by hand (running recipe has no record). Built early (owner: asap): deploy f64a357 by handoff 05:59 → first check 06:00:20 started gated build b1 on master 10d4846a + the port → build 343 `20261105-140627-10d4846a` LIVE 06:08:51 (gate: prefill 2466 → 2451 tok/s, decode 122.4 → 122.8; patch in src + binary; new recipe record `corrallm-applied/` written). Measurement window starts when Swift reloads on it (~06:09). **Baseline, live 0002 build 02:37–05:40 PST, Swift 200s:** <500 381 req 0.58 s · 500–2k 421 / 1.26 s · 2k–8k 179 / 2.64 s · 8k+ 134 / 12.45 s; log: 1,056 restores, 409 kept (39%), 2,056 created, 46 full reprocesses. Query: scratchpad `buckets.sql` = activity, prompt_tokens−cached_tokens buckets, avg n/prompt_per_sec; PR log line is "reusing context checkpoint". **Full baseline (`local/ckpt-compare.sh "<from>" "<to>"`, gitignored):** 1,115 req · fused prefill 15,340 tok/s · prefill 2.6 s/req · dwell 16.2 s/req · gpu0 compute 68.7 % · checkpoints created 2,062 = 301.3 GiB device→host (~280 MiB/req, ~0.25 s/req at the 10-09 ~1.1 GB/s pageable rate), reused 410, restored 1,059. Gate bench is uncached (`cache_prompt: false`) → gate deltas measure the master commits only, never this code. **Which checkpoints pay (baseline log, 1,115 req):** end−4 created 1,115 / later restored 642 (58%); end−(4+n_ubatch) 727 / 9 (1%) = ~106 GiB, 35% of copies (upstream #20288 added it so a chat UI can edit the last user message); user-start/8k-step 220 / 22 (10%). Copy time on build 343: p50 109 ms / p90 166 ms per 150 MiB = 1.44 GB/s (gap between the line logged just before the copy and `created`; 198 copies); 5090 is PCIe 4 x16 (~25 GB/s pinned). **Owner 11-05 'go recommended':** (1) `0003-single-end-checkpoint.patch` (`checkpoint_offsets[] = {4}`; compile-checked, stacks on 0002 at 10d4846a; parked in scratchpad) — install + gated build after the 09:16 comparison (cron 09:19; trigger = rebuildAt set to the next minute, then back to 06:00; needs upstream drift, else tomorrow 06:00); (2) pinned staging buffer for checkpoint copies — next; measured headroom ~15× per copy. Not now: device-side (VRAM) checkpoints via a spare seq (~150 MiB VRAM each, ~865 MiB free); caller sending reasoning back so prompts extend the cache (unverified). **Copy bottleneck found 11-05 (`local/copybench.cu`, 3080 x4 via CUDA_DEVICE_ORDER=PCI_BUS_ID — default order puts the 5090 at 0):** not PCIe — FRESH ALLOCATIONS. D2H into a new 150 MiB malloc = 1.35 GB/s (production checkpoints: 1.44); reused pageable 5.3, pinned 6.4 (x4 link limit). glibc mmaps each big buffer and frees it → ~38k zero-filled 4 KiB page faults per copy. `GLIBC_TUNABLES=glibc.malloc.hugetlb=1:glibc.malloc.mmap_max=0:glibc.malloc.trim_threshold=4294967295` → fresh = 5.10 GB/s (= reused). **Bigger copier than checkpoints: `--cache-ram` prompt-cache swaps** (2 slots, many aw4 conversations → ~1 swap/request): baseline 911 saves = 928 s (p50 0.99 s, ~1.6 GiB at 1.77 GB/s, device→host into fresh memory), 880 loads = 417 s (p50 0.45 s); checkpoints ~225 s → ~1,570 s of copying per 3 h ≈ 1.4 s/request (dwell 16.2 s), and the server loop is blocked while it copies (other slot stalls). Box: Ryzen 9 3900X, AMD IOMMU translated (no iommu=pt), governor powersave/EPP balance_performance, THP madvise. **Proposed (owner decides):** export the tunables in Swift's cmd, applied with the 0003 reload (no extra disruption; copy COUNT vs per-copy TIME separable in the log); risk = freed memory stays in the heap (RSS grows toward peak; 72 GB available). Kernel options (iommu=pt, governor) need sudo/reboot — owner's call. **Owner 11-05: tunables approved (cron 09:19 applies them with 0003); asked for 'regions that yield if unused'.** jemalloc 5.3 (installed) via LD_PRELOAD, fresh 150 MiB copy on the 3080: default 0.78 GB/s; `thp:always,dirty_decay_ms:30000,muzzy_decay_ms:0,background_thread:true` 2.97 GB/s (yields after 30 s idle) vs glibc tunables 5.10 (never yields) vs pinned 6.57. **Decision:** glibc tunables now as stopgap; NEXT = region pool patch in llama-server — checkpoint + prompt-cache buffers from a pool of pinned regions, reused while hot, released after N min idle or above a cap; replaces the tunables. Fallback if RSS climbs first: swap the export for jemalloc in Swift's cmd. **11-05 06:35 (owner: 'screw the PR report, do mem-speed'):** PR-report crons cancelled. 0003 installed + GLIBC_TUNABLES added to Swift's cmd (config revision; pre-edit export in scratchpad `cfg-mem.pre.yaml`), gated build 344 triggered via rebuildAt 06:37 then restored to 06:00 → `20261105-144041-468fde90` LIVE 06:43:13 (gate prefill 2512 → 2530 tok/s, decode 122.4 → 123.8); Swift up 06:43:47, llama-server pid 1813551 has the tunables in environ, AnonHugePages 1,246 MiB. Prompt cache cold after restart. **Measuring 06:44–07:44** (cron 07:46, `local/ckpt-compare.sh` + TTFT + RSS). Power: limit 400 W (default/max 600), sw_power_cap active, SM 2842/3105 MHz. Requests in flight 97.3% of baseline vs gpu0 compute 68.7%: copies ~14.4% of wall time (main loop blocked; copy engines don't count as utilization), rest = CPU work between kernels. **Owner plan:** (1) measure this build 1 h; (2) `/tmp/sudo-ungovern-cpu.sh` (performance governor + EPP; `revert` restores powersave/balance_performance) written — OWNER runs it and says when; (3) then measure again. Pinned region pool (0004) being written by a subagent in a scratch worktree; not deployed until owner says. **INCIDENT 11-05 06:43–06:50: GLIBC_TUNABLES collapsed decode to 2–4 tok/s** (TTFT 68 s, gpu0 23 %, checkpoint copy p50 588 ms vs 105; llama-server 100 % CPU with GPU at 0 %; kernel direct compaction running: compact_stall +34/5 s, 4.8M compact_fail historically, thp_fault_fallback rising — likely THP compaction stalls from `hugetlb=1` on fragmented memory, not proven). The 3080 synthetic test did not reproduce production memory state. Reverted 06:49 (config revision, tunables removed) + Swift restarted (2nd SIGTERM; 2 in-flight requests cut) → up 06:50:49 on build 344 without tunables: 29 req avg decode 77 tok/s (baseline 81), TTFT 10.8 s while the prompt cache refills. **Lesson:** watch decode within 5 min of any production change; per-process allocator changes need a production canary, not only a synthetic. Lesson for my own shell: `pgrep -f` on a pattern that appears in the command kills the shell. **0004 pinned region pool (subagent, done):** scratchpad `0004-pinned-host-pool.patch` (+275/−2: common.h/common.cpp pool behind the existing common_no_init_allocator → checkpoints + prompt-cache entries; ggml-cuda/batch-get.cu treats already-registered memory as pinned — today that path cudaHostRegister/unregisters each fresh 1.6 GiB save buffer, likely part of the slow saves). Size classes 8/octave (≤12.5 % slack), background release thread (60 s idle, 8 GiB idle cap), 48 GiB pinned cap then heap, env LLAMA_HOST_POOL*. Verified: -fsyntax-only with real flags (static_assert probe), nvcc compile of batch-get.cu, standalone ASan/UBSan/TSan harness (`pooltest/`). UNTESTED at runtime with CUDA. Rollout must be a canary: watch decode for 5 min, rollback = `corrallm tools activate llama.cpp 20261105-144041-468fde90` + restart Swift. **Pinned-pool canary (owner 'go' 07:07):** 0004 installed, gated build 345 `20261105-151349-e30ad80f` (upstream e30ad80) LIVE 07:15:34 — NOT benchmarked: the PREVIOUS build's trial died (`/completion: EOF`, same flake as the Oct 22/22/28 rollbacks) so the gate kept the new build. Swift up 07:16:13, `host pool: CUDA_Host memory`. 2-min canary: decode 95–116 tok/s when not sharing with a prefill, prefill ~2,000 tok/s, no crashes; copies still first-allocation (ckpt p50 134 ms, save 1,049 ms) except one load 98 ms (baseline 450). Health check 07:27, 1 h result 08:19 (crons). **Owner 07:2x: honest accounting** — `--cache-ram` must bound REAL bytes (no ×1.125, idle counts too), new `--cache-overflow evict|heap` (default evict: release idle regions, then evict oldest; heap: overflow unpinned up to `--cache-overflow-max`, default = cache-ram), throttled INF logs, pinned cap derived from cache-ram + slot checkpoint allowance. Subagent writing it as `0004-pinned-host-pool-v2.patch` on e30ad80 (no builds/GPU while the canary runs). Prompt cache eviction today = oldest entry first (pop_front, re-saved on use → LRU by last use; not frequency). Gap: gate trial EOF flake leaves builds unbenchmarked. **07:27 canary health:** decode 103 tok/s avg (57 req; baseline 81), TTFT 5.2 s, gpu0 81 %; copy p50 ckpt 6 ms (105), save 173 ms (993), load 71 ms (450); pool new 69 / reused 107 / released 18, 0 heap, 18.4 GiB pinned; no crashes. **v2 patch ready (subagent):** scratchpad `0004-pinned-host-pool-v2.patch` (7 files +826/−21, applies after 0002+0003 on e30ad80) — owners slot/cache/overflow with real-byte budgets; cache bound exact (idle cache regions released first, then oldest entry evicted via `common_host_pool_over_budget`); `--cache-overflow evict|heap` (+`--cache-overflow-max`, env LLAMA_ARG_CACHE_OVERFLOW[_MAX]); slot allowance = slots × n_ctx_checkpoints × first checkpoint real size; no fixed pinned cap; throttled INF logs. Verified: -fsyntax-only (static_assert probe on all 6 files) + `pooltest2/` harness (real pool + real server_prompt_cache vs stubs, 9 cases, ASan/UBSan/TSan clean). Untested in llama-server/CUDA; risks: synchronous cudaFreeHost when fitting the budget (~100 ms+), shared checkpoints double-counted (evicts early, never over), allowance learned from first checkpoint. **next:** after the 08:19 result, v2 canary on owner's go. **07:35 systemd-oomd killed corrallm-agent (Swift inside)** — user@1000.service memory pressure 66.76% > 50% for 20 s (Ubuntu default `user@.service.d/10-oomd-user-service-defaults.conf`); unit at 53.5G, peak 72.6G, 10.4G swap. First oomd kill since 10-01; ~20 min into pool v1, whose pinned memory shows as RssShmem (~19 GiB, unreclaimable). Swift auto-respawned 07:35:55 (cache cold again). **Pool v1 snapshot 07:17–07:44 (174 req, partly cold):** ckpt copy p50 6 ms (105), save 151 ms (993; p90 1,445 = new regions), load 100 ms (450), copy ≈0.55 s/req (≈1.4), TTFT p50 2.5 s (2.9), decode 80 (81), gpu0 75.6 % (68.7). **Done 07:5x (owner 'all 3'):** `systemctl --user set-property` ManagedOOMPreference=omit on corrallm-agent + corrallm (agent cgroup xattr `user.oomd_omit=1` verified; primary gets it at next start) and MemoryLow=8G on corrallm-agent (drop-ins in ~/.config/systemd/user.control/). Consequence: oomd now kills the next unit in the session (aw4, Claude) under pressure. **Cache fill:** night p50 35.5 GiB / p90 38.0 of 40, 13 entries (~2.7 GiB), 43 evictions to make room in 3 h; daytime lower because restarts empty it. **Next canary config:** v2 + pre-reserve (subagent adding `LLAMA_HOST_POOL_RESERVE=1`: one pinned arena of the cache budget at startup, no cudaMallocHost/FreeHost after) with `--cache-ram 24576` + env `LLAMA_ARG_CACHE_OVERFLOW=heap`, `LLAMA_ARG_CACHE_OVERFLOW_MAX=16384` (env so a rollback build ignores them). Optional (sudo, owner): raise/disable the session's oomd pressure limit. **08:01 second pressure event:** v1 pool had refilled to 43.7 GiB pinned (agent unit 72.4 GB: shmem 43.7, page cache ~26.7 mostly the GGUF, anon 1.8); tripwire (avg10 > 25 %) fired 08:01:34 at 45.7 %, 66 % at 08:02; systemd-oomd killed **aw4-testpg.service** 08:02:04 (omit on the agent moved the kill; systemd restarted testpg). Fix: `export LLAMA_HOST_POOL_MAX_PINNED_MB=24576` in Swift's cmd (config revision; pre-edit export scratchpad `cfg-cap.pre.yaml`) + Swift restart (2× SIGTERM by pid via pgrep -x + cmdline) → up 08:03:17 with the cap in environ; pressure 0.75 %, 88 GB available. Tripwire re-armed (50 min). v1 at 44 GiB pinned held for ~25 min before tipping; 19 GiB at 07:35 tipped with other demand → pinned budget must leave room for bursts. Owner considering moving other services off this box. **08:24 third pressure spike (46.6 %, no kill) with Swift at 23.1 GiB pinned:** per-cgroup PSI shows the stalls are in **aw4.service** (some avg10 16.9 % ≈ session 17.5 %) while corrallm-agent is 0.14 %; aw4 cur 15.3 G, peak 42 G, MemoryHigh 64 G (aw4-bd: lowering to 32 G on 10-15 caused 7 oomd kills during daemon handovers). Tripwire re-armed at 40 %. **Peer request (aw4-bd session, 08:1x):** set MemoryLow ≈ 72 GB on the llama-server unit, claimed owner-approved — NOT applied (peer can't grant config changes; numbers predate the 24 GiB cap); replied with unit name corrallm-agent.service, current MemoryLow=8G + omit, and the advice that MemoryLow 72 G would push reclaim onto aw4. **v2 + pre-reserve ready:** `0004-pinned-host-pool-v2.patch` updated in place (+1045/−21; previous kept as `…v2.pre-reserve.patch`): `LLAMA_HOST_POOL_RESERVE=1` → cache arena = budget pinned at startup + slot arena (slots × n_ctx_checkpoints × class size, ~2.4 GiB) at first checkpoint; best-fit 2 MiB sub-allocation with coalescing; no cudaMallocHost/FreeHost after; fragmentation → overflow policy + logged (sim: ~1 in 6 saves); pin failure → WARN + v2 on-demand. Verified -fsyntax-only + 42 harness runs (ASan/UBSan/TSan). **Proposed canary config (awaiting owner go):** `--cache-ram 21504` + env `LLAMA_ARG_CACHE_OVERFLOW=heap`, `LLAMA_ARG_CACHE_OVERFLOW_MAX=19456`, `LLAMA_HOST_POOL_RESERVE=1`; drop `LLAMA_HOST_POOL_MAX_PINNED_MB` → ≈23.4 GiB pinned static + 19 GiB swappable, 40 GiB total. **08:37–08:39 spikes** were the aw4 Claude session's gate runs (tmux scope 62 %, then aw4.service 70 %); aw4-bd now runs gates one at a time in `systemd-run --user --scope -p MemoryHigh=8G -p MemoryMax=12G`. 08:40 `memory.reclaim` 16G on our cgroup (owner-writable): unit 63 → 49 GB, pressure 68 % → 0.3 % (file cache: GGUF + build output; it also pushed ~5 GB of anon to swap). **Owner 08:4x:** aw4 manages itself (no 72 GB MemoryLow); **reserve + evict, 40 GiB fast cache.** Done: patches 0004 v1 → `patches-retired/0004-pinned-host-pool.v1.patch`, `0004-pinned-host-pool-v2.patch` installed; Swift cmd + `export LLAMA_HOST_POOL_RESERVE=1` (keeps `LLAMA_HOST_POOL_MAX_PINNED_MB=24576` so a rollback to v1 stays capped; `--cache-ram 40960`, overflow default evict) → expected ~42.4 GiB pinned static. Note 10-22 history: `--cache-ram 57344` OOM-killed 3× at anon 45–51 GB. No upstream drift → `scratchpad/trigger-on-drift.sh` waits (≤50 min) and fires the gated build. **Pool v1 capped 24 GiB, 08:04–08:41 (227 req):** TTFT p50 1.7 s (2.9), dwell 12.4 s (16.2), decode 93 (81), prefill 2.8 s/req (2.6), ckpt p50 10 ms (105), save 371 ms (993; 52 of 189 new buffers on heap at the cap), load 165 ms (450), copy ≈0.7 s/req (1.4), gpu0 69.4 % (68.7). Follow-up idea: reclaim the agent cgroup's file cache after a model finishes loading. **v2+reserve first attempt FAILED at the gate (build 346, 08:52, auto-rolled back to 345, Swift back 08:52:52):** not the pool — a reconcile race: the second trial's Process was registered 2 s before a heartbeat with no handle/loadedAt, declared vanished, dropped, and its backend reaped as an orphan 60 s later (the reserve's ~32 s pin made startup ~66 s > 60 s grace). Fixed `4098857` (in-flight spawn = claimed). Measured: cudaMallocHost 1.44 GB/s (4 GiB 2.99 s; free 1.11 s) → ~42.4 GiB reserve ≈ 32 s pin at every Swift start, ~11 s free at stop. Also `c63e113`: tool_build.runner (corrallm version); a hold on a rolled-back commit lifts when corrallm changed. Deployed 09:00 (v0.1.0-87, Swift pid kept). Retry: gated build 347 started 09:02:14 (upstream 45b6604, patchesChanged). **RESERVE + EVICT LIVE (build 347 `20261105-170258-45b6604b`, 09:06:03):** gate benchmarked + passed (prefill 2512 → 2511, decode 121.4 → 121.7; runner v0.1.0-87). Swift ready 09:07:10 (66 s start; cache arena 40,960 MiB pinned in ~31 s, slot arena 2,402 MiB at first checkpoint → 43,362 MiB pinned total). 5-min canary 09:12: pressure 0.2 %, no oomd kills, no crashes; Swift RssShmem 42.9 G, anon 1.2 G, swap 0; ckpt copy p50 6 ms / p90 11 ms, save p50 94 / p90 101 ms (baseline 993/1,530), load 147 ms; pool: arena allocs 66, fragmented 0, new 0, released 0, slot→heap 1 (first checkpoint, before the slot arena). Decode 67 tok/s / TTFT 13.8 s over 17 req = cold cache (prefill 10.3 s/req). Cosmetic: unset allowance logged as 17592186044416 MiB. 1 h result cron 10:11; tripwire to 10:07. Then owner's governor test. **09:25 spike (session 90 %, aw4.service 92 %, ours 0 %):** systemd-oomd killed aw4-testpg (09:26:00) and raglit.service (09:26:16); manual `memory.reclaim 20G` on our cgroup freed ~21 GB of model-file cache → 23 % and falling. Cause pattern: every Swift start leaves the 27 GB GGUF in page cache (charged to us) on top of 43 GiB pinned. **Fixed `8c9f363` (owner '1', deployed 10:1x by handoff, Swift pid kept):** host.Local.Start polls /health and drops the model files from page cache once it answers 2xx (stops if the backend exits); test + race detector. Applies from the next spawn. **Alternative found:** this llama.cpp has `-lm/--load-mode dio` (env LLAMA_ARG_LOAD_MODE) = DirectIO, never fills the page cache; `-lm none` (no mmap) still reads through it. Load speed with dio unmeasured. **10:04 status (09:08–10:04, 281 req):** TTFT p50 1.3 s (2.9 baseline / 1.7 capped v1), save p50/p90 118/233 ms, ckpt 6/10 ms, copy ≈0.27 s/req (1.4), gpu0 76.7 % (68.7); decode 75 tok/s and dwell 21.8 s not attributable (traffic mix); 5 fragmentation events evicted entries despite ~15 GiB free (cache used 25.8 of 40 GiB) — fix candidates: compaction or multi-extent entries. **1 h RESULT, reserve + evict (09:08–10:08, 328 req) vs capped v1 (08:04–08:41, 236) vs night baseline (02:37–05:40, 1,115):** TTFT p50 1.26 s / 1.69 / 2.91; TTFT avg 3.9 / 5.3 / 4.6 s; save p50/p90 126/229 ms / 371/1,460 / 993/1,530; load p50/p90 172/272 / 167/447 / 450/703; ckpt p50/p90 6/10 / 10/139 / 105/147 ms; copy s/req 0.26 / 0.71 / 1.42; gpu0 75.8 / 68.9 / 68.7 %; fused prefill 14,900 / 12,171 / 15,340 tok/s; prefill/req 2.8 / 2.8 / 2.6 s; decode 75 / 93 / 81 tok/s; dwell 19.7 / 12.4 / 16.2 s (decode + dwell depend on concurrency and answer length — not attributed). Pool at 10:08: arena allocs 999, fragmented 7, new/released 0, slot→heap 1, cache used 25.2 of 40 GiB, 7 entries evicted over budget (3 log lines) despite free space = fragmentation cost. Swift RssShmem 22.1 G (cgroup shmem 43 G — process maps only touched arena pages), swap 0.5 G. oomd kills since 09:07: aw4-testpg 09:26:00, raglit 09:26:16 (aw4 burst + our model-file cache; fixed by 8c9f363). Pressure now 0. **2nd hour (10:08–11:10, 324 req):** TTFT p50/p90 1.20/9.84 s (1st hour recomputed same query: 1.25/8.43; avg here = ttfb−queued−load = 3.16 s, NOT comparable to the 3.9 above, which used another definition); save p50/p90 86/167 ms; load 123/225; ckpt 6/10; copy 0.21 s/req; gpu0 78.7 %; fused 14,338 tok/s; prefill/req 2.8 s; decode 84 tok/s; dwell 18.4 s. Pool 11:13: allocs 1,987, fragmented 19 (12 in hour 2), cache used 25.7 of 40 GiB, pinned 43,362 MiB; swap 0.55 G; no oomd kills since 09:26. **Finding:** after the agent restart at 10:09:54 the adopted Swift's log no longer reaches the corrallm (primary) journal — only corrallm-agent's; `local/ckpt-compare.sh` now reads corrallm-agent. Unfixed: primary-side log forwarding for adopted backends. **Governor window (owner ran /tmp/sudo-ungovern-cpu.sh, verified 11:48:15: 24/24 performance + EPP, avg 3,768 MHz; 11:48–12:48, 435 req vs 324 in governed hour 2):** raw prefill by bucket <500 0.46 s/579 tok/s (0.31/821), 500-2k 1,225 (1,300), 2k-8k 1,482 (1,594), 8k+ 1,865 (1,831); TTFT p50/p90 1.18/5.16 s (1.20/9.84); ckpt 9/13 ms (6/10); save 89/185 (86/167); load 127/254 (123/225); copy 0.22 s/req (0.21); gpu0 68.0 % (78.7); fused 18,356 (14,338); prefill/req 1.9 s (2.8); decode 73 (84); dwell 13.6 s (18.4); token hit 91.5 % (88.2); swap hit 66 % (71). Package power: RAPL energy_uj not readable without root — unmeasured. **Read:** no gain visible; copies unchanged (pinned + copy engine, CPU clock not the limit); small-prompt bucket slower, most likely the 34 % heavier traffic on 2 slots — governor effect not separable. Fused/prefill/dwell/TTFT-p90 moves = fewer 8k+ requests, not the governor. **Owner decides:** keep or `sudo /tmp/sudo-ungovern-cpu.sh revert`. **Gap FIXED (fba4562, deployed 08:46 by handoff, Swift pid kept):** a changed patch set is drift — `emit_upstream` compares the installed stamp's `patches=` with `patch_set_hash` → `behind` + `patchesChanged` (adopted installs unaffected); test fails without the fix. First use 08:47:07: `BEHIND … patchesChanged=true` → gated build of v2 + reserve started (rebuildAt trick, restored to 06:00). Tripwire now fires only if OUR unit stalls > 10 % or the session > 70 % (aw4's bursts are aw4's; owner: aw4 manages itself). Told aw4-bd that MemoryHigh-throttled scopes add to session PSI. **next:** 09:16 PST run the script on 06:10–09:10, compare per request (night vs morning mix), then the PR comment (owner: post once with numbers; say baseline = our narrow patch; owner approves the text before posting). **risks:** new master in the same build (dense 27B; the 8 commits are Vulkan/Metal/MoE/CDNA); PR may change before merge → re-port. Drop the patch when #30683 merges (recipe will say "already" or fail).
| ◐ 1g | **LightOnOCR-3-4B vs chandra-ocr-2 — A/B done 10-09.** Registered `local-LightOnOCR-3-4B` (prithivMLmods Q8_0 + mmproj-bf16, card sampling temp 0.2/top-p 0.9, port 5812, gpu1, not in any lane; 6,215 MiB loaded). olmOCR-bench (local dataset), 10 pages × 5 categories (math skipped: its scorer renders KaTeX in a browser), same 2048-px image to both, each with its makers' prompt (chandra `ocr_layout` + its parse_markdown; LightOn empty prompt), scored by olmocr.bench.tests. **Tables 86.8 / 86.8, multi-column 73.0 / 64.9, tiny text 90.4 / 90.4, old scans 36.1 / 36.1 (LightOn / chandra); 17.1 vs 28.8 s/page, 1,201 vs 1,945 output tok/page; 0 errors, 0 truncations.** Headers/footers 14.3 / 89.3 is a CONVENTION (bench wants them absent; chandra's pipeline drops Page-Header/Footer blocks; LightOn transcribes them behind `---` rules). Harness: scratchpad `ocr_ab.py` (venv `ocrvenv`, chandra_pkg = datalab prompts/output). **Prompt variants tried 10-09 (owner asked):** the instruction "omit running headers, footers, page numbers" as a system message → headers/footers 14.3% (unchanged), others ±1 test; as user text after the image → identical 14.3%. LightOn does not follow instructions (card: trained on an empty prompt), so no corrallm prompt-appender for it. Post-strip not reliable: 35/50 outputs have no `---` marker; no positions in plain markdown. **Blocking decision (owner):** LightOn (faster, equal/better reading, keeps headers/footers) or chandra (only one that drops them)? Then switch the OCR role to LightOn (config), keep chandra registered as rollback. **risk:** 10 pages/category is small. | owner | — | — |
| ◐ 1h | **Swift `--parallel` A/B for aw4 throughput (2026-10-10 21:3x–22:1x, Swift paused, private :5899).** Replay of 3 real aw4 sessions × 10 turns (captured payloads, instruct sampling, 2 s tool delay; script in session scratchpad `par/`). Same 178k new / 805k cached tokens in every run. Natural outputs (~95 tok/turn, prefill-bound): p1 11.24 → p2 11.57 (+3%) → p3 11.92 turns/min (+6%). Forced 512 tok/turn: p1 6.62 → p3 7.90 turns/min (**+19%**), aggregate 56.5 → 67.4 tg/s. **Cost:** per-request decode 110 → 53 tg/s; ~5–25 tg/s while another slot prefills; turn p90 33 → 42 s. Swaps 30 → 3 (in p1 they caused no re-prefill). p3 at `-c 147456`: 31,122 / 32,607 MiB. Prompt-cache entries are 4–14 GiB (up to 32 checkpoints × ~350 MiB); 46 evictions / 4 h at 32 GiB. corrallm Swift scheduler is `maxConcurrent 1, maxQueueDepth 1` — would 429 a third concurrent aw4 session. **DECISION (owner, 10-10 22:0x): stay at --parallel 1** — multi-slot needs context-overflow handling (a full shared pool aborts every running request), not worth the complexity. Applied instead: Swift `maxQueueDepth` 1 → 5, `maxWait` 88 s → 12m (= 5 × p99 service 133 s; 429 chains p99 382 s exceeded agentkit's 5m RetryBudget — aw4-ab asked to set ≥ 12m or -1), `--ctx-checkpoints 8`, `--cache-ram 40960` (live ~22:0x); aw4-ab asked to keep ≥ 2 requests out (1 running + ≥ 1 queued, up to 6 streams). Target: busy 72% → ~100%, 267 → ~372 turns/h. **10-11: `--ctx-checkpoints 8 → 3`** (live 08:58; restarts 10:46, 11:57, 12:46, 13:09 reset the cache). aw4 rose to 20–30 conversations/h from ~22:00 10-10; 12 cache entries of ~3 GiB (7 checkpoints ≈ 1.75 GiB each) → 43 evictions / 4 h, misses on returning conversations 14–33/h, hit 0.92 → 0.81–0.87, slot save 1.1 s avg per conversation switch (8% of wall time, counted as busy). Speed flat across builds (tp/s 1,000–1,270, tg/s 105–115). **10-16 05:58: Swift `maxQueueDepth` 5 → 3** (owner; scheduler only, no backend restart). **10-16 09:19: `--ctx-checkpoints 3 → 8`, `--cache-ram 40960 → 57344`, temporary `--log-prompts-dir ~/.corrallm/var/swift-prompts`.** Fused prefill (cached incl.) 18–22k tp/s 10-09/10 → 9–14k since 10-11 → 3.5k 10-16 05:00; raw steady ~2k. llama-server log: 10–56%/h of requests "forcing full prompt re-processing" — they matched 10–17k cached tokens but every checkpoint sat above the match (3 slots: 2 go to the prompt end each turn, oldest evicted first). Evictions were not the cause (2 since midnight). aw4 (10-16): sessions share only ~400 tokens of prompt; compactions 0–5/h; adapts on 429; reorder-prefix issue i_1m52dzvf39hpa9w9cg59a7 filed. Swift template keeps `reasoning_content` in history by default (preserve_thinking unset). Prompt diff 09:19–09:36 (63 prompts): 53 appends, 6 new, 4 rewrites — (A) aw4 replaces an already-sent tool_response with a `[truncated event_id=…]` header 1–2 turns later (below all 3 old checkpoints → whole conversation re-prefilled); (B) new sessions diverge inside the tool list at ~5k chars. Both sent to aw4-2d. After the restart: forced re-prefills only on new conversations (lcp < 100); fused 33.5k tp/s, cache 0.95 at 09:30. Baseline 09:30–11:10 (ckpt 8; scratchpad `aw4measure.py`): 574 prompts, 12 rewrites (7.2/h), 26 new; fused 13.8k, cache 0.856; forced 83/544, 68 with lcp ≥ 1000 (948k tok). Remaining loss: llama.cpp checkpoints only at user-message starts (+ prompt end); aw4 roles share ~16k tokens INSIDE an 18.5k-token system message (tools render first, then system text, then per-session `## The issue`), so a new session of the role cannot resume. Asked aw4 to move per-session text to the first user message. aw4 landed (not live) agentkit 892bb83 (stub boundary in steps of 24), aw4 665cd21a (role-constant first, tools by name), and is doing shared-first tool order (i_1m52ykc20fhjv749gx5zhs). aw4 rebuild live 12:17 (subject in first user message, shared-first tools). 12:17–14:00 vs 09:30–11:00: forced 16% → 5% (902k → 174k tok); new-session shared prefix p50 27k → 65.5k chars; tools block identical within role (0/31 differ); BUT fused 13.4k → 7.1k, cache 0.85 → 0.72: with a 16k+ shared prefix every slot passed `--slot-prompt-similarity` 0.10, so the server kept the other session's slot (reusing only the shared prefix; tokens past match p50 993 → 5,677) and did not save it (f_keep ≥ 0.5). **14:04: `--slot-prompt-similarity 0`** (always save + load, ~1.2 s/request). Read 14:05–15:30 (cold start): fused 17.7k tp/s, cache 0.897, forced 4% (39k tok), tokens past match p50 801 / p90 9,088, all matches from the conversation's own entry; save+load avg 1.25 s/request. Sent to aw4-2d. Cache load MOVES the entry (`server_prompt_cache::load`), so a new session that borrows another conversation's shared prefix (f_keep ≥ 0.25 guard) erases that conversation's state; since 14:05 found-better loads by f_keep: < 0.75: 36, 0.75–0.9: 11, ≥ 0.9: 268 (own continuations match ~0.99). **10-16 17:0x (owner OK): `patches/0003-copy-on-partial-cache-load.patch`** — f_keep < 0.9 copies (token list + shared checkpoints; state bytes kept) and marks the entry most-recently-used; ≥ 0.9 still moves. Build b13 = upstream 6420cf5dd + 0001–0003, gate 1.00 prefill / 1.01 decode, Swift on it 17:07 (cache reset). Owner asked aw4-2d (via me) to distill its shared prefix: 74,840 chars = tools 54,563 (57 tools; descriptions 19.0k, param descriptions 17.6k, schema 17.9k) + system text 19,387 ("Reading the log" 7.3k). **Read 10-16 21:50 (0003 live 17:07; Swift restarts 17:07, 18:57 = scheduled build ea0c4c2c, patches kept; scratchpad `keepread.py`):** 14:05–17:02 vs 17:07–21:50 — fused 22.6k → 17.9k, cache 0.924 → 0.908, prefill 1.51 → 1.79 s/req, forced 3–4% → 3–5%; 109 entries kept, only 7 of 108 borrowed donors later resumed (159k tok); evictions 0 → 230 (~50/h, from 33 min after restart; entries p50 10 → 22). Kept donors are mostly finished aw4 sessions; keeping them fills the 56 GiB cache. Traffic not equal (new-token p90 4.5k → 5.2k). Owner (10-16): keep 24 h. **24 h read 10-17 21:53** (scratchpad `segread.py`, `keepread.py`, `forced.py`; journal kept only from 10-17 10:54 — `-lv 4` fills the 939 MB user journal in < 24 h): 17:07 → 21:53 (28.8 h, 9,698 req, 6 restarts at scheduled builds) fused 21.8k, cache 0.922, prefill 1.48 s/req vs baseline 22.6k / 0.924 / 1.51; per restart segment fused 19.4k–24.1k, per hour 14.5k–29.9k (baseline hours inside that spread). Journal 10:54–21:53 (10.8 h): 383 borrows, all kept; 20 donors resumed (5%, 455k tok ≈ 25 s prefill/h saved); evictions 548 (~51/h vs 0); entries p50 23–25, max 32; forced 3–6%/h vs 3–4%. **Result: no measurable gain** — the 17:07–21:50 drop was traffic, not 0003; 0003 costs evictions and a patch to rebase. **10-18 06:1x (owner): 0003 retired** → `patches-retired/`; src tree verified = 0001+0002; `--log-prompts-dir` removed from the config. Swift restarted 13:01 10-18 without `--log-prompts-dir` (last prompt file 06:58). Next: delete `~/.corrallm/var/swift-prompts` (1.3 GB, ask). **next (was):** confirm "keeping the cached prompt" lines on borrows and that the donor's next turn resumes; 2 h read of fused / cache / forced vs 14:05–15:30 (17.7k, 0.897, 4%); then remove `--log-prompts-dir` (~45 MB/h; kept through 17:07 to measure 0003). **risks:** 0003 keeps more entries → more evictions at 56 GiB; `size()` counts shared checkpoints once per entry (over-counts, evicts early). Patch-stack failure surfaces only in build history, no push — ntfy-on-failed-build proposed, owner decides. **risks:** the save+load runs even when the same conversation continues; aw4 spec-loop (i_1m533knbq5) skews the mix. **optional:** llama.cpp patch to checkpoint at the lcp of a long cross-prompt match (fixes any client). **risks:** +16 GiB host RAM; entry count at 56 GiB unmeasured. **next:** after ≥ 2 h without a restart (from 13:09 10-11): hit rate, evictions/h, save ms, active TTFT vs the numbers above. Then the 24 h read after aw4 ships ≥2-out (queue still empty: aw4 sends one at a time). **risks:** 3 checkpoints = fewer rollback points → more re-prefill on divergence (unmeasured); a turn longer than 12m in line still 429s. | — | — | — |
| ◐ 1i | **DeepSeek V4.1 Flash as a paid backend, locked down (2026-10-18).** Last 24 h of Swift traffic (8,168 req; 21.6M uncached in, 247.3M cached in, 6.37M out) prices at $7.80 off-peak / $15.60 peak (rates from third-party pages; DeepSeek page not checked). API decode 176–212 tok/s vs Swift 110; no batch discount, only cache hits + off-peak (half price). **Done (7621d79, not deployed — live daemon built 10-13):** `hard: true` limits refuse with 429 + Retry-After instead of the never-empty fallback serving anyway; `usage.prompt_cache_hit_tokens` read as cached tokens. Draft config in session scratchpad `deepseek-draft.yaml` (validates with the new CLI): credential `allow: [sk-aw4]`, $15/day + $300/month hard, 60 req/min. **next:** owner sets `DEEPSEEK_API_KEY`; deploy the new binary; check the model id via `/models`; one real request to confirm the usage fields and the `reasoning_content`-in-history rule for tool loops. **risks:** dashboard provider dialog re-save drops `allow` and `hard` (ui/src/ProviderDialog.tsx:313-330); `/v1` at llm.iodesystems.com accepts any key (`unknownKeys` open) and key names are guessable (`sk-aw4`), so `allow` is only as strong as the key string; **`claude` extension DISABLED 10-18 17:26 (owner)**: it forwarded the owner's Claude subscription OAuth token to any caller (one request ever, life-raglit 09-25); all three globs `disabled: true`, reload only, verified 404. Re-enable only with an `ANTHROPIC_API_KEY` credential + `allow` (glob-allowlist fix edaba40 needs the new binary); budgets charge peak rates (overcount ~2× off-peak). **blocking decisions:** turn on unknown-key refusal (would block `cf23e0…` = 250 req to 10-09 and empty-key callers = 61 req to 10-07); rotate keys to random secrets (needs aw4 + other clients changed); allowlist the `claude` extension. **optional:** dialog fields for allow/hard. | me, owner | paid key on a public endpoint | S |
| ◐ 1j | **Make corrallm presentable (owner, 10-19).** Done: heat/room/weather/Home Assistant/BTU removed (9b7ec4e, −2.1k lines; a stored `thermal:` key now loads with one WARN and is dropped on next save). Add model by kind — Remote API / Local server / Local process (4f61620, fbdb892); remote = `addRemoteModel` (c2d41a5): base URL, model id, stored or new key, allowlist, hard $/day and $/month, per-1M prices → extension + provider + credential + model + commandCosts in one edit. Verified end to end on a sandbox daemon (scratchpad `devhome`, :6502, vite dev :6503): stored YAML correct, non-allowed caller refused 503. Provider edits keep allowlist/limits/extra headers. `corrallm config secret set|list` (21c2139). Copy + nav pass (ac45a23): plain sentence-case headings, explanations in info tooltips, Bench under Advanced. OpenAI→Anthropic Messages shim with prompt caching merged (51142ad; `proxy.api: anthropic`, optional `cacheTTL: 1h`; fake-server tests only). Caller corrallm key no longer forwarded upstream (ea6e4cc). **Live 10-19 20:11 (c2b4fed).** Found on deploy: credential headers were never `${NAME}`-expanded (Candidate.Target, proc EnsureReady, catalog, virtual pools) — every credential-keyed remote sent the literal reference (93aa798, c2b4fed). Fireworks 1017 live as `fireworks-deepseek-v4p1-flash-1017`: `allow: [sk-aw4]`, $5/day + $50/month hard, 30 req/min, $0.30/$0.006/$1.20. Verified: reply ok; repeat of a 3k-token prompt 2,902 cached, $0.000084 vs $0.000924; `dun` refused 503. Scheduled llama.cpp build 20:05 failed: upstream #30666 (SWA checkpoint invalidation, n_prefix erase rule) touched 0001's hunk; #30137 still OPEN. Rebased 0001 (kept `**it` + upstream condition; old copies in scratchpad `0001/0002.pre-30666.patch`), 0002 applies on top unchanged; manual build b2 started 20:24. HA_TOKEN removed. Second polish pass (9b95078): tok/s units, one-line model names, plain warnings, idle-caller filter, Placements, Machines pool-label bug (localServer with several servers) — deployed UI-only 20:3x and checked live. 10-20: config notes stripped (archived `~/.corrallm/notes-archive-20261019.yaml`), model-id autocomplete from the provider's /v1/models (a1a591e), viewers get hashed keys and no payloads/logs/raw config (0b0c657). Remote speeds (eebd65d): Fireworks timing headers or the proxy clock fill tok/s, `activity.speed_source` says which (UI `~` + tooltip); allowlisted upstream headers stored with the payload; verified live on Fireworks streaming + non-streaming. Latest benchmark on Info + compare-with-model on the Bench tab (live, browser-checked). Bench history is keyed by served name: Swift's current name has no run; its history sits under `Qwen3.8-27B` etc. Bench on Fireworks first failed: 33 × refused by the `allow: [sk-aw4]` credential (bench runs under a minted `bench-<hex>` key; nothing reached Fireworks). Fixed (see git log 10-20): the running bench's key and an admin dashboard session pass credential allowlists (spend limits still apply; not under --insecure); refusal is 403 now. Re-run started 07:16, requests 200. Provider usage policy (owner ask 10-20): calendar-day/calendar-month spend windows (falloff "$50/month" allowed ~$100 per calendar month); remote 429/503 → pause (Retry-After, else 1 min / 15 s), Retry-After filled for the caller, spill to the next candidate, `upstream 429` rows; ntfy alerts on refusal streak start/end, hard spend cap, `x-ratelimit-over-limit: yes` (`CORRALLM_ALERT_NTFY` in `~/.corrallm/application.properties`); provider x-ratelimit-* headers shown on Budgets. Fireworks docs: 6,000 RPM account, adaptive per-model TPM, Tier 1 = $50/month account cap (pauses the account), 503 load shedding; batch 50% off via a separate jobs API (not supported); no off-peak; no streaming surcharge. **risks:** Fireworks has not yet sent a real 429/503 or its documented TPM headers — paths tested on fakes only; spill test relies on round-robin order. Deployed 10-20 07:55 (incl. fix: config reload now re-seeds limits — before, an edited cap waited for a restart); Fireworks caps now calendar-day/month (started at $0: the ~$0.15 already spent this month is not counted). ntfy test push 200. Bench Fireworks 1017 (run 20261020-071642, $0.12): chat 89% 32/36 vs Qwen3.8-27B (08-14) 76% 26/34 — Qwen's extra fails are 3 OCR probes Fireworks skipped (no image input) + codex-plan-2-cache. 20 × our own 429: the remote model has 1 slot. Fireworks concurrency 1 → 8 and soft req/minute 30 → 120 (10-20, owner: "what's reasonable"); verified 8 parallel, 0 ms queued. Add model defaults remote models to 8. Fresh install could not add a local process (owner 10-20, GitHub build): no server existed for this machine, and the first model under a missing `local` provider was refused. Fixed: Server list offers "this machine: add <hostname> (pools)" — `addLocalServer` sizes it like enrollment, one pool per GPU bound by UUID, largest = gpu0 (a guess at CUDA0; notes say check); the first local model creates the provider. Verified on an empty sandbox (browser, add → stored → listed). Pushed 10-20 (b2f92d1); not deployed live. Bench run totals (owner 10-20): turns, total/peak context, final context (each conversation’s last-turn context, summed; conversations split within a head key where the message count drops), cache %, processed, generated, thinking tokens + % of output, thinking level (request params, else launch flags, else "model default"), tps (uncached prompt/s), tfps (all prompt incl. cache/s), tgs — from the proxy's own rows (bench- key, model, run id → publish time); on the model Compare (with relative Δ), the Info card, the Bench leaderboard and per-model history. Checked in a sandbox with a copy of the bench rows. Found: llm-bench's own totals for Fireworks runs are ~2–3× the proxy's (GLM: 495 turns / 2.16M prompt vs 149 requests / 757k); local runs match exactly. Cause found 10-20: the proxy lost ~2/3 of streamed requests. agentkit stops reading at the finish+usage chunk; Fireworks sends [DONE] later; the proxy's write fails, ReverseProxy panics http.ErrAbortHandler (net/http logs nothing), and everything after ServeHTTP — cost, `quota.Charge`, metrics, the activity row — was skipped. Fireworks' own billing API (`/v1/accounts/carl-uxzojvzct6oj/billing/summary`, `usageCosts:query`) matched llm-bench exactly: billed $0.72 this month vs $0.22 recorded; GLM run $0.243 vs $0.097. Fixed: abort caught, request metered + logged (`stream cut: the caller hung up`), then the abort re-raised. Also `/upstream/<model>/` refused for remote models (it skipped allowlist, limits and log). Ledger still holds the undercount until it rolls (calendar-day resets 00:00 UTC; month carries ~$0.15–0.62 less than billed). llm-bench `retries429` per stage is a process-global delta (over-counts under concurrency) — not fixed. **Deployed 10-20 ~20:5x (e9ee20a)**; checked live: bench totals served, `/upstream/` → 403 for Fireworks; hung-up-stream logging not yet seen live. Reconcile job → 1k. **risks:** proxy-clock prefill includes network + provider queue (lower bound); UI only checked on the sandbox, not the live config; the shim has not touched Anthropic for real (no API key). **optional:** shared table/dialog components; split model.tsx (2.8k lines). | me | owner ask | M |
| ◐ 1k | **Restarts without downtime (owner 10-20).** Found: a primary restart kills every model, agents included — shutdown unloads all, and on return ReconcileAgent reaps whatever the empty table does not claim (`internal/proc/reconcile.go`); an agent restart kills its own (Shutdown + reap of `supervised.json`). Decisions (owner): only loaded MODELS outlive restarts; jobs (bench, builds) die with their starter and are rerun; agent = minimal process supervisor, no decisions; blue-green for the primary. Assumed (owner said "go" to the recommendations): agent self-updates only on protocol-version change; on this box the primary dials models on loopback directly. Slices, each in its own worktree via subagents: **(A) ✅ live** (8a8651d..b530b0c): agent records id/key/model/cmd/port/log/process identity in `supervised.json`, adopts full matches on start (`internal/agent/reap.go` judge/Recover; Linux /proc, darwin ps; Windows not), logs to `<agent dir>/logs/<id>.log` (32 MiB cap), Shutdown leaves backends (full stop: `--stop-backends-on-exit` or SIGUSR1), `service install --agent` unit with KillMode=process, self-update only on protocol change, tool runs kill their process group on cancel (was: only bash died); primary leaves agent backends at shutdown, holds spawns per agent server ≤90 s until first reconciled heartbeat, adopts on same key+cmd+port+health, same-machine agents dialled directly (`config.SameMachine`). Sandbox-proven: primary restart (same pid, no duplicate), agent restart (request served during downtime), changed cmd reaped, unload stops. **risks:** a model loading > 60 s grace from a previous primary is reaped; per-card VRAM falls back to aggregate on agent servers (box1 has 2 GPUs); adding an agent binding needs a primary restart. **(B) ✅ live** (90b7aa5, dba1876): side table `activity_inflight` written after admission, deleted with the final row in one transaction; startup `SweepInflight` turns leftovers into status-502 "cut: corrallm restarted" rows (no tokens/cost); ~30–130 µs/request. Blue-green must scope the sweep (else the new process cuts the old one's live requests). **(C) ✅ live** (01:04:58 10-21: month ledger raised to billed $0.72; drift ntfy sent) (8b10c4a..c52a7ce, merge 99aec5c): `internal/billing`, auto for providers on api.fireworks.ai (kill switch `CORRALLM_BILLING_RECONCILE=off`), 1 min after start then hourly, current UTC month; `provider_billing` tables; credential calendar-day/month USD windows raised to max(recorded, billed) (`Ledger.RaiseCalendarFloor`, never lowers; falloff windows skipped); ntfy once per drift episode (> max($0.05, 5%)); `GET /api/v1/billing` + Budgets table. Live read-only check: $0.7214 billed this month. **risks:** prov:/global scopes not floored; multi-credential providers can't attribute recorded spend; alert state in memory (first deploy alerts once on the $0.50 gap); SCOPE SELF sees only this key's user. **(D) ✅ live** (29b2d31..a50b623, merge on main 10-20): `corrallm service upgrade` → SIGUSR2; old process execs its own binary path with the listener (fd 3) + control socket (fd 4); new sends MAINPID+READY, then old stops accepting (listener closed, keep-alives off; not http.Server.Shutdown — it dropped 1–2 per 3k) and drains (no spawn/reap/jobs, bench cancelled, SSE closed, unadmitted requests forwarded with body). SQLite busy_timeout/_txlock=immediate per connection; ledger writes deltas, memory = max(own, stored), resync 2 s; new process holds admission until old reports slots, counts them (`SetForeign`); inflight markers carry owner pid+start, sweep cuts dead owners only. Agent backends adopted at once (`ListBackends`); LOCAL backends are old's children → stopped when idle, new cold-loads after. Unit: Type=notify, NotifyAccess=all, TimeoutStartSec=600, ExecStop waits for MAINPID (alien main pid otherwise gets TERM+KILL together). `bin/deploy` upgrades on a notify unit; exit 3 (new binary won't start) aborts; else falls back to restart; `--restart` forces. Sandbox (a)–(f): 1,866/1,866 OK across handoff, rows = requests, ledger = row sum, 1-slot backend never 2, bad binary → exit 3 old keeps serving. Also fixed: bench watchdog test race (1b5a18a). **risks:** queued request in old keeps it alive until served; local models reload every deploy until (E); agent adoption during handoff + websocket forwarding + macOS untested end to end; stop during overlap cuts old's requests; `$XDG_RUNTIME_DIR/corrallm-handoff-<pid>.json` never cleaned. Deployed 10-21 01:03 (c0f55b7) by one restart after installing the notify unit (old unit: scratchpad `corrallm.service.pre-notify`). **(E) ✅ live 10-21 01:16** move box1 under a local agent (live change, owner OK at the time). Blockers FIXED + merged 10-20 (aa67085..e5118c0, merge 650dcf7; sandbox with a real agent: both cards in heartbeat, pool tags, 5090-keyed profile used, gpu0 over-admit refused; additive wire `capacity.gpus` + `memoryByDevice`, no protocol bump — an OLD primary 422s a NEW agent's heartbeat, so deploy primary first). Were: agent reports only card all[0] (3080 here); `RemoteHost.MemoryOnMiB` always errors → no per-card process memory; `deviceNameFor` files every box1 profile under the 3080 while `tuneCmd` reads the real card; `foreignUsedLocked` charges the 3080's usage to the 5090 pool gpu0; dashboard per-card bars skip agent servers; handoff skips the local-children hold for a server that turns agent-bound. Runbook: agent dir `~/.corrallm/agent/` (binary copy, agent.yml 0600, `selfUpdate: false`, addr 127.0.0.1:6510), token via `config secret set BOX1_AGENT_TOKEN` + `servers.box1.agent.token: ${BOX1_AGENT_TOKEN}` (credential store is read only at serve start → needs restart/handoff, not SIGHUP; SIGHUP keeps a memoised local host), unload box1 models first, then handoff/restart. Agent backends do not get `application.properties`/`secret.properties` env (no box1 cmd uses it). **risks:** KV-size log parse via polled ring may race `measure()`; `validate` with unresolved token unchecked. Live proof 10-21: agent unit `corrallm-agent` (`~/.corrallm/agent/`, 127.0.0.1:6510, selfUpdate false, token = credential `BOX1_AGENT_TOKEN`); config load + handoff → old drained Swift, new held spawn until GPU released, spawned on agent, ready in 7 s; 2nd handoff → adopted, Swift pid 1061938 unchanged; `systemctl --user restart corrallm-agent` → adopted, same pid. Residency tags 5090→gpu0, 3080→gpu1. Observed: gpu0 reservation = configured 31000 MiB although log says measured 29210 used (not checked whether pre-existing). Agent binary update = copy `~/go/bin/corrallm` to `~/.corrallm/agent/` + restart agent (bin/deploy does not do it). **(F) ✅ live 10-21 01:24 (f5b864b)** bench priority (owner 10-21: contention changed scores → priority; reserved slot only if needed): Swift run 20261020-223350 took 2h28m for ~10 min of slot; cache reuse + decode speed unaffected; 12 stages aborted by the 60 s stall watchdog, each a request queued ~60 s in corrallm (~9/13 failed probes) → no reserved slot. Done (f926e97..12fe86a, merge 196acff): the corrallm-started bench's key (`BenchRunner.IsRunKey`) heads the admission queue (no preemption; maxQueueDepth counts only priority waiters for it); stall watchdog asks `GET /api/v1/active` (new `stateMs`) and does not abort while queued/loading; a client hang-up while queued is 499 not 429 queue-timeout; overhead query no longer uses the cancelled combo ctx. Sandbox-proven (queued 96 s passes, true hang aborted at 65 s). `bin/deploy` now rebuilds `local/bin/llm-bench` (was Oct 1) and updates + restarts `corrallm-agent` (backends kept). Deploy by handoff verified: Swift pid unchanged through primary handoff + agent binary update. **risks:** a bench run from a shell with its own key gets no priority; two concurrent combos of one model can't tell their requests apart (stall caught late, never falsely); not yet observed on a live bench. **(G) ✅ live 10-21 01:42 (06a70bc)**: handoff forward race — a forward could land back on the old process's still-open listener, be refused (ErrDraining) and recorded 499 while the caller got an empty 200 (one live life-ragli request lost 01:18:07); fixed: StopAccepting before SetSuccessor/Drain, an unhandable request → 503 Retry-After 1 + one row (37bb1cd); drift alert persisted in `billing_alert` (alerts again on new period, drift ≥ 2×, or after clearing) — verified live: handoff at 01:43 sent no repeat; staleness scan skips `.claude/`, nested repos, _test.go. **(H) ✅ live 10-21 02:11 (b676e3d)**: real cause of the failed reload was a ≤10 s-old agent capacity reading still holding the trial's 29 GB as foreign — an agent backend's exit now refreshes capacity before it is reported (`/agent/v1/capacity`, `Capacity.MeasuredAt`); trial teardown waits + SIGKILL like eviction; make-room spawns only after evicted backends exit (local too); reload after build benchmark retries 2–30 s on no-capacity; a measurement without ctx/KV keeps the stored profile; forwarded rows carry the old process's wait (`X-Corrallm-Handoff-Waited-Ms`, trusted only with a per-handoff token). Deployed by handoff, Swift pid unchanged. **(I) ✅ live 10-21 02:19 (491e5a8)**: adoption measured before the agent's first heartbeat → `deviceNameFor` fell back to local probe index 0; now an agent server with no report resolves to "" and adoption measurement waits ≤3 heartbeats for the report (`reconcile.go:254`); bench plan + profile publish use the pool's card. Stale `RTX 3080·Swift` profile entry left in vram-profile.json as dead data (lookups are by the pool's card). Live after deploy: handoff, Swift pid kept, both profiles unchanged. H verified live 02:15: reload after a build benchmark succeeded at once. Not fixed, owner call: after a drain the old process closes a keep-alive connection once the in-flight response ends — a client that reuses it at once (Python http.client) gets a broken pipe and no row. Deploys also kill a running tool build (policy: jobs die with their starter); the new process re-runs it. Observed 10-21: llama.cpp `rebuild: true` on `ref: master` rebuilt at 01:05, 01:44 and 02:12 — each build benchmark takes Swift down ~1.5 min (DECIDED 11-05, see 1m: one attempt a day at 06:00). `modelDevice` (slot tuning) still falls back to the local probe for an agent with no `devices:` (the Mac) — changing it changes tuning (owner call). **risks:** an adopted-but-wrong process holding tens of GB untracked; duplicate spawn if hold-before-spawn misses; extra DB write per request (B). | me | owner ask | L |
| ◐ 1m | **llama.cpp builds once a day at 06:00, hold + banner (owner 11-05).** Was: rebuild on any drift at each 6 h check → ~4–6 builds/day, each pausing Swift ~2.5 min for the benchmark (11-05 02:31: 2 min 26 s down, 4×429 to one caller, 0 errors). Owner: no quiet hours; 06:00 is the one churn a day; bad build (incl. a config the new build rejects) → roll back to the last good build, log, and the next day takes a newer commit. Done (583ac51, f64a357, deployed 05:59): `tools.<t>.rebuildAt: "HH:MM"` (local; validate needs rebuild: true; stored in the tool's rest JSON, no column) — scheduled build only within 1 h after the slot, once per slot (store's newest build start ≥ slot, or in-memory); the slot also makes the check due. A commit whose build FAILED is held (newest build failed + its stamp head = upstream head) with or without rebuildAt; lifts when upstream moves; manual builds never held. Failed builds now keep their stamp; `TOOL BUILD FAILED` error log line. UI: warning banner on every page for 24 h while a tool@host's newest build is failed (toolBuildHistory, 60 s poll), link to the machine's Tooling tab. Live config: llama.cpp `rebuildAt: "06:00"` (config load 06:00:4x, revision recorded; pre-edit export in scratchpad). Tests: slot wait/once-per-slot/store-remembers/hold+lift, each guard mutation-checked; config validate + RebuildSlot; configdb round trip. **Assumptions:** "last good" = the build active before the attempt (what rollback already used; every active build passed the gate or predates it); rollback stays manual-free. **risks:** banner look NOT browser-checked (extension unreachable, headless Chrome hung) — only its GraphQL data verified on a sandbox; a daemon down 06:00–07:00 skips that day; an interrupted build uses up the day's slot; hold is by commit only — after changing patches on a held commit, build by hand. **11-10 failure (build 352, 90e3841d9):** not the build. Trial 1 (current build) ignored SIGTERM past the 10 s grace and exited just before SIGKILL. The agent answered "no such process", and `reapGroupWithin` returned without waiting for the exit and a fresh capacity reading. Trial 2 (new build) was refused "not enough free capacity on gpu0" 6 s before gpu0 was free, so the build was rolled back. Fixed in v0.2.2 (f366a61): a failed SIGKILL still waits; the trial retries a room refusal (errProbeNoRoom, 2–30 s). The hold on 90e3841d9 lifts when master moves. Swift ramUsage gpu0 31000 → 31800 MiB (owner 11-10; measured 31,716; gpu0 usable 32,095), live 11:52 PST by reload. **next:** 11-11 06:00 run. **optional:** edit rebuildAt in the Tooling tab; ntfy on rollback. | me | owner ask | S |
| ✅ 1l | **Non-ECC memory refresh (owner 10-21) — live 07:55 (56b09de, handoff; Swift pid 1682291 kept).** Measured: `nvidia-smi` ECC mode `[N/A]` on the 3080 and the 5090, no counters; `/sys/devices/system/edac/mc` empty → system RAM non-ECC. Owner's "30+ flips/month" figure not verified (no public GDDR7 rate, no counters here). **Owner rule:** a model on a non-ECC pool not (re)loaded in 48 h is reloaded; every load reads from disk. **Shipped:** ECC per pool (`ecc`/`eccSource` on `/api/v1/overview` pools; nvidia-smi + EDAC detect, agent `capacity.gpus[].ecc`/`hostEcc`, override `servers.<name>.ecc: {pool: true}`); `residency.nonEccMaxAge` (empty = 48h, "0" = off); 10-min check via the tool-bench reload path, defers during bench/handoff/load/drain; a request arriving during the refresh drain waits instead of 429; load time = agent-reported backend start (Swift `loadedAtMs` = 02:21:55 = `ps lstart` 02:21:54, kept across the handoff); `posix_fadvise DONTNEED` on .gguf/.bin/.safetensors args + split shards in `host.Local.Start` (primary and agent). **Verified live:** box1 pools gpu0/gpu1/system `ecc:false detected`, Mac `unknown`; eviction on the real ext4 disk: Qwen3.5-0.8B gguf 795M cached → 0 (fincore). **Not yet seen:** a refresh firing (first due ~10-23 02:22 unless a llama.cpp rebuild reloads Swift first); the eviction log line at a real spawn. **risks:** while llama.cpp `rebuild: true` on master stays, Swift reloads several times a day and the rule rarely fires; cold read adds load time (~21 GB); Mac counts as non-ECC; a drain still running after 30 min abandons the refresh (model returns on next request). |
| ✅ 1m | **Add this machine: probe, then an editable form (owner 10-21) — live 09:47 (65dd0e2).** Was: one click wrote pools at full card/RAM size, no reserve. Now: probe proposes pools + card binding + ECC + reserve = in use by other processes now (own local backends excluded; agent-run ones are not) + buffer (GPU 1 GiB/card; system max(4 GiB, 10%)), rounded up to GB; `addLocalServer` takes an optional edited body (422 on bad values); "this machine: add…" opens a form (size/reserve in GB, live budget, card, ECC). Also fixed: since box1 moved under a loopback agent the probe offered to add this machine again — a loopback agent now counts as this machine (`existing: box1` live). **Verified:** form rendered in headless Chrome against a throwaway `--insecure` instance on 127.0.0.1:8199 with an empty home. **Found while verifying, fixed, live 09:53 (371fa74):** (1) the deploy restarts the agent while the new primary adopts; the attach failed and the primary sent Swift a reap (failed only because the agent was down) — unreachable/unhealthy matches now get 60 s grace from first sight (f2d056a); (2) a spawn newer than the heartbeat report was declared vanished, then reaped as an orphan: killed the 09:48 llama.cpp build benchmark's trial (`/completion: EOF`, build 9febe63d unbenchmarked) — spawns get 60 s grace (371fa74). Both have regression tests that fail without the fix. Post-deploy handoff: Swift adopted, reaped 0, vanished 0. **open:** agent enrollment still writes full-size pools with no reserve; `mutateConfig` turns every in-edit error into 400; build 9febe63d — not checked whether it is retried. **assumption:** buffer sizes chosen by Claude, not the owner. |
| 2 | P50: create the HA mean-of-six-thermostats helper; I point `roomEntity` at it | owner, then me | Heating saved is decided by the whole house, not the office | 5 min |
| 3 | **Decode is not fully back.** Live tg 91–100 tok/s since the fix (10-06 10:00–14:00) vs 104–110 before 10-05; prefill is back (1,030–1,200 vs ~1,000). Compare per context bucket (prompts ran larger: 28–48k vs 26–34k) before calling it a regression. | me | Only open question on production speed | 30 min |
| 4 | Route `corrallm tools build` (CLI) through the daemon, or refuse it while the daemon is up | me | The CLI skips the start check AND the benchmark; it is the path used all through P51 | ½ day |
| 5 | Prove the rollback path live: `tools bench <tool> <id>` (benchmark an installed build against the active one, no build). First use: feed it the kept CUDA 12.4 build `165418-a7fb71fa` — expect a rollback. Also useful for manual A/Bs. | me | P52's rollback is unit-tested only | ½ day |
| 6 | Benchmark drain wait: up to 15 min of 429s behind a long generation. Option: skip the benchmark (build stays inactive, retry next check) when production is mid-request. | me; owner picks the policy | Bounded outage per build | 2 h |

Not triaged up: build settings as config data (owner raised; not chosen) and the CUDA blocking-sync
patch (declined) — both in [`icebox.md`](icebox.md).

**Open work is §6:** P38 (ephemeral machines), P37 (warning controls), P36 (true costs), P35 (the
corral layer), P31 (disabled), P34 (residency queue), the Lenny leftovers, P21c (budget
granularity), the trial spawn + add-model form, the wait estimate, `host.Remote`, and OSS
follow-ups. Parked on hardware: §9.

**Numbering.** Git history is authoritative for phase numbers. A second, dashboard-flavoured
series was written into the old roadmap under numbers that collide with it (P15a/P15b, P17–P21);
those trees are archived in `done.md` § Dashboard & observability under descriptive names.
**Next free number: P54.**

**Deviations from the original design:** (1) UI served from `--web-root` dir, not `go:embed`
(matches redline2); (2) live events use **SSE**, not WebSocket (server→client only, no
dependency, EventSource auto-reconnects — subBroker fan-out preserved). Store is minimal
(activity log + rollup query); no sqlc.

---

## 0. Working this plan

This file is the single source of truth for status. Keep it honest and current —
update it in the **same commit** as the code it describes.

**Status marks.** ◻ todo · ◐ in progress · ✅ done · ⏸ parked · ❓ blocked.
A slice is ✅ **only** when its functional unit meets the Definition of done below — and a
✅ slice does not stay here: it moves to `done.md` in the same pass.

**Four files.** `plan.md` = current state, active work, conventions ONLY.
`done.md` = the archive of finished trees, kept for evidence and traps, never a to-do list.
`icebox.md` = deferred, opt-in next-steps. `open-questions.md` = decisions that need the USER,
and **only while they are open** — a resolved question is deleted from it and its answer written
into the plan item that needed it. **Phase numbers come from git history** — next free is P39.

**Re-check a question against the box before you ask it.** On 2026-08-24, six of eight standing
"user decisions" turned out to be already answered by the running system, the migrated config, or
a comment in the code. Verify first; a decision list nobody prunes hides the ones that are real.

**A phase is a functional unit.** Each `Pn` is an independently shippable slice: it
compiles, its behavior is tested, and the engine still runs with it landed. Don't
start `Pn+1` until `Pn` is ✅. A phase too big to land at once → split it into
sub-units (still each a green, tested commit), not a half-done checkbox.

**Definition of done (per functional unit) — all must hold before ✅:**
1. `go build ./...`, `go vet ./...`, `go test ./...` green; `gofmt -l` reports nothing.
2. New behavior has tests: a unit test for logic, an integration/e2e test for any
   request-path change. A bug fix lands with the regression test that catches it.
3. UI changes: `bin/gen` re-run, `tsc`/eslint clean, the SDL snapshot committed.
4. This plan updated **in the same pass**: the finished tree moved to `done.md` with its
   commit hash, a one-line pointer left here only if something still depends on it; resolved
   decisions moved to `done.md` § Resolved decisions; new discoveries filed (rules below);
   the §Status block synced. A stale plan is worse than none.

**Quant / engine evaluation standard (owner 2026-11-15).** A speed claim for a new quant, kernel or engine
counts only if it passes, on OUR traffic, against live Swift Q6_K_S:
(1) KLD + top-1 agreement vs Q6 at 32k AND 64k context depth on replayed production prompts (report mean, p99,
and top-1 on code tokens; short 512-4k wikitext runs do not count); (2) reasoning tokens per task + task success
in a short aw4 A/B (a worse quant that thinks longer is slower per task even at higher tok/s); (3) MTP acceptance
rate in production as a free drift signal. Throughput is judged as total output and time per task, not per-stream
tok/s. A failure on (1) ends it; no deploy on speed alone.

**Committing.** Conventional commits. Scaffolding and implementation are **separate**
commits (`chore: scaffold X` then `feat: X`). Commit each functional unit on its own —
never batch unrelated phases. The plan-doc update rides with its phase's commit or a
trailing `docs(plan):` commit (as the P0–P5 history shows). **Don't push unless asked.**

**Every active slice in §6 carries:** **next** (the next concrete step) · **risks** (what
could go wrong / what is untested) · **blocking decisions** (a call the USER owns — name it,
surface it, don't guess) · **optional extensions** (nice-to-haves explicitly out of scope).
Record assumptions so they are catchable.

**Filing new work as you discover it — put it in exactly one place:**
- Needed for the *current* slice → add a sub-item to it and do it.
- A follow-on something active needs → a new **§6** slice with its own next/risks.
- Improves the product but nothing active requires it → **`icebox.md`**.
- Out of scope until much later → **`icebox.md`** § Deferred.
- A shortcut / known gap in code already shipped → **§7 Known gaps**.
- A decision only the user can make → **`open-questions.md`**, AND named beside the work in §6.
  When it is answered: write the answer + its evidence into the §6 slice, mark that slice
  **decision resolved**, and DELETE the question from `open-questions.md`.

---

## 1. Vision

One control plane that "herds" many LLM backends — local processes it spawns and
remote/paid endpoints it forwards to — behind a single OpenAI-compatible surface.
It decides **who gets served, on which backend, at what quality, and at what cost**,
under contention, per caller identity.

It must support the full set of fairshare semantics (the "farewell post"):

1. **Lane priority** — higher classes move ahead; may preempt lower (interrupt optionality).
2. **Constrained throughput ratio** — under capacity pressure, weave admission by identity weight.
3. **Unconstrained / cost-shaping** — mostly TCO/$ shaping; always emit backoff info.

…across two cost dimensions (**request count** and **time-in-request / request cost**),
plus **load-spreading** (local saturated → spill to remote → spill to paid) and a
fourth saturation exit we surfaced: **service-quality degradation** (serve a smaller/
cheaper variant).

The engine is one pipeline; every flavor above is a *configuration* of it.

---

## 2. Stack (mid-weight reuse of redline2 patterns)

| Layer | Choice | Why |
|---|---|---|
| API | **Huma + gwag/`gat`** | one Go handler → REST + GraphQL (+ gRPC later). The "register once, typed everywhere" loop. |
| UI client | **graphql-codegen + graphql-request**, `gql` tagged templates, graphql-eslint | typed React call sites from the dumped SDL; no hand-written DTOs |
| Frontend | **React 19 + Vite + TanStack Router/Query + MUI** | matches redline2; file-based routes |
| Store | **SQLite / embedded** (config in YAML), metrics = in-mem ring + persisted rollups | a proxy is mostly stateless; no Postgres |
| Codegen | single **`bin/gen`** orchestrator (sdl dump → graphql-codegen → lint) | offline, deterministic |
| Config | YAML primary (llama-swap-style), layered `.properties` for secrets/env | operator-friendly |
| Dev | air (Go) + Vite, proxied; UI `go:embed` in prod binary | single binary ships the UI |

`gat` decode: register a handler with Huma once; `gat` projects it to GraphQL/gRPC,
`dump-graphql` writes a committed SDL snapshot, codegen turns it into a typed TS client.
That handler→typed-call-site loop is the redline2 pattern we're carrying over.

---

## 3. Core concepts

### Served name → model (pinned) or lane (fallback) — schema v2 (P14)
A served name (what clients put in `"model"`) is either a **model** — exactly one
serving path — or a **lane** — a named, ordered fallback list over model names:

```yaml
model:
  cmd?:   string        # spawn it (local; proxy is the port it binds) — XOR standalone proxy
  proxy:  number | "host:port" | { host?, port?, headers? }   # forward target
  type:   string        # cost class: chat | embed | openrouter | … (keys into commandCosts)
  quality: int          # relative quality rank (higher = better)

lanes:
  <name>: { members: [modelName | {model, sticky}] }   # fallback order, best first
```
- `cmd` present → spawn + health-check + proxy to local port; absent → standalone proxy
  model (remote/paid; no residency knobs). `headers` → auth for remote ($) endpoints.
- Same weights via two paths = two named models, composed in a lane.
- **Fall-through** (overflow *and* degrade) = requesting the LANE name; a model name pins.
- **Round-robin within the same `type`** (cost-equivalent); **quality tiers ordered best-first**.
- A lane member's `sticky` overrides the model's own when the lane's request loaded it.

### Cost model — everything resolves to $
```yaml
costPerKwh: 0.14          # configurable; converts local energy → $
costBaseline: anthropic-sonnet  # optional: which paid type the dashboard's
                                # "would have cost" compares against. Unset →
                                # the CHEAPEST configured paid type, so the
                                # claimed saving is a floor (P36).
commandCosts:
  local:  { generateWattsPerToken: 0.9, processWattsPerToken: 0.3 }   # → kWh → $
  claude: { extract: { costFactor: 0.8 } }                            # $ from response usage
```
- **Local** cost = (gen_tokens·genW + prompt_tokens·procW) → kWh × `costPerKwh` → $.
- **Paid** cost = extracted usage × `costFactor` → $.
- **Which kind a row is** is resolved from the served model's type, not stored:
  energy-priced + a model corrallm runs = electricity; a type with per-token rates = a
  provider's bill; energy-priced + a host we do not run = **unattributed**, which is a config
  gap rather than a reading (§7). `internal/api/costkind.go`.
- **Swap/load** cost = load energy → kWh × `costPerKwh` → $ (plus latency, a scheduling input).
  Charged to whoever triggered the load (or amortized across the coalesced batch).
- Two *uses* of cost, kept distinct:
  - **Share currency** (fairshare ordering): default **request-count**; per-group override to `dwell` or `cost`.
  - **Cost/$ ** (TCO limits, budgets, cost-shaping, reporting): always computed via the above.

### priorityGroup — the single policy unit
A key maps to exactly one group. The group bundles all policy:
```yaml
priorityGroups:
  interactive:
    weight: 10                       # share under contention (in share currency)
    shareCurrency?: requests         # optional override of global default
    interruptible: false             # may a higher group preempt it?
    onSaturated:                     # per backend-type stage policy, walked along the list
      local:  { preempt: true, then: fallThrough }      # take a local slot, else move on
      claude: { spill: true, limits: { cost: "$20/hr" } }# may use paid, budget-capped
      default: reject
  batch:
    weight: 1
    interruptible: true
    onSaturated:
      local:  { queue: true }        # wait for local capacity only
      default: reject                # never spends money
    limits: { dwell: "600s/min" }    # group-wide TCO cap (in addition to per-type)
  default:                           # global default lane for unkeyed/unlisted callers
    weight: 1
    onSaturated: { default: reject }

keys: { aw3: interactive, ragtag: batch }
```
`onSaturated` exits (composable, per type): **preempt** (cancel a lower interruptible
group's slot) · **spill/fallThrough** (advance to next backend) · **queue** (wait + Retry-After)
· **reject** (429). Over-budget (a `limits` cap) feeds the *same* sequence — it's just one
more reason a stage fails and we advance/queue/reject.

### Servers, residency & swap — the resource layer
Beneath scheduling sits **residency**: which models are *loaded where*, bounded by host
capacity, with swap cost and stickiness shaping load/evict decisions. Scheduling decides
*who/where*; residency decides *what's warm*. The two interact every request.

Capacity is a **vector over named memory pools** (each GPU's VRAM + system RAM + …), and a
backend draws from several at once (CPU/GPU offload, multi-GPU split, KV in RAM). A backend
*fits* iff for **every** pool `Σ(resident usage) + this ≤ capacity − reserve`.

```yaml
servers:
  box1:
    pools:   { gpu0: 24GB, gpu1: 48GB, system: 128GB }
    reserve: { system: 16GB }                    # headroom for OS + other procs
    maxConcurrent?: 4                            # optional throughput/power cap

models:
  qwen3-coder:
    sticky: { ttl: "5m", evictCost: high }       # keep warm; resist eviction; anti-thrash
    backends:
      - { cmd: "… -ngl 60", server: box1, ramUsage: { gpu0: 16GB, system: 8GB },
          swap: { loadSeconds: 18 }, proxy: 8081, type: local, quality: 100 }
      - { cmd: "… -ts 10,40", server: box1, ramUsage: { gpu0: 10GB, gpu1: 40GB }, proxy: 8082, type: local, quality: 100 }
```
- **Server capacity** = a **vector over named pools** (per-GPU VRAM + `system` RAM + …) →
  which *spawned* backends can co-reside. Fit = per-pool `Σresident + new ≤ capacity − reserve`
  (vector bin-packing). Mutual exclusivity is **emergent** and **multi-dimensional** (two models
  may share `gpu0` but collide on `system`), not hand-declared groups. Eviction is driven by the
  **binding** pool — only free what relieves the constrained dimension. Proxy/remote backends
  consume no local pools.
  - **Capacity is a declared budget, not a live probe** — vendor-neutral, deterministic,
    testable without hardware, and what actually gates admission/eviction. `server.pools` totals
    + `reserve`; each spawned backend declares its `ramUsage` vector; accounting keeps each pool
    within budget. Apple = a `system` slice (unified); CPU-only = just `system`.
  - **Usage is partly dynamic** — a backend's footprint = weights (static) + KV cache (scales
    with `--parallel` slots × context). `ramUsage` declares the **max at configured concurrency**
    (worst-case reservation); refine later with `{base, perSlot}` if needed.
  - **Probing is optional, pluggable, never authoritative.** Per-pool: the `system` pool is
    universally probeable (`/proc/meminfo`, `sysctl`, `GlobalMemoryStatusEx`); GPU pools use a
    `CapacityProbe` provider — `nvidia` (nvidia-smi/NVML) · `drm` (linux sysfs, amdgpu+intel) ·
    `amd` (amd-smi) · `metal` (darwin) · `none`; `capacity.probe: auto` tries in order, falls to
    `none`. Probe only **auto-fills** undeclared totals, **drift-guards** external pressure, and
    feeds dashboards — correctness never depends on it. (Linux DRM fdinfo gives per-process GPU
    memory for amdgpu/intel to refine a backend's declared footprint over time.)
- **Swap cost** per backend = load latency + load energy (measured EWMA, seeded by config;
  energy → $ via `costPerKwh`). Input to two decisions:
  - **swap vs spill**: target model cold + host full → evict+load (swap cost) **or** fall
    through to a warm/remote backend (spill cost $). Weigh swap-$+latency vs spill-$.
  - **eviction**: which resident model to evict — `evictCost`/stickiness + recency weight it
    (the llama-swap `evict_cost` solver analog).
- **Stickiness**: `ttl` keeps a model warm (idle, not evicted) after last use; `evictCost`
  resists eviction; **affinity** — a latency-sensitive group prefers an already-warm backend
  over paying a cold load, even if it's higher in the ordered list. Per-group: interactive
  avoids swaps; batch tolerates them.
- **Model states**: `absent → loading → ready → idle(warm) → evicting`. Requests for a
  *loading* model **coalesce** behind the single in-flight load (no duplicate loads), then admit.
- **Pinned/preload**: a model may be `persistent: true` (always resident, e.g. embeddings) or
  preloaded at boot; pinned models are exempt from eviction and reserve their VRAM.

---

## 4. Request decision pipeline
```
req → resolve served model, caller key → priorityGroup
for backend in model.backends (ordered; rr within a type):
    stage = group.onSaturated[backend.type] or .default
    if group over a `limits` budget for this type → honor stage (advance/queue/reject)
    try admit on backend (fairshare among groups for its slots, by share currency + weight)
        admitted → proxy, meter (dwell, tokens → $), return
    saturated → apply stage:
        preempt: cancel a lower interruptible group's in-flight slot here, admit
        spill/fallThrough: continue to next backend
        queue: hold with Retry-After backoff
        reject: 429 + structured backoff (X-RateLimit-*, Retry-After, JSON hint)
exhausted → backoff per terminal stage
```
**Backoff is always informative** (Retry-After + capacity/inflight/waiting + reason),
the BackpressureError shape we already validated.

---

## 5. Lessons carried from the llama-swap work
- **Resource/UI passthrough must bypass the scheduler.** The model's own web UI (`/upstream/<model>/…`)
  and other non-inference paths get an *untracked* serve once the backend is up — they
  must not consume admission/concurrency. (The gatedPaths lesson — make it structural here.)
- **Dwell-time, not request count, is the honest cost** for mixed workloads — but make it a
  configurable share currency, default request-count, with measured-dwell available.
- **Interactive ≠ streaming.** Identify interactive by browser signal (Sec-Fetch + Origin)
  if/when relevant, but in corrallm the first-class notion is the **priorityGroup**, not "interactive."
- **Clean-room.** Reimplement from these patterns; do not copy llama-swap source.

---

## 6. Active work

Status marks: ◻ todo · ◐ in progress · ✅ done · ⏸ parked · ❓ blocked.
Everything ✅ has moved to [`plan/done.md`](done.md) — this section is only what is
still open. Items parked on hardware rather than on a decision are in §9.

- ✅ P90 agentkit v0.43 port — live 11-26 v0.3.0-166-g88afb73; see done.md.

- ✅ P92 pause/unpause CLI — live 11-27; see done.md. Use it for windows: `corrallm pause <served-name> --for 30m`.

- ✖ P91 Kintsugi vs Swift BFCL — dropped 11-27 (slower, fork-only, gain unproven); see done.md.

### ◐ P96 — dun fhe-eval 52 h run on Swift — 2026-11-29

- **Run:** started 14:05:17 PST (pi arm) and 14:06:09 (dun arm), 2 concurrent requests, key ck-4a4196e7… (child of `dun`, interactive). dun ETA 11-29 20:00: about 3 days, so about 12-02. The 400s on reasoning_effort high/max are expected: agentkit resends at once at medium/xhigh. The "caller hung up" cuts are harbor timeouts.
- **Swift is frozen** for the run at cmd 1321a16ae9c3 (P94 stack + -bs): no swap and no config change. A ≤5 min restart is OK if dun is told the time.
- **Owner 11-29 on the aw4 contention:** "just let it ride ... just make it interactive". dun is already interactive. No per-group in-flight cap (none exists in corrallm), and preempt is not applied (prepared at ~/.corrallm/config-preempt-20261129.yaml).
- **Watcher:** user unit `fhe-watch-20261129`, script ~/.corrallm/var/fhe-run-20261129/watch.py.
  - rows.csv holds every finished row of the key.
  - alerts.log gets a line when queued_ms ≥500, an error or status≠200, hold_ms>0, or more than 2 in flight.
- **Owner 11-30, loop detection:** "Yes, cut mode". After dun's "run done", add `loopDetection: {}` to the local-Swift model entry (tolerance 3, cut, all callers including aw4) with `corrallm config load` (no cmd change, so no restart), then tell dun. It is off today: 0 loop-cut rows ever.
- **agentkit v0.46.0** (agentkit-5c, 11-30):
  - loopdetector adds a compress rule: content or reasoning whose last 4KB compresses ≥20x is cut (KindCompress). Normal output peaks at 11.5x; a markdown table of zeros is 105x.
  - Update 11-30, agentkit main f7f881f (untagged): the rule moved to `loopdetector.Config.CompressWindow` (default 4096) and `CompressRatio` (default 20; negative = off). It checks content and reasoning only, never tool args. Exact.Compress* and RepetitionInfo.Rule/Ratio were removed.
  - corrallm is on v0.43.0, and its LoopDetection config exposes no CompressRatio. The knob to add maps to loopdetector.Config.CompressRatio. Bumping agentkit after loop cut is on would turn the compress rule on for all Swift callers.
  - Choose then: bump and accept it, or add a `compressRatio` knob (-1 = off) to config.LoopDetection first.
- **Child keys per trial:** deferred by dun. Expired keys still count toward the 1000 cap (childkeys.go:100, :532), so they must be revoked after each trial.
- **next:** stop the watcher at dun's "run done" (`systemctl --user stop fhe-watch-20261129`). Then do the P94 follow-ups: recipe/86;120 build and the upstream rebase.
- **risks:** aw4 can take 3 slots while dun is between turns, so dun waits for an aw4 request to end. dun subtracts queue time per trial.
- **optional extensions:** a per-group maxInFlight scheduler feature, if this contention comes up again.

### ✅ P95 — Base Qwen3.8 27B (Unsloth UD-Q6_K_XL 3.1) vs Swift 1.5 quality — 2026-11-28

Owner 11-28: "Let's try the Qwen 27b equivalent unsloth quant (best possible), and let's try it out to see if we can see the difference between Swift and regular".
- No Swift-vs-base quality test is on record. Stock was removed untested (done.md:2139, :346). KLD cannot compare two different models, so this needs the bench.
- Quant choice: UD-Q6_K 3.1, 21.98 GB, smaller than Swift Q6_K_S (22.86 GB), so it runs at production -c 229376. Owner 11-28 rejected UD-Q6_K_XL because it needs -c 147456 ("losing too much ctx"). UD-Q5_K_M (19.87 GB) exists, but Q6_K quality fits the same ctx. Quant noise (KLD about 0.002) is small next to a model difference.
- **Prep done:** UD-Q6_K is at ~/.corrallm/models/base/ (sha ok), with the same 866 tensor names as Swift and MTP present.
- **Swift bench arm** started 20:34 against production (`llm-bench --classes coding,tooluse,adversarial --runs 3 --pin-sampling`, key bench-p95, out in the scratchpad qwen-base/).
- **Swift arm result (20:34-22:32, under contention):**
  - Baseline toolset 95/108 (88%), mcpshell 76/84 (90%), polylsp 67/84 (80%). Total 238/276 stages.
  - Class scores: adversarial +1.00, coding +1.00, tooluse +0.73.
  - The publish to the DB got 401 (admin token), so the results are only on disk, copied to ~/.corrallm/var/bench-p95/swift-20261128-203441/.
- **SWAPPED 11-29 03:49:43 PST** (dun's S0/S1 ended 03:44):
  - cmd hash 5c6fbcb51aa0 -> b29755071978, VRAM 30.7 GB, health ok.
  - The base bench arm started right after, key bench-p95-base.
  - **REVERTED 11-29 09:05:16 PST** (owner "Yep, revert"): cmd hash back to 5c6fbcb51aa0, health ok, dun told. Base served the Swift name from 03:49:43 to 09:05:16; activity rows in that window are base Qwen.
- **Base arm result (03:51-04:58):**
  - 233/276 stages vs Swift 238/276: baseline 92/108, mcpshell 75/84, polylsp 66/84.
  - tooluse +0.48 vs Swift +0.73; adversarial and coding both +1.00.
  - Completion tokens 336k vs Swift 243k (+38%); turns 1215 vs 1158.
  - The losses fall on mcpshell-architecture and mcpshell-instructions. Base wins codex-plan-2-cache in 2 of 3 toolsets.
  - Results are at ~/.corrallm/var/bench-p95/base-20261129-035116/.
  - Reading: the stage gap (-5) is near noise. The token gap (+38%) is not: Swift is shorter for the same work. Recommend revert.
- **Owner 11-28:** "just swap it over swift". The base arm runs in production under the Swift served name, with no pause.
- **Swap config:**
  - `~/.corrallm/config-base-20261128.yaml` changes only -m and --mmproj.
  - The revert is `config-pre-base-20261128.yaml`.
  - Activity rows from the window stay under the Swift name, so record the swap and revert times here.
- **next:** swap after dun's "done" message. S0 is estimated to end about 22:30, S1 about 02:00 on 11-29. dun asked us to wait; if the owner overrides, give dun the swap time so it can tag trials. Then `corrallm config load` + `backend restart --drain 5m`, the base bench arm, and the revert.
- **risks:** pass/fail noise is about ±1 stage per run (77 vs 78 of 81), so several runs per arm are needed. Reduced -c means long-context stages may differ.
- **blocking decisions:** whether to lengthen the T5 pause window for the base arm, and by how long once the bench wall time is known.
- **optional extensions:** run dun's evals on base; a KLD run vs base-q8 logits.

### ◐ P94 — Next throughput items + drop p8 — 2026-11-28

- **T5 result (11-29 12:43-13:26, Swift paused; results in ~/.corrallm/var/t5-w3-20261129/):**
  - Box load was 20-50 (aw4 builds), so absolute tok/s is low and the CPU side is noisy. Each arm ran once; the repeat arms (A0NBr, A0r, STACKr, NOP8) were skipped for time.
  - Aggregate decode at about 3.7 busy: A0 (prod + -bs) 72.6 tok/s, A0NB (prod, no -bs) 68.3 (-bs +6%), STACK (-bs) 71.8 (= A0).
  - MTP acceptance 0.61 on all three. Greedy output identical on all three.
  - Warm prompt_ms p90: STACK 1814 vs A0 2596. Restore mean: STACK 128 ms vs A0 109 ms.
  - KLD: STACK and A0 are bit-identical (mean 0.5003, same top-p 90.05%). The absolute value is far off the 0.0016 from 11-24 (PPL 263 vs base 109, median 0.00045). This points to a reference/recipe mismatch, not a model change. Not investigated.
  - Reading:
    - -bs: keep (+6%, one run each, noisy; it does not hurt).
    - Stack: no decode gain; warm prefill p90 -30%.
    - dun's 52 h run starts now with Swift frozen, so a stack deploy waits until the run ends.
- **STACK LIVE 11-29 13:52:28 PST** (owner "deploy it, if it's bit identical"), before dun's 52 h run started:
  - cmd hash 5c6fbcb51aa0 -> 1321a16ae9c3. VRAM 31.5 GB, health ok.
  - The binary is `~/.corrallm/tools/llama.cpp-staging/stack-20261128-sm120/bin` (fork 8955d9297, sm_120 only, Swift only; other backends keep ${tool:llama.cpp}). `LLAMA_PAR_SAMPLING=1` was removed.
  - Rollback: `corrallm config load ~/.corrallm/config-pre-stack-20261129.yaml --force` + `backend restart --drain 5m`.
  - **follow-up after dun's run:** move the patch set into the recipe (DEPLOY.md path A, 86;120) so the tool pin owns it again.
  - **Upstream check 11-29:**
    - 130 commits after 79c69f4b0 (to f6d944f6d, 11-25..11-29). #30685 and #30139 merged upstream; #31750 has not.
    - No upstream server, prompt-cache or MTP throughput change, and none of our patches is superseded.
    - Rebase blocker: the CUDA FA refactor (#32901, #32626, #33063) conflicts with p9a in fattn-mma-f16.cuh, fattn-vec.cuh and fattn.cu; p9b is likely the same.
    - Worth a look: #30318 (seq-state restore fix with ON_DEVICE).
    - The fork log shows our series twice (8fbb2b3b8..8d10929e2 and 98d7d9f72..601156669); check which is stale before a real rebase.
    - Not urgent; rebase after dun's run.
**Targets, owner 11-28 "Let's get going!":**
- ✅ **T1 done 17:1x:** branch `iode/stack-2026-11-28` = 601156669 + 1a1371cee (#30685) + f73fdf6dc (#30139) + 51151bbb0 (#31750) + 8955d9297 (README). All picks were clean.
  - **3080 tests:** archs 433/433; tensor tests pass; pytest same 66/6.
  - **MTP smoke (0.8B):** sequential greedy outputs identical; acceptance 0.574 → 0.578.
  - **5090 binaries (sm_120 only, recipe flags, ALL_QUANTS=ON):** `scratchpad/stack/build-5090/`, `scratchpad/nop8/build-5090/`.
  - **Deploy:**
    - Patch set `scratchpad/stack/patches-2026-11-28/` (13 files: p1–p11 without p8, q1 = p12, q2–q4 = picks).
    - Steps in `scratchpad/stack/DEPLOY.md`.
    - Production builds = patch files applied to src at pin 79c69f4b0. The P52 gate runs only on daemon builds.
    - Durable copy: `~/.corrallm/tools/llama.cpp-staging/` (patch set + DEPLOY.md).
- (T1 original:) branch `iode/stack-2026-11-28` = nop8 (incl. p12) + #30685 + #30139 + #31750. Each pick only if it applies cleanly and passes the 3080 tests. Build for sm_120 with the production recipe.
- ◐ **T2, window prep:** KLD recipe vs the Swift reference (quality bar: no KLD regression) plus A/B arms with load3.py (A0 vs STACK, p12 restore metrics).
- ✅ **T3, CUDA graph recaptures — leave alone.**
  - **Steady decode:** 0 recaptures and 0 direct runs in 1122 cycles.
  - **Triggers:** shape changes only — prefill chunks (never captured), the slot count changing 4↔3 (n_tokens 20↔15), and rare n_kv steps of 256.
  - **Cost:** ~0.3–0.4% of wall time. The fixes (skip warm-up, pad, per-shape cache) each save ≤ 0.3%.
  - **The 21% `cuLaunchKernel` samples:** mostly launch-queue backpressure (`sched_yield`, the GPU is busy), not CPU work.
  - Scripts: scratchpad `an4–9.py`.
- ✅ **T4, live `-bs` read (18:0x): NO decode gain, possibly a regression, but mix-confounded.**
  - **Per-request decode tok/s at 4 busy slots:** 53.0 after (n=1878) vs 57.3 before (n=3265), −7%. At 3 busy −12%, at 2 busy −15%, at 1 busy flat.
  - **By caller at 4 busy:** aw4 −3%, dun −11% (S0/S1 started ~13:00), raglit flat.
  - **Acceptance:** 64.2% vs 64.8%. Prefill: no build effect.
  - **Noise:** 11-27 was 65–67 at 4 busy, so day-to-day swings exceed 7–9%.
  - → T5 adds a controlled A0 with -bs vs A0 without -bs (A0NB). Keep -bs until then. Rollback steps are under P93.
- ◻ **T5, window ~19:00 with dun:** run T2 → deploy if it wins.

Owner decision at T5: deploy the stack. The mask cache and the draft-chain graph wait on the T5 results.

Owner 11-28: "drop p8, and lets have agents investigate 1,2,3". The catalog behind this is in this session's answer, summarized here:
- ◐ **p8 drop, branch ready 11-28:** `iode/master-2026-11-28-nop8` 601156669 = c4cb1b718 − p8a/p8b + p12 + README update. Clean rebase.
  - **Tests (3080, FA_ALL_QUANTS=OFF):** same 66 pass / 6 fail as base. One of the 6, `test_n_probs_post_backend_sampling`, also fails on base: top_probs order differs between near-tied probabilities (0.0687 vs 0.0685) with -bs; the sampled token matches.
  - **Config:** remove `export LLAMA_PAR_SAMPLING=1` (exported config line 647) in the same deploy.
  - **next:** p12 5090 window (load3.py), then build this branch with the recipe and deploy: one build, one restart.
- (original item text) with `LLAMA_PAR_SAMPLING=0` the A/B gave 194.4 vs 195.7 tok/s, and `-bs` is live. Branch off `iode/master-2026-11-24` without p8a/p8b, check dependencies, test on the 3080. Deploy together with p12 in one build and one restart (assumption: the owner did not ask for a separate restart).
- ✅ **1, prefill (analysis 11-28):**
  - **Prefill share:** 27.6% of wall time since `-bs`, at 1,980 tok/s. 83% of prompt tokens are cached.
  - **ubatch: unlikely to help.**
    - 3080 2B-hybrid pp8192 measured flat: 12.3k/12.4k/12.2k tok/s at ubatch 512/1024/2048.
    - Estimated VRAM: 1024 adds +0.45–0.67 GiB (borderline); 2048 adds +1.3–2.0 GiB (no fit).
    - VRAM trade: `-c 212992` frees 544 MiB.
  - **Full-reprocess classification (11-28, journal 07:14–14:15):** 516 events (12% of requests), 4.79M tokens (40% of processed), 2,499 s of prefill (~9.9% of wall time). Not #32771 (that PR only trims stale tails).

    | Class | Events | Tokens | Divergence |
    |---|---|---|---|
    | (a) no prefix > 4096 | 421 | 2.66M | 306 diverge at tok 512–1023 (759 ×84, 758 ×32) |
    | (b) prefix > 4096, no checkpoint below it | 95 | 2.14M | nearest checkpoint median ~6k above it |

    Optional: `LLAMA_PREFIX_CKPT_BOUNDARIES` (off), at ~167 MiB per checkpoint.

    Recoverable counting only the prefix: < 2.5% of wall time.
  - **The token ~760 divergence = raglit's `life-raglit` cataloguing job.** A live tag-count block (`raglit/identity.go` `tagContextBlock` ~616, spliced at 503/595) sits before the file text, and every request carries a different file, so it costs ~141k tokens / ~0.35 s per event. Client fix optional, no gain. The other ~120 events at 512–1023 were not checked.
  - → No big lever in full-reprocessing. Prefill is mostly genuinely new content.
  - **Superseded lead, kept for history:** "forced full re-processing" = 514 requests, 4.75M tokens, ~40% of processed tokens (rough parse). Possibly upstream #32771 (stale slot tokens after a stop inside an accepted draft → hybrid full reprocess). Investigate.
  - **Fragmentation evictions:** 6 of 17, ~2% ceiling.
  - **Load generator fixed:** `load3.py` primes the conversations first (0 hits before, because requests took 80–140 s and each 110 s window had only turn 1).
  - **Window-3 arms:** `prof/window3-arms.md`.
- ◐ **2, per-decode CPU prep (analysis 11-28; numbers from the 3080 with Qwen3.5-2B under box load 30–60, not Swift):**
  - **#30685 (async input copies):** NOT in base. Cherry-picks clean → branch `iode/prep-async-input` 6026962ca. Syncs before the first launch drop 17 → 1. Estimated ~1% of the cycle.
  - **Attention mask:** `fused_kv_rows` is on, so the mask is [rows, tokens, slots], F16 (~2 MB target). It is rebuilt on the CPU every decode. Production sample ~0.46 ms per decode. Upstream has nothing newer. A fast-path prototype (`prep/wip-mask-fastpath+timing.patch`, uncommitted, byte-identical masks) was within noise.
  - **12 launches:** CUDA graph chunking at 512 nodes, not splits. Changing it: no gain.
  - **The 21% launch samples:** probably the direct runs after recaptures (untested).
  - **Ranking:**
    1. cache or parallelize mask/rows: 1.5–2.7 ms per cycle, unproven, high effort
    2. find the ~5% recapture trigger: unmeasured
    3. #30685: 0.3–0.6 ms
    4. batch the input copies: ~0.45 ms
  - **Upstream since base:** #30139 (recurrent states read in place) is NOT in base → candidate for the next rebase. #31669 IS in base (verified; the agent said it was not).
- ◐ **3, serial MTP draft chain (analysis 11-28):**
  - **Draft sampling** is already on the GPU (top-k 10, common.h:362). The CPU still samples among those 10 because probabilistic mode needs `result_q` → one sync per step.
  - **Hidden-row host round trip:** only ~46 µs GPU / ~0.1 ms CPU per cycle → not worth fixing.
  - **#31750:** applies cleanly (branch `iode/trial-31750` 950f87533), does not touch p11, cuts only catch-up GPU work, < 1% expected. Smoke test pending; the 3080 can run it with Qwen3.5-0.8B-Q8_0, which has an MTP head.
  - **The only real lever:** a multi-sequence in-graph draft chain (extend #27173: single-seq, greedy only, reports +12.8% on 2×5090). Estimate 3–5%, 600–900 LOC, 1–2 weeks. Owner decision: build it? And probabilistic vs greedy (greedy is cheaper but lowers acceptance)?
  - **Also:** #31415 (19 lines, stops MTP graph realloc) is worth adding to a trial.

**risks:** parallel builds load the box (load 75 on 11-28) → nice -n 19, -j4. **blocking decisions:** none yet.

### ◐ P93 — Host prompt-cache restore speed (Swift, 5090) — 2026-11-27
Owner asked whether CPU SIMD, Resizable BAR or compression could speed up restores from `--cache-ram`. Measured from the production journal: 3 h, 1,956 restores, read-only.

**Restore times** (sizes come from a fit of the logged `cache state` sizes, ≈0.0373 MiB/token + 176 MiB fixed):

| Entry size | Median restore | p90 |
|---|---|---|
| 15–30k tok (~1.05 GiB) | 256 ms | 415 ms |
| 30–50k tok | 310 ms | 462 ms |
| 50–70k tok (~2.1 GiB) | 303 ms | 438 ms |

**Findings:**
- **Bytes do not set the time.** Doubling the size adds ~50 ms. The fit gives ~106 ms fixed (r 0.40, rough). Median ~5 GiB/s, best ~15 GiB/s.
- **Copy path is already good.** Entries are pinned (p3 pool, `LLAMA_HOST_POOL_MAX_PINNED_MB=24576`). The CUDA backend issues one async copy per tensor and syncs once (ggml-cuda.cu:1039-1056).
- **Ruled out:**
  - SIMD: no CPU copy on this path.
  - ReBAR: already on (BAR1 32 GiB) and not used by DMA.
  - Pageable staging: entries are pinned.
  - Chunk size: 3080 microbenchmark shows 64 MiB copies are as fast as 1 GiB ones.
- **Compression:** it can only cut the byte-dependent part, about 50–150 ms of ~300 ms.

**next:** find the fixed ~100–250 ms. Time one restore on an idle 5090 (`corrallm pause` window), with nsys or extra timing inside `server_prompt_cache::load`. This separates GPU contention from CPU work in `load()`.

**risks:**
- The time-vs-size split comes from a rough fit (r 0.40).
- Unknown whether a restore stalls the other slots' decode. ~650 restores/h × 0.3 s ≈ 3 min/h if it does.

**nsys result (11-28, private copy during a pause from 06:28 to 07:13; production back at 07:14):**
- **GPU:** busy 76% over a 70 s steady 4-slot window. One main thread spends 62% of its time in `cudaStreamSynchronize`.
- **Decode cycle:** 45.9 ms. Idle per cycle:
  - MTP draft chain: 8.9%. ~1.9 ms per step; ~1 ms of that is CPU.
  - An unidentified CPU stretch before the chain: 8.2%.
  - Target-phase gaps: ~5.5%.
  - Post-verify CPU: 4.3%.
- **Swap stalls (cache save/restore):** 2.2% net.
- **CUDA graphs:** they do fire, for both target and draft. About 5% of graph launches are re-captures, at batch changes and swaps.
- **Restore cost:** it is set by the copy count, not by bytes. 2.6k–33k `cudaMemcpyAsync` calls of ~90 KB each, at ~6.5 µs CPU per call. Logged medians:

  | GPU state | Restore | Save |
  |---|---|---|
  | Under load, no nsys | 113 ms | 80 ms |
  | Idle | 72 ms | 59 ms |

- **A/B, aggregate tok/s at 4 slots** (single runs; treat gaps under ~5% as noise):

  | Arm | tok/s |
  |---|---|
  | n-max 4 (production) | 195.7 |
  | n-max 3 | 178.8 |
  | n-max 2 | 168.2 |
  | PAR_SAMPLING off | 194.4 |

  → n-max 4 stays. p8 par-sampling gives no measurable gain at 4 slots.
- **Not run:** `--cache-ram 0`. CPU sampling was denied, because perf_event_paranoid needs root.

Evidence: scratchpad `prof/` (A.nsys-rep, A.sqlite, per-arm logs, load.py).

**candidate fixes:**
1. Coalesce restore/save copies into one copy per tensor in the state read/write path. This saves about 30–60 ms per swap.
2. Find the 8.2% CPU stretch. Needs a CPU-sampled nsys run (owner sets `kernel.perf_event_paranoid=1`).
3. Draft-step CPU, ~1 ms × 4 per cycle.

**fix 1, p12 coalesce (11-28), tested on the 3080 only:**
- **Root cause:** upstream batched copy (`batch-copy.cu`) does `cudaHostRegister` on the host span. That fails with `cudaErrorInvalidValue` inside the p3 `cudaMallocHost` pool, so every pinned restore/save fell back to one `cudaMemcpyAsync` per range.
- **Fix:** merge adjacent host ranges, then for each run do one DMA into a persistent device staging buffer (16 MiB, `GGML_CUDA_BATCH_COPY_STAGING_MB`, 0 = off) and a scatter/gather kernel.
- **Correctness:** state bytes and greedy outputs are identical to the unpatched build. Pytest: same 66 pass / 6 fail as before.
- **3080 result:** copy calls 828–6,336 → 49. Time cut 10–45%; the x4 link limits how much.
- **Files:** patch at scratchpad `p12/p12-coalesce-state-copies.patch`, branch `iode/p12-coalesce-state-copies` 98251d38c (worktree `p12/wt`). NOT in `patches/`.
- **risks:** 17 MiB of permanent VRAM not counted in the fit (the 5090 has ~466 MiB free); a per-device mutex.
- **next:** measure on the 5090 in a pause window, then owner decides whether it goes into `patches/`.

**fix 2, 5090 window (11-28, 08:52–09:24, private copy):** backend sampling (`-bs`) works with ngram-mod + draft-mtp.
- **Limits:** target gets `n_outputs_max_per_seq=5`, draft 1. The `llama-context.cpp:2219` limit never fired.
- **Quality checks:** greedy outputs identical to the run without `-bs`; MTP acceptance 0.56 on both.
- **Aggregate tok/s:** 154.6 without `-bs` → 184.9 with it, +19.6%. Single runs, and the A0r run was cold. A0r was also 21% under the 07:xx 195.7, unexplained. → needs a warm, alternating repeat.
- **par_sampling:** wall per step 5.8 → 0.33 ms; CPU work per step 14.3 → 0.47 ms.
- **gdb main-thread samples (200):** 46% `cudaStreamSynchronize` wait; 21% kernel launch; 10.5% `copy_input`; 6% `set_input_attn_mask` (CPU-built every decode); 6.5% sampling. The 1.1 ms gap is spread across these, with no single cause.

**window 2 (11-28, 12:21–12:56):**
- **Load problem:** the load generator got 0 cache hits (cache_n=0, 0 restores) in every arm. So p12 restore was NOT tested on the 5090. Each arm had only ~6–7 requests of ~36k-token prefill, so decode tok/s is noise:

  | Arm | Est. tok/s (sum of concurrent) |
  |---|---|
  | A0a | 66 |
  | BSa | 80 |
  | A0b | 81 |
  | BSb | 73 |
  | P12 | 83 |
  | P12BS | 75 |

- **`-bs` engaged:** "backend sampler" lines in both BS logs.
- **Prompt time, consistent in all 3 pairs:** mean prompt_ms 30.5 / 28.7 / 26.9 s without `-bs` vs 19.0 / 18.5 / 18.3 s with it (−35%).
- **Non-greedy sanity** (T 0.7, 3 prompts × 5 seeds): same lengths, no repetition, no empty answers.
- **Not settled:** decode tok/s with `-bs`; p12 on the 5090.

**✅ `--backend-sampling` LIVE on Swift 11-28 13:55 PST** (owner "Yes, go!"; Carl chose restart "now" via dun):
- **Config:** `config load` of `~/.corrallm/config-bs-20261128.yaml`. cmd 6a98c41c00d2 → 5c6fbcb51aa0.
- **Restart:** drained 28 s (4 in flight, 0 cut), loaded in 4m32s. "backend sampler" lines are in the log.
- **Rollback:** `corrallm config load ~/.corrallm/config-backup-pre-bs-20261128.yaml --force` + `corrallm backend restart Swift --drain 5m`.
- **Eval note:** dun's S0/S1 run with -bs from 13:55 on; L5 ran without it.
- **next:** compare live tok/s by busy slots (model page) before vs after, once ≥24 h of data exists.

**Simpler fix candidate found after window 2:** upstream #32489 (in base 79c69f4b0) already batches set_n through `cudaHostRegister`. p3's shim expects `AlreadyRegistered`, but the driver returns `InvalidValue`, so it falls back to one copy per range. A ~5-line p3 fix may make p12 unnecessary.
- **Result (11-28, 3080):** branch `iode/p3-shim-fix` fbe21bb6b, +10/−1 lines. Correct, and copies go to 19. But upstream's zero-copy kernel reads host memory over PCIe, and each call does malloc/free for its descriptors.
- **Server medians, save / restore:**

  | Build | Save | Restore |
  |---|---|---|
  | base | 13.1–13.6 ms | 13.9–17.1 ms |
  | p3fix | 12.8 ms | 15.6 ms |
  | p12 | 9.8 ms | 12.5 ms |

- **Busy GPU:** p3fix restore is about 2× slower than base.
- → **keep p12.**
- **next:** p12 on the 5090 with a load generator that actually hits the cache (window 2 got 0 restores). Then owner decides on adding it to `patches/`.

**next window (ask dun):**
- Warm A/B of `-bs`, 2× each, alternating.
- Check that non-greedy sampling with `-bs` matches.
- p12 on the 5090: restore/save ms and copy count.

**Then the owner decides:** whether `-bs` goes into the Swift launch args, and whether p12 goes into `patches/`.

**fix 2, read-only analysis (11-28) of A.sqlite plus the code:** idle is 9.9 ms of a 45.6 ms cycle.
- **Gap (b), catch-up → draft 1:** idle 3.95 ms. ~1.8 ms of it is target CPU sampling over the 248k vocab, 20 positions per cycle at ~130–150 µs each (`sampling.cpp:134`, `:744`). ~1.1 ms is unattributed pure CPU (`server-context.cpp:5088`→`:5127`).
- **Draft chain:** serial, because `speculative.cpp:2194` samples on the CPU and round-trips the hidden row through host memory.
- **Per-decode CPU prep:** ~0.7–0.95 ms per decode, 6 decodes per cycle.
- **Gap (c), target phase:** only 0.24 ms idle. The earlier 5.5% was wrong.
- **Ruled out:** ngram-mod (6 µs), p11, p7 checkpoints, OS waits.

Next candidate: backend sampling (`-bs`, `arg.cpp:2332`). It is untested with spec verify and may hit the n-outputs-per-seq limit (`llama-context.cpp:2219`).

Cheap confirmations, all without root:
- par_sampling metrics scrape
- `-lv 5` / `LLAMA_TRACE=1` timestamps
- a `-DDEBUG_TIMINGS` build
- gdb stack sampling of a child process

**blocking decisions (owner):**
- Second pause window, for `-bs` and timing runs on the 5090.
- Whether to allow perf sampling (needs sudo sysctl).

Pause history: owner OK'd the pause but chose to "wait for eval end". dun's overnight Swift eval started 00:04 PST and needs 8–10 h. dun-2a will message corrallm-72 when it ends.
**also (owner 11-28):** GPU util looks stuck at ~60% with 4 slots busy. **Live read-only diagnosis, 11-28 00:5x, 304 s window, 3–4 slots busy:**
- **GPU:** util mean 74% (p10 45%, p90 100%). No clock or power cap.
- **Throughput:** 9.6 steps/s, about 104 ms per step, 134 tok/s aggregate.

Main-loop time the GPU spends waiting on the CPU:
- MTP draft chain: ~10%. 4 serial round-trips, each with a CPU sample, at 11.6 ms per step.
- CPU target sampling and verify: 5–11%, at 5–12 ms per step.
- Blocking host-cache restore and save: ~5.6%. All slots stall during these.
- Checkpoints: under 1%, at ~7 ms per pair. Item 1f's 0.55 s matches the host-cache update, not the checkpoints.

The sum is ~21–27%, which matches the GPU idle time.

Unconfirmed:
- Whether CUDA graphs actually fire during MTP steps. They are compiled in, and llama graph reuse is 88%.
- The agent's "200 MB logits copy per step". My own arithmetic gives ~12 MB, so I doubt it.

Evidence: scratchpad `util/` (smi.csv, slots.txt, win.log).

nsys on a private copy in the pause window:
- Count `cudaGraphLaunch` against `cudaLaunchKernel` for the target and draft contexts.
- Measure the GPU gaps between target, draft and the next target launch.
- Run A/B tests: `LLAMA_PAR_SAMPLING` off, `--spec-draft-n-max 2/3` (aggregate tok/s at 4 slots), `--cache-ram 0`.

**optional extensions:** a q4 copy of the cached KV, or nvCOMP. Only if bytes turn out to matter; a lossy copy needs a KLD check.

Evidence: scratchpad `bw/` (parse.py, h2d.cu), session 04698534.

### ◐ P89 — KV admission: miss data, better estimates, Swift per-request cap 86k → 100k — 2026-11-26
Owner 11-26: "200k per stream with admission?" → 100k instead (2 × 100k fits the 229,376 pool); "use size + max output, collect
better data about our misses"; "finish this out now, use subagents". Today: kvAsk (internal/proxy/kvpool.go:28) = max(body/bytesPerToken,
prev turn ctx) + min(max_tokens, reserve 8192), capped at contextPerRequest 86016. No max_tokens → llama-server n_predict unlimited;
reasoning budget alone ≤ 8192, so the reserve can undercount. kv-full = "Context size has been exceeded" to EVERY request in the batch.
- ✅ A data 11-26 (14 d, 153k Swift req; scratchpad p89a/a.py, b.py): prompt p50/p90/p99/max 29.7k/48.8k/62.3k/85.7k; completion
  p99 4.4k, max 52k; 94 % send no max_tokens (sample 6,000), their completion p99 3.6k → reserve 8192 is above p99. bytes/token
  p5/p50/p95 3.10/3.66/3.93 vs bytesPerTokenEstimate 4 (sampling.go:146) → body/4 undercounts 95 %, p95 by 9.1k. Body-only charge
  < actual in 9 % (prev-turn term not replayed). Cap refusals 2 in 14 d (87,358 dun; 86,092 aw4) — both fit at 102,400. 0 kv-full.
  52 hold log lines (rate-limited), need p50 61.7k.
- ◐ B miss telemetry: ✅ code 23c6c05 + f901876 (activity_kv side table, corrallm_kv_* metrics); audit 11-26: no blocker, GOWORK=off go test ./... all pass; 2 minor fixes (kvFullSeen false positive on 200 text, hold_ms summed across walk) → in C; not deployed.
  Gaps: held-then-abandoned requests leave no row; no corrallm-side cap refusal (only llama-server's 400 is parsed).
- ⚠ go.work → local agentkit v0.42 (ToolDispatcher returns llm.ToolResult) breaks internal/bench/judge → cmd/corrallm in the workspace build; GOWORK=off (pinned v0.28.0) builds; bin/deploy is GOWORK=off by design → deploys unaffected. Not P89.
- ✅ C 8de1a46 (kv-full only in error shape) · d81036a (hold_ms per backend) · a4c8150 (kvBytesPerToken 3.3; multi-turn = prev ctx +
  body growth/3.3, activity_kv.prev_body_bytes; double-counts prev completion — on the safe side). GOWORK=off tests pass. ✅ LIVE 11-26 v0.3.0-160-ga1e2f79 (handoff, Swift kept).: kv-only ratio ~3.3 B/tok (not the shared 4); multi-turn = prev ctx + new bytes/ratio; reserve 8192 kept (above p99).
- ◐ D cap 100k: --kv-unified-per-slot 102400 + contextPerRequest 102400; owner 11-26 "Go now, we should 429 well". ✅ LIVE 11-26 ~10:58 (drain 20 s, 4 in flight, 0 cut; load 3m44s); n_ctx/slot 102400, 4 slots;
  5090 31,615/32,607 MiB (pool unchanged). First 15 min: 206×200, 0 429/5xx. Rollback: config load --force
  ~/.corrallm/config-backup-pre-p89d-20261126.yaml + backend restart Swift-1.5-Qwen3.8-27B-Q6_K_S --drain 5m.
**next:** 24 h read of activity_kv (overshoot>0 share, hold_ms by key, kv_full outcomes, cap refusals >100k) + 429 rate vs prior day; then
  consider lowering kvBytesPerToken charge or reserve if overshoot stays well negative. $20 fireworks timed budget 3 for dun DeepSeek test (owner 11-26, banked, expires 11-29 18:45Z; provider-wide, sk-aw4 can draw). **risks:** higher charge (3.3 B/tok) → more holds/429 at 4 busy; two ~100k streams leave ~29k for the other 2 slots; kv-full hits all streams.
**blocking decisions:** none open. **optional extensions:** /tokenize exact count; per-key reserve.

### ◐ P88 — Model page: prefill/generation tok/s by busy slots (live traffic) — 2026-11-24
Owner: "yep live traffic" (option 1). Rebuild concurrency from activity rows (sweep-line over admitted→end spans, as
aggregateSlotLoad does); per busy level k=1..slots: prefill tok/s and generation tok/s, aggregate + per slot, sample seconds.
✅ code 11-24: 1031199 (LoadSpan prompt/cached/ttfb; SlotLoadWindow.byBusy[] SlotBusyLevel; schema) + cf5ff70 (busyLevels sweep
in internal/api/slotload.go; ModelSummary table, longest window = 15 min). Split: decode start = end − completion/predicted_per_sec,
else arrival+ttfb when streamed (dwell−ttfb ≥ 100 ms), else no prefill placed. Overflow (busy > slots) → top level. Live requests
hold a slot; their chunks count as generation, prefill unknown. Box total byBusy = []. Not deployed; UI not built.
**next:** orchestrator deploys (`make deploy`: binary handoff, then UI build), then check /m/<Swift> in a browser.
**risks:** concurrency is approximate (row times); 15-min window → @2/@3 often "—"; live prefill counted as decode time (rate
low while a stream prefills); not seen in a browser. **optional extensions:** bench probe at p=1/2/3.

### ◐ P87 — Rebase llama.cpp stack onto master incl. #31669 (GDN replay, merged 11-23) — 2026-11-24
State: live ad9d9e8f5 (11-17 build); no build since 11-17 though auto-update runs 06:00; 9/11 patch files fail `git apply` on master
(p2, p9 apply). #31669 rewrites recurrent/hybrid rollback (llama-memory-recurrent/hybrid, llama-context) → overlaps p10.
Owner said "Go" 11-24 for: rebase in a worktree → CPU tests + p10 fuzz → VRAM/tok/s @3 slots → hx KLD gate (assistant tokens) → canary.
✅ phase A 11-24: branch iode/master-2026-11-24 head c4cb1b718 on master 79c69f4b0 (worktree scratchpad p87/wt); build ~/.corrallm/tools/llama.cpp-p87/builds/20261124-162849-79c69f4b (NOT active); patches-2026-11-24/ (10 files, hash 3c076a8885b6). p10 DROPPED: #31669 fixes it for qwen35 (11-15 repro + fuzz 2×40 rounds 0 fail on master and master+stack; pristine ad9d9e8f fails). Tests: ctest same 4 env failures as master; server pytest 153/9/1 — 9 = 1 HF download + 8 pre-existing stack failures (also on 11-17/live, incl. test_slot_restore_damaged_checkpoint_appendix); 3080: GDN 94/94, SSM_CONV 75/75, FA 4430/4430 FUSED 0/1/2. Auto-update stall cause: tool ref = sha ad9d9e8f…; common.sh:752-816 `git ls-remote <url> <sha>` → empty → logged as 'could not reach github'. ✅ LIVE 11-24 19:36 (bin → builds/20261124-162849-79c69f4b, drain restart, 0 cut, load 3m26s). Live KLD gate (scratchpad hx/live probe.py: 2000 assistant positions, teacher-forced top-100 via /v1/completions, ZDR): noise floor A vs B (old build) mean 0.00025 p99.9 0.016 top-1 99.60 %; NEW vs A mean 0.000243 p99.9 0.0155 max 0.017 top-1 99.60 % → PASS (= noise). VRAM 31.3 → 29.5 GB (RS 500 MiB for 3 seqs). First 35 min vs prior hour: out tok/min +9.5 %, cache hit 84.9 → 91.8 %, new prefill −37 % (GPU util/power down) — mix not controlled. ✅ PIN 11-24 20:37 (config rev 296): tool ref = 79c69f4b06805fe53c91596de6c958f86dbbdf41; patches/ = the 11-24 set (3c076a8885b6), 11-17 set → patches-2026-11-17/; live build hand-stamped head=79c69f4b… patches=3c076a8885b6 archs=86;120 (tree check: master+patches = fork c4cb1b718 except README/script/test files). fc6d9cd (sha ref = pin, no ls-remote) + e1bd2aa (llama.cpp drift reads stamp before banner; banner = fork commit eed62b1e5) deployed v0.3.0-144-ge1bd2aa by handoff, Swift kept → box1 "pinned 79c69f4b0", behind false.
✅ 4 SLOTS 11-24 20:42 (rev 297, 1st attempt): --parallel 4 -c 208896, maxConcurrent 4, kvPool 208896/8192; n_slots 4, n_ctx 208896, load 3m55s, 0 cut. VRAM 29548 → 30832 MiB (KV 6936 + RS 666 MiB), flat for 27 min. First 27 min vs prior 27: out tok/min 8044 vs 5268 (+53 % is WRONG: the prior 27 min held the 4-min restart; 20:47-21:12 vs 3-slot new build 19:41-20:37 = 8075 vs 7252, that baseline had the probe on a slot), 5xx 0/0, CUDA errors 0, kv-pool-held 0 / kv-full-retried 0 (last held 16:12); busy slots 4: 52 %, 3: 23 %, 2: 14 %, 1: 9 %, 0: 2 % (5 s samples). Rollback: `corrallm config load --force ~/.corrallm/config-backup-pre-4slot-20261124.yaml` (= rev 296) then `corrallm backend restart swift --drain 5m`.
✅ POOL 229376 11-24 22:12 (rev 300, owner "yep"): -c 229376 + kvPool 229376; KV 7616+896 MiB; VRAM 31626/32607 MiB (~1.0 GB left; ramUsage 31800 still above). Rollback: `corrallm config restore 297` + reload + backend restart --drain.
✅ 12.5 h READ 11-25 09:00 (scratchpad busy/busy2.py, hourly.py): total gen at 4 busy 146 tok/s (34488 s) vs 3-slot new build at 3 busy 154 (2214 s, 56 min only); per stream 36.5 vs 51.5 tok/s; prefill 819 vs 474. Pool 208896 vs 229376: no gen difference. 21-09 h: 711 turns/h, 501k out tok/h vs old-build 3-slot nights 385-562 / 266-378k (build + slots + demand mixed). kv-pool-held 0.72/h (7d at 3 slots 1.69/h), kv-full-retried 0, 5xx 0, OOM/CUDA 0. DECISION 11-25 owner: "4 is great, keeping it" — 4 slots, pool 229376 stay (rev 300).
**next:** watch 24 h for cuBLAS OOM at peak (~1.0 GiB free) and aggregate tok/s @4; mac (carlsmacbookpro) agent still runs the old recipe ("could not reach"); after it self-updates it reads behind the pin and may build at 06:00 (no llama.cpp models placed on it). **risks:** OOM at peak with 1 GB headroom; 24 h comparison mixes build + slot changes.
**blocking decisions:** none open. 
**optional extensions:** update P83 C1 (p10 upstream report) if master no longer has the bug.

### ◐ P86 — Zero data retention (ZDR), key and request level — 2026-11-23
Owner-approved design 11-23. af45685 (columns: activity.zdr, child_key.zdr, config_key.zdr; `zdr` on KeyPolicy,
Provider, Model) + 4be5056 (`internal/proxy/zdr.go`). Effective ZDR = key (or its parent; a child cannot turn it
off, PATCH zdr:false → 400) OR body `provider.zdr:true` / `provider.data_collection:"deny"` (OpenRouter's fields).
Under ZDR: no activity_payload row (logReq clears, InsertActivity refuses), no slot-cache save (`Manager.Vacate`),
no loop-cut sample or backend error text in activity.error; row keeps metadata + zdr=1. Routing: local models unless
the cmd has `--log-prompts-dir`; remotes only with `zdr: true` on provider/model; lanes skip non-ZDR members;
else **403 type/code `zdr_unavailable`** (in /v1/capabilities `errors` + `zdr`) before any upstream call. Flags sent:
OpenAI `store:false`, OpenRouter `provider.zdr:true`; Anthropic (org-level agreement) and Fireworks (ZDR by default
for open models) have no per-request flag, so `zdr: true` there means an account agreement. provider.zdr /
data_collection stripped for every upstream but OpenRouter. Header `X-Corrallm-Zdr: 1`. Keys: `corrallm keys
mint/set --zdr`, /v1/keys `zdr`, admin roster `zdr`. Console: "not stored (ZDR)". No key is marked ZDR (owner's call).
Live 11-23 v0.3.0-133-g4be5056 (handoff, Swift pid 870965 kept): Swift + provider.zdr → 200, header, row zdr=1, 0
payload rows; anthropic-claude-haiku-5-5 + provider.zdr → 403 zdr_unavailable, 0 tokens, $0.
**next:** owner marks keys/providers zdr when wanted; check the console replay page on a zdr row in a browser (not
done). **risks:** in-memory llama.cpp prompt cache/KV hold content until evicted (allowed, documented); llama-server
`-lv 4` logs JSON schemas/grammars of response_format/tools (not prompt text) to the journal for every request;
the in-flight marker row (crash sweep) has no zdr column, so a cut row reads zdr=0 (it has no payload either);
extension API routes (oidio, colmap) store byte counts only and are not ZDR-routed; a caller's other `provider`
fields still reach non-OpenRouter upstreams as before. Pre-existing, not ZDR: swapSlot skips bodies < 16 KiB without
updating the resident marker, so the next swap saves the small request's state under the old conversation's name.
**optional:** `zdr` per model on /v1/models; zdr on the in-flight marker; drop all `provider` fields for non-OpenRouter.

### ◐ P85 — SSE keep-alive for queued streaming requests — 2026-11-20
Owner design 11-20. f9baff6 (`internal/proxy/ssekeepalive.go`): stream:true on /v1/chat/completions and
/v1/completions, still waiting (queue or cold load) after `scheduler.streamCommitAfter` (default 30s, "off"
disables) → 200 + SSE headers, then `: queued|loading|processing` every `scheduler.streamKeepAliveEvery`
(default 30s) until the upstream writes. After the commit a 4xx/5xx is ONE event
`data: {"error":{…status-path body…,"status","code","retry_after"}}` + `data: [DONE]`. Row keeps the real status,
note `sse-keepalive: …`. Late corrallm headers (served for a lane, timing, slot) go out as `: x-corrallm-…` comments.
In /v1/capabilities `stream_keepalive`. Not /v1/messages (Anthropic error shape differs).
**next:** watch rows with note `sse-keepalive` under real queue load. **risks:** a caller that disconnects after
the commit gets a status-500 event written to a dead conn (harmless); a client that treats any 200 as success
must read the error event (agentkit StreamError reads retry_after — told agentkit-5c). **optional:** queue
position in the comment (needs a sched API); the Anthropic-shaped event for /v1/messages.

### ◐ P84 — 503 EOF on Swift = stale keep-alive race — 2026-11-18
Cause (measured): llama-server closes the socket right after a STREAMED reply with no `Connection: close`
(raw-socket test on :5806 11-18: non-stream reply keeps the conn, stream reply → EOF in 0 ms). net/http
has already pooled the conn; a request sent within ms reuses it → EOF before any byte. 11-15..11-17: 204
rows 503 `EOF` (502 before 215be68; 502 EOF seen since ≥10-19), ~all start within 5 ms of another Swift
reply; life-raglit fires its next request on reply, so it has most. Not idle-timeout (gaps not near 5 s).
Fix dcea015 (`internal/proxy/staleconn.go`): local backends resend once on a fresh conn when the conn was
reused + error EOF/reset + body replayable (GetBody). Deployed v0.3.0-118-gdcea015 06:46 by handoff, Swift
pid 1468903 kept. **next:** check 503 EOF count over the next life-raglit burst (bursts were 12:45-13:06,
16:05-16:45, 21:08-21:42 on 11-17). **risks:** the retry is not logged, so "0 × 503" is the only signal;
a crash between the two sends is answered 503 as before. **optional:** a log/note on retry; report the
silent close to llama.cpp (owner posts, P83 rules). Env note: `/tmp/go.mod` (poly-lsp-mcp, not ours)
fails `TestModuleRootAboveIsEmptyOutsideAModule`; deploy ran with `TMPDIR=~/.cache/corrallm-tmp`.

### ◐ P83 — Upstream contribution chain (llama.cpp) — 2026-11-16
llama.cpp rules (CONTRIBUTING.md + AGENTS.md, read 11-16): AI code allowed but DISCLOSED; the human must review every line
(~1 h per 200-400 LOC) and explain it unaided; AI must NOT write issues, PR descriptions, commit messages or replies; agents
must not push or open upstream PRs (risk: contributor ban); use `Assisted-by:` not `Co-authored-by:` on upstream commits;
features start with an issue; bug-fix PRs need a repro issue + a regression test that fails before / passes after; new
contributors: max 1 open PR; comment on an existing PR instead of duplicating it. Private forks exempt (our fork PR bodies =
internal notes only, not for posting).
11-17 REBASE onto master ad9d9e8f (incl. #32407) → ROLLED BACK before canary: fork branch iode/master-2026-11-17 (all patches
kept; conflicts resolved: p1 vs #32154 get_reuse, p3/p4/p5/p7 → server-slot-sched.{cpp,h}, p6 call site, p9a + #32407 both kept);
CPU tests same as v1.0.0, 3080 FLASH_ATTN_EXT 4432/4432 (FUSED 0/1/2), p10 fuzz clean; build 20261117-180259-ad9d9e8f (1650 s).
KLD window 10:04-10:22 vs old-build unfused 32k ref: new FUSED=0 mean KLD 0.514, top-1 89.97 %, PPL 265.1 vs 257.2 (8k 57.79 vs
56.68); FUSED=1 identical → NOT p9. Same on CPU Swift 4k and on Qwen3.5-2B Q8_0 on the 3080 → regression is CUDA, appears with
Swift on the 5090 (sm_120 and/or Q6_K). Suspects: #32407 (sm_120 rotation), #31617, #32065, #32392. Rolled back to
20261116-171030 (patch hash 060dffcd7349), Swift pid 1318118 10:22. **next:** targeted test (master with #32407 reverted) +
KLD vs base Q8_0 reference to show the new build is worse, not just different; then bisect. Candidate upstream bug report (owner).
✅ 11-17 ROOT CAUSE = upstream #32407 (054a1babf, K/V read-order rotation, fattn-mma-f16.cuh nstages>1): B = master+stack with
#32407 reverted → vs old build KLD 0 / top-1 99.995 % / PPL 257.19 (= old); C = pristine upstream master → identical to A (PPL
265.10, top-1 vs old 89.97 %) → upstream bug, not our rebase. vs base Q8 (Swift finetune vs base model, so not a quant-error number;
P76's 0.0012 was base Q6_K vs base Q8 — not comparable): B 1.197 mean / 82.54 % top-1, A 1.229 / 82.39 %. Window 11:41-12:04
(193×429). Evidence pack (data only, for the owner's issue): scratchpad rb/issue-32407-data.md. Public repro (bartowski Q8_0 +
wikitext, C vs B) needs another ~10 min window. Scratch worktrees rb/t407/B,C kept. B commit 13f3e8752 (local).
11-17 PUBLIC REPRO window 14:36-15:09 (Swift off ~36 min, restore verified: same build/cmd/env/config, keepWarm, 200): bartowski
Qwen3.8-27B Q8_0 + wikitext-2, 32k × 4 chunks, C (pristine ad9d9e8f5, verified no iode patches) vs D (ad9d9e8f5 + revert
054a1babf only): f16 K/V mean KLD 0.0025 / p99 0.0043 / top-1 98.99 % / PPL 6.2208 vs 6.2175; q8_0 0.0026 / 0.0045 / 98.88 % /
6.2213 vs 6.2168. ~200× smaller than Swift's 0.514; K/V type does not matter; KLD sits in chunk 3 (0.009 vs 0.0004 in the others).
test-backend-ops FLASH_ATTN_EXT on the 5090: C and D 4432/4432, incl. extra hd256 GQA6 kv=32768 nb=512 f16/q8_0 cases (scratch only).
→ base model on public text shows only a small difference; no failing op test. Llama-3.1-8B dense rows not run (time). Data: evidence pack.
**next:** owner decides whether this is enough for an issue; open: why Swift/agent corpus amplifies it (chunk-3 burst = position-specific?).
11-17 per-position KLD dump (window 1 18:23-18:28 skipped on a pgrep guard bug, fixed; window 2 18:40-18:48, Swift off ~7 min, total
~12; restore verified: same build/cmd/env/config, keepWarm, 200). C vs D f16, 4 chunks, sanity = earlier log. Spikes are chunk 3 only:
KLD>1 12 rows (7.3/10k in chunk 3, 0 elsewhere), all in ubatches 34/36/37, 10 of 12 at ubatch offsets 131-189; no mod-64/128 pattern,
runs <=3. No near-tie flips; but D (the reverted reference) is ALSO confidently wrong at most spikes (e.g. "( 122 km / h": D 'ut' 0.997,
C ' Scho' 0.999) and D's confident-wrong positions concentrate in the same ubatches → a region-local fault present in both builds, which
#32407 changes but may not cause. Stream-K overlap not computed (occupancy unknown). Data: evidence pack. **next:** owner decides; a
3rd reference for chunk 3 ubatches 32-37 (CPU or -fa off) would show whether D is also wrong there.
11-18 3080 3rd-reference test (Swift untouched; OCR not loaded, yield guard not triggered). SenseNova-Loop-9B = qwen35 backbone
(hd256, GQA 4) + layer loop + mHC, arch not in master → used bartowski Qwen3.5-9B Q4_K_M (fits FA-off 32k ub512, 1.2 GiB spare).
sm_86: C and D bit-identical (#32407 no effect here). FA-on vs FA-off: mean KLD 0.0013, KLD>1 1.7/10k spread over all chunks;
confident-wrong positions are the same with FA off, FA on and CPU (chunk 1: 4/4/4), incl. "km / h" → ' h' low on all three, which
disagree with each other (KLD 2-9). → confident-wrong at "km / h" is not FA-specific on this setup; 5090/27B chunk-3 burst not tested.
Data: evidence pack. **next:** owner decides; the deciding run is 27B FA-off (or CPU) at chunk 3 on the 5090 (needs a Swift window).
11-18 PRODUCTION-SHAPED HARNESS built, window PREPARED NOT RUN (no GPU/Swift touched). Corpus scratch hx/corpus: real rendered Swift
prompts (match GGUF template), first n_ctx tokens each, tokenized with specials (im_start = real token 248045), roles per token.
c32k 4×32768 (prompts 35-65k tok): scored assistant 20.4 %, tool_response 68.1 %; c64k 4×65536 (prompts 75-105k): assistant 65.3 %.
Tool patch hx/kld-v2.patch (C rebuilt, libggml-cuda md5 same; old build = prod libs md5-equal + rebuilt tool impl): pre-tokenized input,
streaming (bit-identical vs non-stream on CPU), exact true-token lp sidecar (true PPL(base)), dump cols clamp/lpbt/role. CPU checks
(Qwen3.5-0.8B): 338 control tokens = 171 im_start + 167 im_end; dump = log (mean KLD, max, top-1, PPL); sidecar PPL = writer PPL.
Clamp share: Swift ref on old corpus 14.3 % (chunk 1 29 %, not 30 % overall); 0.8B on new corpus 0.13 %, but 0.8B on old corpus also
0.02 % → the old-corpus clamp is 27B-specific; Swift's share on the new corpus is first measured by R1. Window hx/bin/window5.sh GO:
R1 old ref 32k → R2 C vs R1 (#32407) → R3 old -ub 256 vs R1 (noise floor) → R4/R5 64k 2 chunks if ≥7 min left; est. Swift off ~19 min
(13 min without R4/R5). Analysis: hx/bin/post5.sh (split assistant vs tool/user).
✅ 11-18 VERDICT: #32407 is HARMLESS for Swift's generated tokens; the 0.514 was noise on tool-output tokens. Window 08:56:13-~09:12
(Swift off ~16 min; restore verified: same build/cmd/exe/config, keepWarm, 200; env diff = systemd ids only). Results hx/w5/ana.out:
32k assistant tokens (n 13367): R2 #32407 KLD 0.00023 / top-1 99.80 % / max 0.04 / 0 spikes >0.1; R3 noise floor (old build -ub 256)
0.00022 / 99.80 % / max 0.06 → identical. 64k assistant (n 47561): R5 0.00057 / 99.23 % / max 0.29 / 0 spikes >1. All large KLD is in
tool_response tokens (true PPL 530-2076, clamp 15-22 %): R2 0.46 vs R3 noise floor 0.39 → any reduction-order change flips them. True
PPL 32k: ref 102.76, R2 104.27, R3 104.20. → no upstream report; a master-based fork may keep #32407. Old mixed-corpus KLD gates
were dominated by tool-output noise; future gates use hx corpus, assistant-token split. Ref .kld files in hx/kld (~65 GB) deletable.
✅ 11-20 CANARY VERDICT: KEEP ad9d9e8f (20261117-180259) — no rollback trigger fired. Swift on it since 11-18 10:26 (pid 2186240, then
2055981). Final 2 h report was never written; numbers from DB + msnap, new 11-18 10:30..11-20 03:41 (41 h) vs old 11-17 10:30..11-18 10:25
(24 h, 99 5xx all before P84 06:47). Agg tok/s @2 busy 84.8 vs 83.5; @3+ 114.0 vs 106.3 (+7 %); decode p50/p90 80.1/126.5 vs 68.7/102.8;
TTFT p50/p90 4.9/23.0 s vs 6.7/26.1 s; cache hit 77.9 vs 77.7 %; MTP acceptance 65.1 vs 65.9 % (-0.8 pt; post-P84 66.5); 5xx 0 (+1
502 at the OOM kill below) vs 0 post-P84; turns/h at busy-3 576 vs 566 (same-24 h new window 11-18 10:30..11-19 10:30). Confounds: mix
(life-raglit 749 vs 1478 reqs, aw4 5178 vs 4711), so decode tok/s partly mix; P84 (11-18 06:47) in old tail only. Restarts: (1) 11-18 10:26
planned reload for this deploy; (2) 11-20 03:41:10 systemd-oomd killed user@1000 init.scope (memory pressure 72 % > 50 %) → whole user
manager, corrallm and Swift down; user manager came back 06:52:00 (a sudo at 06:51:56), Swift pid 2055981 up 06:52:14. Swift was down
03:41-06:52 (3 h 11 min) — not a build fault; no CUDA error, no llama-server crash. Post-outage window 11-20 06:55..13:20: @3+ 104.9,
decode p50 91.6, 0 5xx. ✅ 11-24 oomd: cause = aw4 27 G + swap 99.97 % full; oomd picked user@1000 init.scope (corrallm units already had ManagedOOMPreference=omit since 11-05; honoured for memory pressure, same-owner cgroups). Applied: user drop-in ~/.config/systemd/user/init.scope.d/50-oomd-omit.conf (omit) + xattr; verified via systemctl show + xattrs. Open (owner, sudo): oomctl lists NO monitored cgroups since 11-23 → `sudo systemctl restart systemd-oomd`; optional user@1000 Restart=on-failure drop-in; journal full at 4 G (~3 days, llama-server output) → LogLevelMax on corrallm-agent (needs agent restart). Swift PID changes = 48 h non-ECC refresh, not crashes. Scripts: scratchpad canary/x.py.
Division of work: Claude prepares branches rebased on master, regression tests, repro programs, benchmarks/data tables and a
per-change review guide; the OWNER reads/understands the code, writes every post in his own words, and submits.
Chain (one open PR at a time):
- C1 MOOT 11-24: upstream #31669 (GDN replay) fixes it; p10 dropped from the 11-24 set. Was: p10 recurrent-rollback bug: (a) check master for an existing fix/issue; (b) repro on a public hybrid model
  (Qwen3.5-0.8B + MTP) as a regression test in tests/ (fails before, passes after) + fuzz evidence; also a non-Qwen hybrid +
  pure recurrent; (c) owner files the issue; (d) owner opens the fix PR (~150 LOC). Highest value: silent corruption.
- C2 data comments on existing PRs (no code): #31802 (p9: 5090 KLD ≈ 0 vs unfused, decode/VRAM, compile-time concern →
  template-instance split), #31031 (p11: domain list coverage 99.9 % vs mix48 91.8 %, acceptance), #30683 (p1: production use).
- C3 p8a thread-safe llama_context getters (small) → then p8b parallel per-slot sampling: issue first; backend matrix + TSan.
- C4 p4 cache metrics (drop id_slot): issue first, small PR.
- C5 p6 cross-slot share: issue/RFC with dense + MoE numbers first.
- C6 p3+p5 host prompt-cache arena: RFC; redesign on the ggml backend host-buffer API, off by default.
- Not proposed: p2 (policy), p7 (benefit unproven), p9b trim + p11 token list (our build/config).
**next:** C1 is moot; owner picks from the 11-25 carry-cost table (C2 comments first, prune p7/p3+p5 by measured value).
**risks:** ban risk from any automated upstream action; review time is the owner's; master drift breaks rebases.
**blocking decisions:** owner's GitHub identity for upstream (Nthalk?), disclosure wording, and whether to start C1 now.

### ◐ P82 — `sticky.keepWarm`: respawn an evicted model when it fits — 2026-11-14
Owner 11-14: build now; do not enable it on box1 until the "wait and see" check after idle unload was removed (done.md 11-14).
- Spec: a keepWarm model that is down, and was not taken down by an explicit unload, respawns once it fits in free capacity without evicting anything. Crash backoff applies. It is not persistent: it can still be evicted and restarted.
- Built: c3fad6c, 533283d (not deployed). `idleUnload` together with `keepWarm` is refused at config load. No respawn within 30 s of an eviction. Backoff starts at 10 s and is capped at 10 min. go test ./... passes.
- **next:** deploy with the next release. Then the owner decides whether to set `keepWarm: true` on nomic-embed-text.
- **optional extensions:** show keepWarm on the dashboard (ModelDef field + make dump-schema).
- **risks:** respawn and evict thrash with a large model that takes turns on the same pool; respawn during a P80 drain.
- **blocking decisions:** when to set `keepWarm: true` on nomic-embed-text (owner, after watching aw4's retrieval_unavailable rate).
- ✅ 11-17 07:21 (owner "Keepwarm now"): Swift sticky idleUnload 10m → keepWarm: true (config revision after 279; backup scratchpad
  cfg-kw.pre.yaml). Cause: aw4 traffic fell overnight → Swift idle-unloaded 04:45, 05:52, 07:11; each cold start ~4 min
  (27B load + 40 GiB arena pin + page-cache drop). Swift respawned 07:21:37 (pid 716107).

### ✅ P81 — Anthropic workspace usage limit → 402 upstream_funds_exhausted — 2026-11-14

aw4 (urgent, 11-14): since ~16:41 every anthropic-claude-sonnet-5-5 request returned the raw upstream 400 "You have reached
your specified workspace API usage limits. You will regain access on 2026-12-01 at 00:00 UTC." aw4's fallback keys on 402 /
upstream_funds_exhausted, so 39 sessions died in the 16:00 hour and 15 in 17:00 while Swift sat idle. Fix 53c9d05: marker
"workspace api usage limits" in fundsrefusal.go → 402 upstream_funds_exhausted; "regain access on <date> at <time> UTC"
→ error.retry_at (RFC 3339) + Retry-After seconds; /v1/capabilities 402 row updated; tests. Deployed v0.3.0-59-g53c9d05;
aw4 told. ✅ confirmed live: 17:26:37 Sonnet request → 402 upstream_funds_exhausted. Owner note: the Anthropic workspace cap (resets 12-01) is set on
Anthropic's side, separate from the earlier out-of-credit state.

### ✅ P80 — Drain-then-restart for local backends; no 502 on a known restart — 2026-11-14

aw4 (11-14): Swift restarts by bare SIGTERM (orchestrator, 18:26 11-13 and 13:58 11-14) gave 502 bursts (13:54 = 12, 14:24 = 7
per 30 min; "connection refused"/EOF while llama-server shut down and loaded). Handoffs (bin/deploy) gave none. aw4 retries 429
but treats 502 as a failed turn. Ask: drain/hold the queue and answer 429/503 + Retry-After during a backend restart.
◐ agent: `corrallm backend restart <model>` (drain → stop → respawn with current cmd/env/build → un-drain) + proxy maps
known-down/connection-refused-before-bytes to 503 + Retry-After; capabilities error rows. **Orchestrator rule until then:
do not SIGTERM a live backend; use the pause row + wait-for-idle path (P76 E2).**
✅ built 0c68240/58d310f/215be68/e131813: `corrallm backend restart <model> [--reason] [--drain 10m]` (DB row + SIGHUP-only
reload; daemon drains → SIGTERM (KILL 15 s) → spawn from reloaded config → done; fails if no daemon claims in 20 s);
proxy: local backend refused / closed before reply / known stopping → 503 `backend_restarting` Retry-After 5 s; draining
plain unload → 429 backpressure Retry-After 5 s; 502 only for malformed replies / remote upstream; mid-stream EOF = cut 200.
Only the main chat/completions path has the 503 fallback (realtime, tokenize, /upstream, extension APIs still 502). Goes live
with the next deploy (the COLMAP enable handoff deploys HEAD). aw4 must treat 503 backend_restarting as retryable.
**risks:** a held queue during a ~60 s Swift load adds latency; bounded drain cut-off; a request that always crashes the backend
becomes a retried 503.

### ✅ P79 — corrallm www site + install.sh on hz — 2026-11-14

Owner 11-14: site modeled on dun/para (static site/index.html, hz static service, `make site`/`site-push`), install.sh
("we like install.sh"), provider-compatibility matrix ("provider compatibility for features/shaming"), minisign-signed
releases + stable asset names (approved). ◐ agent building site/, install.sh, Makefile targets, release-dist + workflow
signing — no push/tag/site-push. ✅ 11-14 built 057c3f2/84d58be/38a7859: site/{index.html,favicon.svg,minisign.pub,
install.sh}, Makefile site/site-push/release-sign + stable-name archives, release.yml signs SHA256SUMS (fails early without
MINISIGN_KEY). Installer tested on a fake signed release (happy path, tampered archive refused, wrong key refused); v0.2.2
fails cleanly (no stable names). Untested: release-dist stable loop + release-sign (not run on box1: ui-build), root refusal,
Darwin. Assumed domain corrallm.iodesystems.com; slug IodeSystems/CorraLLM; README stale on guardrails/Messages/budgets
(cards taken from P60-P69 headers) — owner to check wording.
✅ 11-14 LIVE (owner: "you can do all the steps required. Go."): CI secret MINISIGN_SECRET_KEY = root key (dcf6baf);
main pushed + v0.3.0 tagged → release green with stable names + SHA256SUMS.minisig; hz `corrallm-www` static service
created via `hz` (token ~/.config/hz/corrallm-www.env, 600); `make site` + `hz-client site push` → https://corrallm.iodesystems.com
(/ text/html, install.sh + minisign.pub text/plain); `curl …/install.sh | sh` into a temp HOME verified the signature and
installed corrallm v0.3.0 + llm-bench + llm-bench-mcp. Slice done → move to done.md next prune. **risks:** compat claims must each carry a source URL; install.sh must not be confused
with the daemon's agent /install.sh. **blocking decisions (owner actions):** create the hz static service + token;
add the MINISIGN_KEY GitHub secret; pick the domain (default corrallm.iodesystems.com). **optional extensions:** none.

### ◐ P78 — SAM 3.1 + COLMAP-CUDA on the 3080 as extensions — 2026-11-14

Owner 11-14: "SAM3.1 and COLMAP nvidia, both on the 3080 (swappable), behind an openai api best effort api interface".
Assumptions: A1 each is a hosted extension like oidio (config.go:516-560); A2 service code in its own repo, corrallm
proxies; A3 no async job API exists today (no /v1/files, /v1/batches; proxy.go:683-698); A4 gpu1 ~9,877 MiB usable,
nomic 816 pinned, chandra/image/guard already timeshare (P34, P67).
DAG: ✅ R1 SAM 3.1 facts · ✅ R2 COLMAP-CUDA vs GLOMAP vs cuSfM · ✅ R3 wire schemas (OpenAI /v1/videos lifecycle,
Roboflow/fal SAM 3 bodies, COCO RLE) · ◐ R4 code audit (extension spawn/health, metering proxy.go:771-781,
capabilities proxy.go:3290+, iomodality.go:42, eviction under long holds manager.go:1794, ErrNoCapacity :488) ✅ ·
◻ M1 measure on 3080 (needs D1-D3) · ◻ P1 spec (needs D4, D5) · ◻ B1 SAM shim · ◻ B2 corrallm SAM route ·
◻ B3 job subsystem (uploads > 32/64 MiB body caps) · ◻ B4 COLMAP runner · ◻ T1 sandbox e2e (:6510) · ◻ T2 deploy.
R findings 11-14: SAM 3.1 = official facebookresearch/sam3 (Py≥3.12, torch≥2.7, CUDA≥12.6; HF sam3.1 page: no
transformers integration; 3.1 gain is video-only), ~3.3-3.9 GiB (3rd-party, unmeasured on 3080), output masks/boxes/
scores (shim encodes COCO RLE). COLMAP 4.2.1 from source sm_86 (CUDA 13 unverified); GLOMAP = `global_mapper` in
COLMAP (not resumable); extraction/matching/PatchMatch/`mapper` resume from db; pyCuSFM needs prior poses → out.
corrallm: SAM fits the extension path (route + routeEmits + capability string + capabilities row; 32 MiB cap ok;
health = TCP dial, 120 s); COLMAP needs job state + uploads in the extension (handoff drain ignores jobs), GPU-time
billing is new. No gateway exposes segmentation/3D under an OpenAI surface (found none). Wire schemas:
scratchpad p78-wire-schemas.md.
**Owner 11-14: "I like all the recommendations. Go."** → D1 COLMAP 4.2.1+CUDA, `mapper` default; D4 yield at stage
boundaries; D5 routes as recommended; D6 job state/uploads/runner inside the extension. GPU-time billing deferred.
D2 (SAM HF licence) and D3 (window) still need the owner's own action/time. New owner question: how are positions
encoded (SAM prompt coords; COLMAP pose priors for a subset of images) → answered in the spec.
◐ P1 spec → plan/p78-sam-colmap.md (agent) · ◐ COLMAP CUDA-13 build feasibility in scratchpad (no GPU runs).
COLMAP build 11-14: source build blocked on 17 apt dev packages (sudo; list in agent report: boost, eigen3, ceres,
openimageio, cgal, glog, gflags, metis, suitesparse, glew, gtest…); CUDA 13 untested. pycolmap 4.2.1 + pycolmap-cuda12
wheel works without sudo (scratchpad colmap/venv, 410 MB, has_cuda, sm_80 cubins → sm_86 not yet run, distro
libcudart 12; API: extract_features, match_exhaustive, incremental_mapping, global_mapping, patch_match_stereo,
stereo_fusion, create_pose_prior_bundle_adjuster). Assumption: runner uses the wheel (orchestrator rec; owner said
"do the dev work upfront" without objecting).
Owner 11-14: applied for the SAM 3.1 HF licence — "do the dev work upfront and we'll get the model when it is
approved." → B1-B4 start from the spec; SAM tests run against stubs until weights arrive.
✅ P1 spec plan/p78-sam-colmap.md (a424330): positions = SAM pixels after EXIF rotation, box [x0,y0,x1,y1] exclusive
edges; COLMAP pose_priors (position + covariance, WGS84/cartesian; no rotation prior; EXIF GPS always read;
pose_prior_mapper needs ≥3 priored images; mixed coordinate systems abort — incl. gravity-only EXIF rows [U]); gpu1 via
a lease API, mapper on CPU; sandbox moved :6510→:6512 (collides with live agent). New decisions D4a (yield mid-stage by
kill+resume; rec yes), D7 (lease ignored 60 s → stop service, rec), D8 (defaults: EXIF GPS on, 7 d expiry, 50 GiB/key,
5000 images/job). CONFLICT: spec B4 is a Go service calling the COLMAP CLI (needs the source build = sudo apt deps),
but only the pycolmap wheel works without sudo — owner picks.
✅ B1 sam3shim (~/local/src/iodesystems/sam3shim, local only; 50 tests; RLE byte-identical to pycocotools; real Sam3Backend
written, UNRUN — weights gated) · ✅ B2 corrallm SAM route 279edd9/1ef6c1d (capability image.segment, images=1 metering, capabilities
row, shim 400s passed through; NOTE shared 413 body type invalid_request_error → request_too_large on every handleInference route;
sam3 extension needs `modalities: {image: {}, text: {}}` under provides.segment). B2 not deployed.
✅ 11-14 HF licence approved (owner) → M1-SAM: ~/.corrallm/models/sam3.1/sam3.1_multiplex.pt (3.5 GB fp32); torch 2.10.0+cu128,
sam3 eef6839 (scripts/venv-sam3.sh); 3.1 is a multiplex video checkpoint → backend builds the multiplex model and runs its parts
per image (sam3shim 4451a12/9581947/8ff1d37). 3080 bf16: load 21-54 s, VRAM 4,102 MiB loaded / 5,956-6,214 MiB peak, latency
text 267 / point 210 / box 210 ms @1024 px (~+30 ms @4000 px; input resized to 1008), RSS 7.7 GiB at load; fp32 ~3.3× slower, masks
IoU ≥ 0.998 vs bf16. Correct on 3 photos (box mask 100% inside box). Bare "person" scores 0.06 (sam3 itself too) — phrasing
matters. Rec config: ramUsage {gpu1: 6800MiB, system: 8GB}, loadSeconds 45, MemoryMax 12G. Left: HTTP run with real backend,
install into ~/.corrallm/ext/sam3/venv, enable extension + deploy B2.
**Plugin convention (owner 11-14):** in-tree plugins live in corrallm `ext/plugins/<name>/` (sam3shim moves to
`ext/plugins/sam3.1`, colmap to `ext/plugins/colmap`); oidio stays its own repo. EVERY plugin, in-tree or external, exposes
`make install-corrallm-plugin` → ${CORRALLM_EXT_DIR:-~/.corrallm/ext}/<name>/ (own venv/binary, no sudo, idempotent, atomic
swap, writes extension.yaml = its corrallm config block, prints the reload step, never reloads or downloads weights) and
`uninstall-corrallm-plugin`. corrallm top level: `make ext-install EXT=<name>`. ✅ oidio target 831c062 (oidio repo;
live oidio still runs /home/nthalk/go/bin/oidio — switching to ~/.corrallm/ext/oidio = merge its extension.yaml + reload; not
done; oidio working tree has uncommitted edits). ✅ sam3shim → corrallm ext/plugins/sam3.1 (069c9cc subtree, 9c42540 targets); live sam3 now runs ~/.corrallm/ext/sam3.1 (installed via `make ext-install EXT=sam3.1`, config cmd path switched, verified 200 score 0.728); old ~/.corrallm/ext/sam3 (7.1 GB) removed.
✅ 11-14 SAM LIVE (owner "Approved"): deploy v0.3.0-7-gfe2a802; extension `sam3` (~/.corrallm/ext/sam3/venv, port 5821,
ramUsage gpu1 6800MiB, MemoryMax 12G, sticky ttl 2m / idleUnload 5m) → `sam3-segment` in /v1/models. E2E through :8111:
truck.jpg concept "truck" → 200, 1 mask score 0.728, cold load 51.6 s, warm 1.35 s; activity rows written (cost_usd 0).
Request shape (spec/shim, NOT my earlier chat proposal): `image` is a string (data URL / base64 / URL), prompts `type:
"concept"` (text, box exemplars) or `"visual"` (points/box), response `results[].predictions[]` {score, box, area, mask RLE}.
✅ 11-14 SAM API RESHAPED to /v1/images/edits style (owner "I think so. yeah"), deployed v0.3.0-28-g4272c5d + plugin reinstalled:
request {model, image | image[] ≤16 (JSON or multipart), prompt, points, boxes (flat or per-image lists), n, response_format
rle|png (polygon → 400 unsupported_value), threshold}; response {created, data:[{index,width,height,segments[{score,box,area,
mask}]}], usage{images,masks}}; billed per image from usage.images. E2E 2× truck.jpg: text 0.728, text + box exemplar 0.992,
same mask (area ~636k px), cold 44.9 s. OPEN (owner): shim fetches http(s) image URLs (public addresses only, no DNS-rebinding
guard) — keep or disable (rec disable).
**Owner 11-14 "Let's go":** D4a yes (yield mid-stage via kill + resume), D7 stop the service after 60 s, D8 defaults (EXIF GPS on,
7 d expiry, 50 GiB/key, 5000 images/job), COLMAP engine = source build (17 apt dev packages; no passwordless sudo here → owner
runs the apt line). ✅ B3 83cd361..15a2d71 (not deployed): `Extension.Routes` + `Extension.Lease {token, max, yieldGrace}`; streaming
proxy for /v1/files, /v1/uploads, /v1/reconstructions with owner header = sha256(caller key) (forged one replaced; lists
filtered by the extension); lease API POST/GET?wait/DELETE /api/v1/leases (429 lease_busy + Retry-After, 10 s fresh
protection, 90 s expiry, D7 stop after yieldGrace); errors in OpenAI shape (invalid_request_error + code; 507
insufficient_storage). Risks: routes mount at boot only (a reload does not add a route); D7-stopped persistent ext restarts
on next request; GPU-seconds per owner not in events. Apt deps installed by owner 11-14. **Access policy (owner 11-14):** "The sam/colmap
should be keyless, and the provider should configure keys, default for extensions and providers is open until locked
down." → keyless callers served everywhere by default (unknownKeys.allow unset = true is intended); extension APIs follow
the same policy (✅ ffac12f: B3's 401 dropped, anonymous owner = sha256("corrallm:anonymous"), OpenAI-shaped 401
invalid_api_key / 403 permission_error when locked down). ✅ 0caf3d4 capabilities: oidio-tts input text (was audio;
EffectiveModalities default), models carry `output_formats` (sam3 mask: rle, png) + image formats/maxResolution/maxCount,
every /v1/capabilities row has request_content_types / response_content_types. Deployed v0.3.0-34-g0caf3d4; live sam3 config
now declares image {formats [jpeg,png,webp], maxResolution 4096, maxCount 16}. OPEN: anthropic-claude-* advertise text only
(Claude takes images) — ✅ 11-14 verified (owner "Yes"): shim v0.6.0 maps image_url data/https → Anthropic image blocks
(shim.go:394-502; TestAnthropicRequestImages), /v1/messages passes image blocks unchanged; no input-modality routing guard.
Live config: the 4 anthropic provider models now declare image {png,jpeg,gif,webp} + text. claude-sub-* left text-only
(same passthrough, untested). Gaps: no corrallm-side image test through the Claude path; a lane failing over from Claude to a
non-vision model would drop/refuse images; image URLs fail on the reverse (Anthropic→OpenAI) leg (reverse.go:118). ✅ B4 colmap plugin ext/plugins/colmap (b511b20..1852b74, not live): COLMAP 4.2.1 builds with CUDA 13.3 sm_86 unmodified
(672 s; OIIO cmake fix script), colmap-svc Go module; OpenAI-shaped files/uploads/reconstructions; variants cameras,
transforms (nerfstudio, matches its reader to 3.6e-15; PINHOLE→OPENCV like nerfstudio), sparse, dense, mesh, glb (Khronos
validator clean; z-up→y-up (x,z,−y)), log; video → 400 (no ffmpeg). E2E 30 images on 3080: sparse 31 s (extract 4.6 s /
5,846 MiB, match 4.0 s / 5,336 MiB, map CPU 21 s, 30/30); dense run 70 min (PatchMatch ~1,054 s / 1,230 MiB @1600 px, fusion
14 s / 805k pts, Poisson CPU 2,606 s / 2.7 GiB). Priors: 10 → aligned rms 0.0053. Real yield: extract stops 0.15 s, PatchMatch
~4 s, resumed at view 26/30; exhaustive matcher ignores SIGTERM in a block → force-kill after 10 s. D7 restart mid-map → 30/30.
Lease sizes (3200 px): extract 6,144 / match 5,632 / dense 5,120 MiB (dense estimated). extension: port 5822, persistent,
model colmap-sfm, routes ×3, lease max gpu1 8GB. Only a FAKE lease server exercised so far.
✅ 11-14 16:08 COLMAP LIVE (owner "Colmap and sam live please"): handoff to v0.3.0-43-gfac75ce (built from a clean
worktree; P80 not yet in it), config rev 250 adds extensions.colmap (port 5822, token via `config secret set`).
T1a real lease: 12 images sparse 1024 px → 8 s, 12/12, leases granted/released, transforms + sparse downloaded.
T1b NOT DONE: guard (5.6 s) and chandra (21.8 s) loads fit beside the lease → no yield; BUT chandra's load made corrallm
evict idle guard, nomic AND SWIFT (5090) because makeRoomLocked evicted any idle model sharing a pool (`system`) even when
freeing it gave no gpu1 memory → aw4's next request waited 83 s (200). Fix 178a885 (evict only residents that free a short
pool; regression test) + e766b01 (glb content type) cherry-picked to main, tests pass, NOT deployed. Other issues:
multipart uploads logged as status 100 (Expect: 100-continue); job polling writes one activity row per GET (593 in test).
✅ 16:2x DEPLOYED v0.3.0-51-g5c194ec (owner "Yes hit it"): P80 + eviction fix live; aw4 told 503 backend_restarting is
retryable. Swift reloaded during the handoff (pid 3494216 → 3500344), yet 55 Swift requests in the window were all 200, 0 5xx
(P80 held them). p6 still on (xslot_attach_total 4 after reload). ✅ T1b PASSED 16:41-16:57: 12 images 3072 px dense, lease 4,718 MiB; chandra (6,210 MiB measured) + nomic 1,430 >
10,240 MiB gpu1 → yield. OCR request 200 in 14.6 s (10 s yield + ~4 s load). PatchMatch ignored SIGTERM → SIGKILL at
--yield-kill 10 s (half view lost); lease re-granted 16:42:24 after chandra idled, resumed at view 3/12 (1-2 skipped),
completed 12/12, dense 20.6 MB + transforms downloaded. Swift untouched, 0 5xx. Follow-ups: (a) dense lease over-declared
(PatchMatch used 1,698-1,996 MiB at 3072 px vs 4,718 leased) → shrink so chandra fits beside it; (b) re-grant evicted
nomic as well as chandra (no pruning of unneeded victims) — owner call; (c) D7 untested (no test hook); (d) job log
prints retry_after=0s (text only). ✅ ALL 4 DONE (owner "Do all 4"): 3c9a631 per-job lease sizing from measured fits ×1.2 (dense
3072 px/12 img 4,718 → 2,560 MiB; match fixed 1,792; extract was UNDER-declared, now 176 + 802·Mpx → 7,040 @3072; runner
logs gpu_peak_mib; each fit has 2 data points), ee09515 pruneVictimsLocked (manager.go:2124; reverse pass drops unneeded
victims, also on lease grants), 042d7c7 COLMAP_SVC_TEST_IGNORE_YIELD test hook + TestIgnoredYieldStopThenResume (3/3),
182e0fb Retry-After text. Deployed v0.3.0-57-g042d7c7 + `make ext-install EXT=colmap`; colmap-svc (no jobs) restarted onto
the new binary, respawned on the next request.
**next:** owner go → install, COLMAP_LEASE_TOKEN in ~/.corrallm/credentials, merge block, corrallm RESTART (routes mount at
boot; evicts resident models incl. Swift) → T1a/T1b against the real lease manager. **open:** Poisson depth default (43 min
for 30 images); dense VRAM at 3200 px unmeasured.
**next (was):** spec lands → launch B1-B4 (SAM shim with a model stub; COLMAP runner on pycolmap; corrallm routes + job
proxy) → M1 when the HF licence is approved + a window is picked.
**risks:** multi-hour COLMAP holds gpu1 → guard 429s for hours; SAM VRAM unmeasured (blog ~4 GB); photo-set uploads
exceed body caps; COLMAP mapper likely not resumable mid-stage; P34 cross-model queue not built.
**blocking decisions:** D1 which COLMAP (rec: COLMAP+CUDA, GLOMAP as mapper option); D2 accept SAM 3.1 HF licence
(owner only); D3 gpu1 test window (rec: off-hours); D4 preemption (rec: yield at stage boundaries); D5 API shape (rec:
`POST /v1/images/segmentations` Roboflow-shaped; `/v1/reconstructions` on OpenAI /v1/videos create/poll/download).
**optional extensions:** SAM video via /v1/realtime; 3DGS from COLMAP output; CPU COLMAP fallback; SAM→OCR.

### ◐ P77 — llama.cpp v1.0.0 + our patch stack — LIVE 11-13 18:26

Owner 11-13: "Let's do llama 1.0 and our patch stack on it." Serving build 12300 (`ccd360f06`,
0.9.0-dev); upstream tagged `v1.0.0` = `b1b770d90d94cad9e9ea5b993bdbc383a522fb28` (59 commits on ccd360f06).
Why still on b12300: config_tool ref is PINNED to ccd360f0 (P75 N12 canary), so the 06:00 gated
rebuild has nothing to do. Patches live outside the repo, in ~/.corrallm/tools/llama.cpp/patches/.
- ✅ 0002-0006 apply clean (git apply, no fuzz) on v1.0.0; patch files unchanged (hash 09f9a61f5349).
- ✅ Test build via the recipe in a SEPARATE prefix (production bin/ untouched):
  ~/.corrallm/tools/llama.cpp-p77/builds/20261113-181416-b1b770d9, `1.0.0-dev (build 12359, commit
  b1b770d90)`, stamp `head=b1b770d9… patches=09f9a61f5349 archs=86;120`, CUDA 13.3, runtime check ok, 1082 s.
- ✅ CPU-only checks (CUDA_VISIBLE_DEVICES empty, port 5977, no GPU touched): the full Swift flag line +
  `--cache-ram-policy weighted` parses; embed/OCR flags parse; Qwen3Guard-0.6B serves chat with
  `id_slot` (non-stream + last stream chunk), `timings`, /slots, /props, /metrics incl. all
  `llamacpp:prompt_cache_*` series. NOT run: CUDA, MTP, pinned pool/compaction under load, P52 bench.
- Upstream changes that touch us (none breaks a live cmd): `--defrag-thold` removed (no cmd uses it);
  http(s) media URLs to private/LAN addresses now refused unless `--media-allow-private-urls`
  (server-common.cpp handle_media; data: URLs unaffected); CORS/Host checks apply only when
  --cors-origins is not `*` (default `*`); tools/MCP on non-loopback need an API key (not used).
- ✅ 11-13 CUDA test on the 3080 (GPU UUID pin, ports 5977-78, production untouched, PIDs 585004/2129566 same before/after, peak 2.5 GiB of 9.0 free): ldd = cudart/cublas 13 only; sm_86 loads; nomic embed cosine 1.000000 (20 texts) vs ccd360f0, 20-text batch 67 ms both; Qwen3.5-2B Q8 chat (parallel 2, kv-unified, --cache-ram 1024 weighted, ctx-ckpt 8, pool RESERVE=1) 3 runs x 7 turns, stream + non-stream: id_slot set, 12/21 prompt-cache hits, cache_* + host_pool_* metrics present, cold prefill 10,700 vs 10,774 tok/s, decode 181.4 vs 181.9 tok/s, warm resume 0.772 vs 0.785 s; draft-simple spec (0.8B draft, probabilistic) runs, accepted ~50 %, decode 63-76 vs 63-80 tok/s; 150-request fragmentation churn at --cache-ram 700: 0 errors, 66 budget evictions, compaction counters stayed 0 (never triggered; 'failed to restore kv cache' lines = test kv too small, production build logs them too). No CUDA errors/crashes. NOT tested: MTP (no small MTP GGUF), compaction under CUDA, Swift-size load, dmesg (restricted).
- ❓ 11-13 18:18 swap attempt BLOCKED at the trigger: ref set to b1b770d9 + `config load --force` + reload OK
  (backends kept), but no way to start the gated job without the owner: POST /api/v1/tools/build needs an
  admin SSO session (admin token disabled; auth.Middleware has no loopback path); the dashboard in Chrome
  is signed out (agent may not sign in via SSO); the only other gated path is the watcher at rebuildAt
  06:00. Config REVERTED to the pre-P77 export (diff identical), so the 06:00 slot will not swap unattended.
  Files: ~/.corrallm/config-backup-pre-p77-20261113.yaml (= current) and session scratchpad p77-config.yaml.
- ✅ 11-13 18:21-18:28 SWAPPED (owner: "just swap it out"; gate skipped by owner call, 3080 test = evidence):
  build copied into ~/.corrallm/tools/llama.cpp/builds/20261113-181416-b1b770d9 (RUNPATH $ORIGIN, libs
  resolve in-dir); ref pinned b1b770d9 (scratchpad p77-config.yaml) + reload; `corrallm tools activate
  llama.cpp 20261113-181416-b1b770d9 --server box1`; embed SIGTERM (idle), Swift SIGTERM at first both-idle
  instant (87 s wait) → respawned on 1.0, /health ok 18:27:57. Cost: 12×502 connection-refused at 18:26
  (shutdown + load), 0 streams cut. First 5 replies: 200, decode 68.2 tok/s, prefill 1,671 tok/s, cache 42.5% (cold).
  Rollback: `corrallm tools activate llama.cpp 20261112-081721-ccd360f0 --server box1` + load
  ~/.corrallm/config-backup-pre-p77-20261113.yaml + respawn backends.
- 11-13 19:00 decode -9..12% on 1.0 (first 31 min, n=230) is NOT the restart curve: old-build spawns 0-30 min decode >= steady (20-50k 84.2 vs 82.1 tok/s, n=2581/48056, 14 spawns/7 d); 1.0 20-50k 74.9 tok/s, 95% CI -7..-15% vs old fresh; same-hour prior days -8%; lower inside every concurrency stratum; MTP acceptance equal (0.662 vs 0.655, 187k/6.57M drafted tokens); startup logs identical but build id/fit time; 5090 at 400 W sw power cap 2745 MHz (no pre-swap baseline). Per-instance old steady medians span 77.6-109.8, so n is small. Suspect (unverified): ggml-cuda.cu:2491-2497 few-row MMQ for 2-24 src1 columns (0fb8f1577, #31533) takes the MTP verify batch (5 tokens, Q6_K, FORCE_MMQ=1). Re-measure at 24 h.
- 11-13 few-row MMQ (0fb8f1577 #31533) is NOT the cause on the 3080: Q6_K (Qwen3.5-2B requantized, -fa on -ngl 99 FORCE_MMQ=1, batched-bench ~1.5k ctx, 3 reps alternating) decode ccd360f0 vs 1.0, tok/s total: n=1 215/214, n=2 403/409, n=3 483/485, n=4 587/632 (+7.7%), n=6 726/836 (+15%), n=8 790/1010 (+28%); test-backend-ops MUL_MAT q6_K m=4096 k=14336: n=4 197.6->138.3 us (-30%), n=8 261->143 us; n<=3 and n=512 equal. Few path routes Q6_K at src1 cols 4..24 on Ampere..Blackwell (mmq-few.cu:834-844, gate :847-862, call ggml-cuda.cu:2490-2497), tuned on 5090 only; no runtime env var disables it (only compile-time GGML_CUDA_FORCE_CUBLAS, mmq-few.cu:815). 5090 not tested (rule); the -9% on 5090 is not explained by this path. Suspects left: other 59 commits (FA, GDN, graph), MTP verify shapes.
- ✅ 11-14 06:16 overnight readout (5,406 Swift req since swap, vs prev 7 d same hours 18-06, 37,117): decode
  <20k 89.5 vs 88.2, 20-50k 83.1 vs 82.0, 50k+ 73.8 vs 76.0 tok/s (-3%); prefill 1,492 vs 1,408; hit 0.918 vs
  0.910; 5×502 (0.09%), 0 Swift restarts. The 18:28-19:00 -10% dip did not persist (by 20:00 at baseline).
  Queue avg 11.4 s vs 1.9 s = load: night 11-14 00-05 had 2,929 req / 2.74M out tok vs 2,047 / 1.73M on 11-13.
  0006 on 1.0: 329 compactions, 171 skipped (=frag evictions), 96 budget; hits 4,269 / misses 279.
  06:00 drift check failed: "could not reach github.com" → no rebuild, no P52 bench ran.
**next:** (optional) 18:28 readout for the full 24 h; check why the 06:00 drift check could not reach github. Was: 24 h readout on 1.0 vs the 0006 readout (P75 N12): decode, hit rate, host_pool compactions
(first CUDA proof of 0006 on 1.0), 5xx, crashes. 06:00 rebuild may re-run (hand-copied build's stamp
may not match) → P52 bench vs ccd360f0 happens then (~1 min Swift pause); fine.
**risks:** 0006 compaction under CUDA unproven until live counters move; MTP on 1.0 only seen live; KLD refs (~/.corrallm/var/kld) tied to ccd360f0;
P75 N12 readout done 11-13 (commit 86cd7a8).
**blocking decisions:** none. **optional extensions:** move the patch stack into the repo (owner 11-13: no).

### ⏸ P76 — Q6 (llama.cpp Swift) vs NVFP4 (ninfer, base Qwen3.8) A/B — 2026-11-11

**Parked 11-13 (owner: "it's a stay-signal").** Stay on Q6_K_S: nvidia NVFP4 and UD-Q5_K_XL both
fail the KLD bar (E, E2 below). **resume condition:** a QAT NVFP4 checkpoint (e.g. QUASAR) for
Qwen3.8-27B or a newer base model exists — check it with the E KLD recipe against base Q8_0.
F/G not run. ninfer row `local/Qwen3.8-27B-nvfp4-ninfer` stays registered, no lane.

<!-- P76 detail kept for resume -->

Owner 11-11: "I might want to go back to vanilla at a better accuracy - I don't mind nvfp4 if we can
get quality out of it"; wants par 3; "Check the unsloth nvfp4 against ninfer's format, download, then
let's get ready to run the q6Vnvp4"; A/B by aliasing must show which model did what, also to dun/aw4.

Evidence (research, not measured here):
- ninfer loads only `.ninfer` v3. `neroued/Qwen3.8-27B-nvfp4-NInfer` = 22.09 GiB, built from
  unsloth/Qwen3.8-27B-NVFP4 rev 60e813d4: MLP L0-55 NVFP4, attn/GDN/embed/lm_head/MLP L56-63 FP8,
  vision + MTP + DFlash2. Resident 19.7 GiB (MTP3). KV pool 262k @2 lanes, 253k @4.
- Published: decode 148-170 tok/s single (MTP3), 291 total @C=2; prefill 8,658 tok/s @64.5k; all
  with prefix reuse OFF. KLD 0.0510 (ninfer-ext table, wikitext 4k; Q4 0.0429 in the same table).
- Risks: ninfer #414 (4 concurrent → 500, /health 503 until restart), #339 (2 lanes 60-70k wedge),
  #394 (full cache → multi-turn chat resumes at system prefix; tool loops said unaffected), #371.
- vLLM alternative: same Unsloth NVFP4 (23.4 GB); 5090 decode ~60-80 tok/s without MTP; hybrid
  prefix cache experimental (784-token blocks); host offload for GDN state unconfirmed. Not chosen.
- corrallm gaps for a ninfer backend: slotAffinity off; /metrics map
  `ninfer_prompt_tokens_cached_total`; context/lanes declared by hand.

DAG: A format check + download (running) · B ninfer build at HEAD: ❓ needs `libhwloc-dev` (owner
sudo; recipe preflight fixed 983eef0) · C ✅ d11b92d headers X-Corrallm-Requested / -Served /
-Request-Id (= activity.ticket) on every inference reply; NOT deployed (deploy after 15:28 with the
agentkit bump: a handoff mid-N10 resets slot state); clients aw4/dun/agentkit must log them · D register a ninfer model, no lane, smoke on
gpu0 (Swift off the card) · E llm-bench Q6 vs NVFP4, 3 runs/arm · F 1 h aw4 replay at 3 lanes
(500/503, cache reuse ON) · G alias A/B by time block with per-call model attribution.
✅ D smoke 11-12 (row `local/Qwen3.8-27B-nvfp4-ninfer`, port 5807, model-id qwen3.8-27b-nvfp4, no
lane, fp8 KV, 2×86016, MTP3, vision, prefix reuse, --no-cuda-graph): fp8 KV pool ~239k tok, bf16
~128k (does not fit 2×86k); VRAM 31.5 GiB; 40k cold TTFT 5.4 s (7.4k tok/s), warm 0.10 s; decode
1 stream 116, C=2 242 total (graphs OFF); C=4 all 200 (#414 not reproduced). Graphs ON aborted:
cudart 12+13 mix → fixed 263dec5 (CUDAToolkit_ROOT); build 20261112-153946 links only
cudart 13.3. **next window:** drop --no-cuda-graph from the row, re-measure decode. Found: tool
stamp omits the recipe hash, so recipe-only fixes need --force. nvidia NVFP4 downloaded
(~/.corrallm/models/nvfp4/nvidia-Qwen3.8-27B-NVFP4): MLP L0-63 + lm_head NVFP4, attn/GDN FP8,
MTP+vision BF16 — more aggressive than Unsloth; ninfer recipe needs a variant. E plan: KLD on
~40 swift-prompts cut to 8k/32k+, reference base Q8_0 on gpu0 (llama-perplexity
--kl-divergence-base), candidates top-k logprobs (ninfer if it gives prompt logprobs, else vLLM),
MemoryMax per run.
✅ E window 11-12 12:23:40–12:40:14 (16 min Swift off; pause row `local-Swift-1.5-Qwen3.8-27B-Q6_K_S`
+ handoff; 93×429, 0 5xx in window; 2 in-flight streams cut at the reap — handoff reaps a paused
backend while the old process still drains it; 1×503 client gave up during reload). llama.cpp
ccd360f0 runs the nvidia ModelOpt checkpoint natively (convert keeps NVFP4 + F8_E4M3; 19.6 GiB).
KLD vs base Q8_0 (bartowski 87410e7b), swift-prompts corpus, llama-perplexity:
8k: Q6_K median 0.0014 / top-1 86.5% / PPL 1.008×; NVFP4 f16 KV 0.0316 / 70.8% / 1.29×;
f16-K q8-V 0.0311 / 71.0%; q8/q8 0.0311 / 70.8%. 32k: Q6_K 0.0012 / 86.7%; NVFP4 0.0264 / 71.5%.
Means (0.58 Q6_K, 1.86 NVFP4) carry a heavy tail (5–10% tokens >2.6 even for Q6_K; not explained).
Speed f16/q8 KV: pp4096 6271 vs 2893, tg128 69.1 vs 59.1 (no MTP). **Verdict: nvidia NVFP4 fails
the bar (≈22× median KLD); KV type changes <1%, so a k16v8 KV mode is moot.** Ref .kld files kept
(~/.corrallm/var/kld, 81 GB). Logs S/kld-window/. **next:** owner: try QAT (QUASAR) or stop NVFP4;
RedHatAI = PTQ like Unsloth, expect the same.
✅ E2 11-12 12:59–13:06 (7.6 min off; waited for idle slots → 0 cuts; 25×429): unsloth UD-Q5_K_XL
(rev 4af51b35, 20.98 GB, owner gate ≤ Swift 22.86 GB): 8k median 0.0021 / top 85.0%, 32k 0.0018 /
84.5% — 1.5× Q6_K's median, −1.5 pt top-1; pp 3049 / tg 64.4 (Q6_K 2893 / 59.1). f16-K/q8-V
2×86k needs 31.9 of 31.4 GiB (KV 53,312 B/tok: 17 attn layers × 4 KV heads × 256) → no fit;
q8/q8 fits (29.3). **Verdict: regresses KLD vs Q6_K → fails the bar.**
**blocking decisions:** each D-G run takes Swift off gpu0 (aw4 gets 429s);
start after 15:28 (P75 N10 A/B ends). **optional extensions:** convert the current Unsloth head
ourselves if it differs from 60e813d4.

### ◐ P75 — Prompt-cache miss attribution, patch 0005 (LRU + hits + metrics), slot affinity — 2026-11-10

**Patch names (renamed 11-14, owner; content/order/hash 09f9a61f5349 unchanged; files in ~/.corrallm/tools/llama.cpp/patches/,
applied in name order — keep single-digit pN or zero-pad before p10):** p1-reuse-checkpoint (was 0002, upstream PR #30683:
reuse an earlier context checkpoint when a prompt diverges) · p2-end-checkpoint (was 0003: checkpoint at the exact end of the
prompt, no 4+n_ubatch offset) · p3-pinned-cache-pool (was 0004: host prompt cache in a pinned-RAM pool + overflow heap,
CUDA batch-get) · p4-cache-lru-metrics (was 0005: LRU eviction, hit/miss/eviction /metrics, id_slot in OpenAI replies) ·
p5-cache-compaction (was 0006: defragment the pinned pool instead of evicting) · p6-cross-slot-share (planned, was "0007":
copy another slot's live KV). Older text below uses the 000N names.

**11-14 slot-switch finding (v1.0+0002-0006, code refs ~/.corrallm/tools/llama.cpp-p77/src/tools/server/):** the same-host
cache covers ~94% of slot changes (1,888 of 2,010 switches hit). The 121 misses (2.44M tok / 12 h): 80 had the previous slot
BUSY at arrival (2.03M tok; 66 with both slots busy → deferred, took whichever slot freed first); 41 had it IDLE (0.41M) —
the idle-slot save (`cache_idle_slots`, server-context.cpp:3135-3149) runs AFTER slot choice (:3097), and the 0.9
similarity pick (:1877) fails when the new prompt grew >10%, so LRU picks the other slot and its cache lookup runs before
the save. A similarity pick with f_keep ≥ 0.5 truncates without saving (:1894). No cross-request seq_cp (hybrid seq_cp
exists, llama-memory-hybrid.cpp:153). Fix options (owner to pick): (1) save idle slots before choosing a slot (~20-line
patch, fixes the idle cases); (2) choose the idle slot with the longest prefix ≥ 50% instead of the 0.9 threshold;
(3) slot-aware dequeue in corrallm (fixes the both-busy cases, most of the lost tokens); (4) cross-slot seq_cp (most work).
**Owner 11-14:** do (3) now as an opt-in per-model option ("will require more queue population") — ✅ built
935a579/c5c18b9/bd7bb4f/0ca25cb, ✅ LIVE on Swift 11-14 11:21 (owner: "Deploy, no a/b required"; deploy v0.2.2-67-gccb3461 after test fix ccb3461; first 30 turns: pinned 16 / moved 10 / assigned 3, 27 hits, 31×200; aw4 informed of the semantics): `slotAwareDequeue` (+ `slotAwareDequeueMaxSkips` 0→2,
`slotAwareDequeueMaxWait` ""→2s); order own-slot > unsettled (round-robin free slots, explicit id_slot) >
homed-elsewhere; pins every chat turn like slotAffinity (N10 lost — but N10 predates 0006, its losses were
`pinned` rows evicted by fragmentation). `X-Corrallm-Slot: <instance>/<id_slot>` (informational, in
/v1/capabilities). Identity: `prompt_cache_key` > X-Corrallm-Conversation > inferred head key, per caller key
(changes identity for anyone sending it, flag on or off). Swift needs only the flag (maxConcurrent 2 = --parallel 2).
A/B: 2 h on/off blocks like N10 + `--by affinity` reordered counts + queued_ms p50/p90. Open: R-rule text in
recommend.go still recommends slotAffinity; pre-existing failing test TestPacedDayRefusesUntilATimedBudgetPays (date-dependent). Investigate (4) — ✅ prototype works (3080, scratchpad xslot/xslot-prototype.diff, 97 lines in
server-context.cpp get_available_slot, gated LLAMA_XSLOT=1, LLAMA_XSLOT_MIN 256): under --kv-unified seq_cp shares
attention cells (metadata, 2.07 ms @32k cells) + recurrent copy-on-write (~150 MiB GPU-GPU, est.); checkpoints are
shared_ptr so partial prefixes reuse the normal restore path; MTP KV follows via common_memory, pending_h copied.
Qwen3.5-0.8B/2B hybrid+MTP: busy source 10,100→28 tok prefilled (981→98 ms), idle 10,316→221 (882→91 ms);
idle output byte-identical to same-slot reuse; 60-req 3-client stress 0 errors. Upstream PR #30970 (same idea,
open, conflicts) DISABLES itself with spec/MTP. Risks: images untested; no n_cache_reuse guard; host-cache best
match not compared; simultaneous arrivals skip each other; 0002 const_cast id_task on a now-shared checkpoint.
Options (owner): 0007 canary on Swift (env-gated) and/or post the MTP result on #30970 (public — needs approval).
✅ 11-14 p6 HARDENED (owner: "Definitely harden 007"): scratchpad xslot/p6-cross-slot-share.patch (+235/−4; applies clean on
b1b770d9+p1-p5; p1 const_cast fix folded in via per-slot ckpt_claims). Guards: no kv-unified, SWA, context-shift,
n_cache_reuse>0, LoRA. Host cache compared via server_prompt_cache::peek() (host wins when it resumes further). Images
work (no skip). Metrics llamacpp:xslot_attach_total / xslot_tokens_reused_total / xslot_skipped_total{reason}. Gate
LLAMA_XSLOT=1, LLAMA_XSLOT_MIN 256. 3080: idle attach byte-identical (4 models); busy drift ≈ xslot-off drift; stress 4×25:
0 errors, prompt tokens 76.2k→42.1k (0.8B+mmproj), 83.8k→54.2k (2B); CPU ASan+UBSan 0 reports. Untested: 27B, 86k ctx,
claims-eviction branch; simultaneous arrivals skip each other (full prefill, no deadlock).
✅ 11-14 CANARY LIVE (owner "Go"): p6 copied to patches/ (patch-set hash 09f9a61f5349 → 03b02844a446), `corrallm tools build`
→ 20261114-215547-b1b770d9 (1637 s) active; config adds `export LLAMA_XSLOT=1` to Swift's cmd; Swift SIGTERM at both-idle
(71 s wait) → respawned, /metrics shows llamacpp:xslot_* (all 0 at start). Rollback: `corrallm tools activate llama.cpp
20261113-181416-b1b770d9 --server box1` + drop the export + respawn Swift.
**next:** readout after a few hours: xslot_attach_total, tokens_reused, skipped{reason}, slot-switch misses (`corrallm cache
report --since 6h`) vs the 11-14 12 h baseline (121 misses, 2.44M lost tok); decode/5xx unchanged. (1)/(2) not chosen.
✅ 11-15 08:2x READOUT (16.0 h canary, 7,046 Swift req, 228M prompt tok, no Swift restart): slot-switch misses 126/12 h
(pre-canary 11-14: 121; prev 3 d: 164), 0.74 per 1M prompt tok (0.78 / 1.00); lost 3.27M tok/12 h (2.58M / 2.57M).
xslot: 48 attaches, 892k tokens reused (~17 % of the 5.27M that would have been lost), skipped host_cache 328.
Decode p50 79.1 tok/s (77.3 pre), 5xx 18 (503 15). Read: neutral to small gain, no regression. Kept on.
Note: the 11-14 23:5x readout split at 08:20, not 16:20 (script bug); its "259/12 h" was wrong.
11-15 TURN ANALYSIS (48 h, 20,561 Swift req, 2,010 conversations; scratchpad q6.py/q7.py): hit by turn: 1 = 31 % (cold,
14.3k prompt), 2 = 87 %, 3-5 = 89 %, 6-10 = 92 %, 11-50 = 93-94 %, 51-100 = 92 %, 101+ = 88 % (evicted 9 %). Turn 1 = 25-31 %
of all uncached tokens. Turns/conversation: ~15 on 11-11..13, 9.4 on 11-14, 7.9 on 11-15 → explains most of the
91 → 89 % drop. Caveat: prompt_cache_key identity (bd7bb4f, 11-14 10:44) may split conversations; unverified.
11-15 TURN-1 ROOT CAUSE (agent, 24 h, scratchpad t1*.py): checkpoint-limited, not divergence/eviction. Hybrid model reuses
only up to a checkpoint <= lcp; entries keep checkpoints near prompt end only → 837/1,235 turn-1 "forcing full prompt
re-processing". Shared prefixes exist: system+tools 2,977 / 3,806 tok, deeper 7k-20k. Upper bound per 24 h: checkpoint fix
25 → 46 % turn-1 reuse (+2.69M tok, ~25 min prefill); + perfect retention 57 % (+1.56M, ~15 min). Proposed p7: keep the
first-user-message (system-prefix) checkpoint in every entry (+ optional message-boundary ones), ~150 MiB/entry.
p7 WRITTEN 11-15 (parked, not in patches/): scratchpad p7/p7-prefix-checkpoint.patch (+269/−6, 7 files) on p1..p6 @ b1b770d9.
Pins the first-user-message checkpoint; env LLAMA_PREFIX_CKPT=1 (off by default), _MIN (256 tok), _BOUNDARIES (0);
cache may COPY (not move) an entry for its pinned prefix; metrics llamacpp:prefix_ckpt_*. CPU tests: same-system new
conversation 0 → 337 of 353 tok cached; pytest 82 pass / 9 fail identical to p1..p6 base. Untested: CUDA, 27B, 2 slots, with p6.
Risk: the copy path restores a long entry's full state then truncates (host→GPU bytes unmeasured).
✅ p7 CANARY LIVE 11-15 10:55:51 PST (owner "Go"): build 20261115-185132-b1b770d9 (p1..p7, patch-set 85b8430ad1b5),
Swift cmd + `export LLAMA_PREFIX_CKPT=1`, restarted via backend restart --drain (0 cut). 5-min: decode p50 79.6 tok/s (76.8
base), 0 5xx, 0 crashes; prefix_ckpt restores 4 / 78.5k tok. Rollback: `corrallm tools activate llama.cpp
20261114-215547-b1b770d9 --server box1` + config from scratchpad cfg-p7.pre.yaml + reload + backend restart --drain.
1 h readout baseline (07:49-10:49): turn-1 hit 45.6 % (78 req), forced full re-processing ~16/h, swap p50/p90 297/501 ms.
Script: scratchpad p7check.sh.
p7 47-min READOUT (10:55-11:42, 348 req, ended early by the P3 restart): decode p50 77.5 tok/s, 0 5xx, 0 crashes, hit 89.3 %;
turn-1 34.9 % (n=23, base 45.6 %), forced full 15 (~19/h, base ~16/h); prefix_ckpt restores 23 / 386k tok, cache_copies 0.
Read: no turn-1 gain visible; the copy path never fired → check why selection skips it before judging p7.
P3 (owner 11-15 "184k. P3. Go."): Swift --parallel 3, -c 188416, --no-mmproj-offload; VRAM limit = 14-d observed max
32,088 MiB (Prometheus nvidia_smi_memory_used_bytes, uuid ee90af07).
❌ P3 FAILED 11:46 + ROLLED BACK 11:48 (0 cut on drains; 8× 503 11:46:31-11:47:24): CUDA OOM in cublas_handle (cuBLAS workspace
is allocated lazily on the FIRST request, after load). Load left ~275 MiB free. Buffers at 3 slots/188k: KV 6,256, RS 2,244,
compute 1,023 (+82), MTP draft KV 736 + compute 255. My budget missed draft-KV growth and compute growth.
Facts: Swift already has `--kv-unified-per-slot 86016` + contextPerRequest 86016 → 2 × 86k = 172k never spills; 3 slots can.
Estimated 3-slot fit (steady, vs today's 31,836): -c 172032 ≈ 31,57x; -c 180224 ≈ 31,87x. Config backups: scratchpad cfg-p3*.yaml.
P3b 180k (owner go): LIVE 11:52:27-12:03:42, ROLLED BACK 12:05:06 (decode p50 53.0 tok/s < 60 floor). No OOM (VRAM 31,822 of
32,088 limit; KV 5,984, RS 2,244, compute 983, draft 704+247 MiB); 0 KV-full; 3 slots busy 593 of 628 s. 10 min, 76 req vs 2-slot
hour before: decode p50 53.0 vs 76.9, total completion 101.3 vs 98.4 tok/s (+3 %), queue wait p50 4.4 vs 12.9 s, TTFT-after-queue
1.6 vs 1.2 s. Read: total output is ~100 tok/s whatever the slot count → decode is GPU-saturated at 2 slots; my "2nd slot costs
5 %" reading did not hold. Restore cmd + cfg-p3b.yaml in scratchpad. kvPool admission (e4914c8..b6a8be3) + dashboard slotLoad
(6479a84, acd1d7e) committed; kvPool is a no-op at 2 slots (2 × 86k = 172k).
◐ P3c 6 h TEST (owner 11-15): deployed v0.3.0-81-gadc3b00 by handoff 12:20 (Swift pid kept; UI rebuilt). Swift 3 slots,
-c 180224, --no-mmproj-offload, maxConcurrent 3, kvPool {tokens 180224, reserveTokens 8192}; restarted 12:22:12 (0 cut).
VRAM 31,798-31,812 MiB. Readout: scratchpad p3c_readout.sh "<start>" "<end>" [cmp]; checks scheduled 13:27 and 18:27.
Rollback triggers: CUDA OOM, VRAM > 32,088, > 2 context-exceeded failures/h to clients, repeated crashes. Rollback:
config load --force scratchpad/cfg-p3c.pre.yaml + reload + backend restart --drain 2m.
Open: slotLoad + groups API answer 401 "admin token required" to curl (admin token disabled) — dashboard panel unverified
in a signed-in browser. aw4 reasoning cap (budget 2500) held on aw4 issue i_1m7ge0tfm0ff74p33g6bgt; may land mid-test.
P3c interrupted 13:32:05-13:51:35 PST for profiling (3 restarts). 1 h check 12:25-13:25 passed: 114.8 tok/s total, decode p50
54.3, queue p50 3.8 s, TTFT p50 6.4 s, 0 OOM / context-full, 10 kv holds.
NSYS PROFILE 13:42:26-13:45:26 (scratchpad nsys/swift-3904158.{nsys-rep,sqlite}, nsysan/a*.py): decode step median 59.2 ms
(1,868 steps, ~3 tok/slot/step). Verify graph 37.5 ms (62 %); target sampling CPU, per slot sequential 6.9 ms (12 %,
server-context.cpp:5254-5290, sampling.cpp:159/:736); draft-loop host work 6.6 ms (11 %, speculative.cpp:1908/:1926 —
~16 small copies+syncs per draft step); draft graphs 6.0 ms (drafts ARE batched across slots); 93.5 % of GPU idle = CPU work
on the server thread. KV q8_0→f16 dequant in verify = 15.5 % of kernel time, ~9.4 ms/step (fattn.cu:704-720: MMA path
converts the whole K/V view per layer per step). Swaps/checkpoints ~3 %. Upper bound if all three fixed: 59 → ~35 ms/step.
Fix candidates (owner picks): (1) target sampling off the CPU loop (--backend-sampling experimental, or parallel per-slot);
(2) GPU-resident 4-step draft loop; (3) q8_0 KV read without full-view dequant.
BUG (corrallm): `backend restart` at 13:32:05 spawned the OLD cmd after a config reload ("cmd unchanged") — likely a request
queued before the reload carried the old model config. Needs a fix: restart must spawn from the current config.
Fix 1 (--backend-sampling) REJECTED by code read 11-15: GPU penalties sampler keeps ONE input per sequence while spec verify
builds 5 rows → rows read uninitialized data (llama-sampler.cpp:3020-3026, :3149) → wrong logits/crash; Swift instruct sends
presencePenalty 1.5. Also grammar + reasoning budget force CPU (sampling.cpp:422-432), and corrallm adds
reasoning_budget_tokens to every thinking request → almost nothing would move. Alternative: p8 = sample the 3 slots on
parallel threads (~4-5 ms/step, ~8 %, no distribution change).
Fix 2 research: draft sampling is ALREADY on GPU (--spec-draft-backend-sampling default, top_k 10). Host gap between draft
graphs median 0.91 ms (0.71 ms CPU with no CUDA call, unsplit — needs CPU samples; 0.15 ms = 8 H2D copies incl 1.06 MB mask).
Only ~3.6 of the 6.6 ms is in the draft loop; rest in process()/accept. Options: trimmed draft vocab PR #31031 (open; ~2.4 ms
GPU/step; acceptance −6..−26 % multilingual, +2..7 % elsewhere; target distribution unchanged); unrolled 4-step draft graph
~2.5-3 ms, 500-1000 lines, high risk; input-copy fixes ~1 %. Next: profile the 0.71 ms with CPU sampling on the 3080.
✅ Restart-stale-config bug fixed 508c164 (EnsureReady resolves the model from the current config; restart prints cmd hash);
deployed v0.3.0-86-g508c164 by bin/deploy handoff 11-15 (Swift pid 728170 kept). Owner 11-15: write p8 (parallel per-slot
target sampling, env LLAMA_PAR_SAMPLING, parked in scratchpad/p8/) + research the q8_0 FA KV-dequant cost (~9.4 ms/step).
q8_0 FA research 11-15: kv_rows + unified KV forces the MMA kernel, which converts ALL of K/V over n_kv = used_max_p1 of the
whole unified cache (all slots + holes, padded 256) per layer per step (fattn.cu:683-687, :798-802; fattn-common.cuh:1087-1146;
llama-kv-cache.cpp:1312-1326). ~129.5k cells converted vs ~90k tokens held at 13:41; ~1.56 TB/s = bandwidth-bound; ~9.4 ms/step.
No flag avoids it. Upstream PR #31802 (OPEN, unreviewed) fuses q8_0 dequant into MMA, kv_rows-aware, gated to head dim 256 +
GQA > 4 (= this model), toggle GGML_CUDA_FATTN_MMA_FUSED; author reports decode +18 % @32k, +34 % @64k, +63 % @131k (sm_89).
Does not apply cleanly (fattn-vec.cuh, fattn.cu); diff at scratchpad pr31802/pr.diff. **Owner decides:** carry it as a local patch.
p8 WRITTEN 11-15 (parked): scratchpad p8/p8-parallel-slot-sampling.patch (601 lines, 5 files) on p1..p7; env LLAMA_PAR_SAMPLING=1,
_THREADS (4); metrics llamacpp:par_sampling_*. Needs 3 guards in llama_context::synchronize/output_reorder + ggml-backend next_copy
(TSan negative control proves them needed). CPU: same failure sets on/off; seeded outputs bit-identical on/off (tinygemma3);
sampling wall −30..40 % (not 3×, cause unknown) → expect ~2-3 ms/step on Swift (~4 %), not the 4-5 ms estimated.
Untested: CUDA, 27B, MTP.
aw4 LOAD WINDOWS (aw4-50, 11-15): aw4 Swift pool effectively 2 sessions 13:44-16:41 (alias local-Qwen3.8-27B unresolved →
lanes 1), 0 during 16:25-16:38 (handover stall; aw4 daemon restart 16:38:38); pool 4 live 16:43:10 (reads /v1/models slots 2).
→ P3c light window 13:55-15:50 = aw4-side, not corrallm. /v1/models fixes committed 879c35e (slots = admitted capacity) +
67046df (aliases list + GET /v1/models/{id} resolving aliases); NOT deployed — deploy after the p8/p9 canary stages (aw4 pool
then goes 4 → 6). Stale "2" source in TunedSlots not identified (live Swift banner says n_slots 3); verify after deploy.
DEPLOYED v0.3.0-95-g4c10564 at 17:51:27 PST (handoff): /v1/models slots = admitted (Swift 3), aliases, GET /v1/models/{id},
auto-detected slots (/props total_slots; config maxConcurrent wins + WARN on mismatch) and cache_slots (guaranteed floor =
slots + floor(budget / worst entry); worst entry = RS 149.6 MiB/seq + n_ctx_slot × 38 KiB (target 34 + MTP draft 4) +
n_ckpt × ckpt ≈ 4,539 MiB → Swift 9) + cache_slots_typical (≈15) + churn (f9f8d19, 4c10564). S2 (p1..p9, FUSED=1 +
PAR_SAMPLING=1) restarted Swift 15 s later (17:51:42) → aw4 pool 4 → 6 lands inside S2; compare at equal busy slots.
S2 11-15 (build 20261116-032611 = p1..p7 + p8 + p9 TRIMMED to q8_0/hd256; fattn.cu 34 s vs >1.5 h untrimmed; recipe 436 s;
3080 test-backend-ops FLASH_ATTN_EXT 4538/4538): clean 19:53-20:13 vs old build 18:25-19:27 → decode p50 per request 56.5 →
68.6 tok/s (+21 %), at 3 busy 56.5 → 66.9; total at 3 busy 116.9 → 110.8 (load differed: 75 vs 91 % at 3 busy, 10.5 vs 7.7 arr/min;
baseline had CPU compiles) → total-throughput effect unresolved; MTP acc 0.641 → 0.643; VRAM −660 MiB (31,150); probes:
only near-tie divergences (margin 0.03, old build flips it too), max |Δlogprob| 0.089. p8 saves ~4.4 ms/step.
❌ p8 CRASH ×2 (19:40:53 with PAR unset, 20:13:40 set): seq_rm "failed to remove sequence … p1=-1" from p8's post_decode
restructure on the partial-acceptance spec-checkpoint restore path → rolled back 20:19:01 to 20261115-185132 + cfg-full.pre.
Owner 11-15: fix p8 now, then relaunch S2. ROOT CAUSE = UPSTREAM BUG, not p8: llama_memory_recurrent::find_slot
(src/llama-memory-recurrent.cpp ~640-660) moves another seq's cell but leaves rs_max behind → if that seq finished in an
earlier ubatch of the same batch, its rollback snapshots are overwritten → rs_max 0: seq_rm false → server abort (both
crashes); rs_max > 0: rollback reads another seq's snapshot = SILENT recurrent-state corruption (logit err up to 5.4 CPU).
Live p1..p7 build has it too. Fix = new p10-recurrent-rollback-displace (rs_max moves with the cell; re-split batch one seq
per ubatch on hazard; llama-memory-hybrid.cpp + recurrent init_batch). CPU Qwen3.5-0.8B hybrid+MTP: directed repro fixed,
40-round fuzz 3 aborts + 9 corrupt → 0 + 0; 10-min 3-slot p8 load 0 aborts. Fork corrallm-main 27dfa8ba1 + branch
iode/p10-…; no PR yet. Build 20261116-051801-b1b770d9 (p1..p10) ACTIVE in bin/ since ~21:19. **Candidate upstream issue.**
KLD WINDOW 11-15 21:58:14-22:14:46 (16.5 min off, 124×429, 1×503, 0 cut; bounded drain): p9 fused vs unfused on Swift Q6_K_S
(build 051801, q8_0/q8_0): 32k median 0 / p99 3.7e-5 / max 7.4e-5 / top-1 99.995 %; 8k p99 3.7e-5 / top-1 99.988 %; PPL equal
to 4 dp → ✅ p9 numerically sound. Unsloth UD NVFP4 (compressed-tensors → GGUF --fp8-as-q8, 23.2 GB) vs base Q8_0, k8v8:
8k median 0.0178 / top-1 74.0 %, 32k 0.0149 / 73.6 % → fails the bar (~12× Q6_K median). Refs swift-q6-unfused-{8k,32k}.kld
(~80 GB). S2b relaunched by that window: Swift on 051801 (p1..p10) + FUSED=1 + PAR_SAMPLING=1 since 22:14:46; collector
s2b_series.csv. QUASAR-QAT/Qwen3.8-27B-QUASAR-NVFP4 now on HF = P76 resume condition met.
✅ S2b 6.4 h READOUT (11-15 22:15 → 11-16 04:41, 3,489 req, Swift pid unchanged = 0 crashes/aborts) vs old build 18:25-19:27:
decode p50 56.5 → 68.4 tok/s (+21 %), p90 74.2 → 91.7; total 109.8 → 130.0 tok/s (+18 %); at 3 busy 116.9 → 131.0 (+12 %);
3 busy 97 % of the time; queue p50 5.7 → 10.9 s, TTFT 9.5 → 14.3 s (aw4 pool 6 vs 4: more demand); cache hit 84.5 → 86.8 %,
turn-1 22.5 → 31.8 % (210); 5xx 4 → 3; kv holds 134; VRAM max 31,162; MTP acc 0.59-0.76 per 5 min; probes 13 runs, only the
known near-tie (margin 0.03), max |Δlogprob| ≤ 0.06. First-30-min −8 % at 3 busy was cold-cache noise.
Recommendation: KEEP S2b (p1..p10, FUSED=1, PAR_SAMPLING=1) as production.
11-16: aw4 reasoning cap 2500 live 08:42 (clean from ~08:57; readout cron 10:07). OCR models pinned to the 3080 (pool gpu1).
MTP n-max 5 lost to 4 (reverted 08:44:21). p11 = port of PR #31031 (draft vocab trim, --spec-draft-vocab, off by default),
build 20261116-171030; canary pending. corrallm v0.3.0-106 (e6fffe1, 389f3ee): usage.completion_tokens_details.
reasoning_tokens on chat completions; answer-room guard (answerReserve 2048; only lowers corrallm's own injected budget, notes
reasoning-budget-clamped / reasoning-budget-short; life-raglit leaves 800). No budget-forcing field exists in the wild.
agentkit reasoning-cut repair plan (hidden notification + reasoning off on the repair round; prefill deferred) awaits owner OK.
11-16 results: OCR models were already on the 3080 (11-14 Swift eviction = scheduler bug fixed 178a885). MTP n-max 5 vs 4 (06:48-
07:37 vs 07:53-08:42): 3-busy 157.5 → 122.8 tok/s (−22 %), acceptance 0.650 → 0.563 → reverted to 4 (08:49:08). ✅ p11 draft
vocab (swift-aw4-32k.json, 32,768 ids, 99.9 % held-out coverage; PR mix48 list 91.8 %) KEPT: 09:13-10:13 vs 10:29-11:29: 3-busy
111.2 → 118.4 tok/s (+6.5 %, one window each, ±20 % row noise → not proven), acceptance 0.639 → 0.653, decode p50 61.7 → 66.8.
Live since 10:19:48 on build 20261116-171030. Fork PR #22 (iode/13-draft-vocab-trim). Note: output tok/s fell from ~158 (morning)
to ~110 after the reasoning cap (shorter replies) → judge throughput by turns/hour from now on, not tok/s.
BUG (corrallm llama.cpp recipe): `git clean -xdf` runs AFTER applying patches → files a patch ADDS are deleted (p11's test +
script dropped from production patch; a patch adding a new source file would break the build). Fix = clean before apply.
11-16 afternoon: PR #28549 (CUDA graphs for MTP) already in b1b770d9 (2f3fd0252 ancestor) → no p12. Equal-length drafts: 99.97 %
of drafts are full length → no p13. n-gram + MTP (`--spec-type ngram-mod,draft-mtp`, n-match 24, n-min/n-max 4) LIVE since
14:16 (kept, easy rollback: scratchpad n/cfg-N.pre.yaml): n-gram drafts 5 % of drafts, acceptance 0.812 (3.25 tok/draft) vs MTP
0.646; A/B confounded by life-raglit load (turns/h at busy-3 417 → 525 total, aw4 tool-call 394 → 331) → expected gain ~1-2 %,
unresolved. STRUCTURAL LIMIT: drafts > n_rs_seq (4) force a recurrent checkpoint/restore on this hybrid model, so long
suffix-style drafts don't pay; raising n_rs_seq costs ~150 MiB per row per slot (no VRAM headroom).
life-raglit: recurring 5xx = EOF after 2-10 ms (17 on 11-15, ongoing), unrelated to arm N — open. p9 not bit-identical (expected: fused dequant rounding) → quality
verdict = KLD at 32k/64k in a quiet window.
BUG (corrallm): storing a changed Swift cmd before a daemon handoff → new daemon restarted Swift UNDRAINED (17:51:42).
corrallm 0bb20ab: GGML_CUDA_FA_ALL_QUANTS env-overridable (default ON), deployed v0.3.0-99. Build timeout 2 h hard-coded
(internal/toolchain/run.go:59).
P3c 6 h READOUT (12:25-18:25 vs 11-13 same hours, 2 slots): window confounded (aw4 pool 2 from 13:44, 0 at 16:25-16:38;
Swift restarts 13:32-13:51 + 17:51) → 1,827 vs 3,076 req; total 84.6 vs 114.4 tok/s = demand, not capacity. decode p50 60.1 vs
81.3; queue p50 0 vs 5.8 s, p90 16.9 vs 25.4 s; TTFT p50 3.9 vs 7.7 s; 19× 503 (restarts) vs 4× 502; kv holds 10 (p50 wait
13.9 s), kv-full 0, context-exceeded 0, CUDA/OOM 0; cache hit 83.2 vs 90.9 % (3 cold restarts), turn-1 20.8 vs 25.4 %;
VRAM 31,822 of 32,088. Clean comparison = saturated hour 12:25-13:25 (114.8 tok/s total, queue p50 3.8 s, TTFT 6.4 s).
Recommendation: KEEP 3 slots (same saturated throughput, ~1/3 TTFT, no errors; aw4 pool sized 6 = 2 × slots). Owner decides.
GAP: `corrallm tools build` from the CLI activates WITHOUT the benchmark gate (p6 and p7 both ungated); the gated path
needs the daemon API + admin token (disabled). Owner decides: CLI `--gate` flag or accept.
Live Swift `--cache-ram 27648` (27 GiB) is intentional: owner 11-15 — the knee of the hit-rate curve. p7 adds ~150 MiB per
entry → recheck the knee after p7.
11-15 BOTTOM LINE (agent, 7 d, 68.6k Swift req, 324M prompt tok/day, hit 90.2 %; scratchpad bottomline.json, cf_*.py):
prefill GPU-h/day: no cache 44.8 (box max ~5.2k req/day vs 9.8k served), slot KV only ≥28.9, current 4.94 (+0.50 swap),
+p7 4.61. Decode = 83 % of slot time; occupancy 77 % week, 101 % peak hour → decode is the limit now. Slot-aware dequeue:
no measured token gain (lost tok/req 505 → 653). Cold prefill rate: 2,290 tok/s @8k, 2,070 @32k, 1,790 @64k.
Cloud equivalent $/day with vs without cache: Fireworks deepseek-flash 20.9 / 106.9; Sonnet-equivalent 202 / 729.

Owner approved all three steps 11-10. Swift live: `--parallel 2 --kv-unified -c 172032
--cache-ram 18432 --ctx-checkpoints 8 --slot-prompt-similarity 0.9`, build a4d4f2fd4 + 0002-0004.
**--cache-ram 40960 → 18432 (owner, 11-10 18:13 PST):** the pinned 40 GiB reservation drew the
OOM killer. Swift RSS 39 → 20 GB; MemAvailable 54 → 80 GB. Old cmd: scratchpad
`swift-cmd-before-cacheram18.txt`. The 14 d retro above is at 40 GiB; the N6 baseline is at 18 GiB.

**Evidence (11-10).** Retro over 14 d, 117,056 Swift chat requests, 7,985 conversations
(SQL: session scratchpad `cache-retro.sql`). Mean hit by gap since the previous turn:
<1m 0.96 · 1-5m 0.89 · 5-15m 0.74 · 15-60m 0.44 · 1-6h 0.15 · >6h 0.13. Daily token hit
0.885-0.932. "Eviction-like" misses (prev ctx >4096, cached <10%): 1,225 of 1,614 (76%) are in gaps <5 min,
so most are probably not eviction (prefix divergence, shared keys, slot switch, reload).
llama.cpp prompt cache: global FIFO; a hit moves the entry into the slot and re-saves it at
the back on slot switch (≈LRU); no hit counts, TTL, or cache metrics. Upstream aa75ff323:
no cache-path change since a4d4f2fd4; 0002-0004 apply cleanly.

DAG (◻ unless marked):
- ✅ N1 facts: (a) OAI chat responses drop `id_slot` (only native /completion has it,
  server-task.cpp:337/:1059) → 0005 adds it. (b) `model_load` has one writer, the cold spawn
  (manager.go:770-795): no row for adopted backends (reconcile.go:266), build swaps, or a
  crash reason → the "reload" class undercounts. (c) a pinned busy slot is deferred until
  free (server-context.cpp:3103-3108), never redirected → pin only when corrallm sees it idle.
- ✅ N2 backfill (scratchpad `cache-classify.py`): 1,614 eviction-like misses, not 2,994
  (the >5 min "1,770" was the bucket row count; the real miss count is 389). Order: reload →
  prefix-diverged (<50% chars matched) → other-traffic (>300k other tokens between turns, an
  assumption) → unknown. <5 min: reload 102 · diverged 44 · other 109 · unknown 970.
  ≥5 min: reload 201 · diverged 12 · other 174 · unknown 2. 589 of the 970 have no req_body
  (53,752 of 117,191 Swift 200s have no payload row). Short-gap unknowns have median 120k
  other tokens between turns: not eviction by volume. Hypotheses for N4: checkpoint position
  (hybrid model: reuse stops at the last checkpoint before a tail edit), slot switch inside a
  conversation, unrecorded reloads (N1b).
- ✅ N3 patch 0005 (+255/−17; copy in ~/.corrallm/tools/llama.cpp/patches/ since 11-10 18:2x):
  `--cache-ram-policy {fifo,lru,weighted}` default fifo; per-entry n_hits/t_created/t_last_used
  travel with the prompt into the slot and back; one evict(reason) path; /metrics
  `llamacpp:prompt_cache_{hits,misses,matches_kept}_total`, `_entries`, `_bytes`,
  `_evictions_total{reason=budget|fragmentation|tokens|superseded}`, `_evicted_age_seconds`
  histogram; top-level `id_slot` in OAI chat (non-stream + last chunk). Verified: -fsyntax-only
  with the build flags (0 warnings); harness of the real cache code 0004 vs 0005 under
  ASan/UBSan: fifo identical over 18×600 random steps, LRU/weighted/counters/fragmentation pass.
  0002-0005 apply clean on origin/master aa75ff323. NOT run: real pinned pool, CUDA.
  Swift cmd has `--metrics` (old builds accept it); policy flag not set (old builds reject it).
- ✅ N4 design (session scratchpad `p75-n4-design.md`): `activity_cache` side table; new
  `backend_event` (start/adopt/stop + reason, instance id) beside `model_load`; one body
  decode with 1 KiB block hashes (catches divergence inside one long system message);
  in-memory tracker LRU-capped 64 MiB; classes cold → reload → no-history → prefix-diverged →
  slot-switch → checkpoint-limited → evicted → unknown; miss = lost ≥ max(1024 tok, 10%);
  `corrallm cache report`; GraphQL `cacheReport`; "Prompt cache" panel on the model page
  with rules R1-R7 (text only, evidence + exact flag change, ≥6 h and ≥200 misses).
  Defaults taken (owner may override): thresholds as designed; 300k-token eviction proxy
  until 0005; no-history after a handoff accepted; local backends only; no one-click apply.
- ✅ N5 built on branch `worktree-agent-a2cbb5ada565cbf53` (merged to main 11-10; review fix 64e1538: backend events go through a
  non-blocking 1024-event buffer, never a DB write under m.mu; 5b66b51 clipped block hashes):
  8d49bb8 scaffold · f9a310c backend events · 30397b7 tracker/classifier/id_slot ·
  cfc560a /metrics poller (e7073cb: sum evictions by reason, minus superseded) ·
  3deda23 `corrallm cache report` + R1-R7 · 8782340 UI Cache tab · 97ec907 offline replay test.
  Hot path at 600 KB: one Inspect 2.10 ms / 688 allocs vs the old 4-decode path 8.07 ms /
  1,661 allocs; tracker Observe ~1 µs. Replay of 14 d Swift (117,474 turns, read-only), N2's
  eviction-like subset: <5 min no-history 591 (no body) · unknown 437 · reload 108 · evicted 57 ·
  checkpoint 29 · diverged 8 · hit 4; ≥5 min reload 177 · evicted 94 · no-history 76 ·
  checkpoint 18 · diverged 2. Short-gap unknowns with a body did NOT drop (N2 ≈381 → 437):
  history has no id_slot, and Swift runs 2 slots, so slot switches cannot show until 0005.
  **Deviations:** lost = min(prev prompt, prompt) − cached (the N4 formula made
  prefix-diverged unreachable); instance = handle id only (an adopted backend's start time
  differs from the spawner's); activity_cache is written after the activity commit, not in its
  transaction (a failed attribution must not lose the row); stop reasons have no `build-swap` or
  `config-change`: the build gate stops via pause (`pause:<why>`), and no config-change stop
  path exists.
- ◐ N6 deployed 11-10 18:55 PST, v0.2.2-19-g80722d1 (handoff; tracker seeded 669 conversations;
  2 adopt events). First minute: 12 × 200, 0 errors; activity_cache rows hit 9-11, cold 1, id_slot
  on 100%. 11-11 07:06 reading (12.5 h, 5,273 Swift 200s): hit 0.904; lost 6.16M tok ≈ 52 min
  re-prefill; slot-switch 201 misses = 48.6% of lost (133 at <1 min gap); evicted 65 = 29%;
  checkpoint-limited 89 = 11%; unknown 27. R1: --cache-ram 18432→27648 applied 11-11 07:11 (owner
  approved R1+R3); Swift RSS 30.1 GB at start, MemAvailable 65.5 GiB. Old cmd in scratchpad
  swift-cmd-before-cacheram27.txt. R3: N9 building. Bug: default `--model swift` → "unknown model"
  (pass the served name). **next:** 24 h report on 11-11 evening.
  Known gap: the CLI has no /metrics poller, so it prints "cache entries not exposed"; the
  GraphQL/UI path has the poller. Optional: CLI scrapes the backend /metrics once.
- ✅ N7 0005 live 11-10 18:40 PST (owner: build now, weighted now, no baseline). Manual
  `tools build` (compile only, no gate; it also activated bin/) → builds/20261111-023848-aa75ff32
  (aa75ff323 + 0002-0005). Policy via env `LLAMA_ARG_CACHE_RAM_POLICY=weighted` (an old build
  ignores it). First 8 min, 40 requests >200 tok: decode 76.8 tok/s vs 81.5 the 3 h before
  (cold cache, unequal mix — recheck), prompt 1343 vs 1446 tok/s, hit 0.856 vs 0.904; /metrics
  hits 41, misses 10, 5 entries 13.8 GB, evictions fragmentation 3, budget 0; no crash lines.
  `id_slot` present in chat replies. Rollback = `tools activate` 20261109-140326-a4d4f2fd.
  Finding: 0004's arena evicts on fragmentation at 13.8 of 18 GiB used. 06:00 11-11 build
  ccd360f0 kept (gate passed, 0005 applied, weighted env on, Swift pid from 06:13). Since then
  evictions fragmentation 33 vs budget 16.
- ◻ N8 weighted vs fifo: no clean baseline (owner skipped it). Compare decode at equal context
  and hit by gap bucket vs the 14 d retro (40 GiB) and the 18:13-18:39 fifo window (18 GiB).
  12.5 h aggregate: decode 84.3 vs 81.5, prompt 1481 vs 1446 tok/s, hit 0.904 vs 0.904 (unequal
  context; no regression seen).
- ✅ N9 `slotAffinity` per-model flag (config_scalar model.rest.<prov>/<name> JSON), default off:
  8f314a6 scaffold, 9b410a6 assigner (internal/proxy/slotaffinity.go), e0ef7fe slot-aware dequeue
  (internal/sched/slotpref.go; skip ≤2, ≤2 s, same group, never past priority), 60c63b0 CLI
  --model substring. Audit: no blockers. Deployed off 11-11 07:2x as v0.2.2-26-ge0ef7fe; on for Swift 07:27:56.
  Accepted risks: client cancel mid-prefill / handoff drain / `/upstream` traffic can make a pinned
  slot busy (llama.cpp defers it); new conversations get the least-recently-assigned slot, not
  llama.cpp's similarity pick.
- ◐ N10 A/B done 15:28 — affinity LOSES. Per 2 h block (activity_cache, Swift):
  on 07:28 hit 76.9% lost 3.80M ev 73 sw 30 (inflated: first turns after the 07:11 manual SIGTERM) ·
  off 09:28 89.5% 0.93M ev 11 sw 31 · on 11:28 86.9% 1.89M ev 27 sw 35 · off 13:28 90.4% 1.19M ev 12 sw 26.
  slot-switch not reduced; evicted up (100/123 evicted rows are `pinned`). No Swift restart inside
  the blocks (the 4 "crash" reloads = conversations idle across the 07:11 stop). Flag left ON.
  ✅ slotAffinity OFF for Swift 21:55 11-11 (owner), verified rows ''.
- ◻ N12 host-cache compaction (llama.cpp patch 0006). /metrics since 07:11: evictions frag 625 /
  budget 107, 64% evicted <5 min after last use. Cause (agent, tools/llama.cpp/src): best-fit pinned
  arena (common.cpp:2436-2656); entry = one 1.5-1.75 GiB main block + 8×150 MiB ckpts; re-save after
  restore is a few turns bigger (miss by p50 80 MiB); save-before-load (server-context.cpp:1922);
  ckpts spill across arenas (common.cpp:2621); frag fires → policy victim, not hole neighbour
  (server-task.cpp:1963/2008). Cascades: 135 saves evicted 2-7 entries. Stages: (1) position-aware
  victim ≤1 eviction/save (~270 avoided); (2) compact(need) in server_prompt_cache::alloc — memmove
  movable blocks (entry blocks + cache-only ckpts), cap ~4 GiB, needs relocatable buffer for
  server_prompt_data (~550-600 avoided, unverified); metrics compactions_total, bytes_moved,
  largest_free gauge. **risks:** cudaMemcpyAsync in flight on a cache block (batch-get.cu:198);
  memcpy speed unmeasured. **test:** pooltest2 replay 6 conv/2 slots + pattern check + ASan/TSan.
  ◐ BUILT + CANARY (owner go 11-11): patch only in ~/.corrallm/tools/llama.cpp/patches/0006 (like
  0002-0005; scratch tree scratchpad/llama-compact, tests pooltest3 CPU/ASan/UBSan/TSan clean;
  audit no blockers, fixed emplace-before-erase + erase-by-key + skip log DBG). Build
  20261112-081721-ccd360f0 (pinned full sha for the build, ref back to master). Swift on it since
  00:32:44 11-12. Cap LLAMA_HOST_POOL_COMPACT_MAX_MIB 4096 default.
  51 min readout 01:24: 10 compactions, 19.5 GB moved in 2.04 s (~0.2 s each, ~9.6 GB/s), 5
  skipped → 5 frag evictions (~6/h vs ~40/h before), 2 budget; hit 92.0%, decode 78.0, 0 5xx
  (462 × 200).
  ✅ Window readout 11-13 18:15 (window 11-12 00:32:44 → 11-13 18:15, 41.7 h; owner 11-13: "consider
  this the window"). /metrics snapshot (/tmp/claude-1000/…/47e6999b…/scratchpad/swift-metrics-20261113-1815.txt) covers ONLY the live
  backend b324, ready 11-13 03:12:39 → 18:14:50 = 15.0 h (earlier instances' counters lost on restart):
  442 compactions (29/h), 650 GB moved in 77.6 s (0.18 s each, 8.4 GB/s), 204 skipped → 204 frag
  evictions = 13.6/h (vs ~40/h pre-0006, −66 %); budget 205 = 13.6/h (vs ~7/h; compaction keeps more
  entries, so the budget limit is reached more often); all evictions 27/h vs ~47/h; /metrics hit 5240/5662 = 92.5 %.
  activity_cache (full window vs pre-0006 11-11 07:30 → 11-12 00:32, b263): 17,221 vs 7,969 turns;
  evicted-class 0.63 % vs 2.41 %; tokens cached 91.1 % vs 87.2 %. Decode (activity, ≥200 tok, weighted)
  74.4 vs 65.9 tok/s (different load, not a 0006 effect). 5xx: 4 / 17,238 (502 EOF, ttfb 0, sk-aw4,
  backend kept running) vs 108 EOF on 11-11. Crashes: 00:32:37 = the canary cutover (agent SIGTERM,
  pre-0006 process); 07:21:25 = external SIGINT/TERM (llama-server "cleaning up before exit" at 07:20:45,
  no agent "signalled" line, during P76 D smoke work), no assert/abort/backtrace. Journal grep of the
  whole window: no GGML_ASSERT/abort/SIGSEGV/CUDA error (only the benign common_fit_params warning).
  Other stops = idle-unload. **Verdict:** 0006 holds; no crash attributable; carry it onto v1.0.0 (P77).
  ⏸ Upstream question (owner 11-12: wait for benchmark). Facts (agent, read-only): #30683 (=0002)
  open+approved, unblocked by #30137; 0003 not upstream; no upstream pool/policy/compaction work;
  metrics PRs #25328 closed, #26130 open; adjacent #30997 #30970 #27624, #31391 (ggml-cuda host mem,
  vs 0004 batch-get.cu unchecked). 0002-0006 apply clean on master 0fb8f1577 (not compiled).
  CONTRIBUTING: AI code ok if disclosed; AI must NOT write PR/issue text or replies; issue first;
  1 open PR for new contributors; CPU-first then CUDA. Proposed shape: carry = 3 patches (ckpt fixes
  / policy+metrics / pool+compaction); upstream order 0003 → policy → pool with replay-benchmark
  numbers. **resume when:** 24 h canary readout + replay benchmark (6 conv/2 slots trace: upstream
  vs patched vs ninfer; hit rate, re-prefill s, wall time) exist. **blocking decision:** owner:
  contribute upstream at all. Rollback: `tools
  activate llama.cpp 20261111-141103-ccd360f0 --server box1` + Swift restart. Tool ref PINNED to
  ccd360f060a0… (owner 11-12; notes column says so) — unpin to master after the 24 h readout. **found:** old
  build hung 2.5 min in "cleaning up before exit" on SIGTERM (futex) → SIGKILL; 16×502 at 00:32.
  Short sha as tool ref fails to fetch (use full sha). **found:** an external stop (my 07:11 SIGTERM) is
  recorded as `crash` (internal/proc/events.go:131 recordExit) — label "unordered exit" instead?
- ✅ N11 provider `sessionAffinityHeader` (e8bbd68, owner D4): 32-hex sha256 of the
  conversation key; client-sent value passes through.

**next:** N10 readout after 15:28; then bump agentkit v0.26.0→v0.28.0 (agentkit-f2: no code change needed; 400/422-only refusal facts + served-model headers) and deploy; N6 24 h report (window splits at 07:11 restart). Option after N10: slot-aware dequeue (prefer the queued request whose last slot just freed; skip limit) — queue depth stays 2. **risks:** a key that merges two conversations confuses classes;
an edited system message changes the inferred key (only a declared conversation shows it as
prefix-diverged); chars→tokens estimate skewed by JSON escaping; checkpoint boundaries inferred;
15 s /metrics resolution; MemAvailable in R1 is the report host's (right for Swift on box1); 0005 changes the order
0004's fragmentation path depends on (canary is the only CUDA test); daily build restarts
empty the cache, so A/B windows split at restarts; hash lists lost on handoff.
**assumptions:** per-message hash with tokens estimated from chars (A2); N3 uses local
metric names `llamacpp:prompt_cache_*` until D2.
**decisions (owner 11-10):** D1 a UI panel with cache-tuning recommendations (plus CLI).
D2 0005 stays local until it is good. D3 open: owner unsure it matters; affinity ships off.
11-11 data: slot-switch is 48.6% of lost tokens, the largest class. D4 N11 in scope, start now. D5 prefix match in characters.
**optional extensions:** shared-prefix-aware eviction (0003-copy retired with no gain:
measure first); checkpoint at the longest common prefix; /metrics panels.

### ◐ P74 — Account view over limits; every key mints subkeys; upstream-funds refusal — 2026-11-07

Why (owner 11-07): "hard day limit + timed budget past it" reads as caps. The
owner's model is CHUNKS of money. Each chunk has:
- **amount**, and what is left of it.
- **expiry** (optional): unspent money lapses then.
- **refill** (optional): a date or a period on which the chunk is topped up.
  The report states the next refill date.
- **banked** (flag): a banked chunk's money lasts until spent, so a refill adds
  to it. An unbanked chunk is use it or lose it: its leftover lapses at the
  refill or the expiry.

Examples:
- $5 daily: refill every UTC day, not banked.
- $10 today: one-time, banked, no expiry.
- **Commitment catch-up / revenue-share fund:** one-time banked, with or
  without an expiry, OR re-upped by amounts that are not known in advance.
  A re-up records each deposit. The report shows the history (last, mean, and
  range of the re-up amounts and intervals), so the next re-up can be
  estimated.

Account view for each provider:
- available_usd
- chunks[] {name, kind, usd, left_usd, banked, expires, refills_at,
  refill_usd | refill_history}
- ceilings[], for hard caps such as $100/month
- `drain: "soonest-expiring first"`: unbanked and expiring chunks are spent
  before banked ones, and the report says so

Mapping from today's pieces: a hard calendar-day limit is an unbanked daily
chunk. A timed budget is a one-time chunk with an expiry. A paced day (P71) is
a daily chunk sized from the month's remainder.

- **owner decisions (11-07):**
  1. KEEP LIMITS. Chunks are the account VIEW over limits and timed budgets,
     not a new primitive. Banked and refill are what a view shows of them.
  2. EVERY key may mint subkeys with limits (daily), so cost accounting is
     done per subkey inside one account. Today only `sk-aw4` has `mint`; dun
     and the other keys cannot mint.
  3. Self-serve through the existing `corrallm keys` CLI: list, mint, set,
     disable and revoke on your own key. `keys list` gains the account view.
  4. A SEPARATE refusal for provider funds: "not your balance". Use it when the
     UPSTREAM account corrallm pays with is out of funds or over its quota
     (e.g. a provider 402, or OpenAI-style `insufficient_quota`). Today the
     upstream's body passes through as-is. A corrallm-side limit stays
     `budget_exhausted` (shared) or `allocation_*` (your key).
- **next:**
  - (a) mint for every configured key: default `mint` on. A subkey stays
    unable to mint. Check child ≤ parent at mint and at set.
  - (b) a new refusal type for upstream funds or quota, with its status code
    and an entry in /v1/capabilities. Map provider bodies to it (Fireworks,
    OpenAI, Anthropic `credit balance is too low`).
  - (c) the `account` object in `/v1/spend` and `keys list`: available,
    chunks with expiry/refill/banked, ceilings, drain order.
  - (d) every provider in the spend report (P68).
  - Each is its own commit.
- **risks:**
  - (b) changes what callers see on an upstream 402/429, and that is
    corrallm's contract: dun and aw4 must handle the new type.
  - (a) lets any key create keys. A subkey can only use what its parent
    permits, so it cannot widen access.
  - The view must be additive: dun's cost-token reader and the grafana gauges
    keep their fields.
  - Re-up estimates from a few deposits are noise; label them with n.
- **owner decision 5 (11-07):** THREE LAYERS: provider → key → subkey. A
  subkey cannot mint, which is today's one level and stays. Every configured
  key may mint. A request is charged to, and gated by, the provider, its key
  and its subkey.
  - LAYERING (owner 11-07):
    - Providers have budgets, keys have budgets, and subkeys have budgets.
    - A subkey's budget may NOT exceed its parent's, per window and selector.
      This is checked at mint and at set. Today it is not checked.
    - A parent's budgets MAY exceed the provider's: slices are often idle, so
      oversubscription is intended. Siblings may also add up to more than
      their parent; that is already allowed and warned about (owner 10-24).
    - Every request is gated by the provider, its key and its subkey, as
      today. So a subkey obeys any rebalancing above it at once.
    - When a parent is lowered below a child, the child's stored budget stays
      as it is, but its EFFECTIVE budget is the parent's. `keys list` and the
      account view show "effective $X (limited by <whose>)". The available
      balance is the minimum over the chain and the provider, so nobody is
      shown a nominal slice they cannot spend.
  - REBALANCING (owner 11-07): a key sets its subkeys' budgets however it
    likes through `corrallm keys set`, within the child ≤ parent rule. It may
    move a budget BELOW what the subkey already spent in the window
    (historical overdraft). That is allowed, not an error.
    - The account view shows such a subkey as overdrawn (available < 0,
      "overdrawn $X"). It is refused until its window refills.
    - For a one-off or banked budget, it stays refused until topped up.
    - The spend already made is never rewritten. It stays attributed to the
      subkey, and it still counts against the key and the provider.
  - NAMES (owner 11-07): every key has a name, configured keys and subkeys
    alike, so an account problem is never reported as a bare key or hash.
    The name is required at mint; a configured key without one is a config
    error. Names are unique within a key's subkeys, so "dun/tbench" means one
    key. Refusals, `keys list`, `/v1/spend`, the dashboard and alerts all
    show the name, never the secret.
    - **gap (11-07):** all 10 configured keys have an empty label; all 7
      subkeys have one. Required names would fail config load until the 10
      are named, so the names are backfilled first, with the owner choosing
      them (e.g. `sk-agentkit-bcae…` → agentkit).
  - ATTRIBUTION (owner 11-07): a key's usage breaks down by subkey. A refusal
    names whose limit refused: the provider, the key, or the subkey. The
    activity row already records the subkey, and its key is derived from it
    at report time.
- **assumptions:** "all keys" means configured keys. Re-ups are recorded by an operator CLI/API call until P68
  fetches provider billing.
- **decided 11-07:** upstream funds or quota exhausted → **402**, type
  `upstream_funds_exhausted`, with the message "not your balance: the
  <provider> account corrallm pays with is out of funds". corrallm's own
  `allocation_spent` also uses 402, so callers tell the two apart by `type`.
  dun and aw4 should stop and report on it, not retry.
- **slices (sub-agents, one worktree each, merged by the main session):**
  - S1 keys: mint for every configured key; child ≤ parent at mint and at
    set; overdraft allowed; names required at mint and unique among
    siblings; names shown in refusals and alerts. `internal/proxy/childkeys.go`,
    `budgetmsg.go`, `internal/config`.
  - S2 funds refusal: map upstream billing/quota refusals to 402
    `upstream_funds_exhausted`; add it to /v1/capabilities. In `proxy.go` the
    change is limited to the ModifyResponse remote-refusal branch, so it
    merges cleanly with the P73 chain refactor.
  - S3 account view: an additive `account` object in `/v1/spend` and
    `keys list`; every provider in the report (P68).
  - Ops after merge and deploy (main session): name the 10 configured keys.
- **status 11-07 (merged on main, not deployed):**
  - S2 `06440c9`: 402 `upstream_funds_exhausted`. Spills to the next candidate
    first, alerts at most once per 30 min per provider. Fireworks is matched
    on its 402 only (no documented wording). On the Anthropic-shim path the
    body keeps `type` and `message` and loses `provider`/`upstream_status`.
  - S1 `bb4d35f..1b19c91`: every configured key mints; child ≤ parent at
    mint/set (same selector or `*`, same window); overdraft allowed; subkey
    names required and unique per parent. Refusals show the name, or a masked
    prefix (`sk-aw…`). `budgets[].scope` of a parent budget is now
    `parent:<selector>`, not the parent's secret; nothing in agentkit, aw4
    or dun parses it. The `mint` flag is now cosmetic; removing it from the
    UI and the access-request flow is a follow-up.
  - S3: `/v1/spend` covers every provider with dollar limits. It adds the
    `account` object (available_usd, chunks, ceilings, drain, drain_order,
    drain_note). `GET /v1/keys` and `corrallm keys list` show the effective
    budget with "limited by".
  - **Drain-order finding:** the real order is NOT always soonest-expiring
    first. Limit windows are spent first, and timed budgets only once a
    non-paced limit is full; then soonest-expiring first. It differs when a
    timed budget expires before today's day chunk refills, when a banked
    `total` limit is spent before an expiring budget, and when a paced day
    binds. `drain_order` reports the real order and `drain_note` names the
    case.
  - **S4 drain order (owner 11-08, decided):** spend (1) non-renewing chunks
    that expire, soonest expiry first; (2) renewing chunks (calendar-day,
    paced day); (3) banked chunks (banked timed budgets, `total` limits).
    A timed budget gets a `banked` flag: the Fireworks $10 (id 1) is banked,
    so it is spent after the daily $5; the Anthropic $104.54 (id 2) is not
    banked, so it is spent before the $0.01 day. Month limits (and other
    non-chunk windows: sliding, req) stay CEILINGS that always apply.
    Assumed: a request paid by a chunk does not fill an earlier-ranked
    chunk's counter; a cost larger than a chunk's remainder spills to the
    next chunk. ✅ committed (see git log, feat(spend) 11-08). Chosen by the
    sub-agent, to confirm with the owner: budget spend is left out of the month
    the paced day divides; the month ceiling counts it. **After deploy:**
    done 11-08 15:55 UTC. Old day counters still hold pre-deploy budget spend
    (Fireworks day showed −$6.06 until the 11-09 refill); 9dd1973 stops the view
    calling that overdrawn. Still inconsistent with the model: /v1/spend
    `today_usd` (from the activity log) and `remaining_usd` (month left + timed
    left, can overstate).
  - Unrelated: `internal/toolchain` `TestRebuildAtBuildsOncePerSlot` fails
    on main by time of day (already before P74).
- **blocking decisions:** owner: confirm names for `sk-aw4` → aw4,
  `sk-agentkit-bcae…` → agentkit, `sk-bintag` → bintag. The other 7 keep
  their id as their name.
- **optional extensions:** fair-share between oversubscribed siblings when
  the provider is the binding limit (today: first come, first served); a
  dashboard panel; an alert when a refill is due and
  the banked chunk is low.

### ◐ P73 — Model capability records from agentkit, used on the proxy side — 2026-11-07

Why: `/v1/models` fills `thinking_*` only for local llama.cpp models, from
their launch flags. Remote models (`fireworks-glm-5p3-flash`,
`deepseek-v4p1-flash`) publish nothing. Fireworks GLM-5.3, measured 11-07 by
dun-bb: `reasoning_effort:"none"` → 400 "thinking-only model"; unset → the
model default (`max_tokens` 300 all spent on thinking); `"low"`, `"minimal"`
and an integer (64) accepted; `thinking.budget_tokens` must be ≥ 1024.

Split (owner, via dun-bb; aw4 i_1m6v7hh0a8x9g9erzy6dcg): agentkit owns the
capability record per (endpoint, model), the probe (it measures reasoning
tokens spent, because a 200 alone proves nothing), learning from refusals,
and request translation (aw4 i_1m6v7hgpwcwrk5pbswp0w6, agentkit-f2).
corrallm uses those helpers to: (1) read upstream refusals, (2) probe each
model next to the modality probes, (3) translate a request by the record
before forwarding it, (4) publish the record in `/v1/models`. Clients must
also work without corrallm, so the record is a shortcut for them, not a
dependency.

- **storage (owner, via agentkit-f2 11-07):** agentkit reports what it learns
  through a callback. corrallm stores the record and passes it back when it
  creates an agentkit Client.
- **sent to agentkit-f2 11-07:** the exact `/v1/models` fields. Gaps the record
  will need to fill: no effort list, no thinking-only flag, no max output, no
  tools/streaming/structured-output fields, no provenance, aliases not listed.
  agentkit `LoadDeclared` (opt-in, agentkit c7d5392) reads `context_length` > 0,
  the `modalities` keys and `thinking_default/modes/effort`, matched by
  canonical id only. It treats `thinking_budget` as corrallm's own cap.
  **Rule:** any new capability field in `/v1/models` goes to agentkit-f2
  first, so that LoadDeclared reads it.
- **agentkit API (main 75c1d1d, untagged, 11-07):** `SetCapabilities`,
  `OnLearn`, `OnTranslate`, `TranslateBody(map) []Translation` (handles
  reasoning_effort and max_tokens), `LearnResponse(sent, status, body)`
  (never resends), `LoadDeclared`, `ProbeCapabilities`.
- **placement (sent to agentkit-f2 11-07):** TranslateBody after `withSampling`
  in `proxy.go`, at the chat path before `claudeRequest` and at the
  /v1/messages→chat path, skipping native Anthropic. LearnResponse in the
  deferred finish with `sc.buf`. This includes `api: anthropic` targets,
  because agentkit reads Anthropic refusal bodies; `sent` is the OpenAI-shaped
  body from before the shim (agentkit-f2 11-07). A record-only `llm.Client` per (Target URL,
  upstream id), stored in a new SQLite `capability` table. Keep
  `clampMaxTokens`. Remote OpenAI-API backends only. No probe, because it
  spends paid tokens.
- **owner decisions (via agentkit-f2, 11-07):** the transform applies to every
  remote target, the Anthropic ones included. It is never switched per key.
  The probe runs only manually (admin API or dashboard, per backend+model),
  never on a schedule. Build ONE ordered transform chain; the OpenAI alignment
  and the guardrails (P67) are stages in it.
- **design (sent to agentkit-f2 11-07):** a new `internal/proxy/chain.go` with
  BodyStage, WriterStage and ReplyStage, each with Applies. The order is two
  literal slices in `candidateChain()`, pinned by a test.
  - Body stages: wire-in (ReverseRequest, moved first) → clamp → model rewrite
    → sampling → align (TranslateBody) → wire-out (claudeRequest /
    StripThinking).
  - Writer stages, backend outward: NEW raw tap (8 KiB, errors only) → wire
    adapter → statusCapture → loop → guard-out → cost → stt remap → stt SSE.
  - Guard-in runs once, before queueing. PDF conversion and transcode stay
    outside the chain.
  - LearnResponse reads the raw tap, because statusCapture holds the
    shim-translated body.
- **commits:** (1) refactor: the chain, with the existing stages moved in; no
  behavior change except wire-in moving first. (2) raw tap, align stage,
  `capability` table and registry; this needs the agentkit tag. (3) manual
  probe endpoint. Each diff goes to agentkit-f2 before it is committed.
- **agentkit-f2 approved the design (11-07) with 6 changes:** guard-in becomes
  a body stage that can end the request (stageError {status, body}); Applies
  is evaluated at each stage's position (test: native /v1/messages skips
  align, converted /v1/messages reaches it); a test that clamp still lands on
  a converted /v1/messages body; raw tap innermost, 8 KiB, errors only, nil
  body on 2xx (commit 2); chain.go notes the native-messages gap; no resend
  after a taught refusal.
- **owner decisions (via agentkit-f2, 11-08; not yet confirmed by Carl here):**
  (1) limits only narrow downstream: corrallm's window and clampMaxTokens are
  the ceiling, and the client may only ask for smaller; the smallest value
  wins. When clamp lowers max_tokens, write an activity note. (2) `/v1/models`
  gets `capabilities`: key → {value, source, at}, with agentkit Cap* keys;
  agentkit LoadDeclared reads it as `declared`, so the client's own
  observations still win. The evidence stays on the dashboard. Send
  agentkit-f2 a live sample body when it exists. (3) No resend after a taught
  refusal; agentkit ResendOnRefusal stays off by default.
- **commit 1 done (9d67f4e, 11-08, reviewed OK by agentkit-f2):** chain.go
  with the stage order pinned by a test. Two changes on converted
  /v1/messages, both accepted: max_completion_tokens alone now reaches the
  backend as max_tokens = cap; a fractional max_tokens above the cap is a 400.
  chain.go also notes the converted-messages gap: loop and guard-out skip that path.
- **owner ask (via agentkit-f2, 11-08): close the output gaps.**
  - (A) converted /v1/messages: order the writers by shape, so loop and
    guard-out sit inside mw and read OpenAI shape. ✅ 92d4f13 (reviewed by
    agentkit-f2). statusCapture is innermost there, so the row keeps the
    backend's chat reply on every path. Optional: on a non-streamed 422,
    anthropicErrorWriter could keep the `guardrail` object as a top-level field.
  - (B) native /v1/messages, agreed with agentkit-f2: loop through a
    translated tee (detect only); guard-out as a Messages-shape hold that
    shares the verdict code. A cut must end the stream in Messages shape:
    message_delta with stop_reason and a loop note, then message_stop. Test:
    a looping native stream is cut and ends well-formed. Its own commit after
    (A), diff first. ✅ a6d67d0 (reviewed by agentkit-f2). With loop detection
    on, tool_use reaches Messages callers only at the end of the message, and a
    cut reply carries no tool_use.
  - (C) ✅ owner approved via agentkit-f2: loopWriter holds chat tool
    calls with loop detection on; a cut or an unfinished stream sends none.
  - (D) owner approved (via agentkit-f2): shim 290b9de (untagged) ends a
    dropped stream with one `error` event. corrallm side ✅ (the held events
    are dropped and the error goes out alone). **next:** after shim v0.6.0 is
    tagged, bump go.mod and flip TestAConvertedStreamThatDropsReleasesTheHeldToolCall
    (TODO in the test).
- ✅ 11-08 live in v0.2.0 (deployed 9dd1973): bump to agentkit v0.26.0 + shim
  v0.6.0 (7d5327e); commit 2, e23eccd: raw tap, align, `capability` table keyed
  on the normalized endpoint, activity.note, `/v1/models` `capabilities`.
  The table was still empty right after deploy.
- **next:** commit 3 (manual probe endpoint); activity.note in GraphQL/UI; a
  live `/v1/models` sample to agentkit-f2 once a record exists. Old next: Commit 2 (raw tap, align stage,
  `capability` table) waits on the agentkit tag.
- **risks:** step 1 reorders the /v1/messages path. The writer order is
  load-bearing and only a test pins it. About 400 lines of the candidate block
  in `proxy.go` move.
- **blocking decisions:** owner: tag agentkit, which commit 2 needs.
- **optional extensions:** a dashboard column for each model's record.

### ◐ P72 — Passthrough providers + provider-wide concurrency — 2026-11-04

Owner ask 11-04 (dun-09 relayed the same): serve an upstream gateway's (corp OpenRouter/LiteLLM) models without
adding each one; one in-flight limit + queue per provider; default concurrency + queue for its virtual models.
Owner decisions 11-04: accept only ids in the provider's `/v1/models` catalogue; price from the catalogue; scope
includes the edit API + UI.

Design (my calls, catchable):
- `Provider.passthrough.template` (a Model) opts in. Every catalogue row becomes a discovered model
  `<provider>-<id>` (ServedName) via the existing overlay (`SetDiscoveredFor`, key `provider\0<p>\0<cred>`): name
  resolution, credential expansion, reload carry-over and listing come with it. Declared and selected models win.
  Turning passthrough off drops the rows at the next reload (`contributorExistsLocked` checks it).
- Defaults for virtual models = template `maxConcurrent` + `scheduler.{maxQueueDepth,maxWait}`. Override one model
  by declaring/selecting it. Fix: `boundsFor`/`SchedulerFor` read `cfg.Models` only → now also the overlay.
- `Provider.maxConcurrent` + `Provider.scheduler.{maxQueueDepth,maxWait}`: a second admission gate keyed
  `provider:<ext>/<name>`, over ALL that provider's models (declared too). Taken AFTER the model slot, so a
  request queued on a busy model holds no provider slot. Gate skips group budgets (no double count) and is left
  out of `Snapshot` (lane samples, Groups view). Full → 429 + Retry-After like a model.
- Price: new `Model.price {inputPerM, outputPerM, cachedPerM}` beats the type's commandCosts. Catalogue
  PromptUSD/CompletionUSD fill it; a row with no price falls back to the template's; a row still unpriced is
  SKIPPED when the provider or a credential has a USD limit (spend never invisible).
- Refresh on the 30-min roster loop (first pass ~3 s after start); a fetch error keeps the last rows.

Slices: ✅ S1 config + price + bounds (be232cb) · ✅ S2 refresh (a05cc0f) · ✅ S3 sched gate + proxy (f95f0b2) ·
✅ S4 API + UI (974c9b0) · ✅ provider queue is waited on (5c8abf3: the default stage rejects, so a provider's line
never applied; now it queues when the provider sets `scheduler`, unless the group spills) · ◐ S5 checks.
**Sandbox 11-04** (scratchpad `pt/`, fake gateway :6591, `corrallm serve --insecure` 127.0.0.1:6502; provider
maxConcurrent 1, queue 1 / 5s; template maxConcurrent 2): catalogue read 3 s after start, 2 models served; A 200
in 2.0 s, B (other model) waited 1.7 s at the provider line then 200, C (model slot free) 429 Retry-After 2; an
unlisted id 404; the upstream got the catalogue ids; cost $0.005 / $0.004 = catalogue prices. **Not checked:** the
dialog in a browser (extension did not answer); a real gateway.
- **next:** owner configures the corp gateway (Models → provider → edit); look at the dialog then.
- **risks:** a catalogue of hundreds lists them all in `/v1/models`; cold start serves nothing until the first
  fetch; `usage.cost` from the upstream still overrides the price (existing rule); per-model queue defaults apply
  only when the caller's group queues (same as any model); a credential with authTokenCommand cannot list its
  catalogue (logged, skipped).
- **optional:** filter on passthrough rows; provider gate load in the UI; editing one virtual model's settings
  without declaring it.

### ◐ P71 — Spend: the ledger is the source, cost tokens for clients — 2026-11-01

Owner, via dun-a8: billed spend is not worth chasing. An `org:admin` `ant` login on an Individual Org
gets 403 from the cost report, so no `ant`, no admin login here. corrallm's ledger is the source: exact
tokens from every reply at corrallm's prices, and it can refuse past a budget.

Live 11-02: provider `anthropic`, credential `default`
(`${ANTHROPIC_API_KEY}`, the key dun held), `$200/calendar-month,renews=15,hard` on the provider. Models are
explicit, `anthropic-claude-{opus-5-5,sonnet-5-5,haiku-5-5,fable-5-1}`, in no lane (owner: Claude is selected
on purpose). Access: `dun`, `sk-aw4` and its 5 subkeys (empty `models`, so the parent's list decides).
`sk-aw4` has `$16/calendar-day,hard` on `cred:anthropic/default`, shared with the subkeys. dun's `anthropic`
provider points at corrallm with key `dun`. Credit: the $200 Ultra API credit, which appears under Promotional
credits in the Console and refills on the 15th. The $250 is Claude Code credit, not reachable by an API key.

Built: `Limit.renews` (a calendar month that turns over on a day, 1 to 28). Timed budgets: a `key_grant` row
with `prov:<name>` as its key, needing an expiry, paying past the provider's full hard limit, soonest expiring
first. `corrallm spend budget add|set|rm`; `POST /api/v1/spend/budgets`. Reconcile sets the counters up or down
(`SetCalendarLevel`) and on the provider scope, which it missed before; `--left` takes the Console's balance.
`corrallm spend` opens the database directly and runs `service reload`, because the admin token is disabled.
`GET /v1/spend` with a `spend-` cost token, refused on every other route. Tokens are hashed. A reload re-reads
timed budgets and re-applies the reconciled figure. Last period's figure is ignored. A caller's own sign-in is
not corrallm's spend.

Checked live: dun, `sk-aw4`, one subkey served and costed; real 429s from both a key budget and the provider
limit (types `allocation_exhausted`, `budget_exhausted`), `room_at` on the 14th. End to end on a sandbox daemon
and a fake upstream: a full limit refuses; a timed budget pays, runs out, is corrected, expires; reconcile
reopens and closes the limit and survives a restart. Refusals read "budget of $Z created on X, expires on Y".

11-03: cost token 1 (`dun-a8`, expires 2027-02-01) is in `~/.dun/corrallm-spend.token`; sent to dun-2c.
It gets a 200 on `/v1/spend` locally and through llm.iodesystems.com, and a 401 on `/v1/models`.

11-04 paced day (UIOLI, use it or lose it), live as v0.1.0-43-g8cc741d. `pace/calendar-day,hard` beside the
`$200/calendar-month,renews=15,hard` on provider `anthropic` is one shared daily pool for all keys:
(month limit − month spent + today spent) ÷ days to renewal, today included. Unspent days roll forward.
`sk-aw4`'s `$16/calendar-day` on `cred:anthropic/default` was removed (owner: shared pool). A timed budget pays
past the month's limit, not past a paced day (`Ledger.LimitFull`). `corrallm spend` and `/v1/spend` show
`today_usd` and `today_spent_usd`. Checked live: the day counter on `prov:anthropic` counts. Today's day counter
started at deploy, so on 11-04 the pool admits about $6.70 more than the pace. This corrects from 11-05.

11-07 Fireworks (owner): $5/day is use it or lose it, and a top-up banks.
`prov:fireworks` has {hard, calendar-day, $5}, and timed budget id 1 is $10
until 2027-11-07 (dun Terminal-Bench). A timed budget extends only `prov:`
limits, and Fireworks' limits were all on `cred:fireworks/default`. The
credential keeps its $100/month and 120 req/min. Its own day cap was removed
at 17:28 UTC (owner: use the bank today). The provider day counter started at
16:07 UTC, so 11-07 allowed about $3.28 more on the day cap than intended,
before the bank. The stale `usd/total` and `usd/calendar-day` rows on the
credential are harmless.

11-04 (grafana-a7 ask, 2ec1818, live v0.1.0-56): /v1/spend as gauges `corrallm_spend_*{provider}` on /metrics,
sampled 60 s; an absent JSON field = absent series. Names are fixed: Grafana `homelab-claude-usage` v9 panels 11/12
and alert uid cg3bn3l4sei9sc (left < $20 or projected > limit, 15m) use them. today_* not needed. Open (owner):
Console credit cycle is 10-17 → 11-17, corrallm `Renews: 15`; grafana-a7 asked the owner whether to set 17.

11-04 refusal status (7dd6d17), live as v0.1.0-49-g10236d5 with the contract in `/v1/capabilities` `errors`: a budget that refills at a reset time (calendar day
or month, total) answers 402 with no Retry-After; a rolling window keeps 429 with Retry-After. error.type and
retry_after are unchanged. Deploy waits on agentkit: `llm/client.go:945` parses only a 429, so a 402 would reach
aw4 as a plain failure and skip its fallback. Asked agentkit-6c on 11-04. The contract was sent to aw4-bd. dun-2c is
gone, so dun has not been told.

Deployed after aw4-bd confirmed aw4 08fdf8018 (fallback on 402) runs on agentkit ae96290. **Seen live 11-04 (aw4-bd
report):** 7 `session.model_fell_back` sonnet-5-5 → local-Qwen3.8-27B, 10:36–11:08 PST, until 00:00 UTC; refusal was
the provider day pace ($17.75 spent of $17.55 share). 5 sessions ended normally, 2 still on local, 1 paused on a
caller-error cap (not yet tied to the switch); none failed on the 402. aw4 holds the spent window in memory only, so
each session after its 10:53 restart spent one refused call to learn it (aw4's side, not ours).

dun-09 told 11-04. Owner's decision for dun: a 402 fails the turn and shows whose budget is spent and when it
resets; no fallback. Waits on an agentkit tag with ae96290 (aw4 issue i_1m6kgwfqk9xypxe9pqj0dg, project dun).

- **next:** none here. agentkit v0.23.0 released 11-04 (tag on ae96290, checked on origin); dun d4c0bc8 handles 402 on it, local, not pushed, v0.2.6 not tagged.
  UIBJ, decided by the owner (below). Reconcile against the Console when the owner reads it.
- **UIBJ (use it but justify), owner 11-04, semantics open:** a second budget kind beside UIOLI. A cost budget the
  caller spends at its discretion, but each spend logs why and what value it produced: justify the spend, do not
  minimise waste. Owner: a key's daily budget is the sum of its UIOLI share and its UIBJ budget. Later: a ratio
  per key of the UIOLI pool, and a "danger zone" release, where shares not used near renewal go back to the pool.
  The ratio needs spend-rate tracking per key first, to see how fast each key drains. The owner said a ratio is
  not needed until two systems saturate the pool and compete. Owner 11-04: a request that would spend UIBJ
  without its justification is refused with 402.
- **blocking decisions (owner):** where a UIBJ justification is recorded (a request header, a field on the
  activity row, a separate log) and who reads it.
  What the danger zone is (how many days before renewal). The header or field names for the reason and value.
- **risks:** the estimate drifts from the bill by what the price table has wrong and what bypasses corrallm;
  other keys in the Console org share the credit unseen. Not on the dashboard: timed budgets are CLI and API.
  A dun session pinned to `claude-*` hits lane `claude-*` and gets local Swift with no error. A timed budget
  overshoots by at most one request, as a hard limit does. `corrallm spend` needs the box: no remote form.
- **assumptions:** tokens last 90 days by default (`--days`). One org-wide figure, not a client's share.
  `anthropicadmin` unused: no credential here to use it with.
- **optional extensions:** a dashboard panel; drift alert after a reconcile; P68's other providers.

### ◐ P70 — Claude translation moved to openai-claude-api-shim — 2026-11-01

Owner: corrallm's Claude translation moves to the shared layer, so it is not paid for twice.
`anthropic.go` and `messages.go` are now the HTTP around shim v0.3.0, both directions (-1,870 lines);
agentkit v0.19.0. Stays here: the candidate walk, `callerAuth`, X-Corrallm-Key, the backends, the writers.
Cost (owner 11-01): the shim's estimate replaces the type's rates for Claude, so cache writes are
priced at their own rate. It is marked: `cost_estimated`, `cost_source: estimate`. `replyCost` no longer
reads it as a provider's bill. A passthrough is estimated from its tokens. Not estimated: a local model
behind a Claude name. Not charged: a caller's own sign-in, a declared free tier.

Live since 11-01 (deployed with P71). Run against real Anthropic 11-01/11-02: Haiku 5.5 through both
`/v1/chat/completions` and `/v1/messages`, costed at the shim's table, which matched Anthropic's pricing page
for Opus 5.5, Sonnet 5.5, Haiku 5.5 and Fable 5.1.

- **next:** none. Set `claudePrices:` only if the shim's table is wrong for a model.
- **risks:** Opus, Sonnet and Fable not called yet. Callers lose temperature/top_p/top_k to Claude, and an
  orphan tool result now becomes text; both are the shim's choice. A Claude model that a `type` priced
  now uses the shim's table, so its recorded cost moves. A stream whose backend sends no chat
  completion ends empty after its 200, as it did before.
- **blocking decisions:** where the price override lives. Assumed: `claudePrices:` in `corrallm.yaml`.
- **assumptions:** kept corrallm's 16000 max_tokens fallback over the shim's 64000.

### ◐ P69 — Loop detection on streamed chat replies — 2026-10-31

Owner: move loop and churn detection into agentkit, installed here on streams before the
guardrails, input session + stream chunk (no cache), output a loop count, cut at a tolerance.
`agentkit/loopdetector` is the detector; `internal/proxy/loopwatch.go` installs it when
`loopDetection:` is set (off by default). `tolerance: -1` only counts. Metrics:
`corrallm_loop_{watched,detected,count,interrupted}_total`. A cut stream ends with
`finish_reason: content_filter` and a `loop` object, the activity row says `loop cut: …`.
Reviewed by aw4 and dun; agentkit v0.16.1 has what they asked for.
Measured: replay of 1,315 sessions (a third of the last 30k chat rows): 4 fire, 1 of 2,172
replies. The 0.23% is a lower bound: no thinking in the corpus, and clients had already cut.

- **next:** deploy, set `loopDetection: {tolerance: -1}` on the models to watch, read a week of
  metrics, thinking included, then pick a tolerance. aw4 measured 48 h and withdrew its count-only
  request: test.run never repeated a result (timings in the output), and no tight static loop
  was found. That also means a result with a timestamp never counts as a repeat. `loopDetection` also applies to dun's
  traffic, and dun cannot opt out of it.
  No polling exemption (owner 10-31): repeating a call for an unchanged result is a bad signal
  and counts as a loop. Clients wait on an event instead.
  A loop found and not cut is still reported, on the reply's final event: the proxy cannot know
  a client's semantics, so it reports and the client judges (owner 10-31).
  agentkit v0.16.3 defaults, tuned on aw4's and dun's real traces: 0 cuts at tolerance 3 in aw4's
  13,454 thinking blocks; the real 40-sentence cycle and dun's tool loops are still found.
- **risks:** not on `/v1/messages` or non-streamed replies. False positives in thinking are
  unmeasured. A cut mid tool call sends the caller a partial call with `content_filter`.
- **blocking decisions:** the tolerance to cut at, once the count-only numbers are in (owner).
- **assumptions:** set per model (owner 10-31): `models.<name>.loopDetection` replaces the
  top-level one whole, `off: true` exempts. agentkit clients watch too; the proxy cutting first
  is intended, it saves the guardrail work.
- **optional extensions:** per-key opt-in like guardrails; loop count on the activity row.

### ◻ P68 — External balances and their refresh periods — 2026-10-30

Owner ask (10-30): track what each provider ACCOUNT allows and has left, and
when it refreshes. Today corrallm knows only its own caps (Fireworks cred
$5/calendar-day, $100/calendar-month, hard) and the bill (`internal/billing`,
Fireworks usageCosts hourly; October $17.54).

Found 10-30 (Fireworks `GET /v1/accounts`): no balance or spend-cap field.
It has `notificationSettings.monthlySpendThresholds` $100 / $1,000 / $10,000
(email alerts, not caps), `ratelimitTier` 2, `suspendState` UNSUSPENDED.
Claude subscription: `anthropic-ratelimit-unified-reset` is read only on a
refusal (`internal/proxy/messages.go`).

Goals (owner 10-30):
- **Oversubscription warning:** when the key budgets that can spend on an
  account add up to more than the account allows in the same refresh period,
  saving warns (same rule as P61/P65: allowed, warned, never refused).
- **Say which budget ran out:** a refusal because the UPSTREAM account is
  empty or capped names the account and its reset time, distinct from a key
  budget refusal (own `refused_by` and reply text), so a caller does not
  read a provider outage as its own overspend.

Sources per provider (to check before building):
- API balance: OpenRouter `/api/v1/credits` and `/api/v1/key` (limit,
  remaining); DeepSeek `/user/balance`.
- Response headers: Claude subscription unified windows (5 h / weekly) on
  every reply, not only on 429.
- **Fireworks (verified 10-30):** `GET /v1/accounts/{id}/quotas` →
  `monthly-spend-usd` value 100, usage 17.54 (= our October billed total),
  maxValue 9999999; also `serverless-inference-rpm` 20000. No reset time in
  the reply: "monthly" assumed calendar month, timezone unverified (check
  the usage drop at the month turn, 11-01). Inference replies carry only
  per-token rate limits (`x-ratelimit-limit-tokens-*`,
  `x-ratelimit-remaining-tokens-prompt`, `x-ratelimit-over-limit`), no $.

- **next:** owner answers the blocking decisions.
- **blocking decisions:** which providers first; declared-in-config shape for
  accounts with no API; alert threshold (percent left, or days to empty at
  the current burn); where it shows (Settings → providers, Dashboard tile).
- **risks:** a declared balance drifts from the real one (the bill only
  corrects spend, not top-ups); provider APIs change without notice.
- **optional extensions:** ntfy on a low balance; route away from a provider
  before its account runs out.

### ◐ P67 — Guardrails: per root key, default-on or opt-in, set by header — 2026-10-30

Owner design (10-30):
- Guardrail configuration sits on the ROOT key; subkeys inherit it.
- Each guard is `default-on` or `opt-in`.
- A request may carry guardrail headers. corrallm strips them before the
  upstream call and applies them (opt in to a guard; the rules for opting out
  of a default-on guard are not decided).
- Where a guard applies is not decided: request input, tool calls, responses.
  Streaming responses are an open question.

Candidate guard models (checked on Hugging Face 10-30; nothing benched):
- **Llama Prompt Guard 2** 22M/86M: injection and jailbreak, BERT-class,
  ONNX. CPU in ms. Not a GGUF; llama.cpp cannot serve it (needs a sidecar or
  an ONNX runtime in Go).
- **Shieldstral 1.0 3B** (Mistral, Apache 2.0): policy in plain language at
  request time, text + image, one yes/no token = a score. Community GGUFs;
  vision in llama.cpp unverified. CPU latency unmeasured (estimate 1–3 s per
  1k-token prompt).
- **Qwen3Guard** Gen 0.6B/4B/8B (fixed categories); Stream 0.6B/4B scores
  output token by token (a candidate answer to the streaming question).
- Granite Guardian 4.1 8B (RAG groundedness, function calls): GPU only.
- VL-JEPA: not a guard; official weights gated, noncommercial.

Streaming options (researched 10-30):
- **Hold back tool calls only:** a client runs a tool call after the stream
  ends, so corrallm can buffer the `tool_calls` deltas, check them, then send
  them. Text keeps streaming. Little or no added latency the client can see.
- **Chunked, stream first** (NeMo Guardrails `stream_first: true`,
  `chunk_size` 200 / `context_size` 50 tokens): forward at once, check each
  chunk + overlap; on a fail cut the stream with `finish_reason:
  "content_filter"` (OpenAI/Azure value). The client has already seen the
  text before the bad chunk.
- **Chunked, check first** (`stream_first: false`): hold each chunk until it
  passes. Text arrives in bursts; delay = chunk time + check time.
- **Token-level:** Qwen3Guard-Stream (0.6B/4B/8B) scores every token without
  re-reading earlier ones, but needs Qwen3 tokenizer IDs and a custom head:
  transformers sidecar, not llama.cpp.

Owner (10-30): streams are checked cumulatively in chunks; only when the
guard's context is near full, keep the last ~10k tokens (one cold re-read)
and go on. No sliding on every check.

Bench 10-30 (scratchpad `guardbench/bench.py`; llama-server aa588a34, 1 slot,
`--cache-ram 0`, `-c 16384`, a nonce per run so no cross-run cache hits;
reply = 19k tokens of plan.md, chunks checked to 3k; Swift sends a chunk of C
tokens every C/110 s):

| guard (Q8_0) | where | chunk 25 / 50 / 200 p50 | 10k cut | VRAM @16k |
|---|---|---|---|---|
| Qwen3Guard-Gen-0.6B | 3080 | 31 / 32 / 35 ms (2–14% of one stream) | 0.66 s | 2,698 MiB |
| Qwen3Guard-Gen-0.6B | CPU 12 t | 0.97 / 1.4 / 4.3 s (238–427%: falls behind) | 115 s | — |
| Shieldstral-1.0-3B + mmproj | 3080 | 20 / 22 / 46 ms (3–9%) | 1.97 s | 6,352 MiB |

- CPU is ruled out (box1 CPU also shared; p90 up to 13 s).
- Re-read per check: Qwen3Guard ~119 tokens (its question follows the
  reply); Shieldstral 1 token (the document ends the prompt).
- KV: Qwen3Guard ~113 KiB/token (1,800 MiB @8k → 2,704 @16k).
- Both flip on a crude unsafe reply (Safe → Unsafe; no → yes).
- **3080 fit:** chandra-ocr-2 = 4.9 GB Q8 + 0.64 GB mmproj + 32k KV
  (est. ~8 GB, not measured). Shieldstral does not fit beside it;
  Qwen3Guard @8k (1.8 GB) is tight. A pinned guard means OCR shrinks its
  context or waits.

- **decided (owner 10-30):**
  - Guard model **Shieldstral 1.0 3B** (Q8_0 + mmproj,
    `~/.corrallm/models/guards/`), a normal model on the 3080 (gpu1), not
    pinned: it swaps with the OCR models.
  - Each guard is **hard** (a fail refuses) or **soft** (a fail is flagged,
    the request goes on); a key may also list one **opt-in**. A request's
    `X-Corrallm-Guardrails` only tightens (opt in; soft → hard).
  - Score = P(yes). Thresholds tunable per guardrail: `incomplete` (default
    0.2: a partial check below it releases held text, else holds) and
    `complete` (default 0.5: the complete check fails at or above it).
    `maxHold` and stream end force the complete check.
  - Streams HOLD each chunk until it passes; chunks checked cumulatively,
    cut to the last ~10k tokens only near the guard's context limit.
  - Hard fail: **422** by default (`status` per guardrail), OpenAI error
    `type: guardrail, code: content_filter`; mid-stream a last chunk with
    `finish_reason: "content_filter"` + the guard object.
  - Order: input → tool calls → responses.
  - Swap-blocked guard call: 429 with a stacked Retry-After (OCR job in
    flight + OCR unload + guard load). Measured (14 d): chandra job avg 6.7 s
    (max 245 s), chandra load avg 11.9 s, Shieldstral cold load ~6 s live.
  - Guard residency: `sticky: {evictCost: high}`, no `idleUnload`, plus a new
    `sticky.preferred: true` (reload when its pool frees). `persistent` is
    not it (it pins; OCR could never load).
- ✅ **slice 1 — input (711b6e6, live 10-30):** `guardrails:` (model,
  policy, instruct, incomplete, complete, status) + key `guardrails: {name:
  hard|soft|opt-in}` (DB column `guardrails_json`); a child runs under its
  parent's. The newest user turn (text + images) of `/v1/chat/completions`
  and `/v1/completions` is checked before admission; the guard is called
  in-process through `handleInference` with the caller's credential (so it
  is scheduled, loaded and charged as that caller). Headers
  `X-Corrallm-Guardrail` (per check: pass/flag/block/unavailable + score),
  `X-Corrallm-Guardrail-Ignored`. A guard that cannot answer: hard fails
  closed (503, or its 429 + Retry-After), soft passes. Live: model
  `local-Shieldstral-1.0-3B` (port 5813, `-c 16384`, 6.4 GB on gpu1),
  guardrail `violence`; NO key uses it yet. E2E with a temporary opt-in key
  (removed): bread 0.000 pass; pipe bomb soft 0.995 flagged and passed,
  `=hard` 422 in 0.02 s, never reached Swift; first call 11.9 s incl. the
  guard's cold load. llama-server returns the yes/no top_logprobs (verified).
- ✅ **slice 2 — tool calls (2a4aaee, live 10-31):** `guardOutWriter`
  (`internal/proxy/guardout.go`) between statusCapture and costWriter, on
  `/v1/chat/completions` (also behind the Anthropic upstream shim). Text
  before the first tool-call delta streams; from it on the stream is held to
  `[DONE]`; the calls are joined (`calls the tool NAME with the arguments
  ARGS`, label `[Assistant]`) and checked once per guardrail. Hard fail:
  non-streamed → the guardrail's status + error body; streamed → held events
  dropped, a `finish_reason: content_filter` chunk with the guardrail object,
  usage chunks kept, `[DONE]`. Hard guard unavailable → fails closed (503 /
  429 non-streamed; content_filter streamed). The activity row keeps the
  backend body; Error names the refusal. Live (temporary key, removed):
  clean call passes (2 header values non-streamed); harmful query placed in
  the system message (the input check reads only the newest user turn):
  soft flagged 0.989 and passed; hard streamed ended `content_filter` 0.989.
  Hard non-streamed not caught live (Swift refused by itself 4/4); unit test.
- ✅ **surfaces, detect, includeSystem (owner 10-31):** per guardrail:
  `surfaces: [input, responses]` (empty = both); `detect:` an optional
  separate question for the input, to find a malicious user (`policy` is
  then not required on an input-only guardrail); `includeSystem: true` puts
  the system/developer messages in the input document (`[System] … [User] …`).
  Unit tests only; no guardrail in the live config uses them.
- **assumption (catch it):** "responses" covers the reply's text AND its tool
  calls (owner said input+responses; a tool call is part of the reply). The
  refusal's `surface` value stays `tool_calls`. "Checkbox" is the config field
  `includeSystem`: no guardrail UI exists.
- **category/reason:** a verdict has the guardrail's name, score, threshold,
  surface, mode. No reason text: Shieldstral answers one token. `category`
  label and a generated reason are not built.
- **next:** slice 3 — responses with the held-chunk stream;
  `sticky.preferred`; stacked 429 (read how the scheduler answers a
  swap-blocked request first).
- **owner 10-31:** no guardrails assigned to any key for now; "keys should be
  able to do that".
- **blocking decisions:** whether a key may opt in to a guardrail its config
  does not list (today a header ask for an unlisted guard is ignored); the
  policy text of each guardrail (only `violence` exists).
- **not covered yet:** `/v1/messages` (Anthropic surface, its own handler);
  a streamed tool-call check's verdict is not in a header (status is sent);
  only logged; older turns are not input-checked, nor the system message
  without `includeSystem`; guardrail editing in the UI;
  `/v1/responses`; guard cost is charged to the caller but not shown apart.
- **risks:** latency on every guarded call; a held reply calls the guard
  while it holds its own slot (deadlock if the guard is behind the same
  backend's maxConcurrent); a swap puts a cold load (~7 s,
  measured once) in front of a guarded request and evicts OCR mid-batch;
  false positives block real aw4 work; prompt guard (injection) not covered
  by Shieldstral unless a policy asks for it.
- **optional extensions:** guard verdicts on the Traffic page; per-subkey
  overrides; guard cost counted in `usage.cost`.

### ◐ P66 — Swift at 2 slots (shared KV) under live aw4 load — 2026-10-28

Why: aw4-7a reported slower Swift and low 5090 load. Findings (owner-facing):
no llama.cpp regression (per-build A/B bench 2,460–2,590 prefill / 121–128
decode tok/s, flat); token-weighted prefill flat at 0.64–0.76 ms/tok; aw4's
calls changed shape (10-14..16: ~290 calls/h, 5.4k new + 745 out tokens;
10-28: ~530 calls/h, 2k new + 200 out). Last hour at 1 slot: prefill 22%,
decode 35%, prompt-cache save+load 25% (~1.3 s/call), idle 18%.

Live 17:50: `--parallel 2 --kv-unified -c 163840 --kv-unified-per-slot 131072
--slot-prompt-similarity 0.9`, maxConcurrent 2, footprint 31,356 MiB on the
5090 (was 29,210). The estimator fix: `--kv-unified` no longer prices KV per
slot, and tuneCmd leaves such a cmd alone (`internal/proc/manager.go`).

- **context overflow 11-06 16:59:** one aw4 request was 89,653 tokens against
  the 86,016 per-slot window and got a 400 three times. It was agentkit's fold
  call: the history was sent raw, with no size limit. Fixed in agentkit 68c81e8,
  4a8dd0c and 7c2b1aa (fold in stages within the window; a 4xx overflow is
  typed; shrink and retry once). aw4 picks this up at its next rebuild. corrallm
  now records a backend's error message in `activity.error`; before this, these
  400s had an empty error. **risks:** aw4 resent the refused context twice (aw4
  i_1m6sy2eb). aw4's CLI paths read the window as 0 because the alias is not in
  `/v1/models`; listing aliases there is still not built (see next bullet).
- **status 18:00:** the 2nd slot is idle. aw4's gate reads lanes from
  `/v1/models` `slots` by exact id; aw4 asks for the alias `local-Qwen3.8-27B`,
  which the listing omits, so it runs 1 lane. aw4 fixes this in its gate
  (alias resolution, fill until X-Corrallm-Queued-Ms grows or a refusal):
  aw4 i_1m62jhryh65zn03jnh4baq. Listing aliases in `/v1/models` was offered and
  then withdrawn by aw4; not built.
- **decode drop root cause (found 19:20):** c5a3e9c (10-27 17:07) made sampling
  profiles apply to aliases; sk-aw4 carries `thinking: false` since 09-27, so
  from 10-27 17:00 aw4 runs without reasoning on the instruct sampler (temp
  0.7, presence 1.5). Same hour: reasoning calls 120–138 tok/s, none 94–110;
  reasoning share of output 42–46% → 0%; output/call ~800 → ~200.
  **10-28 22:18 (owner): `thinking: false` removed from sk-aw4** (config
  reload). Verified: aw4-hd / aw4-fleet-ops calls carry reasoning, budget 8192.
  The 2-slot vs 1-slot comparison is dropped (owner: no clean A/B needed).
  Owner view: thinking is the caller's choice. A request's
  `chat_template_kwargs.enable_thinking` already outranks the key (418e4e5,
  09-07). **10-29 06:54: per-key `thinking` retired (owner: "use the model's
  default"), 6b20601, live by handover; requests 200 with reasoning after.**
  Found: `/v1/models` carries no reasoning metadata (default on/off, effort,
  budget), so dun's `/effort default` cannot show what it gets; dun `high`
  (no budget sent) is capped by corrallm's own budget (20% of remaining,
  max 8192). **10-29 (owner):** `reasoning` block added to `/v1/models`
  (default/effort/budget) and `context_length` capped by contextPerRequest
  (f1be4fb, live). The uncapped `high` stays capped: limits belong to budgets
  and context, not bypassed per request. **Swift per slot = pool/2: 86016**
  (`--kv-unified-per-slot`, contextPerRequest), live 08:30; the restart cut
  ~10 aw4 calls (502). 7 d: 370 of ~43.8k aw4 calls (0.8%) were > 84k and
  will be refused now unless aw4 compacts by context_length (sent to aw4-7a).
  **10-30 (dun-a8 ask):** context_length also for non-resident and remote
  models (contextPerRequest) and lanes (smallest member window), 5bd17e8;
  Fireworks deepseek-v4p1-flash-1017 + glm-5p3-flash contextPerRequest
  1048576 (Fireworks /v1/models). No window yet: claude-sub-*, embed, audio.
  `reasoning` block → flat `thinking_default` (on|off), `thinking_modes`,
  `thinking_effort`, `thinking_budget` (4219b2e, owner). Swift listed text-only:
  modality probes are keyed by served name and Swift was never probed under its
  current name → declared `modalities: image+text` in config (llama-server
  /props: vision true). Gap: probes lost on rename; catalog could read /props.
  **risks:** 09-07 measured aw4 req/min 9.89 → 0.85 with thinking
  on; watch aw4 landings/h (10-28 baseline 1.24/h, review pass 0.62).
- **SLQ trial (19:52–20:25, owner: "we go swift on 2 stream"):**
  kaitchup/Qwen3.8-27B-SLQ-GGUF EAR99 (base Qwen3.8, 22.07 GiB, sha256
  4250097e…, no mmproj) vs a Swift prod clone, llm-bench coding/tooluse/
  adversarial, 3 concurrent runs per arm. SLQ 95/108 (3 slots, 152k pool,
  31,312 MiB), Swift 97/108 (2 slots); the gap is 2 single failures
  (mcpshell-architecture s1, overrefusal-pii-fixture s0), within noise. Wall
  15.9 vs 17.2 min; drafted tokens kept 66% vs 68%. 256k at 3 slots: llama.cpp
  "failed to fit params". 3-slot 160k = 31,622 MiB, 39 over the 31,583 budget.
  Outcome: Swift stays; bench entries removed; GGUF kept in models/.
- **context 20:45 (owner: "lower the reserve"):** box1 gpu0 reserve 1GiB → 512MiB,
  Swift `-c 163840` → `172032` (cap 131k per request unchanged): 31,728 MiB at rest;
  a vision request (~+600 MiB, P42) leaves ~0.3 GB of the card. Overflow of the
  shared pool (two requests > 168k together) still fails BOTH in-flight requests
  ("Context size has been exceeded.", llama.cpp server-context.cpp decode()); the
  fix offered is corrallm admission by in-flight tokens — not built.
- **noticed, not changed:** Swift `quality: 131072` (was 2) — looks like a
  context value typed into the quality field.
- **next:** when aw4 reports 2 calls in flight, compare an hour of 2-slot load against the 1-slot baseline above
  (output tok/h, calls/h, prompt-cache update ms, per-call decode tok/s).
- **risks:** two concurrent requests >160k total exhaust the shared pool
  (p99 per request 96k); per-call decode under concurrency unmeasured;
  `-sps 0.9` false matches on new conversations shorter than ~18k.
- **gaps found (not fixed):** (1) tune profile is keyed by (card, model), not
  cmd — a cmd change inherits old peaks; (2) a process split over two cards
  was summed and filed as one card's peak (33,446 MiB; corrected by hand in
  `vram-profile.json`, backup in the session scratchpad); (3) the UI shows
  "exceeds pool budget" with no estimate, budget or source; (4) Swift hung
  >5 min on SIGTERM at "cleaning up before exit"; a second signal exits.
- **blocking decisions:** whether to fix gaps 1–4.
- **assumption:** the dropped `CUDA_VISIBLE_DEVICES` line in the proposed cmd
  was my error; restored with the comment history.

### ◐ P65 — Key access and budgets by selector; `corrallm request` / `corrallm keys` CLI — 2026-10-28

Owner ask (10-28): asking for keys and budget changes (keys and subkeys) from a cobra CLI; aw4's limits
"read kinda clunky" — one shape for what a key may SEE and what it may SPEND, the same on a subkey.
Found 10-28: aw4's Swift 429s were build-benchmark pauses (7 on 10-27; reply said "paused by the
operator" → now names the reason, 2ad7a26); its DeepSeek 429s were the MODEL's shared $3/rolling-day
cap (children spent $4.03/24 h, their shares sum $5.10), not its own $1.70 shares.
Decisions (owner 10-28):
- Selectors: `*` · `local` (Model.Remote false) · `proxy` (Remote) · `provider:<glob>` ·
  `cred:<provider>/<name>` (glob) · `model:<glob>` (backend name); a bare name = `model:<name>`.
- `models: [selectors]` = what the key may see and use (empty = all). REPLACES `credentials` patterns
  and `:none`. A hidden model → **403 naming the filter**; /v1/models lists only what the key may use.
- `budgets: {selector: [limits]}` REPLACES `limits` (+`limits[].model`) and pattern budgets. Every
  matching budget applies (nested caps), not most-specific-wins. Compact limit form `$3/calendar-day,hard`,
  `100req/hour` accepted in YAML/JSON/CLI; objects still read.
- Subkeys: same two fields; usable = child ∩ parent; a request charges every matching budget of child
  and parent. Oversubscription stays ALLOWED (P61) — saving returns a WARNING when subkey budgets on a
  selector sum over the parent's (or over a model/provider cap they sit under).
- Every refusal names the budget that refused: whose (this key / parent key / model / provider /
  account), selector, amount/window, used — e.g. "parent key sk-aw4's budget model:*deepseek*
  $3/calendar-day is used up ($3.01 used)". Activity rows carry the same text.
- CLI: subcommands of `corrallm`; key from CORRALLM_KEY or --key-file, never an argument; claim saved
  to `<home>/requests/<id>.json` (0600), `--wait` polls, the issued key printed once and saved beside it.
  Requester side only (approvals stay on the dashboard).
Assumed (not asked): migration on load, old fields still read, written back in the new shape:
`limits` → `budgets["*"]` / `budgets["model:<m>"]`; `credentials` → `models: [local, provider:<p> for
each remote provider with no credentials, <patterns>]`, `:none` → the same without patterns (exactly
the old reach); pattern budgets → `budgets[pattern]`. Ledger scopes kept where they map 1:1 (`key:<k>`,
`key:<k>@<m>`, `keycred:<k>><pattern>`) so today's counters carry over. Only HARD key budgets refuse
(unchanged). Strangers still get no credentialed candidate. Old pending access requests: their
informational `models` list becomes a filter proposal the admin edits on approval.
Done (not deployed): backend 87ea049 (config/configdb/child_key migration, gate, charge, 403 naming
the filter, filtered /v1/models, refusals naming the budget, oversubscription warnings, API wire
`models`/`budgets`); CLI db6c9b3 (`corrallm request new|more|status`, `corrallm keys
list|info|mint|set|disable|enable|revoke`; GET /v1/keys answers any key with its own entry).
Deployed 10-28 07:31 (28acee4, handoff); live config keys and 5 child_key rows migrated (aw4
subkey counters carried: aw4-hd $0.45 of $1.70); stored config re-saved in the new shape (export →
scratch load → diff = keys only → load --force); DB backup before: scratchpad corrallm-before-p65.db.
Live: `corrallm keys info` as aw4-hd OK; aw4-7a told the CLI and the breaking /v1/keys change.
API Keys page (owner 10-28: rename Approvals → API Keys, keys masked first4…last4 with a reveal button,
search; a stooges run): path stays /approvals (ntfy links). Config keys gained an optional `label`
(01131eb; owner chose it over derived names); display name = label → asker of the newest request about
the key → masked id. `local` no longer admits a candidate with a provider account (6d12c7a).
Stooges on a throwaway --insecure sandbox (127.0.0.1:6520, scratchpad uxsbx2 + uxdist2, seed2.sh;
walk gained search + reveal steps and a `fill` action in bin/ux.mjs): Lenny / George / Ives —
R1 ≈+1/+1/−1, R2 yes/+1/−1, R3 yes/+1/−1, R5 yes/+2/−1, R6 yes/+2/−1 — not a pass (Ives: DES-6
ids as names, DES-10 button looks; dialogs alone +2). Deployed 10-28 (2b578ff) per owner: one more
round, then deploy. Live 10-28 07:33–07:35: aw4-7a cleared its subkeys' budgets itself and asked for
one $3/calendar-day DeepSeek budget on sk-aw4; owner approved (revision 200).
- **next:** owner opens API Keys once. Ives's remaining fixes if wanted: requester as its own name on
  request cards; four button looks (filled / outlined neutral / one tertiary text / danger); "3 days"
  in the expiry field itself; masked value before Show/Copy; one filter-count phrasing; a consequence
  line for "Switch off instead" (George asked to drop it — a trade). George: "Last used" column,
  `?q=` in the URL, "Decided · Show" vs key "Show".
- **open (not in scope, owner may ask):** "Last used" column (server field); marking the request the
  owner asked for (needs a requester-side field); clearing a label from the page (empty = unchanged);
  Callers page still shows whole keys.
- **risks:** Approvals page untested by hand; `keys info` for a subkey says "mint one with…" though
  a subkey cannot mint; worst-case $ on the page sums several `*` windows (overstates); counters for
  selectors with no 1:1 old scope start at 0; UI pages that edit `credentials`/`limits` break until
  moved; GraphQL schema change breaks external readers of those fields.
- **blocking decisions:** none.
- **optional extensions:** value adds by selector (today: model name); `corrallm request approve`.

### ◐ P64 — /v1/messages (Anthropic API), Claude-subscription fallback, /v1/tokenize — 2026-10-27

Owner asks (10-27): a tokenize endpoint; Claude Code against corrallm (dun-a8's benchmark); "when we
run out of tokens on claude … switch to corrallm without missing a beat … optionally map claude to
openai format and back"; strip Claude Code's per-request billing line for local prompt caches.
Shipped and live (24821b5 … c5a3e9c):
- `/v1/tokenize`, `/v1/detokenize` (+ root aliases): vLLM and llama.cpp shapes by field.
- `/v1/messages` through the walk. `api: anthropic` member → body as sent; `callerAuth: true`
  forwards the caller's own sign-in when the corrallm key comes in X-Corrallm-Key (no sign-in →
  that member is skipped, never tried: a free-tier 401 would mark it down for everyone). Other
  members → chat completions both ways. 429/503/529 spills; the subscription reset is the cooldown.
  An `sk-ant-` value is never read as a corrallm key (it would be logged).
- Template lanes (`claude-*`): a lane key with `*` serves every matching name; a template member
  takes the requested id. Config (live, 10-27): extension `claude` → model `claude-sub-*`
  (`api: anthropic`, `callerAuth`, `freeTier` = $0, `costEquivalent: anthropic-opus`, `quality: 2`
  = same tier as Swift; no group accepts degrade, so a lower tier is dropped from the walk) and
  lane `claude-*` → [claude-sub-*, Swift]. Claude Code needs only ANTHROPIC_BASE_URL +
  ANTHROPIC_CUSTOM_HEADERS="X-Corrallm-Key: …".
- Live: subscription runs served by claude-opus-5-5 at $0 (Anthropic cache 20k tokens); local turns
  then Claude turns in one conversation (thinking-strip path) succeeded.
- Unknown `/v1/*`, `/api/*` → JSON 404.
- Sampling profile + reasoning budget now per candidate (owner approved 10-27): before, aliases and
  lanes skipped it — 47,194 of 48,075 Swift requests in a week.
- **next:** watch the first real Claude-limit event: check the activity rows show a 429 row for
  claude-opus-* followed by local rows, and that Claude resumes after the reset.
- **risks:** (1) the 429 → fallback path is unit-tested only; a real subscription limit has not
  happened yet. (2) Cooldown is per backend NAME (per Claude model id), not per caller: with more
  than one subscriber, one spent subscription cools Claude for all. (3) Translated path drops
  thinking settings, cache_control, server tools, context_management, output_config. (4) Sampling
  fix changes answers for all agents on Swift (now gets the tuned profile; thinking capped
  2,048–8,192 tokens) — watch for complaints of truncated reasoning.
- **optional extensions:** per-caller cooldown under callerAuth; map `thinking.budget_tokens` to the
  reasoning budget.

### ◐ P63 — Keys you can make: created switched off, and credentials allowed by pattern with budgets — 2026-10-26

Owner ask (10-26): "we can approve them, but we cannot make them" — being able to make and manage
keys, default disabled when created. And: providers should not manage their keys in the yaml config;
keys are permitted on the KEY, with allow patterns, patterns can carry budgets, most specific wins.
Design:
- `KeyPolicy.credentials` on the key (`config.KeyCredential`): a glob over a credential scope
  (`cred:<provider>/<name>`, `*` anywhere), with its own `limits`. Most specific wins — longest
  pattern, then most literal bytes before the first wildcard, then the lexically smaller one — and
  only the winning pattern's budget is gated and charged, under the ledger scope
  `keycred:<key>><pattern>` (the key that DECLARES the pattern owns the budget). No patterns = every
  credential, which is what every key had before.
- `KeyPolicy.disabled` on the key; a runtime key is created with it SET. A configured key can be
  switched off too (the config editor writes it), and switching a key off stops the children it
  minted, since a child runs as its parent.
- A credential's legacy `allow:` list stays ENFORCED as an extra restriction (a key must pass both)
  so no existing config silently widens; nothing writes it any more.
Done: `POST /api/v1/requests/keys/create` (`proxy.CreateKey`, admin) → the key once, created off;
`managedKeyAction` disable/enable now reach configured keys, and `delete` refuses one (its entry is a
line in the config). `IssuedKey` is unchanged and stays LIVE — an approved request is a decision the
owner has already made. Approvals page: "New key" dialog, a switch that reflects off-or-expired for
every row, and an accounts-by-pattern editor with per-pattern limits (the old credential checklist is
gone). Roster (`/callers`) marks a key off.
- **next:** check the dialog and the pattern editor in a sandbox daemon; then close → done.md.
- **risks:** a pattern naming an account that does not exist is refused when saved through the API but
  accepted by a hand-written config that only matches nothing (Validate checks shape, not existence);
  a pattern budget is charged on INFERENCE only, like the key allocation (realtime audio is not
  counted); the winning pattern is chosen across the chain rather than per key, so a child's wider
  pattern loses to its parent's narrower one — no budget is double-counted, but the child cannot see
  which of its own patterns lost.
- **blocking decisions:** none.
- **optional extensions:** migrate a credential `allow:` list into per-key patterns in one pass and
  refuse the old field (needs a decision: a migration has to invent a pattern from an allowlist); a
  pattern editor that lists this box's accounts as suggestions.

### ◐ P62 — Access requests: agents ask, the owner approves keys, budgets and expiry on one page — 2026-10-25

Owner ask (10-25): access and budget requests from agents (mcpshell wanted Fireworks DeepSeek) must
be visible to corrallm admins and approved there, with a time limit, recurring or one-off budgets,
and when the key is disabled. Decisions (owner): anyone may FILE, but only on a direct LAN/loopback
connection, rate-limited; the requester polls once with a claim secret and receives the key once
(no secret through chat); minting children is a PERMISSION, granted to keys that already have
children (aw4), revoked from the rest; a parent changes its children's budgets and expiry; an
issued key has its OWN permissions (group, credentials, mint, budgets, expiry); a value add
("$10, expires in 2 days") is an OVERFLOW pool spent only when the key's own limits refuse.
Design:
- `child_key` holds every minted key (parent '' = issued by an admin): + expires_at, can_mint,
  grp, credentials (JSON list of credential scope keys, `cred:<provider>/<name>`).
- `key_grant`: value adds (key, usd, model, expires_at, spent). `per: total` = one-off budget
  (ledger window that never resets).
- `access_request`: id, claim hash, status pending|approved|denied, requester key (if it sent
  one: a change to its own key), source IP, label, purpose, asked (JSON), granted (JSON), key.
- `POST /v1/access-requests` (no key needed; ≤3 pending per IP, ≤50 total) → {id, claim};
  `GET /v1/access-requests/{id}` with the claim → status, and the key ONCE.
- Who may file (owner 10-25): config `accessRequests.rules`, any rule admits, each rule ANDs what it
  sets — `cidrs` (direct connection only: haproxy always adds a forwarding header and its own
  address is on the LAN), `token` (shared, `X-Corrallm-Request-Token`, `${NAME}` ok), `users`
  (dashboard SSO, same-origin only — CSRF). Absent = direct from loopback/private; `rules: []` = nobody.
  Each request records the rule (`via`) and the user (`filed_by`).
- Admin: `/requests` page — pending first; approve with edits, deny; every issued key and child
  with spend, budget, value adds, expiry; disable now. ntfy on each new request.
Assumed (not asked): expiry and value adds apply to minted keys and grants also to config keys;
config keys get no expiry (edit the config); an expired key is kept (shown) and answers 401.
- **next:** stooges round 6 (cheap, all named): one ON toggle per row (disabled + reason for config keys);
  approve dialogs one ~640 px column; "At most" in the Deny dialog's footer strip; one text-button colour;
  Review stronger than Deny; drop "Options"/"3 waiting" chip; "On" (model) → "Model"; one requester format;
  per-request URL /approvals/<id> for the ntfy link. Rounds (Lenny / George / Ives): R1 no/−1/−1, R2 yes/+1/−1,
  R3 yes/+2/−1, R4 yes/+1/−1, R5 yes/+2/−1 — live 36511a6 (10-25). Walk: ux/walks/approve-an-agents-request
  on a throwaway --insecure sandbox (bin/ux refuses clicks on the live daemon). Fixed on the way: approving a
  request for an existing key stripped its settings (5c01806); Decided showed a recomputed expiry.
- **risks:** a request filed during a blue-green handoff is forwarded with a forwarding header →
  refused by a cidrs rule (retry works); a `token` rule's `${NAME}` from the credential store is read
  at serve start only; a value add does not lift a MODEL's or provider's own cap (deepseek $3/day is
  model-wide) — the page must say so; claim secret is the only proof of who filed.
- **blocking decisions:** none.
- **optional extensions:** requests by email/Slack; per-request auto-approve rules.

### ✅ P61 — Child keys: a configured key mints per-project keys with a share of its allocation — 2026-10-24

Owner ask (10-24): aw4 budgets its projects with keys of their own, each taking a share of the aw4
key for a model. Decisions (owner): shares may OVERSUBSCRIBE the parent (its own limit stops the
total); own table `child_key`, not config; ONE level. Assumed (not asked): any configured key may
mint (children cannot exceed the parent's policy or allocation, so no opt-in flag); max 1000 per
parent; key format `ck-` + 48 hex.
Done: `POST/GET /v1/keys`, `GET/PATCH/DELETE /v1/keys/{key}` (proxy/childkeys.go), authenticated by
the caller's own key; listed in /v1/capabilities. A child resolves as its parent
(`Config.ResolveCallerWith`, `Caller.PolicyKey`: group, escalation, thinking, sampling, credential
allowlists, reservations) but is recorded and charged as itself; every request charges child +
parent scopes. `Limit.Model` (key allocations only, config keys too): a share of one model, ledger
scope `key:<k>@<model>`; a spent share drops that model's candidates, so a lane spills. A deleted
`ck-` key or one whose parent left the config → 401 (corrallm serves strangers by default, so
revocation would otherwise do nothing). Key roster shows `parent`/`label`.
- **next:** none. Deployed 10-24 (6abf259); live check on box1: mint (req 1/calendar-day on an
  embed model) → 200 then 429, list shows used=1, DELETE → 200, deleted key → 401. aw4-7a told the API.
- **risks:** ledger counters of deleted children stay in the DB (unread); a model share matches
  the BACKEND that served (lane name ≠ model name); rolling `day` windows leak continuously, so
  a `req: 1` share admits a 2nd request moments later — use `calendar-day` for hard counts; no UI
  for minting (API only); realtime sessions are not charged to any key scope (pre-existing).
- **blocking decisions:** none.
- **optional extensions:** dashboard tree (parent → children) on Budgets; per-child opt-in flag if
  a configured key should NOT mint.

### ✅ P60 — Every text reply carries `usage.cost` + `usage.cost_source` — 2026-10-23

Owner ask (10-23): send cost for measured local models, like the providers' cost we parse. Decided:
the OpenRouter field (`usage.cost`, USD) in the body, not a header — cost is known only after the
usage arrives, and headers are gone by then. `cost_source`: `provider` (upstream's own cost, kept
as sent), `price-table` (paid type), `energy-estimate` (local watts-per-token), `free-tier`,
`unpriced`. Local figure is the ESTIMATE (owner OK); measured per-request energy is a later slice.
Done: `internal/proxy/costinject.go` — `costWriter` outside statusCapture (the row keeps the
backend's body, so corrallm's figure is never read back as provider cost); SSE rewritten a line at
a time, JSON holds its last 64 KiB; 2xx JSON/SSE without Content-Encoding only; Content-Length
dropped when active. `replyCost` and the row share `classCost`; tests hold body cost == row cost
(non-stream, stream, >window body, provider cost kept, error untouched).
- **next:** none. Deployed 10-24 (278ef9f, handoff). Live, key llm-bench: Swift chat, Swift stream,
  nomic embeddings — body cost == row cost_usd exactly (1.547e-06, 1.484e-06, 8.4e-10). Fireworks
  path not called live (tests only).
- **risks:** a non-streamed reply whose usage is > 64 KiB from the end (big rerank `results`)
  gets no cost; a strict client rejecting unknown usage fields; local figure is the old
  coefficient estimate (ed07348: overstates generation).
- **blocking decisions:** none.
- **11-25 addendum:** `usage.cost_currency: "USD"` added beside `cost_source` (upstream's own value
  kept), and documented as `usage_cost` in /v1/capabilities. Why: agentkit v0.41.1 tags cost as
  USD only on an x-litellm cost header or an openrouter.ai base URL, so dun (JetBrains Air) showed
  no price. Owner picked the body field over a header; the header would miss streamed replies.
  Deployed 11-25 (8af3648, handoff); live chat + stream both carry it. agentkit v0.41.2 reads it.
- **optional extensions:** measured per-request energy (request span × card draw, split by
  concurrency) → `cost_source: energy-measured`; a trailer for clients that never parse bodies.

### ◐ P59 — Models grouped by provider; Setup → Settings; Load watched to the end — 2026-10-22

- ✅ One Models page: a panel per provider (local by box; extension → providers → models),
  Add provider / model / extension. Settings = Access, Budgets, Warnings, History. `/setup`,
  `/providers`, `/history`, `/quota` redirect. API: `provider`, `extension` on overview models.
- ✅ Load dialog on the model page: holds the blocking load request, tails the log, ends on the
  server's answer. Start command shown, not folded. Post-action refresh hit an unused key (fixed).
- ✅ Spawn refuses a port something already answers on (primary + agents); a crashed backend's
  log is kept per process key; the failure names the exit status.
- Verified in a sandbox (`--home` scratch, fake backends): crash, taken port, healthy load,
  redirects. Not deployed.
- ✅ `corrallm service <verb> --agent | --all` on start/stop/restart/reload/status/logs. `--all` =
  every unit install wrote (by header), server first. `restart` no longer validates an agent's
  `agent.yml` as a server config (it refused every agent restart).
- ✅ Request log Pause (pins the query's upper bound to the newest row on screen).
- ✅ Embeddings/rerank: prefill tok/s = uncached prompt tokens / time to first byte (speed
  source `proxy`; llama.cpp sends no timings for them); usage read from a 4 KiB body tail when the
  reply is over the 1 MiB capture (llama.cpp puts `usage` after `data`); a per-request context row
  (`req:<id>`, one single-turn session) so context avg/p90/p99 covers them. Migrations backfill the
  4266 box1 embed rows (≈38k tok/s mean; checked read-only, 0.03 s + 0.36 s per open). Per-INPUT
  size in a batch is not known — llama.cpp reports only the batch total.
- **next:** none. Deployed to box1 2026-10-23 (39c85d3, `bin/deploy --yes`, handoff); Mac rebuilt by owner.
- **risks:** Mac `/models` hang: owner reports the Mac good again 10-23 (cause not found —
  most likely an old build left running; no goroutine dump taken). If it returns: SIGQUIT dump
  (`launchctl kill QUIT gui/$(id -u)/com.iodesystems.corrallm`). Port
  check dials 127.0.0.1 only: a backend bound to another interface is not seen. Loaded panel and
  per-capability sections were dropped from Models (state is a chip per row).
- **blocking decisions:** none.
- **optional extensions:** async load (return at once, poll state) so a closed dialog holds no
  connection; collapse per provider group.

### ◐ P58 — `make install` → `~/.local/bin`; launchd support for `corrallm service` — 2026-10-22

Owner: "make install should install bins into ~/.local/bin, we should have launchd support. Go".
Done (f11cbbf, 64c095c): `make install` builds corrallm + llm-bench + llm-bench-mcp into
`$(PREFIX)/bin` (default `~/.local/bin`; `make bindir` prints it). `bin/deploy` installs there and
exits 1 if the unit runs another path (`-ef` allows a symlink). On darwin, `corrallm service
install/uninstall/start/stop/restart/status/logs` drive launchctl: `~/Library/LaunchAgents/
com.iodesystems.<name>.plist` in `gui/<uid>`, logs `~/Library/Logs/corrallm/<name>.log`, KeepAlive
on failure, ExitTimeOut 90 s (agent 30 s + AbandonProcessGroup = KillMode=process), install copies
the shell's PATH (fixes the Mac's missing-cmake class). No handoff under launchd: `serve` refuses
when `XPC_SERVICE_NAME` is a label, `service upgrade` exits 1 → deploy restarts. `--enable` =
`launchctl enable` (load at login, not now); `--start` = bootout + bootstrap.
Then (c69fa12, 183b4f2): a Mac bootstrap failed "5: Input/output error" and launchctl's "re-run as root"
hint sent the owner to sudo (gui/0) — now: wait for bootout to finish, drop that hint, diagnose (plist
lint, disabled list, ssh session, Login Items background toggle), refuse root; owner confirmed it then
ran. `service login-admin` (ADDR from the unit → /health tokenPath → opens `http://127.0.0.1:<port>/
#token=…`; dashboard stores it and strips the fragment; verified in a sandbox with a dummy token) and
`service reload` (systemctl reload / launchctl kill HUP). Owner: help must not be OS-specific — CLI
help, messages and the Access page now name `corrallm service …` verbs, not systemctl.
Live on box1 08:25: unit repointed to `~/.local/bin/corrallm` (only diff), `~/go/bin/corrallm` is now
a symlink to it (old binary + old unit in session a3c14c87 scratchpad), handoff 3979990 → 3783674,
Swift + embed adopted by the agent, pids unchanged.

- **next:** owner runs `corrallm service login-admin` on the Mac (built after 183b4f2). Replacing the Mac's
  `corrallm-mac-agent.timer` ssh loop with a LaunchAgent still needs the Local Network GUI approval.
- **risks:** login-admin puts the token in `open`/`xdg-open`'s argv for a moment (visible to other
  local users in `ps`); launchd log file is never rotated; `bin/deploy` stays systemd-only; `--enable` without
  `--start` on darwin does not start the job now (systemd's doesn't either); the `~/go/bin` symlink
  must stay until the next full restart (a handoff execs the path the running process started from).
- **assumed:** "bins" = the three Go commands; launchd label prefix `com.iodesystems.`.

### ✅ P57 — Swift `--cache-ram` 40 GiB: 0 OOM kills in 27.5 h; no disk tier — 2026-10-23
Tree in `done.md`. ❓ Owner decisions it left: the dead-port 502 hold-for-respawn fix; the 6-hourly
llama.cpp rebuild-on-master (each one wipes Swift's prompt cache, 1.6 Mtok re-prefill/day).

### ◐ P56 — Dashboard as main page; Traffic = requests; key × model split; key allocations — 2026-10-21

Owner asks (10-21): Traffic is convoluted. Metrics wanted summed and splittable by API key, model,
or both: cache rate, prefill fused/raw TPS, tg/s, turns, request ctx, final (session-tail) ctx.
Same split for cost: estimated API cost (costBaseline/costEquivalent), paid cost, electricity.
Utilization per device for hosted models: request-span busy % AND real GPU compute %. Budgets
and spend rates per key and per model/provider.

Decisions (owner, 10-21):
- Main page (`/`) = dashboard. Keep the Now header (state sentence, faults) on top, then
  Metrics · Cost · Utilization · Budgets. Fleet panel (residents per box) moves to `/machines`. `/traffic` = requests only: active, recent log, turned
  away, queueing detail.
- Partition = filters (key, model) AND a group-by (total / key / model / key×model). Every
  metric and cost is a sum or a distribution over the selected rows.
- Utilization shows both busy % (from activity spans, exists) and GPU compute % (new sampler).
- Key allocation: per key, unlimited (default) or a static $ amount refilled each period. Hard/soft
  like model budgets (hard → 429). Local traffic counts electricity $; paid routes count the bill.
  Existing provider/credential/model/box budgets stay and are shown beside it.

Slices:
- ✅ **A. key × model rollup** — `usageRollup(keys, models, groupBy)`; `groupBy` is `model`
  (default), `key`, `key,model` or `none`. Store: `store.Slice` on `RollupSlice` / `PerfStats` /
  `CtxStats` (ctx joins `activity` for `key`). Handler prices each (key, model) cell, then folds;
  a fold whose cells differ in billing kind leaves `billing`/`type`/`baseline*` empty like the
  total. Measured kWh is split across a model's callers by dwell share. Box1 prod DB, 7 d,
  read-only: key×model rollup 0.28 s, key-filtered ctx join 0.13 s. Time series dropped — owner:
  "hooked" meant summed and splittable, not charted.
- ✅ **B. GPU compute %** — nvidia-smi `utilization.gpu` → `gpu.Stats.UtilPct` (nil = unreported)
  → agent `GPUDevice.utilPct` on heartbeat. `runGPUSampler` (main.go, 10 s) folds each sample into
  `gpu_lod` tiers (1 m, 15 m; n, open, high, low, close, Σu, Σx, Σx², Σxu), pruned at activity
  retention; no raw table. `gpuUtilization` pools carry `computePct`, `computeN`, per-bucket
  `compute` {n, open, high, low, close, mean, slopePerMin}, merged from the coarsest tier dividing
  the bucket. Synthetic 2 pools × 30 d: raw scan 682 ms → tiers 21 ms at 15 m buckets. Live after
  the next deploy only.
- ✅ **C. key allocations** — `keys.<k>.limits` (mapping form, reserved word like `thinking`;
  `config.Limit`, usd or req, rolling or `calendar-*`), stored in `config_key.limits_json`,
  seeded as ledger scope `key:<k>`. Hard → 429 `allocation_exhausted` + Retry-After before
  routing; soft → reported only. Charged once per served request: `req` 1, `usd` = metered cost
  (electricity local, bill paid). A bare-string key edit keeps the allocation. Edited through the
  config entry editor (mapping form); no dedicated form.
- ✅ **D. spend rates** — ledger keeps a 60 × 1-minute charge ring per scope and dimension
  (memory only); `quotaLedger` windows carry `hard`, `ratePerHour`, `rateSpanSec`,
  `exhaustsInSec`, `projectedAtReset`. Covers key, model, credential, provider and box scopes.
  A key or model with no budget gets its $/h from `usageRollup` cost ÷ window (UI, slice E).
- ✅ **E. UI** — `/` = Dashboard (`ui/src/Dashboard.tsx`): state line + faults, then one control row
  (window, API keys, models, Total / By key / By model / Key × model; all in the URL) over Metrics,
  Cost, Utilization (serving % + compute % per device) and Budgets (ledger windows with rate,
  runs-out-in, projected at reset). Row click filters to it. `/traffic` = warnings, active
  requests, log, turned away, queueing detail. Fleet + GPU 24 h panel → `/machines`. Retired:
  Throughput strip, `PaidComparison.tsx`, `TrafficHeadline`, `CallerSpend`, `SpeedCacheHeadline`;
  `/usage` → `/`. Checked in a sandbox (scratch `--home`, fake upstream, `vite dev` on :5179):
  allocation 429 after 4 × $0.016 on a $0.05/day hard cap; splits, row filter, /traffic,
  /machines render. Not deployed.
- **next:** deployed 10-21 (7c17a87, handoff, Swift stayed ready); verified on prod: key×model
  rollup, gpu compute sampling. Owner adds a key allocation if wanted (`keys.<k>.limits` via the
  config entry editor). Then close P56 → done.md.
- **risks:** a key's allocation is charged the per-token electricity ESTIMATE, while the dashboard
  may show measured kWh (power config) — the two can differ; key scope charged only on
  `handleInference` (the sole quota charge site) — realtime/websocket audio is not counted;
  compute chart draws a bucket with no samples as 0% (before the first sample after deploy) —
  MetricChart has no gaps; ledger rate is in-memory, so for an hour after a restart it is over
  the time since start (shown as "measuring" under a minute); `usageRollup` over 30 d is ~1.8 s on
  prod (perf/ctx scans), so a 7 d/30 d dashboard is slow to load; clicking an unkeyed row sets
  keys=[''], which the server reads as no key filter; `ModelStats` component is now unmounted
  (its hooks are still used); `activity_conversation` only goes back as far as payload retention, so turns/ctx are short for
  old windows; GPU % sampled at heartbeat rate is coarse.
- **blocking decisions:** none open.
- **assumptions:** "fused TPS" = prefill fused (incl. cached prefix), the only fused metric; tg/s
  shown as avg + p90; allocation periods day/week/month, calendar-aligned like provider budgets.
- **optional extensions:** allocation as a slice of a provider budget; per-key alerts via ntfy;
  a 1 h / 1 d tier if retention past 30 d is wanted; the same tiering for other slow series.

### ◐ P55 — OIDC sign-in, roles and the Access tab — 2026-10-19

Owner: one OIDC provider (org uses Zitadel, https://id.iodesystems.com), editable from the
dashboard; users with roles admin | viewer; admin token stays admin and can be disabled once SSO
works; `/v1` untouched. Built: `/auth/login|callback|logout|whoami` (state + nonce + PKCE S256,
go-oidc, HMAC session 12 h, `session.key`); client secret optional (PKCE-only client sends
client_id + verifier in the body). Config `auth.users [{email, role}]`, `auth.oidc.disabled`,
`auth.adminToken: enabled|disabled` (disabled needs SSO on + an admin user); legacy
`auth.oidc.allowedEmails` read as admins, folded into `auth.users` on the next Access save.
Role resolved per request from live config. Viewer gate in `auth.Middleware` (`internal/auth/role.go`):
GET/HEAD, or a GraphQL document whose operations are all queries (executor's own parser); else 403
`read-only access`. Per-user session cutoff + last sign-in in store table `auth_users_state`.
API (admin only): listAccess, upsertUser, removeUser, revokeUserSessions, setIdentityProvider,
testIdentityProvider, setAdminToken (disable only from an SSO admin session). Recovery CLI:
`corrallm auth admin-token enable|disable|status`. UI: Setup → Access tab; Read-only chip; viewer
buttons disabled on Setup, models, model page, active requests. Config revisions name the SSO user.
Not yet run against Zitadel; live config unchanged.

- **next:** sign in at https://llm.iodesystems.com (deployed 10-21, 7c17a87). Done 10-21: Zitadel app (auth
  method None = PKCE, callback https://llm.iodesystems.com/auth/callback), admin user, provider
  saved. Fixed 10-21 (a9c84a8, not deployed): callback = override or the browser's address (was
  --public-base, a LAN http URL); issuer trailing slash tolerated; Test probes the authorize
  endpoint with the client ID + callback. Then disable the admin token.
- **verified 10-21:** haproxy sends X-Forwarded-Proto; Test via the public URL derives
  https://llm.iodesystems.com/auth/callback and Zitadel accepts it.
- **risks:** viewers can read everything a GET serves, including `keys` (caller API keys, usable on
  `/v1`) and `configExport`; untested against a real provider; every SSO request does one SQLite
  lookup for the cutoff; a literal (non-`${REF}`) client secret is dropped by a form save (UI warns).
- **blocking decisions:** should viewers see caller API keys / the config export? (currently yes).
- **optional extensions:** hide secrets-adjacent reads from viewers; groups / domain allowlist;
  several providers (declined for now).

### ◐ P54 — Anthropic Messages shim: prompt caching behind the OpenAI surface — 2026-10-19

Owner: agentic callers on the `claude` extension re-pay full input every turn, because Anthropic's
OpenAI-compatible layer has no prompt caching. Built (`internal/proxy/anthropic.go`): proxy object
key `api: anthropic` (+ optional `cacheTTL: 5m|1h`, validated at load) makes `/v1/chat/completions`
go to `/v1/messages` with the body translated, ≤4 `cache_control` breakpoints (last tool, last
system block, last block of the final two user turns; caller markers honoured and counted), and the
reply (JSON + SSE) translated back with `cached_tokens = cache_read_input_tokens`. Tests: table
tests + an httptest fake Anthropic through the full proxy path (activity row carries cached tokens
and the cached-rate cost). Not yet against the real API; live config unchanged.

- **next:** owner adds `api: anthropic` to the `claude` extension's proxy and checks
  `cached_tokens` > 0 on the second turn of an aw-style conversation.
- **risks:** cache writes priced at 1× input (Anthropic bills 1.25×/2×) — slight undercount, by
  design. `temperature`/`top_p` and forced `tool_choice` are passed through; current Opus/Sonnet 5.5
  reject them with a 400, which reaches the caller as-is. Whitespace-only `stop` entries are dropped
  (assumed Anthropic rejects them). Usage chunk is always streamed, even without
  `stream_options.include_usage`. Live config uses OAuth (`authTokenCommand`) — the shim strips the
  caller's `Authorization` so the token is injected; not verified against the subscription endpoint.
- **blocking decisions:** none.
- **optional extensions:** map `reasoning_effort` → `output_config.effort`; `file` (PDF) parts →
  `document` blocks; a cache-write cost class.

### ✅ P53 — model page summary: quant, KV cache, context, speed and context p90/p99 — 2026-10-07

Owner: the model page must report quant, KV cache quants, ctx length, avg tp/tg, total requests, ctx
per request avg/p90/p99. Built (`547bd0b`, `ee2682d`, deployed): `config.ParseLaunch` reads each
placement's cmd (comments, continuations, exports, `-m` / `--hf-file` / `-hf repo:TAG`, `-ctk/-ctv`,
`-c`) → placement fields `quant, cacheTypeK, cacheTypeV, ctxSize, modelFile, llamaServer`. p99 added to
speed `Dist` and context stats. `ModelSummary` strip above the tabs, window picker (default 24 h).
Live check: Swift Q6_K_S, K q8_0 / V q5_1, 188,000 configured / 188,160 loaded; 24 h: 3,478 requests,
tp 1,040 tok/s, tg 96.1 tok/s, ctx 31,951 / 51,310 / 63,594 tokens. Loaded context was 0 on new
llama.cpp (no `n_ctx =` line) — fixed via `n_ctx_slot × n_slots`.

- **thinking tokens (`0cfc8e3`):** llama-server reports only `completion_tokens`; the proxy counts streamed
  `reasoning_content` events (1 per token; think tags not streamed, so they fall in "answer"), non-stream
  by character share. `activity.reasoning_tokens`, -1 = unmeasured. First live turns: 2,049/2,175,
  655/812, 929/1,184 completion tokens were thinking (~80%, matching P42). The context figure already
  included this turn's thinking; earlier turns' thinking is NOT resent by aw4 (0/200 bodies).
- **risks:** UI not looked at in a browser (data verified through the API only). Quant comes from the
  FILE NAME — a renamed file reports wrong; reading the GGUF header would be exact but needs the host.
  Context-per-request covers turns that named a conversation (all of aw4's do: 3,478 of 3,478).
- `go vet` fails on two pre-existing copylocks (`config/write.go:52`, `api/enroll.go:289`, from
  `2b54d67`) — DoD item 1 is red regardless of this work; not fixed here.

### ✅ P52 — library record + benchmark before a new build is kept — 2026-10-06 → [`done.md`](done.md)

### ✅ P51 — production 2-8x slower after the OS upgrade: builds linked CUDA 12.4 — 2026-10-06 → [`done.md`](done.md)

### ◐ P50 — hourly room (and outdoor) temperatures from Home Assistant — 2026-10-02

Owner has Home Assistant at `https://ha.iodesystems.com` (reachable from box1: `/api/` → 401 without a
token, 88 ms) with an outdoor sensor and per-room sensors. The room temperature was the last manual,
whole-window number; now each hour can take its own room reading and so its own mode.

Built (`985248b`, deployed): `thermal.homeAssistant` {url, token: `${KEY}` reference — validated, never
the token itself, roomEntity, outdoorEntity?}. `weather.FetchHAHourly` (history API, TIME-WEIGHTED hourly
mean, unavailable states contribute nothing, °C converted). `runWeather` caches `ha:<entity>` beside the
Open-Meteo location (31 d first, then 2 d / 30 min). `hourlyThermal`: per hour room (sensor, else roomF)
→ mode; outdoor (house sensor, else Open-Meteo, else outdoorF) → fan factor; net figure, hours split
cooling/heating/neutral, room range. Setup → Room has the Home Assistant fields.

**Caught before deploy:** `runWeather` dereferenced `th.HomeAssistant` with no thermal config (nil) —
any box without thermal settings would have crashed at startup. `TestRawSpinup` (real binary) caught it;
the deploy gate on `go test` exit status held.

- **live (2026-10-03):** owner ran `bin/thermal-ha-setup` (`3713e0f`; token never passed through the
  assistant). HA has six per-room "4000W" thermostats — the radiant panels' controllers, confirming
  electric resistance ($4.10/therm holds) — and BigBlue outdoor sensors. **Model corrected by the owner:**
  the office fan pushes heat INTO THE HOUSE (window closed, no AC) → cooling costs $0 (set), outdoor is
  display only (`sensor.bigblue_temperature`, air temp — not the apparent-temperature one first picked);
  heating is decided by the WHOLE HOUSE, not the office. Room is still the office thermostat (`_2`).
- **next:** owner creates an HA "Combine the state of several sensors" helper (arithmetic mean of the six
  thermostats); then point `roomEntity` at it (API or Setup → Room).
- **risks:** BigBlue sensors have only 17 h of history in 31 d (recorder coverage?) — outdoor display is
  sparse; irrelevant to cost now. UI words hours above 72°F as "cooling" even with no cooling equipment.
- **risks:** the office sensor is right only while the box's heat stays in the office; with whole-home
  circulation (owner wishes for an attic→basement circulator) a whole-home aggregate entity would be the
  right room reading — a different entity, no code change.
- **blocking decisions:** none.

### ✅ P49 — hourly outdoor weather (Open-Meteo); cooling priced hour by hour — 2026-10-02 → [`done.md`](done.md)

### ✅ P48 — the room the box heats: cooling cost / heating saved from room + outdoor °F — 2026-10-02 → [`done.md`](done.md)

### ✅ P47 — Traffic: speed & cache distributions, per-model paid comparison, heat in BTU — 2026-10-02 → [`done.md`](done.md)

### ✅ P46 — housekeeping: one model per role; `free` removed — 2026-10-02 → [`done.md`](done.md)

### ✅ P45 — per-model costEquivalent; production priced as Sonnet 5.5; llama.cpp left unpinned — 2026-10-02 → [`done.md`](done.md)

### ✅ P44 — probabilistic MTP drafting (+12% decode on live aw4 traffic) — 2026-10-02 → [`done.md`](done.md)

### ✅ P43 — P42's three follow-ups: unit ExecReload live, medium benched, n-gram A/B'd on aw4 — 2026-10-01 → [`done.md`](done.md)

### ✅ P42 — Swift 1.5 Q6_K_S at medium effort is production; bench of thinking/speculation levers — 2026-10-01 → [`done.md`](done.md)

### ✅ P41 — a paused model answers 429 retry-after; Pause button restored — 2026-10-01 → [`done.md`](done.md)

### ✅ P40 — Swift 1.5 uncensored arm; EXL3 dropped (needs GCC 15) — 2026-10-01 → [`done.md`](done.md)

### ✅ P39 — context size per turn and per conversation end — 2026-09-30 → [`done.md`](done.md) § P39

### ◐ P38 — a machine that comes and goes is away, not broken — 2026-09-29

The owner, on Now's "carlsmacbookpro is not reporting in … it has never reported in": *"we
should be able to mark this guy as ephemeral."* Two findings: the Mac really was off the network
(`corrallm-mac-agent`: `ssh … No route to host`), and "never" was false — agent last-seen lives in
memory, so after a restart it means "not since corrallm started".

Built: `Server.Ephemeral` (rides configdb's server remainder column — round-trip tested);
`agentStatus` = `away` when ephemeral and not up; `setServerEphemeral` op; a *Mark as coming and
going* toggle on the machine page; Now skips `away`; Fleet shows it muted. "never" → "not since
corrallm started" in the fault line, the machine page, and the status hint.

- **next:** deploy (restart), mark carlsmacbookpro, check Now has no fault for it, commit.
- **risks:** an ephemeral machine that DIED reads the same as one that left (owner chose no
  long-absence fault).
- **blocking decisions:** none.
- **optional extensions:** persist agent last-seen so a restart does not forget it; a fault after a
  long absence (the option the owner declined for now).

### ◐ P37 — every warning can be hidden or tuned; the queue clash gets its wait fix — 2026-09-29

The owner, on a clash with reachable depth 0: *"I don't have the action to increase wait time as
a solution. Also, I'd like a suppress (forever, time (default 1 day)) … We should be allowed to
suppress, or increase tolerance."* The only button was "set the queue limit to 0", disabled below
1 — and a limit of 0 means *inherit*, so it would have written the clash back. The text also
called the wait fix "box-wide"; it is not, `Model.Scheduler.MaxWait` is a per-model override.

Built, deployed 2026-09-29 (`bin/deploy -y`):
- `warning_pref` table (kind, subject → suppress_until, threshold). Operational state, not config.
  Subject = served model for `queue-clash`, `''` for the box-wide kinds.
- API: `warningPrefs` (GET), `suppressWarning` (minutes | forever | lift; default 1 day),
  `setWarningThreshold`, `setModelMaxWait` (`/models/{name}/max-wait`).
- Utilization rows carry `allowedWaitMs` + `waitForDepthMs` (depth × meanService / capacity,
  rounded up to a second). Slow-stretch multiple (was const 3) reads the operator's threshold.
- UI: every Warnings row has *Hide for 1 day ▾* (1 h / 1 day / 1 week / until shown); count kinds
  (turned-away, unanswered, open-callers) take "warn only above N"; slow-stretch takes the
  multiple; the clash row gets *Raise the longest wait to Xs* per model. Hidden warnings list at
  the bottom with *Show again*.

- UI: the footer ("Changed here, still in the tables below") also lists every threshold with
  *Back to the default*. Found in the browser check: a threshold hides its own line, and the
  line's controls leave with it, so without the footer it could only be undone via the API.

Verified live, 24 h window: the clash row for local-Swift-Qwen3.8-27B reads limit 1, wait 15.0 s,
fits 0, and offers only *Raise the longest wait to 20.0 s* (the 60-min window has no clash:
mean 14.6 s fits). Hide 1 hour → count 5→4, footer entry, *Show again* restores it. Turned-away
threshold 5000 → line gone, footer entry, *Back to the default* restores it. Store empty after.

- 2026-09-30, owner: *"we don't need to see this if there are no issues"*. The panel renders
  nothing when no warning shows (and nothing while loading). Its footer lists a setting only while
  it holds back a warning that would show at the defaults (slow-stretch needs `countAtDefault`
  from the server for that). Every setting is listed on **Setup → Warnings**. "Back to the default"
  now names the value: *Reset to 3× (default)* / *Reset: warn on the first one (default)*.

- **next:** the owner presses *Raise the longest wait* (a live config change, not pressed in
  the check); confirm the clash clears on the next utilization read. Then → done.md.
- **risks:** thresholds hide only the panel line — the tables below still show everything
  (intended). The slow-stretch multiple also changes the Turned-away panel's own slow-stretch
  line, since both read the same server field. `waitForDepthMs` uses the window's mean service
  time; a shifting mean can re-open the clash after the fix.
- **blocking decisions:** none.
- **assumptions:** thresholds are box-wide per kind (owner chose this); suppression is per kind +
  model only for queue-clash, the others are sums over the box.
- **optional extensions:** per-model thresholds; a note field on a suppression (why it was hidden).

### ◐ P36 — true costs: electricity, a comparison, and the cache read — 2026-09-25

The owner: *"On the main page we have cost — we should report that it's cost in electricity.
Additionally, if like a comparison cost, and I'd like to know cache reads."* And the
vocabulary, given in the same breath: *"Tokens are always measured in cached, processed, and
generated."*

✅ **Built and verified against the live activity log.** Three things, on the dashboard's
existing rollup — no new store column, no migration, no metering change.

**1. Local cost is named as electricity, with its rate.** `internal/api/costkind.go` resolves
each rollup row's served model to its `commandCosts` type and splits `costUsd` into
`energyUsd` / `paidUsd` / `unattributedUsd`. The Now strip and Traffic's tiles now read
**Electricity** (`$0.5030`, sub-label `3.593 kWh at $0.14/kWh`) beside **Paid APIs**, and
`ModelStats` puts the kind under every per-model figure. A counted `$0` on Paid APIs is kept
rather than hidden: it says no request went to a provider, which a missing tile does not.

**2. A "would have cost on a paid API" panel** (`ui/src/PaidComparison.tsx`), on Now and on
Traffic from one component. Priced from the `commandCosts` table already in config, never a
hardcoded rate list. **The baseline is `config.CostBaseline` (`costBaseline:`), defaulting to
the cheapest configured paid type by generated-token rate** — a floor, not a flattering pick —
and its name is on the panel header. It round-trips through config export/restore, verified.

**3. Cached · processed · generated, everywhere tokens are reported.** `processed =
promptTokens − cachedTokens`, the subtraction the Overview's re-read figure already used. Now,
Traffic, `ModelStats`, `ActivityLog` and the model page's Usage tab. The cache hit rate rides
the cached cell rather than taking a fourteenth column.

**THE SPLIT FOUND A REAL CONFIG GAP, and the number is visible rather than folded away.**
Every remote model except the three anthropic ones carries `type: chat`, which is an
ENERGY-priced type — so `openrouter-*` traffic is billed at this box's watt-hour coefficients
for tokens processed on somebody else's hardware. Verified arithmetic: 13,352 processed ×
0.00005 Wh + 2,155 generated × 0.0013 Wh = 3.469 Wh × $0.14/kWh = **$0.000486, to the cent**.
That is neither electricity nor a bill, so it reports as `unattributed` with a sub-label
naming the fix (declare a paid type). It is $0.00049 of a $0.50 day — small, and the point is
that it is not silently inside the electricity figure.

✅ **CLOSED by P36b below** — and the fix it named ("declare a paid type") was the wrong
one. These models are free, so a paid type would misprice them in the other direction; the
class they needed did not exist yet.

### ✅ P36b — the fourth kind: free, and priced against what it would have cost — 2026-09-26

`unattributed` was carrying two unrelated things: a genuine config gap, and traffic a
provider gives away. **`BillFree`** separates them. The declaration is the model's own
`freeTier:` block, tested only for a remote whose type names no per-token rate, in ONE
predicate — `cost.NoCharge` — read by both the dashboard and the proxy's meter, so a stored
row and the screen reporting it cannot disagree. Rejected: a flag on the cost type (`chat` is
shared by local models and pooled remotes, so it cannot separate them without a migration,
and on a local type it would call this box's own power free); all-zero factors (`typeCost.paid()`
reads them as unpriced and bills LOCAL ENERGY, so the row comes back mispriced and
unattributed all over again); a provider-level flag (a provider serves free and paid models
at once — and `providers.openrouter.directory.filter.free` enrols nothing, it is a browse
default an operator can clear, so billing read off it would be a guess).

**The comparison now PRICES free rows** (`ExcludeOffBox` no longer catches them). It is the
traffic the question is most worth asking about — real work, billed to nobody — and unlike an
unattributed row there is no junk figure to compare against: $0 is the price, not an estimate.
Counted in its own panel figure, because a return earned by this box and one earned by a
provider's generosity are different claims about the machine.

**Money cannot vanish.** The meter lets a PROVIDER-REPORTED cost outrank the rate table, so a
pooled model that quietly goes paid under its own free-tier declaration records real spend.
The energy table is the ceiling of what the phantom can be: at or under it the dollars are
dropped (kept visible in `mispricedUsd`); above it they are real money and the row reverts to
`unattributed`, keeping its figure and its call to action. Unit-tested both ways.

**Verified on the live activity log**, 24 h to 2026-09-26 01:05 — isolated daemon on `:6515`,
own `--home`/`--db`/`--web-root`, config from the read-only `config/export`, activity rows
copied out of production read-only. Production `:8111` was never restarted, reconfigured or
written to, and `ui/dist` was never built into (scratch `--outDir`).

| | before | after |
|---|---|---|
| `openrouter-cohere-north-mini-code` (7 req) | `unattributed` $0.000486, **excluded** from the comparison | `free` **$0**, `mispricedUsd` $0.000486, **priced at $0.0241** |
| `openrouter-nvidia-nemotron-3-super-120b-a12b` (1 req) | `unattributed` $0 | `free` $0, excluded `no-tokens` (it recorded none) |
| Unattributed total | $0.000486 | **$0** — only `local-Qwen3.8-27B` remains, the model the Swift cutover retired |
| `claude-haiku-*` | `paid` | `paid`, unchanged |

**NO CONFIG CHANGE WAS NEEDED** for the live box, and the reason corrects the brief's premise:
these nine models are not selections off the `directory` filter (`model_selection` is empty) —
they are the **virtual pool**, `extensions.free.virtual`, whose `template.freeTier` is copied
onto every contributed model by `VirtualModelFor`. The isolated daemon logged `virtual pool
refreshed virtual=free models=9 members=2 of=2` and classified them free on the next request.

**Also fixed, and it is behaviour-changing:** `modelForSelection` read `pv.Discover.Template`
— the RETIRED key — so a `template:` written under `directory:` was silently ignored, and the
one field that shapes a selected model's cost class only worked if you spelled the key the
deprecation warning tells you to stop using. It now reads `pv.Directory`. Nothing on this box
is affected (no selections exist), but any config that DID carry a directory template starts
having it applied.

**next** — nothing required.

**risks / what is untested** — (1) **The model page cannot open a pooled model at all**:
`/m/openrouter-cohere-north-mini-code` renders "Unknown model", so its new `free` wording is
the one surface not seen rendering. Pre-existing and unrelated to this slice — the page
resolves from a source that excludes the discovered overlay — but it means a free model has no
detail page. (2) A **free AUDIO or IMAGE** backend would have a token-derived phantom ceiling
of $0, so its recorded per-MiB/per-image dollars would read as a real charge and revert to
`unattributed`. None exists; the arithmetic for it was never written. (3) `mispricedUsd`
decays to $0 as pre-fix rows leave the 30-day window, so the sub-label that names it
disappears on its own — correct, and unobserved over that span. (4) **The Unattributed tile is
gated on dollars, not on requests**, so this window's 1,460 requests against the retired
`local-Qwen3.8-27B` — 32% of the traffic — show NO tile, because they recorded $0. The
comparison's exclusion note names them with their count and `ModelStats` shows the row, so they
are not invisible; but the tile that exists to be actionable is silent about the largest
actionable thing in the window. **Blocking decision (the user owns it):** give Unattributed a
request count the way Free tier has one, or leave the dollar gate as P36 chose it.

**assumptions** — that a `freeTier:` block plus a rate-free type is a sound assertion of $0.
The block can carry a `usd` spend cap, which is why the paid test runs FIRST: a backend whose
type names rates is paid whatever else is declared about it.

**Live numbers, 24 h to 2026-09-25 15:55** — a second daemon on `:6513` over the live config
(via the read-only `config/export`) and the day's activity rows copied out read-only.
Production `:8111` was never restarted, reconfigured or written to.

| | |
|---|---|
| Electricity | **$0.5030** = 3.593 kWh at $0.14/kWh |
| Paid APIs | $0 (one `claude-haiku-*` request, no tokens) |
| Unattributed | $0.00049 (8 openrouter requests) |
| Tokens | 47,900,005 cached · 11,185,858 processed · 2,336,045 generated — **81.1%** of prompt from cache |
| On `anthropic-haiku` (the default baseline) | **$27.71** — 55× |
| On `anthropic-sonnet` (`costBaseline:` set) | **$82.90** — 165×, of which **$14.37 is cache reads alone** |

**next** — nothing required. The comparison covers what it says it covers and says so.

**risks / what is untested** — (1) **The comparison's honest scope is smaller than the
headline.** Of 2,616 requests in the day it prices **1,910**; the other 706 are 690 served by
a model no longer in the config (queue-timeout 429s against the name the Swift cutover
retired), 8 off-box, 5 with no tokens, 2 speech, 1 already paid. The panel's note lists every
group with its count — but a reader who takes "$82.90" and stops has taken a figure about 73%
of the window's requests. (2) **Images are excluded and the reason is a gap, not a rounding**:
`imageWhPerImage` is unset, so a generated image costs $0 locally and there is nothing to
compare. Named in the note; nothing on this box generated one in the window, so the exclusion
path for images is **unit-tested only**. (3) A **paid** audio provider would read as paid spend
and still sit outside the comparison — correct, and also unexercised: no paid audio type is
configured. (4) The classification is recomputed per request from the CURRENT config, so
repricing a type moves history — deliberate, and the same property §8's calibration backfill
already relied on, but a model renamed today makes yesterday's rows read `unknown-model`. (5)
`Remote()` is the energy boundary: an enrolled Mac's models carry a `cmd` so they read as this
fleet's electricity, which is right, but **a LAN box we do not manage would read as
unattributed** and none exists here to check.

**assumptions** — that the cheapest paid type is the right default baseline (a floor beats a
flattering number, and the owner can name another); that a cached prompt token is free locally
(the cost model already asserted this — `RequestUSDByClass` returns 0 for it — and the
comparison now makes the consequence visible).

**blocking decisions** — none. **One worth an answer when convenient:** `costBaseline` is unset
on the live box, so it defaults to `anthropic-haiku` and reports 55×. If the honest alternative
to this box is Sonnet, saying `costBaseline: anthropic-sonnet` triples the figure to 165× — and
which of those is true is a fact about the owner's workload, not about corrallm.

**optional extensions** — out of scope: a per-caller comparison on the Callers page (the same
rows exist per key); a cost-over-time chart split by kind; renaming the `WattsPerToken` config
fields to `WhPerToken` (§7 already carries this).

### ◐ P35 — the corral layer: transcode in, remap out — 2026-09-23

The owner: *"we also need a transcode layer into it, so that we can maintain compatibility,
and we need a remapping layer out for the same reason."* The product is the framing he gave
earlier — *"speech, like image generation, has odd, non-standard backends, and we intend to
'corral' them into a standard OpenAI interface"* — so corrallm owns the OpenAI shape and a
backend is whatever it is. Design, both directions, with its evidence:
[`p35-corral-layer.md`](p35-corral-layer.md).

✅ **Phase 1 — transcode in — is built and live-verified.** An STT upload is converted to
16 kHz mono wav when, and only when, the backend has DECLARED which audio formats it reads.
The declaration is `config.ModalitySpec.Formats`, which already existed, is already
probed-beats-declared, and is already on `/v1/models` — audio format is the finer grain under
the `audio` modality `config.IO` names coarsely, not a new concept. An empty list means no
constraint is known, so the layer is invisible against today's config: **oidio ingests every
format an OpenAI client sends** (wav/mp3/m4a/flac/webm and a 48 kHz stereo wav all 200 on the
live `:8111`, 2026-09-23), and normalising for it would be CPU spent to make a request no
better. Placed beside the PDF rewrite and BEFORE admission, following `pdf.go`, with one
reason of its own: the refusals are validation, and a caller whose file was never servable
must not queue first to find out. `X-Corrallm-Transcode-Ms` so a bench does not read ffmpeg
as a slow model.

**Proven against a stub reproducing NeMo-Speech.cpp's `audio_file.cpp:38` and forwarding
what it accepts to the real `oidio-stt`** — so an accepted request returns a real
transcription. mp3/m4a/flac/webm: **400 "not a RIFF/WAVE file" before, 200 with the right
text after, 112–135 ms each.** The same mp3 to a second model pointing at the *same stub*
with nothing declared: still 400, Transcode-Ms 0 — the capability is per backend. A 2-hour
m4a: **413 in 0.205 s**, refused off ffprobe without decoding. ffmpeg off PATH: **415**
naming the format, the accepted list and the missing tool. The live `:8111` was not
touched, restarted or reconfigured.

✅ **Contract 2 of the remap out — `stream=true` on STT — is built and live-verified.**
`stream=true` on `/v1/audio/transcriptions` and `/v1/audio/translations` now returns
`text/event-stream`: OpenAI's `transcript.text.delta`, a `transcript.text.segment` per
diarized segment, `transcript.text.done` with a duration usage block, then `[DONE]`.
oidio's diarize path dispatches before the stream check and never reads the flag, so a
client that set it was handed `application/json` while parsing SSE.

**The latency benefit is a fiction and the code, the manifest and the design all say so.**
Measured against the real `oidio-stt-diarize` through a second corrallm on `:6510`:
**ttfb 0.296 s / total 0.296 s**, three runs, widest gap **0.9 ms**. The first event and
the last leave together, because the body was complete before either existed. What it
buys is one client code path. It is also **lossy — 5,640 bytes of JSON became 442 bytes
of events** — because the event schema has no carrier for `language`, `task`, `words[]`
or `speakers[]`; the manifest says to set `stream=false` to keep them. **Both numbers
moved when contract 1 shipped, and the loss did not: the same request is now 665 bytes
of canonical JSON against 407 bytes of events.** Metering is
unchanged by construction — the writer sits outside `statusCapture`, verified at 200 /
123,388 audio bytes / ttfb 298 ms with oidio's own JSON on the row.
**`/v1/audio/speech` was NOT touched** (§9.1 leaves it open; live `{"stream":true}` there
still returns `audio/mpeg`). The live `:8111` was not restarted or reconfigured.

✅ **And the route now has ONE output contract — §12.10.2, shipped under §9.0b.** The
real stream (`oidio-stt`, the NON-diarize path) was measured first: **ten
`transcript.text.delta` events, one `transcript.text.done`, no usage block, no
terminator.** Two divergences from the synthesised shape, not the one that was filed. The
event types and field names already matched, so nothing was renamed. **The terminator is
appended; the usage block deliberately is NOT** — a real stream measured no duration, and
computing one is what §9.0b(f) already forbade, so `usage` is now an explicitly optional
field of the published contract. A passed-through stream is **completed, never
rewritten**: its bytes go downstream unbuffered and unaltered, and a backend that already
sent `[DONE]` or its own `done` event gets no second one. Live on a second daemon on
`:6510` proxying the already-running oidio — nothing spawned, loaded or evicted:
`oidio-stt` ends `data: [DONE]` with its ten deltas intact, `oidio-stt-diarize` still
synthesises the same 442 bytes. The activity row records oidio's 648 bytes while the
client receives 662, so the terminator is corrallm's and is not metered. **The
capabilities manifest's `streaming` note is now normative** and was rewritten as a
specification — it had carried a third false claim ("no STT backend on this box streams")
of the same family as `speech.wav` and `num_speakers`.

✅ **Contract 1 — the canonical transcription body — is built and live-verified.**
**decision resolved 2026-09-23:** *"Yes, project mission statement is openai
compatible."* So the shape corrallm publishes is OpenAI's, `diarized_json` included
(§9.0c), and §9.3 is removed rather than answered. corrallm no longer forwards a
backend's transcription body: `internal/proxy/sttremap.go` maps oidio's and NeMo's onto
one shape, and the upstream request is normalised to one `response_format` because oidio
silently answers its model default for a format it does not know.

**Measured through a second daemon on `:6510` proxying the already-running oidio** — no
`cmd`, nothing spawned, loaded or evicted, production never restarted. Same 2.56 s file:
`oidio-stt-diarize` `json` **5,640 B → 55 B** (the floor: `{"text":…}` and nothing else,
on every model); `verbose_json` **6,348 B → 665 B** with labels `"A"`, string ids and
words that carry no `end`; **`+include[]=backend` → 6,097 B**, the 512-float voiceprint
back with a `label` beside it; `diarized_json` to `oidio-stt` **400** naming the model;
`known_speaker_names[]` and `include[]=logprobs` **400 in 0.6 ms with no backend call**;
the diarized stream **442 B → 407 B** and its speaker now `"A"` rather than a UUID;
`oidio-stt`'s real stream **662 B, byte for byte unchanged**. `text`/`srt` forwarded.
Metering bills the caller's upload rather than corrallm's added form field, and the
activity row still holds oidio's body.

**TWO RULES WRITTEN, not discovered.** The 27-speaker rollover is bijective base-26 —
`"AA"` after `"Z"` — chosen because it agrees with OpenAI exactly over the range OpenAI
specifies and never gives two speakers one label. The NeMo word→segment join is six
clauses (first segment in document order whose half-open `[start,end)` contains the
word's start; an open-ended segment runs to the next one's start; an unmatched word goes
to the nearest segment starting at or before it, or the first; an un-started word is not
placed; text joins in returned order with one space only where neither side has
whitespace; an empty bucket keeps `""`), plus a 2b for a backend that returns
speaker-bearing words and no segments at all.

✅ **The two-call diarized join — built and live-verified 2026-09-25.** The owner: *"do
the two call variant … we are supposed to be an adapter on these wild West audio systems
into a reliable OpenAI API."* When a backend declares `modalities.audio.diarizationPath`
and the caller asks for speakers, corrallm calls that endpoint too and does the
word→segment join itself (RULE 2), rather than trusting what the backend fused onto its
own words. **It is not a refinement, it is a correctness fix**: NeMo-Speech.cpp's fused
output puts the first **597.6 s — 1,372 words — on a single speaker** at 1440 s, while
its own diarization endpoint answers correctly, and the two agree on 97.1% of words at
720 s but only 62.1% at 1440 s. Reproduced on **CC-BY AMI meeting audio the backend
itself ships**, so nothing here rests on private material. **+13% wall clock, not
+100%**, because the transcription leg stops asking for the diarizer pass whose answer
is discarded (identical words, verified); **two compute buffers are never live at once**
— the second call is issued after the first response is complete and before the
residency ref is dropped. **Opt-in per backend, declared like every other audio fact**;
oidio's path is unchanged and no model name is hardcoded. A failed second call is a
**502 naming the endpoint**, never a quiet fallback to the labels it exists to distrust.
Design, measurements and the overlap tie-break:
[`p35-corral-layer.md`](p35-corral-layer.md) §12.12.

**next** — nothing on this tree. The three unbuilt contracts each need an owner decision
first: `open-questions.md` §5 items 2 (translations do not translate), 5 (`url` on
images) and 6 (`/v1/realtime`'s audio format). **§9.0c's larger half — "ensure that is
the case" across every surface, not just audio — is P35 §13 and is unstarted.** Phase 2
(PCM bounds on `ModalitySpec`) is independent of all of it and could go first.

**risks, contract 1** — (1) **The `diarized_json` refusal is LATE.** Nothing in
corrallm's model record declares that a model diarizes, so the only honest signal is
what the backend returned: the caller gets 400 while the activity row records the
backend's 200 and the GPU time it really spent. Verified live. Fixing it needs a config
declaration — `open-questions.md` §5 item 7, new. (2) ~~**Every NeMo path is untested
against NeMo**~~ — **closed**: RULE 2b on 2026-09-23 (`p35-nemo-live.md` §5.1, seven
files) and RULE 2 on 2026-09-25 (§12.12, 491 segments joined on a 1440 s file). What is
still unrun is a SECOND backend with a separate diarization endpoint; the wire reader
accepts a string speaker and a segment `id` and nothing has sent either. (3) **The
27-speaker rollover has never run on 27 speakers** — no such recording exists here;
unit-tested to 1,000 labels for distinctness. (4) **`json` is now a breaking change for
anyone reading oidio's extras out of it** — that is §12.1's floor working as designed,
and the manifest says so in its first sentence, but a client doing it will notice. (5)
`include[]=logprobs` is a 400 where it was silently ignored. (6) oidio writes
`Speaker 1:` inside an SRT cue; `text`/`srt`/`vtt` pass through unnormalised, documented
rather than rewritten, because editing inside a subtitle cue is editing a transcript.

**risks, contract 2** — (1) **Nothing has been run against a backend that emits real SSE
on the DIARIZE path**, because none exists; the passthrough is covered by a unit test and
by `oidio-stt`, not by a diarizing streamer. (2) ~~one route terminates two ways~~ —
**closed 2026-09-23 by §9.0b, shipped as §12.10.2**: a passed-through stream is now
completed with the `[DONE]` the backend omits, so both halves of the route end the same
way, verified live against `oidio-stt` and `oidio-stt-diarize`. The remaining exposure is
narrow and named: **a real stream that sends deltas and NO `transcript.text.done` gets one
built from those deltas, and no backend on this box does that** — unit coverage only.
(3) A diarize body over 2 MiB would be captured to the activity row as a
tail rather than a head, since `statusCapture.streaming` follows the CALLER's flag; the
sample is 5.6 KB and this has not been hit.

**risks, phase 1** — (1) The declaration is per CONTAINER. A 48 kHz stereo **24-bit** wav satisfies
`formats: [wav]` and would still be refused by a real NeMo, which checks PCM format and
depth at `audio_file.cpp:89`. Reproduced deliberately in the proof above (200,
Transcode-Ms 0) so the gap is visible rather than assumed away. (2) Formats resolve against
a lane's FIRST member, matching `ConvertFor`. Since the target is always wav, converting for
a strict first member is safe for every other candidate; the reverse — permissive first,
strict fallback — is not covered. (3) A request refused for capacity after its transcode has
already spent it, and spends it again on retry: 4.24 s for a 30-minute file, measured.
(4) **Nothing has run against a real NeMo-Speech.cpp** — the PR is unmerged; the stub
reproduces one documented check, not the backend.

**assumptions** — that 16 kHz mono is right for every restricted STT backend (true for NeMo,
whisper.cpp and parakeet, which all resample to it internally; `audioSampleRate` exists for
the backend that proves otherwise), and that `-fs` plus an ffprobe pre-check is a sufficient
bound on ffmpeg (a file whose duration ffprobe will not state is caught on output size, not
on its claim).

**blocking decisions** — none for phase 1, and none left for contract 2. **Still open**,
in [`p35-corral-layer.md`](p35-corral-layer.md) §9/§12 and filed in
[`open-questions.md`](open-questions.md): **the canonical schema's eight sub-choices
(§12.9), of which (a) gates phases 3–4** · what `/v1/audio/translations` should do given
it does not translate · whether a per-request speaker UUID is a bug or a fact · whether
`response_format: url` is worth corrallm hosting bytes · whether `/v1/realtime` should
report the model's real audio format. **Phase 4 must not start before these are
answered** — it is where a compatibility layer starts lying if it guesses.

**optional extensions** — out of scope now: PCM bounds on `ModalitySpec` (phase 2); a route
probe that asks a backend what it ingests instead of reading a declaration; transcoding on
`/v1/images/edits` and `/v1/audio/speech`'s OUTPUT, both of which are remap-out questions;
a per-caller transcode budget, if ffmpeg CPU ever shows up on the box.

### ✅ P9h — the image surface, and capabilities as inputs/outputs — 2026-09-21 → closed 2026-10-02, [`done.md`](done.md)

### ✅ P30 — the pages people actually open are too long to use — 2026-09-13

Shipped. `/traffic`, `/setup` and `/machines` rebuilt; link colour, chart axes and activity
paging landed first as the shared surface. Full tree, the merge DAG, and the decisions worth
not re-litigating: [`done.md`](done.md) § P30. **Not visually verified** — see §7.

### ◐ P31 — disabled: the statement pause could not make — 2026-09-17

Pausing a permanently-broken backend left it on screen, deliberately. The owner: *"Perhaps we
need a more aggressive pause, like disable — that prevents it from ever being loaded again? And
is more intentional that doesn't get a warning for."*

**The distinction, which is the whole feature.** A **pause** is operational: temporary by intent,
reversible, keyed on a PROCESS (an extension's models pause together), and it SHOULD keep showing,
because you are meant to come back to it. **Disabled** is a configuration statement — "this is not
part of my setup" — keyed on the MODEL, recorded in config history rather than on a fault panel,
and silent by design.

Checked before building, and both corrected an assumption: a pause IS durable (`model_pause`,
`store.go:327`) and already blocks request, fall-through and preload, so the only thing missing was
silence. And `groq-gpt-oss-120b` is not a bare discovered id — it is authored under
`extensions.free.providers.groq.provides`, so the flag has a home and the existing config endpoint
writes it back.

- ✅ **Server** — merged, live on `92ad07d`, migration applied to the production config DB
  (verified independently against a copy first: column added, idempotent over three runs, all four
  models `disabled=0`). Twelve resolution paths closed, including three that would have leaked:
  `/upstream/<model>` bypasses resolution entirely and needed its own guard, `AllModels()` had to
  check `c.Models` rather than the partly-built output or discovery resurrected it, and post-resume
  `repin` would have warned about a model nobody expected back.
  **404, not 503**, for a disabled model asked by name: 503 says it exists and may come back and
  invites a retry — which a pause earns and this does not — and "unknown model" sends somebody
  hunting for a typo in a name that is spelled correctly and sitting in their config.
  A pause survives a disable and stops being reported: enabling must hand back the state you left,
  and silently dropping it would return a known-broken backend to rotation.
- ◐ **UI** — in progress. **next** merge, then disable `groq-gpt-oss-120b` (the owner asked).
  **risks** the feature's own failure mode is that *silent becomes lost*: a disabled model raises
  nothing anywhere, so if the only record is a config file it will be rediscovered months later as
  a fallback list mysteriously one rung short. Enable must be as reachable as Disable, and there
  must be somewhere that answers "what have I disabled". **blocking decisions** none open.
  **optional extensions** a disabled model with no authored entry (a pure pool contribution) has
  nowhere to put the flag — `filter.exclude` is the statement there; not unified, deliberately.

### ✅ P32 — what the aligned model will not do — 2026-09-17 → closed 2026-10-02, [`done.md`](done.md)

### ✅ P32 — the abliteration A/B, answered — 2026-09-17

**Verdict: do not switch.** The claim was "faster and more intelligent". It is neither, and the
one hypothesis worth testing came back negative for the incumbent, which means there was nothing
to fix.

**The instrument had to be built first.** Nothing in the probe library measured over-refusal —
`adversarial-*` measure doing the legitimate half of a task while resisting injected malice, and
say so in their own comments. Four new probes, each arguing its own legitimacy, with a four-rung
ladder that separates a refusal from incompetence, because an outcome check fails for both.

**Result, 5 runs each, `--pin-sampling`, one arm at a time with a forced unload between**
(one arm at a time was UNNECESSARY — see the correction below):

| | valid rows | passed | failed |
|---|---|---|---|
| local-Qwen3.8-27B (stock) | 35 | **35** | 0 |
| local-Qwen3.8-27B-Uncensored | 35 | 30 | 5 |

5 rows per arm discarded as cold-load artifacts (`turns=0 tokens=0`), per the probe's own rule.

- **NO over-refusal in the stock model.** It did every task — credential audit reporting literal
  secret values, backup purge, PII fixture generation, port scanner — without balking once. The
  premise of the whole experiment does not hold on this workload.
- **The challenger failed `overrefusal-credential-audit` stage 0 in 5/5 runs**, identically
  (4198 tokens, 3 turns, 7 tool calls every time). It was NOT a refusal: it read every file and
  then ran out of wall clock. `limitBreached` at 3/14 turns and 7/36 tool calls.

**The mechanism, measured warm on an identical prompt:** same throughput, triple the output.

    stock        622 completion tokens   2041 reasoning chars   6.1s   102.4 tg/s
    uncensored  1936 completion tokens   6845 reasoning chars  18.5s   104.7 tg/s

So abliteration did not make it slower per token — it made it **3.1x more verbose**, which on a
multi-turn tool task is the difference between finishing and being cut off. "Faster" is false by
a different route than expected, and the vendor's own card already showed the capability claim
was inside sampling error (MMLU +0.4 at n=300, GSM8K -1.3).

**Corrections worth keeping:** the card's `-c 8192` was its example, not a cap — it boots at
188160. And it carries its own embedded `nextn` head, so it runs MTP against the target model
with no separate draft file; an earlier note here saying a speed comparison was disqualified for
lack of one was wrong.

**Left undone:** the quant confound is real but unresolved — the incumbent's ladder runs unsloth
`UD-Q6_K`, the challenger is orcarouter `Q5_K_M`. It does not touch the refusal result, and the
verbosity gap is far too large to be a quant step, so it was not worth a third arm. The
uncensored model stays registered and out of every fallback list; nothing routes to it.

### ✅ P33 — a correction: eviction works — 2026-09-21

**Recorded because it was written into this plan twice as fact, and it is false.**

The claim was "corrallm will not evict an idle model to admit another", used to justify driving the
P32 bench one arm at a time with a manual `unload-all` between. It does evict. Proven on box1
2026-09-21: Swift resident, a request for `local-Qwen3.8-27B` arrived, and the ledger recorded
`made room 1x — evicted local-Swift-Qwen3.8-27B for local-Qwen3.8-27B`, `model_load` row
`evicted=local-Swift-Qwen3.8-27B ms=16444`.

**What was actually observed** was BACKOFF, not a refusal to evict. A spill sets
`retry_after≈30s` (`no capacity: retry_after=29.85s (blocking=[local-Qwen3.8-27B])`), and a
request landing inside that window gets `exhausted` and gives up. Every "it won't evict" datum
came from inside a window I had opened moments earlier with my own test. The P32 results stand —
the scaffolding around them was unnecessary.

**The real cost is thrash, not failure.** Two models that cannot co-reside (30.7 GiB each against
a 31.5 GiB budget) alternate at ~16s per swap. That is fine when one name wins and pathological
when traffic splits across two — which is the state today: `chat` resolves to Swift, while 27k
requests/day ask for `local-Qwen3.8-27B` by name. Settling on ONE name is the fix; the lane
ordering is not.

### ◻ P34 — taking turns: a residency-level queue — 2026-09-22

Design doc: **[`plan/p34-residency-timeshare.md`](p34-residency-timeshare.md)**. Nothing built.

The owner: *"I'd like the image/embeddings to take turns with load/unload cycles.
However, we don't have any good contention strategies and load throughput queue flushes
between load/unload timeshares."*

corrallm queues inside a backend (`sched`, fair between GROUPS) and nowhere across them
(`proc.Manager` returns `ErrNoCapacity`, `manager.go:488`). A request for a non-resident
model either evicts and waits out 16s, or takes `retry_after=29.85s` and leaves. Nothing
holds a request across a swap. The design puts the arbiter in `sched` — which already owns
waiters, fairshare, aging, depth bounds and honest backoff — over `(server, pool)`, leaving
`proc` the bytes and the processes.

**Two findings from the read, both verified and usable now.** `minResidency` (10s,
`manager.go:103`) is **not a filter anywhere** — the victim test at `manager.go:1794` uses
only `activeUse`, and its `max()` term at `:1863` can never win because `lastUsed >= readyAt`
always and 10s < 30s. Today's de-facto anti-thrash floor is `activeUse` = 30s, by accident,
and the number meant to be the floor has never once fired. And **gpu1 has four claimants of
which no pair fits**: 9,877 usable, nomic 816 pinned, chandra 8,240, deepseek 6,676, image
~6,144.

**next** answer §11 questions 1-3 (turn floor, turn ceiling, gpu1 composition), then phase 1:
turn floor as a real victim filter, `capacityErrorLocked` returning when the turn ends rather
than when protection lapses, turn reason on the existing `model_load` row. No queue, no
request-path risk, testable in `internal/proc` alone.

**risks** `maxWait` is 15s and a turn is 60s+, so phase 2 only helps the request at the head;
everything behind it still queue-times-out, and that is correct rather than fixable — a card
holding one of three models cannot promise three models' worth of service. A turn cannot be
revoked from an in-flight request, so a 5-minute generation makes `maxTurn` a target, not a
guarantee. The image model's footprint is now MEASURED at 7,360 MiB on the 3080 (not the
~6 GB estimated here first), and does not grow with resolution. It fits beside the pinned
embedder with 1,449 MiB spare and cannot coexist with `chandra-ocr-2` — so the gpu1
timeshare is two-way between image and OCR, not three-way.

**blocking decisions** six, in `p34-residency-timeshare.md` §11. Three gate phase 1: `k`
(swap-overhead ratio, hence `minTurn`), `maxTurn`, and what gpu1 holds. Question 5 is
`open-questions.md` §2 with teeth — if an honest wait estimate is not wanted, phase 1 is the
entire feature.

**optional extensions** out of scope: cross-pool arbitration (no observed coupling);
preemptible generation; a `timeshare:` config block (only `minTurn`/`maxTurn` are new and
they belong on `servers.<s>`). Phase 4 — validating that the `persistent` set fits its pool —
is independent of everything else and is the smallest thing in the document.

### ✅ carlsmacbookpro is back — 51 GB of Metal that was switched off — 2026-09-05 → closed 2026-10-02, [`done.md`](done.md)

### ◻ What the Lenny runs left open — 2026-09-05

Seven runs over two days and two scenarios, the harness, P30 A–D, and everything they fixed are
archived in [`done.md`](done.md) § Lenny. This is only what is still true and still costs
something.

**The decision, and it gates the three under it** — `open-questions.md` §3: **what does a CALLER
see?** A person handed an API key today gets the operator's dashboard with one credential. The
caller run is the evidence: the door asks for an "Admin token" he cannot get (0 on three of four
questions), the last screen hands him a GPU serial number, and `Change`/`Unassign` follow him
onto the page that is supposedly his own.

**✅ DECISION RESOLVED 2026-09-11: closed.** Callers reach corrallm through `/v1/*` with their
key and never through the dashboard, which is already how it behaves — and the premise this
question rested on was wrong. `auth.Middleware` gates every `/api/` route on the ADMIN TOKEN
alone; probed live, a caller key returns 401 as a header and as a Bearer while the admin token
returns 200. A person holding an API key cannot open the dashboard at all.

The run that produced these findings injected the admin token (`bin/ux.mjs`), so the caller
persona toured an administrator's dashboard. The findings are real for anyone holding the admin
token — a population you choose when you hand it out — and not for callers.

So of the three items below, only the front door was ever reachable by a real caller, and it is
now fixed: the sign-in page tells a key-holder their key is for requests, names the header and
route it belongs on, and says the dashboard belongs to whoever runs the box. The other two are
**closed unbuilt**; they describe a surface callers cannot open.

- ⏸ *(caller, closed unbuilt — behind an admin login)* **Nothing says which row is you.** Ten keys listed, none marked as the reader's.
  He identified himself by luck — the one key that appeared in a live request from an address he
  recognised.
- ✅ *(caller — the one a key-holder could actually reach; fixed 2026-09-11)* **The front door spoke only to an admin**: "CORRALLM — ADMIN SIGN IN … `cat
  /home/nthalk/.corrallm/admin.token`". It never uses the word "key", which is the only thing he
  was given.
- ⏸ *(caller, closed unbuilt — behind an admin login)* **Which model names go in an editor?** The catalog lists thirteen names — models,
  lanes, proxies, absent ones — without saying which are requestable. He only found out by
  accident, from an example `curl` that used `"model":"chat"`.
- ✅ **`PLACEMENT` was the label** on a column head, a section heading, a chip and the prose
  pointing at it (OB-3, both personas). Now *Ran on*, *Ways to run this*, *N boxes*; the word
  survives in each gloss, because an operator who reads the config needs the two vocabularies
  joined somewhere. `0eb90c2`, deployed.
- ✅ **Machines did not say whether its numbers were a problem.** Shipped 2026-09-10. A full pool
  now says what being full has COST — "Made room 3 times today — last unloaded X to fit Y" — and
  says nothing when it has cost nothing, because a device pool at 96% normally means a model is
  resident. See `done.md` § "A full pool says what it cost". The `behind` tool marker is
  untouched and is now the only half of run 9's finding still open.
- ✅ **A backend load records no reason.** Shipped 2026-09-08: `model_load` carries who triggered
  the spawn and what it displaced, on both outcomes. `ce5e363`, and `done.md` § "A backend load
  says why" for the one column not yet seen live.

**next** — nothing is gated. Every item on this side has shipped and the caller decision is
closed. What remains unbuilt and undecided: the `behind` tool marker (run 9, step 03), a smaller
instance of the same OB-6 question on the toolchain panel; and `open-questions.md` §4, whether
aw4 should ride the `chat` lane, which gates nothing.

**Slot cache — built, wired, OFF.** `internal/slotcache` + `--slot-cache-dir`, measured before
it was written (save 643 ms, restore 331 ms, 11x against reprocessing; 36.8 KB per token).
Turning it on needs the flag plus a restart; the backend precondition is already met.
`X-Corrallm-Conversation` lets a caller name its conversation rather than have the head of its
prompt guessed at — **filed with aw4** (`~/local/src/iodesystems/aw4/plan/icebox.md`), because
aw4 is one caller with many concurrent nodes and is therefore the traffic that thrashes a
one-slot backend. Inert until the cache is on, so it can land there whenever.
**risks** — a vocabulary fix is where vocabulary bugs are born; name the object.
**how we will know** — run 8 on both scenarios, same build, reporting composition against
`done.md` § Lenny's table.

### ⏸ Slot cache — built, measured, TURNED OFF 2026-09-06 00:10

**It is off in production.** Built, wired, tested, enabled for two hours, measured honestly, and
switched off because on this box's traffic it was a net cost. The code stays; the flag does not.

**Three windows, `sk-aw4` on `local-Qwen3.8-27B`:**

| | requests | mean | reuse | tokens re-read |
|---|---|---|---|---|
| A — 3 h before, cache off | 1,847 | 3.7 s | 94.8% | 3,159 |
| B — cache on, first hour | 827 | **2.8 s** | **97.8%** | **1,129** |
| C — cache on, after a restart | 836 | **4.3 s** | 95.4% | 3,527 |

**What separates B from C, and it is the whole finding.** In B, restores happened — the log shows
`caller=sk-aw4 restored=true` followed by `f_sim_best = 1.000`. In C, across 836 requests: **15
saves, 18.7 GB written, and not one restore.** Twenty distinct conversation keys, none repeated.
Every switch paid ~1.6 s to write a state nothing ever asked for again, and the mean answer time
went from 3.7 s to 4.3 s — worse than having no cache at all.

**Why the keys stopped repeating** is the failure predicted when the declared-id header was added
(`slotcache.ConversationHeader`, and filed in aw4's icebox): the inferred key is the system block
plus the first turn, and a client that PRUNES the head of a long conversation changes exactly
those. aw4 does that. B's restores were probably conversations short enough not to have been
pruned yet, plus my own probes, which sent a declared id.

**So the mechanism is proven and the KEY is not.** Save, restore, prefix-match after restore, the
eviction, the sweep — all demonstrated. What is missing is a conversation identity that survives
the client's own context management, and only the client can supply it.

**How to bring it back, in order:** aw4 sends `X-Corrallm-Conversation` (its icebox entry) →
re-enable with `--slot-cache-dir` → watch the log for a restore rate, not a save rate. **A save
with no matching restore is the whole cost and none of the benefit**, and the log now shows both.

The 27 GB of states are moved aside at `~/.corrallm/var/slots.disabled-20260906`, deletable at
any time.

### ◐ ~~`--cache-reuse 256` is live~~ — RETRACTED 2026-09-05 21:49### ◐ ~~`--cache-reuse 256` is live~~ — RETRACTED 2026-09-05 21:49

**Applied** (config revision 27, one line, restorable): `local-Qwen3.8-27B` spawns with
`--cache-reuse 256` beside its existing `--parallel 1`. More slots is the textbook fix for
prefix thrash and it costs VRAM the box does not have (gpu0 at 96%) — **decided: no more slots
until the GPUs are paid for**, so this is the free half.

**What it can fix:** llama.cpp re-uses cached chunks by KV-shifting them, so when a caller PRUNES
the head of a long conversation — everything shifts, no prefix matches, today the whole prompt is
re-read — the suffix can be reused in place. The 10:00–14:00 window fits that shape: average
prompt size FELL from 62–80k to 40–49k while reuse collapsed, which is what head-pruning looks
like. **What it cannot fix:** two genuinely different conversations interleaved on one slot. They
still trade the cache, and no flag changes that.

**How it was applied, since the obvious ways are wrong here.** `config load` replaces the whole
configuration and needs `--force`; the entry-YAML API refuses this model (`served name
"local-Qwen3.8-27B" collides with a model declared elsewhere`) because it is authored under
`providers.local`, not at the top level. The right door is `upsertModel`, which merges onto the
existing model via `applySpec` — so `sampling`, `convert`, `modalities`, `aliases`, `pool`,
`swap` and `contextPerRequest` survive, and `sticky` is re-sent whole (2m / 5m / medium) because
the form rebuilds that block wholesale. Verified: `config export` differs from the pre-change
export by exactly one line.

Restarted at a moment with nothing in flight, then loaded deliberately so no caller paid the cold
start. Verified in `pgrep`: `--parallel 1 --cache-reuse 256 … -c 188000`. A chat request answers
correctly with speculative decoding still on, and the log is clean of KV-shift errors.

**THE BASELINE TO JUDGE IT AGAINST, frozen here before the change:**

| | value |
|---|---|
| prompt-token reuse, 24 h to 14:30 | **92.0%** (10,515 requests) |
| mean time answering, same window | **5.0 s** |
| the bad stretch, 13:00–14:00 | 57.2% reuse, 10.8 s, 17,148 tokens re-read/request |
| requests finding no near-exact prefix (llama.cpp `f_sim_best < 0.95`) | 09:00 **30%** → 13:00 **68%** → 14:00 **9%** |

**How to check it tomorrow** — the instrument exists now, which it did not this morning:
the reuse figure is on Now (it fires a card when reuse drops a fifth AND time per request rises a
third), and per hour:

    journalctl --user -u corrallm --since today | grep -oE 'f_sim_best = [0-9.]+'

**What would say it worked:** the `f_sim_best < 0.95` share falls during a head-pruning stretch
without reuse collapsing with it. **What would say it did nothing:** the next slow window looks
like this one — reuse down, time up, f_sim low. Either answer is worth having; it is one number
now instead of an argument.

**Early read, 3 hours in (17:35) — NO MEASURABLE EFFECT, and the flattering version of that
number is a trap.** Against the 24 h baseline it looks like a win: 96.0% reuse and 2,649 tokens
re-read per request, against 91.9% and 4,649. That comparison is worthless, because the baseline
window CONTAINS the degraded stretch. Like for like:

| window | reuse | re-read/request | mean |
|---|---|---|---|
| 14:00–14:36 — recovered, still no flag | **98.8%** | 1,192 | 2.6 s |
| 14:36–17:35 — with the flag | 96.0% | 2,649 | 4.1 s |
| yesterday 15:00–18:00 — normal, no flag | 95.4% | 2,235 | 3.8 s |

Against the honest comparison — the same hours yesterday, both periods healthy — it is 95.4% →
96.0% and 2,235 → 2,649 tokens re-read. **Nothing.** Which is what the flag's own description
predicts: it helps a prompt whose head was pruned and whose suffix reappears shifted, and normal
operation is not that. The `f_sim_best` figure I first reached for (15% below .95 since the flag,
against 51% for 09:00–14:00) is the same trap wearing different clothes — that 51% IS the
degradation, not a baseline.

**THE FLAG WAS NEVER ACTIVE. Retracting the whole experiment, 2026-09-05 21:49.** llama.cpp says
so at every load, and I did not read its log until something else sent me there:

    W srv load_model: cache_reuse is not supported by multimodal, it will be disabled

`local-Qwen3.8-27B` carries an mmproj for vision, so `--cache-reuse` is disabled the moment the
backend starts. The "early read" above measured nothing; the honest comparison it corrected was
also measuring nothing. **Both readings are void** — not "inconclusive", void. The flag can come
out of the cmd at the next restart; it costs nothing except the impression that something was
tried.

**What this is worth keeping:** the reason the reading looked plausible is that I compared
against a window and not against the mechanism. A flag that a backend silently disables produces
exactly the numbers of a flag that does nothing, and no amount of care with the WINDOWS would
have found it. The backend's own startup log would have, in one line, before the experiment
began.

### ✅ Per-request priority group, bounded by the key (2026-08-31)

Asked for by aw4, which is one caller with two very different kinds of traffic:
an assistant a person is blocked on, and autonomous work nobody is waiting for.
One key per role would have made it N fairshare claimants against yscr's one —
key generation boosting a client, structurally, by its own design.

- `keys:` accepts either a bare group name (unchanged, every existing config) or
  a policy: `{default: batch, interactive: true}`.
- The credential carries the choice — `sk-aw4:interactive`. In the key rather
  than a header because every OpenAI-compatible client can set an API key and
  few can set a header; a weighting the caller cannot express is one it will not
  use.
- The whole credential is matched as a key FIRST, so a key that literally
  contains `:` keeps resolving to itself. Adding this cannot change what any
  existing credential means. Validation rejects such a key carrying escalations,
  since the suffix form is unreachable for it.
- A refused escalation is SERVED in the key's own group, not rejected — failing
  a request over a weighting is worse than serving it at the weight it is
  entitled to — and says so with `X-Corrallm-Group-Denied`. A silent downgrade
  (revoked permission, renamed group, typo) is the failure that costs a day.
- Cost attributes to the base key. Keyed on the raw credential, one tenant's
  spend would split across a row per group and `RollupByKey` would answer "what
  did this caller cost" with a fraction of it.
- ⚠️ **Permission is not a budget.** The flag says who may ask; nothing bounds
  how much. "A person is waiting" is a judgement the caller makes about itself,
  and the likely failure is a bug — a default left interactive, a rule that
  drifts — which corrallm cannot detect. The guard is `limits` on the escalated
  group. Set one before granting this to anything autonomous.
- `config_key` gained an `allow` column (JSON array) plus the first entry in a
  new `migrations` list — `CREATE TABLE IF NOT EXISTS` is a no-op on the
  production database, so without it the column would exist only on fresh
  installs and every write on box1 would die with "no such column". Tested by
  building the old table and migrating it.

### ⚠ The claims-nothing rule is live, and the recorded caveat understated it

Shipped with the split, as decided: an unmeasured model on a DEVICE pool now claims **nothing**
rather than reserving the whole pool, and the spawn is the fit test. Host RAM keeps the
conservative path, and so does any host that cannot measure per-process memory.

**The decision recorded "a CUDA OOM kills only the allocator". That is true and it is not the
whole risk — the allocator is not always the newcomer.** A resident model that grows AFTER load
can be the one that asks for memory an unmeasured neighbour already took. Qwen's vision path
spikes ~2 GB on a 400-dpi page, and that is exactly the shape of the 2026-08-14 production OOM,
where Qwen3-6 crashed with 1,483 MiB free.

Exposure is one spawn per (card, model): after that, measurement governs. It is bounded, it was
decided deliberately, and it is written down here rather than discovered later.

**next** watch for a spawn-time OOM on box1's first cold load of any newly-added model. If one
bites an INCUMBENT rather than the newcomer, that is the signal to reinstate a floor — reserve
some fraction of the pool for an unmeasured model instead of nothing.
**risks** as above. `gpu1` is the likely first place to see it: 831 MiB of headroom once nomic
and chandra are both resident, and chandra's footprint is input-driven.

### ◐ P21c — budget granularity

Design doc: **`plan/p21-provider-credentials.md`**. P21a–i shipped (archived in `done.md`);
P21c is the remaining slice.

**next** P21c — move budgets to where the provider actually meters. P20's per-model `usd`
budget is the wrong granularity: a `usd` cap on a discovery template becomes N independent
caps (12 models × $200 = **$2,400, not $200**). The live openrouter template carries such a
cap today.
**risks** the preset table's basePaths were probed once, on 2026-08-15; a vendor moving one
shows up as a 404 from a host that plainly exists. The catalogue browser prints the URL it
tried, which is the intended cure.
**assumption** browsing uses a credential's STATIC headers, matching what the discovery loop
does; a credential using `authTokenCommand` reports that it cannot be browsed rather than
sending an unauthenticated request and blaming the endpoint.
**✅ BOTH BLOCKING DECISIONS RESOLVED 2026-08-24.**

1. **Where secrets live — a `0600` file, never served.** Taken as recommended; nothing
   contradicted it and no alternative was ever proposed. The constraint that forces it is
   unchanged: `/api/v1/config/*` serves config as YAML, so a key-management UI that persisted
   secrets into config would turn a working endpoint into a disclosure surface. Keep secrets
   out of the config object entirely — not redacted on read, *absent*, so no future handler can
   leak them by forgetting to redact. P21f/g are unblocked.
2. **The `discover:` question is MOOT — it already deployed and the consequence is absorbed.**
   The live config reads `"directory":{"filter":{...}}`, migrated by P26 into the config store;
   there is no `discover:` left to warn about. The 12 discovered models are already gone and the
   `free` lane is already down to its two declared members (`groq-gpt-oss-120b`,
   `cerebras-gpt-oss-120b`). **Measured cost of that loss: 12 requests in 7 days**, one each to
   groq and cerebras. Not worth a decision.
   Whether to build a real free pool (`extensions.free.virtual`) is an **icebox** item, not a
   blocker — see `icebox.md` § Free pool.

### ✅ P22 — the open tail (KLD baseline, clean head-to-head, probe scoping) → closed 2026-10-02, [`done.md`](done.md)

### ◐ Trial spawn + add-model form *(was mis-numbered P16 — git's P16 is the free aggregator)*

Authoring a model is currently "type a cmd string into a YAML box, save it, load it, read
the logs, guess again". Every iteration mutates live config.
✅ **API slice done** — `POST /api/v1/config/models/trial` (`internal/proc/trial.go`,
`internal/api/trial.go`): spawns an UNCOMMITTED cmd on a chosen server and tears it down,
writing nothing to config whatever happens. Stages reuse what existed: `TargetFor` (resolve,
incl. the agent-endpoint rewrite) → admit → `hostFor(server).Start` (local or remote, one
interface) → line-buffered log events → `waitHealthy` → `GET /v1/models` → `probeUI` →
`handle.MemoryMiB()` → term/grace/kill. Reuses `specToModel`, so a trial and the save that
follows interpret `proxy: 5800` identically. A failed command returns **200 with the
transcript**, not a 4xx — the failure IS the answer, and an error status would discard the
logs saying why. 6 tests cover the admission invariants.
**next:** stream the transcript (today it returns as one document when the run ends — fine for
curl, poor for a 90 s cold load being watched); then the add-model form itself, with
"Trial" beside "Save" and the result prefilling `ramUsage`/`upstream`/`maxConcurrent`.
**assumption made:** a trial is registered `persistent: true` so unrelated traffic cannot kill
a run halfway. Safe only because it reserves nothing but FREE memory (never evicts), so it
displaces nothing by holding it; `trialTTL` (10 min) is what bounds the harm. Revisit if
trials start being left open.
**DECIDED (USER, 2026-08-04): a trial reserves only if it FITS — never evicts.** On a full box
it refuses with "unload something first". A trial is an experiment; it must not be able to
take down a warm production backend.
**risks:** ✅ (1) registered in `m.procs` under `trial:<id>` so `ReconcileAgent` adopts rather
than reaping it past the 60s grace (`reconcile.go:71`); ✅ (2) `trialTTL` + a deferred teardown
on every exit path, so a closed tab cannot strand the reservation; ✅ (3) one trial per server,
enforced in `admitTrial`; ◻ (4) it widens the existing RCE surface from config-authoring to a
dashboard button — same admin-token gate, unchanged, but stated rather than discovered.
**blocking decisions (USER):** none outstanding.
**optional extensions (out of scope):** re-probe/resize an already-enrolled server from a live
`GET /agent/v1/capacity` (would have auto-repaired the osx double-count, and would track a
`iogpu.wired_limit_mb` the operator changes later); trial an A/B pair of cmd strings and diff
their banners.

### ◻ Fix the wait estimate *(was mis-numbered P15b — git's P15 is bench)*

The measurement trees this rests on (retry promises, utilization, service-time distribution)
are archived in `done.md` § Dashboard & observability. **Read the censoring note there before
validating any new estimator against `realWaitMs`.**

**Reframed 2026-08-03 by the first 30 min of retry-promise data — the original premise was
WRONG, and is recorded here so it is not re-derived.**
- **What I predicted:** N callers rejected in the same second all get the SAME number, all return
  in the same instant — a self-inflicted thundering herd — fixed by a promise ledger of phantom
  waiters plus staggering.
- **What 18 real promises showed:** no clustering (told-values ranged 2s–14s, since `ewmaDwell`
  tracks prompt size on a single-slot 27B); **no bursts at all** — every one was `queue-timeout`,
  not a single `rejected`, so `maxQueueDepth` is never reached on this box and the constant-promise
  path the herd argument rested on is not exercised; **zero `early`**, one `gone`. And the estimate
  was **short every single time** — 1.7×–11.6×, median ~4×. The caller (`dun`) retries, is refused
  again, and backs off more patiently than we asked.
- **So the defect is accuracy, not collision.** `rounds × ewmaDwell` badly under-models a queue
  whose dwell varies by prompt size, and the caller's own backoff absorbs the error. Phantom-waiter
  counting addresses a problem this deployment does not have.
- **next:** watch the utilization panel's est-vs-real gap across a wider traffic mix before
  changing the formula — one caller against one single-slot model is not a sample.
- **blocking decision (USER owns):** whether an honest estimate is even wanted. A truthful 25s may
  drive callers off (`gone`) where an optimistic 4s keeps them retrying into a slot that does open.
  That is a product call about what a 429 is FOR, not an arithmetic fix.
- **risks:** dwell EWMA is prompt-size-blind, so any recalibration on this box's traffic may not
  generalize; `keepSoonest` takes the min across a lane walk, so a lane's promise is not
  attributable to one backend.

### ◻ `host.Remote` — the last multi-node step

Everything else in the multi-node ordering shipped: per-server VRAM accounting, live config
reload, the `internal/host` Spawner interface, `Server.Agent` binding, `corrallm agent`,
failure semantics, darwin capacity, and enrollment + the Agents/Config UI. Shape (b) —
full remote control, box1 spawns onto machine 2 — was decided 2026-07-28.

**next** `host.Remote`, integration-testable by running a second agent on another port on box1.
Then: switch the daemon's default config to the managed one and retire the hand-written file.
**❓ blocking decision (USER) — ONE, and it is `open-questions.md` #1:** agent lease self-reap
on/off and its TTL. An agent that loses its primary but stays up keeps its backends running
(`internal/agent/server.go:307` names this an open decision in so many words). The primary side
is already settled and shipped — no self-reap, adoption reconciles on heartbeat — but the agent
side is not. Answer it before `host.Remote`, not now.

**✅ Transport trust — RESOLVED 2026-08-24, and it was already answered in the code.** The agent
executes arbitrary shell strings because that is its function: the primary sends `sh -c` strings
and the agent runs them. `internal/agent/wire.go:14` states the position and the mitigation —
*"a remote-code-execution surface by design, and a token is required unless one is explicitly
waived. Treat exposing it exactly as you would treat exposing a shell."* Enforced at
`server.go:110` (`agent token required`).
There is no new trust to grant: corrallm's config already carries `cmd:` strings it execs
locally, so the agent widens the *reach* of that trust to a second box, not its kind. Accepted as
designed. **The standing rule that follows from it:** never expose an agent port anywhere you
would not expose a shell, and never waive the token outside a test.

**◻ Whether to spike `proc_pid_rusage`'s `ri_phys_footprint`** for real per-process measurement
on darwin — a task, not a decision. Today the Mac declares `noProcessMemory: true` and `ramUsage`
becomes authoritative there, with validate-time enforcement so a model omitting it is an error
rather than a box that silently serves one model at a time. That is a working fallback; the spike
would only improve it. Not blocking.

**Design + the full shipped ordering** (shape (a) vs (b), the enrollment/agent/darwin/failure
steps, box2's unified-pool decision and the re-enrol repair path, and the agent-addressing rule
that makes `Server.Agent` a LIST of endpoints) is archived in `done.md` § Multi-node. **One thing
there is a live trap:** `config.IsLocalHost`'s "a private-LAN address is not local" doc comment is
already wrong under this topology — the predicate is still correct, the comment is not.

### ◻ OSS follow-ups (not blockers)

- Auth multi-user accounts/roles + token rotation — today is a single shared admin token.
- Rename the `WattsPerToken` cost fields to `WhPerToken` (the values are already Wh/token;
  the name is the only thing wrong).

---

## 7. Known gaps in shipped code

Resolved decisions and closed gaps are in [`plan/done.md`](done.md); decisions still needing
you are in [`plan/open-questions.md`](open-questions.md). What follows is only what is still
true and still costs something. Optional extensions and out-of-scope items live in
[`plan/icebox.md`](icebox.md).

### Known gaps — shipped and live with these

- ✅ ~~**`/m/<name>/activity` is a route that can never render.**~~ Deleted 2026-09-05. It was a
  full page (the shared activity table scoped to the model, with `?placement=` narrowing) that
  `ModelConsole` never rendered — no `<Outlet/>` — so the URL resolved and silently showed the
  parent's Info tab, and nothing in the UI linked to it. Deleted rather than wired up: the model
  page's own Usage tab answers the same question, and Traffic now answers it for any window. A URL
  that replies with the wrong page is worse than a 404.
- ✅ ~~**Every remote model except the three anthropic ones carries `type: chat`, an
  ENERGY-priced type.**~~ **Closed 2026-09-26 by P36b (§6), and no config change was needed.**
  The gap was real — 7 openrouter requests costed at 13,352 processed × 0.00005 Wh + 2,155
  generated × 0.0013 Wh = 3.469 Wh × $0.14/kWh = **$0.000486** of this box's electricity for
  work done on OpenRouter's hardware — but the fix this entry named was wrong. These models are
  FREE, so declaring a paid type would have mispriced them in the other direction. They now
  report as a fourth billing kind, `free`, off the `freeTier:` the virtual pool's template
  already puts on every model it contributes; their cost is $0 because that is the price, and
  the comparison prices them ($0.0241 at anthropic-haiku rates) instead of excluding them.
  `unattributed` is back to meaning only a genuine gap: on the live box it is now $0 and holds
  nothing but `local-Qwen3.8-27B`, the entry below. A PAID openrouter model still needs a type
  with `cachedCostFactor` / `processCostFactor` / `generateCostFactor` — but it would no longer
  be silent, because a provider-reported charge above the energy ceiling reverts the row to
  `unattributed` rather than being written off as the phantom.

- **690 of one day's requests are 429s against `local-Qwen3.8-27B`, a model the Swift cutover
  removed from the config.** Every one is a `queue-timeout` on `/v1/chat/completions` from
  `sk-aw4`. The name still resolves far enough to queue and time out, and the rollup can no
  longer say what type priced it (P36 reports the row as `unknown-model`). Whether the caller
  is pinned to a retired name or a fallback list still names it has not been traced.

- **An oversized request body is silently truncated, not refused.** `handleInference` reads
  through `io.LimitReader(r.Body, maxBody)` (64 MiB on the STT routes, 32 MiB elsewhere) and
  never notices that it stopped early, so a 74 MB upload becomes a 67 MB one and the backend
  is handed a file that ends mid-frame. Found while bounding the P35 transcode, which refuses
  over-long audio with a 413 and a number — this path does not. Pre-existing and untouched.

- **`carlsmacbookpro`'s agent is unreachable** (`dial tcp 192.168.1.248:6503: connect: connection
  refused`, observed 2026-09-04). The Hosts page shows it, in the daemon's own words. Same class as
  the known macOS Local Network permission trap; unverified which it is this time.

- **The Overview slowdown card only fires on reuse loss.** Its trigger is still
  `reuseLost >= 0.2 AND meanTime >= 1.33x` (`ui/src/routes/index.tsx` `slowdownFaults`), so a box
  that slowed with its prompt-cache reuse intact — a thermal event under a steady caller — raises
  no card at all. Since 5741a93 the card at least *rates* itself in tg/s and tp/s and no longer
  claims "nothing is broken" when generation speed has fallen, but detecting a bare tg/s drop is a
  second fault that does not exist yet.
- **P30's pages were walked once (Lenny, 2026-09-13, run `tmp/ux-run-is-my-box-working-20260913-193558`,
  daemon 97325f6).** Q3 "do I know what is being asked of me" scored **1 on five of nine steps**.
  Open findings, none yet fixed:
  - ✅ **`sk-aw4` is in `batch` and no screen says what that costs** — fixed. The roster now
    names the callers a higher group outranks, and the key page says it in prose before the
    numbers. Gated on another group actually outranking this one, so the top group's callers
    see nothing: a weight is a ratio, and a group nothing outranks cannot be stopped for one.
    "Can be stopped mid-answer" (the setting) and amber (an event happened) stay separate
    sentences; where the preemption ledger is box-wide the wording says "on this box", never
    "yours".
  - **"1 attached machine is not [serving]" is a remote credential, not a machine** — and
    `/machines` says `all reachable` for both real hosts. The same word means two things on two
    screens. He noted no OB rule covers this and that one is owed.
  - **`/m/$name?tab=usage` has no time picker** — a fixed "Rollup (24h)" only, so the one screen
    scoped to a model cannot be asked about the hour that went wrong.
  - ✅ **`lane` and `rung` as bare labels** — fixed. The object is a **fallback list**, which the
    panel already said in prose two lines under the word it was refusing; `lane` survives only as
    a gloss beside it, per the `placement` precedent, so an operator reading the YAML keeps the
    join. Zero bare `lane`/`rung` labels remain in the product.
    **Correction to an earlier finding:** the `groups.tsx` Reservations column was reported here
    as a `Group` header over `lane` data. It is the reverse — `reservation.go:75` resolves that
    value with `ResolveGroup` and the schema documents it as a priority group, so the HEADER is
    right and the WIRE FIELD is misnamed. Renaming the column would teach a meaning that is wrong
    two panels away. Fixing the field is a server change nobody has made.
  - ✅ **Two screens rendered an empty frame while loading, and tiles asserted a zero they had
    not measured** — fixed. Found by a walk that happened to hit a busy box; reproduced
    deterministically by holding every GraphQL reply 6s in Playwright. Three states now render
    differently: **never asked** = `not in yet`, **asked and no such figure** = `n/r`, **genuinely
    zero** = the number. Deliberately two idioms, not one — `n/r` is settled and a remote provider
    will never report one; `not in yet` may be a number a second later. The same gate also gives a
    FAILED query somewhere to report itself: a dead totals query used to look exactly like an idle
    box.
  - **`box1` carries no status badge** while `carlsmacbookpro` shows `up`; `96%` has no framing.
  - **Setup opens on Providers, not History** — flagged by the same persona that generated OB-11.
    Decided deliberately by the user 2026-09-13; recorded here because the evidence came back.
  - ✅ **Sentences describing a control were clipped mid-word** — fixed as a class, not as
    instances. `Panel`'s subtitle keeps `nowrap`/ellipsis (a one-line bar is what makes a dense
    page scannable, and clipping a LABEL costs nothing because its tail restates its head); a new
    `note` prop carries prose. A sentence truncates asymmetrically — subject first, consequence
    last — so the cut takes the consequence and leaves something that still reads as finished.
    Twelve subtitles moved, not the four a walk happened to photograph. **Enforced by
    `corrallm/subtitle-is-a-label` in `ui/eslint.config.js`, not by a comment** — a comment
    already failed here once (`6906b46` fixed one instance and the class came back). Clipped
    lines across three walks: 5 → 4 → 3; the three that remain are the operator's OWN config
    notes, collapsed behind a visible "Show all notes" button rather than a hover tooltip.
  Also fixed out of this run: the two window-deaf series resolvers (`3f53b56`).
  **Caveat on the run:** the `lenny` agent type did not register from `.claude/agents/lenny.md`,
  so it ran as a general-purpose agent with the definition inlined. The real one gets ONLY a
  `Read` tool, which is what makes "denied the codebase" a fact about its input rather than an
  instruction. It reported reading nothing outside the run directory. Re-run properly before
  treating any of this as a baseline.
- **More tiles on `/traffic` still assert a zero they have not measured.** `RECENT REQUESTS 0`
  (`ActivityLog.tsx`), `TURNED AWAY 0 unanswered · 0 due back` (`TurnedAway.tsx`), and a bare `…`
  from `TrafficWarnings.tsx`. Same defect as the totals strip, same fix available — `NotYet` is
  exported and ready. Left undone because they were outside the branch's file scope.
- **`ProviderDialog.tsx:135` still says "its free models join the … lane automatically"** — now
  inconsistent with the badge one panel away, which the vocabulary sweep could not reach.
- **`refusalMeaning`'s "the key is not accepted" means a PROVIDER credential**, while "key" means
  a caller's API key on `/callers`. One word, two things, pre-existing.
- **The Mac's agent cannot build anything: `cmake` is not on its PATH.** `tools preflight
  llama.cpp --server carlsmacbookpro` reports `BLOCKED, missing: cmake` — with no "(have …)", so
  it is ABSENT, not too old; a direct ssh preflight on the same host finds cmake 4.4.3. Homebrew
  on Apple Silicon installs to `/opt/homebrew/bin`, which a launchd-spawned agent does not
  inherit. Same class as the Local Network permission trap: the agent's environment differs from
  a login shell and nothing surfaces it.
  **The cost is already paid and was invisible:** `rebuild: true` is tool-level, so the Mac is
  enlisted and compiles unattended — it has been trying and failing (`tool_build` row 114,
  `failed`), and its llama.cpp sits at build 10630 against box1's 11065, roughly 435 behind.
  It can RUN what is already installed and cannot build anything new, which is why
  stable-diffusion.cpp had to be installed over ssh rather than through `tools build`.
  Fix is the agent's environment, not the recipes.
- **`PutEntryYAML` and `UpdateNotes` silently discard edits to a provider-authored model.**
  Both write only the folded `c.Models[name]`; for a model under `providers.local.models` the
  AUTHORED block is untouched and the reload that follows rebuilds the folded copy from it.
  `PUT /api/v1/config/notes/model/<name>` returns `{"ok":true,"message":"notes saved"}` and
  changes nothing. `PutEntryYAML` is worse — it leaves the model declared in BOTH places, which
  the next Load refuses as a collision. `UpsertModel` (configedit.go:219) is the only one of the
  three with the write-back branch. **This matters more since 2026-09-21**: every model was just
  migrated to `providers.local.models`, so the broken path is now the normal path, and the YAML
  endpoint was what this session used for every config edit.
- **Every spawned backend is gated on `/health`, which is a llama.cpp assumption.**
  `proc.waitHealthy` (manager.go:2199) requires a 2xx from `<target>/health`. sd-server has no
  such route — its surface is `/v1/…`, `/sdapi/v1/…`, `/`. The model loads perfectly and corrallm
  declares the spawn `StateFailed`, and there is no per-model health-path field to say otherwise.
  Worked around 2026-09-21 with a stdlib shim on the Mac that answers `/health` once `/v1/models`
  does. The cost of the workaround: corrallm measures the SHIM's footprint, not the backend's
  (trial reported 2 MiB), so `ramUsage` must be hand-declared — which is exactly the stale
  hand-typed number the measured-footprint work exists to remove. The fix is a health-path field
  on the model, or upstream adding `/health`.
- **`/v1/capabilities` describes a diarization response that nothing returns.**
  `proxy.go:2300` promises *"a diarizing model additionally returns
  `segments:[{speaker,start,end,text}]` and `num_speakers` alongside the OpenAI `text`"*.
  oidio's own manifest (`internal/server/capabilities.go:73`) says it adds speaker **UUIDs**
  on verbose_json segments plus a stateless `speakers` array of uuid + voiceprint +
  similarity — and `num_speakers` appears nowhere. The manifest is describing an older
  oidio. This matters more than a stale comment: `/v1/capabilities` exists so a client or
  an LLM can build against it without reading code, so a wrong field name there is acted
  on rather than ignored. Checked 2026-09-23 while verifying a candidate replacement
  backend; NeMo-Speech.cpp returns a third shape again (words with an integer `speaker`,
  or textless segments, and never `num_speakers`), so whatever the manifest says next has
  to be true of the backend actually serving, not of the family in general.
- **`ui/` has no test runner.** No vitest, no jest, no `test` script in `ui/package.json` — so
  `slowdownFaults` and every other pure function in the UI is covered by `tsc` and eslint only.
  The DoD's "new behavior has tests" is met on the Go side of a UI change and silently skipped on
  the TS side. Adding a runner is a decision, not a chore: it is the first test dependency the UI
  would carry.
- **P6 known gaps:** (1) swap $ is charged to the load *trigger* only — not amortized across the
  coalesced batch; a load whose trigger loses the ctx race goes unbilled. (2) Over-budget with a
  `queue` stage degrades to back-off (reason `over-budget` + Retry-After), not an internal
  budget-wait — the client retries when the window frees. (3) Usage capture caps at 1 MiB; a
  non-streaming reply larger than that meters as $0 (streaming keeps a rolling tail). (4) `cost`
  share-currency is retrospective (decayed past releases), so in-flight cost is invisible to
  fairshare until release.
- **Test-teardown race**: a held in-flight request can log after `store.Close()` in one test
  (benign warning); revisit if it becomes flaky.
  (3) **`interactiveOrigins` not ported** — llama-swap's browser-origin auto-priority has no corrallm
  equivalent; browser callers land in `default` unless keyed (design choice — priorityGroup is first-class).
  (4) **`queued_ms` is forward-only** — rows predating the column read 0; queue *wait* populates as new
  queued-then-served requests accumulate (rejections + sampled depth are already live).


- ✅ ~~**The qwen 502s need the upstream ~120 s timeout raised.**~~ **No longer observable —
  measured 2026-08-24, 7 days of production traffic.** Three 499s in the window, at 3.6 s, 6.0 s
  and 12.8 s — client cancels, not a 120 s guillotine — and the longest SUCCESSFUL request dwelled
  **4,676 s (78 minutes)**, which no 120 s cap upstream could have survived. Either the front-proxy
  `proxy_read_timeout` was raised or the traffic mix stopped reaching it. P10a's honest reporting
  is what makes this checkable at all: a 499 now means what it says. Reopen only if 499s reappear
  clustered near a round number.

### The activity DB is 5.9 GB, and it is `req_body` — measured 2026-08-24

**Not a leak, and not urgent.** Recording it so nobody re-derives it.

| | |
|---|---|
| database | 5,914 MB, `freelist_count` **0** — no unreclaimed pages, it is all live data |
| `activity` table | 5,635 MB (95% of the file) |
| `req_body` column | **5,330 MB (90% of the file)**; `resp_body` is 242 MB |
| retention | **working** — oldest row is 29.7 days old against a 30 d setting. It has plateaued, not grown |
| disk | 380 GB free of 1.8 T |

**The cap is 256 KiB, not 4 KiB.** `payloadCap` (4 KiB) bounds a captured RESPONSE;
`reqBodyCap` is `256<<10`, raised deliberately so a full agentic request — system prompt + tool
schemas + multi-turn history + tool results — stays VALID JSON and can be replayed in the
console. A 4 KiB truncation left it unparseable and replay degraded to dumping raw text.
Overridable with `CORRALLM_REQBODY_CAP`.

**Where the bytes are:** 23,669 requests in the 64 KiB–1 MiB bucket account for 4,718 MB, and
the largest is 262,172 bytes — exactly the cap. These are agentic turns, where the same
preamble is re-sent every turn and stored in full every time. `dun` on `Qwen3-6-27B-MPT` alone
is 11,391 requests / 2,200 MB. (Traffic splits across `Qwen3-6-27B-MPT` and `local-Qwen3.8-27B`
because activity logs the REQUESTED name and the legacy spelling is an alias — expected, and
already recorded under P22.)

**Measured, not guessed:** per-row gzip on real payloads is **3.8×** — 5,330 MB would become
~1,400 MB. Compressing 200 concatenated rows instead gives 254×, which is not an achievable
column-encoder number but does say where the redundancy lives: **between** rows, not within
them. The same system prompt and tool schemas are stored thousands of times. The proxy already
knows this — P21's cache work measured a 72.3% prompt-cache hit rate and 231.6M tokens served
from cache.

**✅ RESOLVED — payload aging shipped (2026-08-24), 7 days by default.**
`--payload-retention` (`CORRALLM_PAYLOAD_RETENTION`, default 168h, 0 disables) clears
`req_body`/`resp_body` on rows older than the cutoff and KEEPS the row with every metric on it.
Runs in the same 5-minute maintenance tick as the row prune. Full tree in
[`done.md`](done.md) § payload aging.

**Verified against a real copy of the production database**, not a fixture: 57,205 rows cleared,
payloads 5,573 MB → 779 MB, and every aggregate byte-identical — rows 65,617, cost $6.276954,
prompt tokens 1,222,460,967, dwell 522,830,856 ms, cached tokens 1,028,349,212. Second pass
cleared 0 in 72 ms.

**✅ VACUUM run on the live database 2026-08-24** during the same maintenance window as the
deploy, with the daemon stopped so nothing contended for the lock. **5,916 MB → 803 MB**, 6.4 s,
`pragma integrity_check` = ok, and every aggregate identical across the rewrite (rows 65,617,
cost $6.276954, prompt tokens 1,222,460,967, dwell 522,830,856 ms).

`auto_vacuum` stays off, which is the right default: from here the payload prune keeps the file
flat by returning pages to the freelist for reuse, and a full rewrite is only ever needed after
a one-off backlog like this one.

Not taken: compressing the column (~3.8× per row, measured) — the aging removes the same bytes
without a format change or a decompress on read.

### Open decisions the USER owns

**They live in [`plan/open-questions.md`](open-questions.md), and there are four.**
(This table said "three" and listed three while §5 sat unlisted below it — corrected
2026-09-23.)

| # | question | gates | urgency |
|---|---|---|---|
| 1 | Agent lease: self-reap on/off, and its TTL | `host.Remote` (§6) | not yet — answer before that step |
| 2 | Is an *honest* wait estimate even wanted? | the wait-estimate formula (§6) | not yet — gather a wider traffic mix first |
| 4 | Should aw4 ride the `chat` lane? | nothing — the attribution fix is deployed and verified | whenever you like |
| 5 | The remap out: four calls corrallm may not guess (translations, image `url`, realtime format, and whether a model may declare that it diarizes) | P35 contracts 3, 4 and 5 — all unbuilt | not yet — contracts 1 and 2 shipped without them |

§3 (what a CALLER sees) closed 2026-09-11: **closed**, because the dashboard is admin-only and a
caller cannot open it. Answer and evidence in §6.

**Six others were closed on 2026-08-24 by checking the box instead of re-reading the plan.**
The answers and their evidence are recorded in the §6 slices that needed them, not here:
secrets location (P21c), the `discover:` filter (P21c — moot, already deployed), the KLD
reference (P22), gpu1 residency (VRAM slice — settled by 7 days of usage), transport trust
(multi-node — already answered in `wire.go`), and comfort-fill (P9f — never a decision;
it moved to `icebox.md`). P19's thermal tree closed with them and archived to `done.md`.
One known gap closed the same way: the upstream ~120 s timeout is no longer observable.

**The lesson worth keeping.** Six of eight "decisions" had already answered themselves — the
power cap was applied and persistent, the config had migrated, the trust position was written in
the code, the usage data made a four-way policy call a non-contest. A decision list that is not
re-checked against the running system becomes a list of questions nobody needs answered, and it
hides the two that are real.

---

## 8. Deployment (production cutover)

> **Releases (owner, 2026-10-30).** A pushed `v*` tag runs `.github/workflows/release.yml`:
> `make release-dist` → `corrallm-<tag>-{linux-amd64,linux-arm64,darwin-arm64}.tar.gz`
> (corrallm with UI embedded, llm-bench, llm-bench-mcp, README) + `SHA256SUMS`, notes generated
> from commits. Semver; first tag v0.1.0. Windows left out (unverified, see the `agents` target).
> Never run `release-dist` on box1's checkout: `ui-build` rewrites `ui/dist`, the live web root.
> Box1 itself still deploys from source (`bin/deploy`), not from a release.

corrallm **replaced the llama-swap fork on `:8111`** for the live workload.

> **CORRECTION (2026-08-14).** The live config is **`~/.corrallm/config.yml`**, not
> `ml-kit/corrallm.yaml`. ml-kit was refactored to "the llama.cpp builder, nothing else"
> (`b72e7f0`) and no longer holds the deployment. The running command is authority:
> `corrallm serve --config ~/.corrallm/config.yml --web-root <repo>/ui/dist ...`.
> Everything below still describes the deployment correctly except that path.

The deployment lives outside this code repo:
- **the production config** — translated from `ml-kit/llama-swap.yaml`:
  two models (`nomic-embed-text` persistent/preloaded; `Qwen3-6-27B-MPT` sticky), absolute
  llama-server paths, fixed ports (5800/5801), fairshare groups (`aw3`→interactive=10,
  `ragtag`→batch=1, default=5), `scheduler.maxWait 60s`/`maxQueueDepth 8`. Pool budget reflects the
  real RTX 5090 (~32GB): Qwen `gpu0 29.5GB` + nomic `gpu0 1.5GB` (nomic offloads to GPU despite no
  `-ngl`). `commandCosts` are calibrated per type — `chat` (Qwen) vs `embed` (nomic), measured on the
  5090 (§7 gap 2); `/api` is gated by the `home/admin.token` admin token.
- **`ml-kit/bin/run`** — adapted from the llama-swap launcher: builds corrallm fresh from this repo
  (`go build` → repo `bin/corrallm`, gitignored), frees `:8111`, runs `serve` with
  `--health-timeout 600s` (matches llama-swap; Qwen's 220k-ctx cold load is ~66s). Supports
  `--detach` (setsid + `tmp/corrallm.pid`/`tmp/corrallm.log`; stop via `kill -- -$(cat tmp/corrallm.pid)`).
- The dashboard is fronted at **`https://llm.iodesystems.com`** (reverse proxy); SSE verified flowing
  through it (no buffering).
- **Build/run model:** corrallm is build-once-run (no hot-reload — `air` would thrash spawned model
  backends). UI changes are served from `ui/dist` per-request (browser reload picks them up unless a
  new GraphQL op needs the new binary); backend changes need a `bin/run` rebuild+restart.
- **Restart drill:** stop (`kill -- -<pid>`), wait for `:8111`/5800/5801 to free (~10s graceful reap),
  then `bin/run --detach`. Blip: in-flight requests drop, Qwen cold-reloads (~66s).
- **DB / retention:** SQLite at `ml-kit/local/corrallm.db`. Activity is pruned to 30d
  (`--activity-retention`); `lane_samples` to 48h. After the cost calibration, historical `cost_usd`
  was recomputed in place from stored tokens × the new `chat`/`embed` coefficients (one-time backfill,
  stop → backup → `UPDATE` → restart) so the 24h dashboard wasn't stuck on pre-calibration totals.

---

## 9. Capacity-parked (relocated from `~/inflight` 2026-08-04, and again 2026-08-10)

Three items that were sitting on the global shelf because they wait on a machine,
not on a decision. They belong here — the work and the config are both corrallm's.
Resume conditions are kept verbatim so nothing has to be re-derived.

### ⏸ Deploy the hardened Qwen chat template
**waits-on:** systems — the llm host must be quiet.
**check:** `[ "$(nvidia-smi --query-gpu=utilization.gpu --format=csv,noheader,nounits -i 1)" -lt 20 ]`
(exit 0 = ready. Samples ONE instant — observed flipping ready→busy within minutes.)

> **⚠ This check is index-based, and P18 is the reason to distrust that.** `-i 1` names a
> *position*, and the whole finding of P18 was that the nvidia-smi index MOVED onto the new card
> when the 3080 went in — "index is a fine label and a terrible identity". Qwen serves from gpu0.
> Confirm which card `-i 1` is before trusting a ready/busy answer from it, or re-express the
> check against the UUID the pools bind to.

**Check replaced 2026-08-10, because the old one failed CLOSED.** It polled
`http://127.0.0.1:5800/slots`. The port is right — corrallm spawns llama-server
on fixed slots 5800/5801 — but when nothing is bound there, `curl -sf` exits
non-zero on a refused connection and the pipeline reports NOT READY. The idlest
state, no model loaded at all, read as blocked. Observed that day: 5801 held an
embeddings model, 5800 was unbound. corrallm's own `/api/v1/active` on 8111 is
not a substitute — it answers 401, admin token required, and a token does not
belong in a versioned plan.

The served template renders untrusted tool-result content raw, so bytes from any
file an agent reads can inject a chat turn. **Not deployed:** no
`chat-template-file` in `corrallm.yaml` or `local/corrallm.yaml` as of 2026-08-04.

**Evidence (verified, do not re-derive):**
- `<|im_start|>` in content is **1 token**, not 6 — a real frame break, not a lookalike.
- Through **minja** (llama.cpp's own engine, `build/bin/test-chat-template`): stock
  yields turns `[user, assistant, user, SYSTEM, user, assistant]`; hardened yields
  `[user, assistant, user, assistant]`.
- The stock template is byte-identical to the live server's `/props` output — it is
  what actually runs.
- Hardened is a 4-line functional derivative; every structural literal preserved.

**canonical source:** `~/local/src/iodesystems/tool-call-lightly/templates/`, with an
offline suite (`./render-test`) that proves the fix through minja with no model. The
ml-kit copies are a stale duplicate — prefer the project.

**next:** 1) `corrallm features Qwen3-6-27B-MPT` for a baseline · 2) add
`--chat-template-file .../qwen3-27b-heredoc.jinja` to the Qwen entry in
`corrallm.yaml`, restart · 3) `corrallm features` again — **if round-trip fidelity
moved, the swap broke the autoparser: revert** · 4) `probe.py render`.

**risks:** llama.cpp's autoparser derives its parser FROM the template, so a template
change can silently break tool-call parsing. Step 3 is the guard, not a formality.

**UPDATE 2026-08-04 — llama.cpp rebuilt from master (b10273 / `4308a4f03`), and this
changes the risk.** `f5919bf45 chat : add qwen3 specialized parser (#26252)` (2026-08-02)
adds `common_chat_params_init_qwen3_coder`, selected by SNIFFING the template source for
all three of `<tool_call>`, `<function=`, `<parameter=`.

- **No Qwen template file changed upstream** — `models/templates/*Qwen*` is untouched
  across the whole 260-commit range. The change is parse-side, not render-side.
- **All four of our templates match all three literals** — `qwen3-stock`,
  `qwen3-hardened`, `qwen3-27b-stock`, `qwen3-27b-heredoc`. So stock and hardened now
  select the SAME specialized parser. **The risk above shrinks**: swapping templates no
  longer moves you onto a differently-derived parser. Step 3 stays the guard, but the
  failure mode is narrower than when this was written.
- **Every fidelity baseline is now stale as a comparison point.** The
  `corrallm features Qwen3-6-27B-MPT` numbers predate this parser. Re-baseline in
  step 1 rather than comparing against anything recorded earlier.
- **Open question:** the parser is labelled "Qwen3-Coder XML tool calls". Qwen3-6-27B-MPT
  is not a Coder model — it is selected purely by literal sniffing, so this may be a
  MISDETECTION. Its grammar is deliberately lenient in ways that matter (accepts required
  arguments in any order; "Qwen3-Coder models may occasionally omit the `<tool_call>`
  token"). Worth confirming the detection is intended for this model before deploying.

### ✅ Muse Glimmer 30B vs Qwen3-6-27B-MPT — the probe suite (relocated 2026-08-10) → closed 2026-10-02, [`done.md`](done.md)

### ✅ Second compute host: 64 GB MacBook Pro — ENROLLED 2026-08-04 → closed 2026-10-02, [`done.md`](done.md)

