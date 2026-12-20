# DeepSeek-V4.1-Flash on RTX PRO 6000 / SM120

Status: **SERVING** under the gateway key `deepseek-v4_1-flash`, backed by
the sybil/MoET recipe (`ds41-moet`, port 9219) on every four-GPU node;
`local-ai-proxy` fans out across the fleet, least-loaded. Context cap 512K
(`MAX_MODEL_LEN=524288`).

The Karmic Kraken profile is retained in
`admin/install-deepseek-v41-flash.yml` but is no longer deployed. Its
sections below stay as the reference for that recipe: the R36 image, the
R36-only tokenizer patch for Responses API `input_text`/`output_text` parts,
the 4.7M-token KV pool, and the needle results measured on it.

## Model

`deepseek-ai/DeepSeek-V4.1-Flash-1214` @ `1589ebaad349c28fa53ee02584ff0b48c1728522`
is the deployed checkpoint; the playbook and staging-script defaults point
at it. It is config-identical to the 1017 update
(`deepseek-ai/DeepSeek-V4.1-Flash-1017` @ `1bae0e1088993b9b82de08f59de5be5a34e42170`,
a 2026-10-17 weights update to the 0909 launch model): same architecture
(`deepseek_v41`), config, tokenizer, and prompt format — only weights
differ, plus a vision-tower shard re-layout. ~510 GB on disk (48
safetensors shards). Serving 1214 requires the prompt-encoder override
described under the MoET deploy checklist; 1017 weights run unchanged on
the same image and encoder.

This is **not** a weights-only update of our current DS4
(`DeepSeek-V4-Flash-0731`, model_type `deepseek_v4`). V4.1 is a different
architecture: causal encoder-decoder (20+20 layers, hidden 5120), 384
routed experts, ~183 GiB of Engram n-gram hash tables, and a ViT vision
tower. It requires the B12X kernel fork, not the r16/r10 DSpark images.

## Runtime image

`localinferencelab/vllm:jovian-judgement-community-20260912-r36`
(digest `sha256:23ab683d7ce32083f33c163df7dfe554b59aba75bbae8f5b8e4b5a2ef590209b`).

R36 is the only B12X release receipt-qualified with **both RAM and SSD
Engram**. R37/R38 exist but only qualify RAM Engram, which needs ~189 GiB
of pinned host RAM — more than our candidate host has available. R36's
SSD mode reads Engram rows from local NVMe via io_uring with a bounded
staging buffer.

The 1017 checkpoint shares config with the 0909 launch model the R36
receipt tested, but has not been independently re-run. Qualification is
ours to execute.

R37, R38, and the newer Karmic Kraken profile channel exist; see
[Karmic Kraken upgrade notes](#karmic-kraken-upgrade-notes). R36 stays
deployed until a newer build is qualified with disk Engram on this host.

## Hardware requirements

| Resource | Requirement | Notes |
|---|---|---|
| GPUs | 4× 96 GB RTX PRO 6000 (SM120) | TP4/DCP1; 3 GPUs won't fit the checkpoint |
| NVMe | ≥ 510 GB free for checkpoint + cache headroom | Local SSD, not network FS |
| Host RAM | 64 GiB staging buffer (disk Engram) | ~189 GiB if RAM Engram (not recommended here) |

## Host PCIe P2P path

The current host is in the public "before" state: IOMMU on, no NVreg P2P
registry keys, ReBAR off, and ACS enabled on the GPU root ports. C1 codegen
decode measures 208–250 tok/s. A public Max-Q report moved 237 → 444 tok/s after
`amd_iommu=off` + NVreg P2P keys + reboot, but that costs VFIO GPU
passthrough. Do not apply it to this host. Prefer 0xSero's DS4.1 recipe; if
IOMMU off is required, target the all-passthrough four-GPU host instead. See
[gpu-p2p-iommu.md](gpu-p2p-iommu.md).

## Measured prompt-depth throughput

Single-stream sweep through the gateway on 2026-10-28, using
`inference bench deepseek-v4_1-flash`: 256 decode tokens, warmup enabled,
three repeats, temperature 0, `ignore_eos`, and a unique prefix so every
prompt is a cold prefill (`cached=0`). This is a prompt-length curve, not the
C1 codegen benchmark in [gpu-p2p-iommu.md](gpu-p2p-iommu.md), and it does not
measure concurrent throughput.

| Prompt tokens | TTFT | Prefill tok/s, median [min-max] | Decode tok/s, median [min-max] |
|---:|---:|---:|---:|
| 865 | 0.57 s | 1,517 [1,459-1,545] | 194.8 [93.5-197.0] |
| 3,387 | 0.71 s | 4,753 [4,688-4,808] | 209.8 [195.5-229.2] |
| 13,469 | 1.88 s | 7,180 [6,918-7,278] | 186.0 [112.0-205.9] |
| 53,739 | 5.74 s | 9,363 [9,087-9,467] | 230.8 [206.5-231.1] |

Decode medians stay in the 186-231 tok/s band across prompt depth. Prefill
throughput rises from 1.5k to 9.4k tok/s as the prompt grows, while TTFT rises
from 0.57 s to 5.74 s. The low decode minima on the short and 13k prompts are
individual-repeat outliers; medians are the useful comparison.

## Karmic Kraken upgrade notes (researched 2026-10-25, not applied)

Upstream moved past the per-model R36–R38 entrypoints to a shared profile
runner (`PROFILE=ds41-flash`, `lil-serve`). Latest channel builds as of
this note:

| Image | Digest |
|---|---|
| `ghcr.io/local-inference-lab/vllm:karmic-kraken-beta-20261020` | `sha256:bc48d33ee167fb7675a59889fe0a7fea539bc6700c53cada89284d594a754b54` |
| `ghcr.io/local-inference-lab/vllm:karmic-kraken-20261020` (stable) | `sha256:94887a58d4c003a06cb2d96ee5522eb7cea216838cfdad318076f9a08e2e762c` |

What changes on top of R36:

- **R37**: kernel-dispatch and projection-tile tuning (+17.7% C1 vs a
  public-source control on +6000-VRAM hardware); corrects named reasoning
  budget `high` to 75. RAM-Engram qualification only.
- **R38**: adaptive-verification padded-graph pricing, page geometry
  256/128, corrected speculative-token metrics. Stock-clock matched run
  vs R37: C1 +14.5%, C8 aggregate +36.8%, prefill +0.4%, KV pool
  1.55M → 4.57M. RAM-Engram qualification only.
- **Karmic Kraken beta (2026-09-20/22)**: shared profile runner, wheel-built
  components, CUDA 13.4.1 / PyTorch 2.14. vs saved R38 on Max-Q clocks:
  C1 +8.0%, C8 +7.65%, prefill +2.7%. Component PRs not yet merged
  upstream ([checklist #808](https://github.com/local-inference-lab/vllm/issues/808)).
- **2026-10-20 builds**: DS4.1 server default `top_p` 0.95 → 1.0, matching
  the 1017 model card. The stable build is wheel-built with only native
  smoke and LMCache contract tests qualified; serving performance is
  unqualified.

Migration notes if we move:

- Not a drop-in image bump: `serve-ds41-jovian.sh` is gone. Launch with
  `-e PROFILE=ds41-flash -e HARDWARE_PROFILE=rtx-pro-6000-pcie` and
  re-declare deployment-specific choices: `PORT=9218`,
  `ENGRAM_TABLE_MEMORY=disk`, served name `deepseek-v4_1-flash` (the
  profile default serves `DeepSeek-V4.1-Flash`), plus context/slot
  overrides.
- Profile defaults differ from ours: RAM Engram (needs ~189 GiB pinned),
  32 slots, automatic context. Our host wants disk Engram, and at the
  512K cap the worst-case slot bound is ~9 (see
  [scheduler fairness](#scheduler-fairness)).
- The staged original checkpoint is supported: mount it and pass
  `MODEL=<path>`; the runner detects an HF-layout original directory.
  Dry-check with `--print-config` before recreating the container.
- Optional lossless FP4-CSF repack
  (`local-inference-lab/DeepSeek-V4.1-Flash-1017-lossless-CSF`): +35% KV
  capacity at a measured 1.2–3.5% decode cost for DS4.1. Separate
  download and qualification.
- The Responses API tokenizer patch is upstream now (the KK tokenizer
  accepts `input_text`/`output_text`); drop the bind mount on KK.
- Disk Engram is functionally tested past R36 but has no repeated
  throughput benchmark in R37/R38/KK receipts — their numbers are
  RAM-Engram on different clocks. Any upgrade re-runs the smoke/needle
  suite plus a matched short benchmark against R36 before serving traffic.

## MoET recipe (r21, the deployed backend)

The recipe serving this model, for the same checkpoint, from
`sybil-solutions/local-ai-registry` (0xSero / kacper-daftcode `vLLM-Moet`),
installed by `admin/install-deepseek-v41-moet.yml` as `ds41-moet`. Every
opt-in host is registered under the same `deepseek-v4_1-flash` gateway key,
so the fleet is N MoET engines behind one model id:

- The split is unweighted (least-loaded, ties broken randomly) and roughly
  even across the hosts; every member is the same recipe, so the blend is
  homogeneous.
- MoET's kernels are lossy by design (top-1 agreement 0.974, mean KL 0.0195)
  and its scheduler is the recipe stock shape: long prefills get no
  prefill-compute-share fairness, so concurrent generations stall behind
  them. That is the recipe's trade-off, not a per-host one.
- Benchmark per host, not through the gateway:
  `inference --local bench deepseek-v4_1-flash` on a serving node resolves the
  local backend of that model key. Gateway numbers are a blend of the fleet.
- Retiring one engine means `ycluster inference remove <url>` for its
  backend, not removing the model entry.

| Item | Value |
|---|---|
| launch id | `vllm-moet-deepseek-v4.1-flash-1017-512k-tp4` |
| served checkpoint | `deepseek-ai/DeepSeek-V4.1-Flash-1214` @ `1589ebaa…` (config-identical to 1017) |
| image | `ghcr.io/sybil-solutions/vllm-moet-dsv41@sha256:ef1e28b7…` (r21) |
| runtime | vLLM nightly df3bd094 + sm_120 steps 1-36, DSpark k=7 |
| needs | 4× 96 GB sm_120 in one host with GPU P2P; 47 GB host RAM; 520 GB local NVMe |

The image repository has since published two newer tags: `r21-engram-v3`
(2026-11-12, digest `sha256:21d8fcb5…`, which adds the mmap/worker-pool
`engram_disk_v3` library and a zero-copy shard overlay entrypoint) and
`r40-engram-v3` (2026-12-08, digest `sha256:6ce3edd9…`, vLLM-Moet r40 /
steps 1-61). Neither has been qualified for this deployment yet. Upstream
`kacper-daftcode/vLLM-Moet` has also tagged `dsv41-r41`, `dsv41-r42` and
`dsv41-r43` (2026-12-13/14) in its own GHCR namespace, but those images omit
the disk-Engram layer (they expect the ~189 GiB host-RAM Engram tables) and
still build on the October `nightly-df3bd094` base.

It differs from the Karmic Kraken profile in what it turns on, not in what it
serves: fused decode MoE kernel, FP4 KV record + MXFP4 indexer keys, MXFP8
target `lm_head`, sparse-MLA gather loads, PCIe P2P all-reduce, and an
`engram_disk` layer that reads the Engram tables from the checkpoint on NVMe
instead of pinning ~330 GB of host shared memory. That last point is why it
fits a 125 GiB host at all — and why the model directory must be local NVMe.

Quality is lossy by design (top-1 agreement 0.974 vs a stock-kernel reference,
mean KL 0.0195, needle PASS at 245K and 510K upstream). Every `VLLM_MOET_*`
switch falls back to the stock path when set to 0.

Throughput expectations, from the reference host (125 GiB RAM, PCIe 5.0,
300 W per card, disk Engram — the same shape as our candidate hosts):

- recipe-kit prose sweep: prefill 8k 8,944 / 32k 10,695 / 64k 11,119 tok/s;
  decode C1 137.6, C2 191.7, C3 202.5, C4 263.2, C8 271.7 tok/s aggregate;
  C1 at 32k 73.1 tok/s.
- `fraser_bench` (2,048-token code bench): median 403, undisturbed reps
  557-573 tok/s at 5.4-5.6 accepted tokens per step.

The widely quoted 600+ tok/s figures are a different configuration: an
upstream `fraser_bench` run at 325 W with +5000 MHz memory clock and the
Engram tables in host RAM (189 GiB). Do not quote them for a disk-Engram
host. Decode is power-bound, so record the GPU power limit with any number.

Operationally, the launcher recreates the container on every start, so the
FlashInfer/DeepGEMM/Triton JIT caches must be bind-mounted out (the playbook
mounts `/root/.cache` from the host) — otherwise each restart pays the ~22 min
first-start autotune again. The unit attaches to the existing container the
same way the Karmic Kraken unit does, so a deploy does not bounce inference.

### KV offload tiers and the disk budget

VRAM spillover has two tiers, and both are deployment choices, not engine
defaults:

| Tier | Backing | Size | Set by |
|---|---|---|---|
| primary | pinned host RAM | 8 GiB total across TP4 (the flag is not per rank), LRU | `ds41_moet_kv_offload_gb` |
| secondary | local NVMe | `ds41_moet_kvcache_max_gb` (default 64 GiB) | `ds41-moet-kvcache-prune.timer` |

`--kv-transfer-config` selects `OffloadingConnector` with a
`TieringOffloadingSpec`. Blocks evicted from the GPU prefix cache land in the
CPU tier; every block written there is also written through to the filesystem
tier (16 read / 16 write threads, O_DIRECT, hash-named `.bin` files). A disk
hit is promoted into the CPU tier and then copied to the GPU.
`offload_prompt_only: false`, so decode-phase blocks spill too. On the two
serving hosts that showed up as 6.4 GB and 16.5 GB offloaded, the same byte
count on disk, and 144 MB promoted back on the busier one.

The tier is sized from measured capacity, not from the recipe default. This
model is pure MLA with TP-only parallelism, so the connector keeps one host
copy per block and the offload cost is ~1 KB per token: a full 512K context
occupies ~0.5 GiB. The GPU pool is 8,243,108 tokens (15.7 max-length requests)
built from 10.62 GiB of KV per rank, so 8 GiB of host RAM holds about one
GPU pool's worth of evicted blocks — every block the GPU could still have
cached has a RAM slot — and anything older is a filesystem read at a fraction
of a second, against ~30 s to recompute a 512K prefill. The recipe's 32 GiB is
that same tier four times over, which only buys RAM-resident history beyond
the GPU's own reach.

Two properties of that filesystem tier drive the deployment:

- **It has no quota and no eviction.** Files are dropped only when a short
  read proves corruption and lookups are plain `exists()` probes, so left
  alone the tree grows until the host filesystem fills — on these nodes the
  same LV as the podman store and the checkpoint.
- **It is not part of the container's identity.** In the writable layer it is
  destroyed by the `podman rm -f` the launcher runs on every restart. The
  launcher therefore bind-mounts `ds41_moet_kvcache_dir`
  (`/home/dev/.cache/ds41-moet-kvcache`) at `/srv/kvcache`, and
  `ds41-moet-kvcache-prune.timer` runs `ds41-moet-kvcache-prune` every 10
  minutes to delete the oldest blocks back under the byte budget.

Pruning is a cache trade, not a correctness one: blocks younger than 5 minutes
are never pruned, and deleting a block the engine is about to read is just a
cache miss (the request recomputes). Keep the budget well clear of free space;
offload traffic on these hosts runs at a few GB per hour, so the budget is what
decides whether the cache stays resident or churns.

### Why the tiers stay, whatever the quiet-hour hit rate says

A day of steady traffic showed the tiers doing almost nothing: ~38 GB written
across both hosts and 8.6K prefix tokens served back out of ~36M queried
(0.02%), with every real hit coming from the GPU pool. That is the quiet
baseline, not the design target. The tiers exist for request storms — the same
long prefix arriving from many clients at once, or a retry wave behind a slow
prefill — where a hit replaces seconds of prefill and a miss means queueing
behind it. Do not size them, or retire them, from a day of low reuse.

Size against the slot count instead:

| Scenario | KV in flight | Where it lands |
|---|---|---|
| 8 slots × 512K (current `MAX_NUM_SEQS`) | ~4 GB per wave; the 8.24M-token GPU pool holds ~2 waves | GPU, then the 8 GiB RAM tier (~16 max-length contexts) |
| slots raised to 32 × 512K | ~16 GB per wave | GPU holds half a wave; the RAM tier overflows into disk on every eviction |

So the RAM tier should scale with `MAX_NUM_SEQS × max context × 2`: 8 GiB at
the current 8 slots, more if the slots go up. Raising slots without raising
the tier moves the cache onto NVMe and turns a storm's warm hits into disk
reads.

Note what a storm surplus actually does. A request computes only the tokens it
carries; the KV it can reuse is the prefix from earlier turns, and that prefix
can be in the tiers after the previous turn's blocks were evicted. The
scheduler asks the connector about such a request while it is still queued —
`get_num_new_matched_tokens` runs for any waiting request with
`num_computed_tokens == 0`, and the load is asynchronous — so a promotion
starts before the request is admitted and the disk read overlaps its queue
time. What is never parked in the tiers is KV for tokens that have not been
computed: a first-turn request with no prior history has nothing to load and
only waits.

Preemption is recompute rather than swap: the victim's blocks are freed (and
captured by the connector) and the request returns to the waiting queue with
`num_computed_tokens = 0`, so a surviving copy in the tiers is what saves the
re-prefill.

Raising `MAX_NUM_SEQS` therefore buys storm capacity only for decode-heavy
traffic with short prompts. For long-context storms it buys nothing: prefill is
compute-bound and flat under concurrency on this engine, and the extra slots
just move the same queue from the gateway into the scheduler.

Under storm pressure the engine degrades safely rather than stalling: the
tiering backpressure policy drops *stores* when the filesystem tier is slow or
the primary tier is pinned, which costs a future cache miss and never blocks a
prefill, and reads are unaffected. Watch
`vllm:kv_offload_cpu_cache_usage_perc` (sustained high means transfers are
being dropped), `kv_offload_tiering_active_promotion_jobs`, and the
`vllm:kv_offload_tiering_promotion_latency_seconds` histogram during a burst.

### Measured on our host (first bring-up)

4× RTX PRO 6000 96 GB (Max-Q, 300 W), single socket, IOMMU on, all four cards
Gen5 x16 with peer access `OK` on every pair; 125 GiB host RAM, disk Engram.

| Measurement | Result |
|---|---|
| engine ready after container start | ~7 min (upstream quotes ~22 min for a cold autotune) |
| C1 codegen, 512 tokens, 3 runs | 377 / 406 / 426 tok/s, median **406** |
| conc 4, 512 tokens each | 653 tok/s aggregate, 163-185 per request |
| prefill at 127K prompt | 17,311 tok/s |
| needle at 127K (50% depth) | PASS |
| steady-state VRAM | 91.6 GB per card |
| host RAM in use while serving | 72 GiB used, 52 GiB available |

That is roughly 1.6-1.9× the Karmic Kraken profile's 208-250 tok/s C1 on the
same card model, with the same checkpoint and the same IOMMU-on host. The gap
to the published 557-573 tok/s bench numbers is the untuned upstream
configuration (325 W, +5000 MHz memory, RAM Engram); do not expect it here.

### Published numbers and image revisions

Two different sets of figures are in circulation; ours matches the newer one.

| Source | Prefill | C1 decode | Notes |
|---|---|---|---|
| r13 submission (2026-10-21), same image/flags/300 W as ours | 8.9k / 9.9k / 10.7k / 11.1k at 8k/16k/32k/64k | 137.6 tok/s prose | **measured on a live box**: `LIVE: shared with agent traffic`, swap at 21 GB |
| vLLM-Moet README, served image `-r21` (2026-10-26) | 163K in 8.6 s (~19k tok/s) | prose ~277, code ~796; C8 ~717 prose / ~2,055 code aggregate | measured at **400 W** per card |
| this host, **r21 image** (deployed), 300 W Max-Q cards | 17.7k–18.1k flat to 55k, 17.2k at 127k | 420 tok/s median at 512 tokens, 392 at 2,048 | prefill equal to r13; decode ~2× below the 400 W figures |

So the mismatch is not a version gap. The 9–11k figures are r13, measured on
the *same* image, flags and 300 W power limit we run — but with live agent
traffic sharing the box and the host swapping (21 GB), which the submission
states outright. Its decode shows the same live-vs-idle spread: `fraser_bench`
median 403 tok/s live, 557–573 undisturbed, against our 406 idle. Prefill
landed above that because our box is idle.

r21 then publishes ~19k prefill on an idle box at 400 W, i.e. prefill is
roughly unchanged between the two revisions, and on this host neither is
decode different by more than a few percent (see the Fraser A/B below).

Image revisions (same repository, `ghcr.io/sybil-solutions/vllm-moet-dsv41`):

| Tag | Digest | Stack |
|---|---|---|
| `r13-5d25cff` (deployed here) | `sha256:08f61e680ddab3f1f1b50f92020133c382630f9798ab0ff5729f8931a604f82d` | vLLM-Moet `5d25cff`, steps 1-28 |
| `df3bd094-r21` (deployed) | `sha256:ef1e28b719025690e24f0d6406b34cbe1a32c50ec7bbba2dc7358a0048c81a4a` | vLLM-Moet `b0dc737`, steps 1-36 |
| `r21-engram-v3` (published 2026-11-12) | `sha256:21d8fcb5deb6b23ce9ce1eefe73c2abe955f356327a9821688d8cfced088910c` | vLLM-Moet `b0dc737`, steps 1-36, `engram_disk_v3` + overlay |
| `r40-engram-v3` (published 2026-12-08) | `sha256:6ce3edd9d7f49aa231ca580bcb7c2cc5f18b9b3df3696617180bd1349cc4819b` | vLLM-Moet `2471c10`, steps 1-61 (r40), `engram_disk_v3` + overlay |

r21 adds switches the r13 recipe does not set: `VLLM_MOET_P2P_AR_FUSED_MAX_ROWS=8`
(8, not 16), `VLLM_MOET_P2P_AG=0`, `VLLM_MOET_DFLASH_PREP_GROUPS=1`,
`VLLM_MOET_CANDIDATE_DET_TOPK=1`, `VLLM_MOET_SWA_DECODE_BUILD=1`,
`VLLM_MOET_MOE_TOPKSUM_ADD=1`, `VLLM_MOET_SWA_DRAFT_BUILD=1`, plus
`--gpu-memory-utilization 0.92` and a JIT-cache mount at `/root/.deep_gemm`
alongside `/root/.cache`. It also carries deterministic MoE output above 8
rows (`B12X_DYNAMIC_DETERMINISTIC_OUTPUT=1`), which matters for repeatable
agent runs. The registry later published its r21 launch
(`vllm-moet-deepseek-v4.1-flash-1017-512k-tp4-r21`, 2026-11-12) with
`engram_disk_v3`, DSpark k=5, 16 slots and 32 GiB CPU KV; the playbook
predates it and follows the r21 image README (DSpark k=7, 8 slots, 8 GiB).

r40-engram-v3 carries vLLM-Moet r22–r40: the sequence-parallel pipelined
prefill (`PREFILL_PIPE=2`), BF16 sparse-MLA prefill, cubit SASS attention
(`v43c`/`v46`) and fast prefill MoE kernels, fused `wo_a` MXFP8 GEMV/quant,
VMM scale compression, and Wave-2 P2P all-reduce. Upstream r41–r43 add
repaired zero-`CCTL.IVALL` `fc2` SASS schedules, relaxed spin-polls, a FIFO
ticket lock and `CUDA_DEVICE_MAX_CONNECTIONS=32`, but are not built in the
sybil image family. None of them ships the post-2026-11-28 prompt encoder;
all still pin `nightly-df3bd094`, so the override below remains required.

### Prefill and decode by depth (measured, client on the serving node)

`inference --local bench <model>` (on the serving node; `--local` reads the
gateway registry and asserts this host serves the model) — 2 repeats, 128
decode tokens, cold prompts:

| Prompt tokens | TTFT | Prefill tok/s | Decode tok/s |
|---:|---:|---:|---:|
| 6.9k | 0.39 s | 17,673 | 294 |
| 13.8k | 0.78 s | 17,650 | 278 |
| 27.5k | 1.52 s | 18,115 | 326 |
| 55.0k | 3.04 s | 18,103 | 330 |

(r21; the r13 run on the same harness gave 17.8k/17.9k/18.2k/18.1k prefill and
335/297/303/307 decode, i.e. the two revisions are indistinguishable here.)

The cards are **power-bound**: during decode all four sit at 288-300 W of a
300 W limit, and the hardware ceiling is 325 W. The r21 figures of ~277 prose
and ~680-796 code tok/s were taken at 400 W on full-power cards, so they are
not reachable on a Max-Q part; treat them as a different SKU's numbers.

A 127k prompt measured 17.2k tok/s end to end (r21; 17.3k on r13), so the rate holds with depth:
a cold 500k prefill is roughly half a minute, not the several minutes the
advertised curve implies.

That is ~1.6× the recipe manifest's own prefill sweep (8,944 / 9,937 /
10,695 / 11,119 tok/s at 8k / 16k / 32k / 64k). The manifest notes its
reference box was serving other agent traffic during the sweep, and its
client was not on the node. Treat 9-11k as the number to quote for the
recipe, and this host as measuring above it.

### 1214 checkpoint (measured)

The 1214 weights run through the same recipe and the vendored encoder. Same
harness as the table above (`inference --endpoint http://127.0.0.1:9219 bench
deepseek-v4_1-flash`), 5 repeats, 128 decode tokens, cold prompts:

| Prompt tokens | TTFT | Prefill tok/s median [min-max] | Decode tok/s median [min-max] |
|---:|---:|---:|---:|
| 5.9k | 0.46 s | 12,724 [12,558-13,147] | 199 [166-283] |
| 11.8k | 0.78 s | 14,986 [14,058-15,275] | 224 [169-282] |
| 23.1k | 1.56 s | 14,822 [14,447-15,185] | 268 [197-281] |
| 46.2k | 3.13 s | 14,756 [10,372-15,046] | 157 [117-295] |

A 512-token decode window at 11.8k and 46.2k gives 288 tok/s median at both
depths (prefill 15.4k / 14.4k); the 128-token decode medians are noisy.

Conditions matter for these numbers. With a busy Unreal render VM on the same
host (qemu at ~880% CPU on a 16-core box) the same run gave 5.7-11.1k prefill
and 142-282 decode. The table above is the quiet-host figure, still ~15%
below the 1017 depth table. The measured host's boot NVMe link is at
32GT/s x2 (downgraded from the x4 it negotiates at, ~3.2 GB/s direct read) --
the disk-Engram tables are read over that link on every prefill step, so
treat the delta as host/link-bound until re-measured on healthy hardware.
Peak card power during the run was 240-257 W of the 300 W limit.

Prefill saturates the GPUs, so concurrency buys nothing. Cold 32k prefills,
no shared prefix, two rounds per point:

| Concurrency | requests/s | TTFT | end-to-end |
|---:|---:|---:|---:|
| 1 | 0.64 | 1.51 s | 1.55 s |
| 2 | 0.66 | 2.25 s | 2.93 s |
| 4 | 0.66 | 3.83 s | 4.82 s |

Throughput is flat within noise and TTFT grows linearly: a second or fourth
prefill queues behind the first rather than sharing compute. That also means
a two-prefill fairness run reports a "combined span" that is just the sum of
two serialized prefills -- do not read it as an aggregate rate.

### Fraser bench: r13 vs r21 on this host (300 W)

The authors' own bench (`tools/sm120_perf/fraser_bench.py` and their
`fraser_prompt.txt`, 2,048 output tokens, temperature 0, 5 reps) against
`127.0.0.1:9219`:

| Build | median tok/s | range | accepted/step | steps/s |
|---|---|---|---|---|
| r13 (`5d25cff`) | 550.6 | 516-560 | 5.4 | 101.6 |
| r21 (`b0dc737`), deployed | 566.6 | 540-589 | 5.4 | 104.7 |
| r21 as published (400 W cards) | 680 (best 741) | - | 5.34 | 127.8 |
| upstream r43 greedy, 425 W cards (1214) | 733 (best 811) | - | 5.10 (best 5.61) | 145.0 |
| upstream r43 BRRR, temp 1.0 (1214) | 859 p50 (895 p1) | - | 6.04 | - |

That is what the upstream release history predicts. r18 → r21 is +1.6%
steps/s (125.95 → 127.95 over 20 production reps, outputs bit-identical): the
mHC boundary kernel as a five-CTA cluster, the sparse-MLA XV loads on one
transposed `ldmatrix`, step 36's drafter metadata, and
`P2P_AR_FUSED_MAX_ROWS` 16 → 8. r13 → r18 bundled the launch-reduction steps
30-33 (drafter input prep, DSA candidate blocks on the deterministic top-k,
each SWA builder's decode build, the shared-expert add folded into the MoE
top-k), each worth tens of microseconds on a ~8-10 ms decode step. None of
those is a throughput multiplier, and the upstream README described r13 at
325 W while its 680 tok/s row is 400 W on an idle box.

So "r13 and r21 are within a few percent here" is expected, and the quoted
403 → 680 jump spans measurement conditions (live box, 300 W for the r13
submission) plus one power-limit change, not the kernels alone.

The remaining gap to 680 is step rate, not speculation quality: accepted
tokens per step match (5.4 vs 5.34) while steps/s are 104.7 vs 127.8 (0.82) —
that is what the 300 W cap costs, with all four cards sitting at 288-300 W of
a 300 W limit (hardware ceiling 325 W).

Decode rate on this model is dominated by draft acceptance, so prompts are not
interchangeable: the same r21 build measures 392 tok/s on a generic "write an
LRU cache" prompt, where acceptance is 3.58 tokens/step rather than 5.4.
Compare decode numbers only on a fixed prompt.

Upstream's r43 record (2026-12-14, 1214) reports 859 tok/s C1 on the BRRR
bench (895 p1) and 733–811 tok/s greedy on `fraser_bench`, but on 425 W
Workstation cards with GDDR7 +5000 MHz, GPC +200 MHz, ReBAR 128 GiB and
host-RAM Engram, and its BRRR pass is temperature 1.0. The like-for-like
r21 → r43 gain is ~1.5x, not 3x: ~1.2x from the 300 W Max-Q vs 400 W
Workstation card/host settings (566.6 → 680 on r21), ~1.08x from r21 → r43
kernels and 400 → 425 W (steps/s 127.8 → 145.0, acceptance 5.34 → 5.10),
and ~1.17x from draft acceptance (6.04 vs 5.10 tokens/step on BRRR
temperature 1.0). Compare steps/s and accepted tokens per step on a fixed
prompt; do not compare the 859 number against a 300 W disk-Engram host.

### Fairness on the MoET recipe (measured, client on the serving node)

Run against `127.0.0.1:<port>` on the GPU node, not through the gateway: a
remote client adds the storage-leader hop and the WAN path to every TTFT and
ITL figure. `inference --local fairness <model>` does this: the flag reads the
gateway's etcd registry, asserts the model has a backend on this host, and
talks to it over loopback without a gateway token.

Stimulus: 2 generations (16k context) plus 2 concurrent cold prefills, decode
deadline 10 s, baseline ~59 tok/s and p50 ITL 15.9 ms.

| Step budget | Long-prefill cap | Prefill rate | p50 ITL under prefill | Decode under prefill |
|---:|---:|---:|---:|---:|
| 4096 (stock), r13 / r21 | off | ~20.8k tok/s | 231 ms | 4.3 / 4.4 tok/s (0.07×) |
| 8192 | 4096 | ~7k tok/s | 434 ms | 2.3 tok/s (0.04×) |
| 8192 | 1024 | ~9k tok/s | 136 ms | 7.2 tok/s (0.12×) |

This image schedules a long prefill as its own step, so a running decode
advances about one token per prefill step: decode rate tracks the step's
prefill token count, and every halving of the cap buys decode smoothness by
halving prefill throughput. Raising the budget while capping chunks makes it
worse, not better — the cap and the budget are not independent here.

The Karmic Kraken profile gets 0.71× decode at near-baseline prefill because
its fork has `--prefill-compute-share`, a time-based service-class scheduler.
This image has only `--prefill-schedule-interval` (defer prefill to every Nth
step), which reproduces the same token-per-step dilution rather than
reserving a decode lane. Reproducing the Kraken numbers here needs the fork
patch, not a lower cap.

Practical default: ship the recipe stock shape (4096 budget, cap off). Cap
`LONG_PREFILL_TOKENS` only if smoothest decode matters more than prefill
throughput, and pick it from the table above.

### MoET deploy checklist

1. In private host_vars: `ds41_moet_enabled: true` and `ds41_moet_gpus` set to
   four CDI **GPU-UUID** names (`nvidia-ctk cdi list`). Index names track the
   driver minor number and renumber when cards move between vfio and the host.
2. `admin/setup-gpu-podman.yml` must have run since the last GPU change: it
   emits both index and UUID CDI device names.
3. `admin/install-deepseek-v41-moet.yml --limit <node> -e ds41_moet_autostart=false`
   installs the staging script and the quadlet without starting anything.
4. As dev on the host: `~/bin/ds41-moet-setup.sh --download` (image ~25 GB on
   disk, checkpoint ~510 GB). It also seeds the host JIT caches from the image.
5. Re-run the play without the override, or as dev run `systemctl --user start
   ds41-moet`. First start does the FlashInfer autotune.
6. Qualify: `/health`, `/v1/models`, smoke chat, needletest at 100K/245K, then
   the C1 and conc-8/32 sweep against the Karmic Kraken baseline before
   promoting the gateway key.

### Prompt-encoder override (1214 readiness)

The image's prompt encoder is vLLM's own
`vllm/tokenizers/deepseek_v41.py` + `deepseek_v41_encoding.py`. The deployed
base (`nightly-df3bd094`, 2026-10-20) rejects any added-token spelling in
message text:

```
Message text contains image special token ...; provide images as image
content parts.
```

Upstream fixed this in `6cddaa4dd4` (2026-11-28, "Align with
`deepseek-recipe`: treat special tokens as plain text when part of user
messages"): client text encodes the spelling as ordinary text, assistant
content keeps the eight grounding tokens special, and tool-call arguments go
through the shared parser. That is the encoding contract
`DeepSeek-V4.1-Flash-1214` is written against (same architecture, config and
tensor shapes as 1017; the tokenizer files are byte-identical), and for 1017
traffic the new code takes the same path as the old one whenever no
special-token spelling appears.

No published MoET tag ships the fix — the sybil `r40-engram-v3` image and
upstream `dsv41-r41`/`r42`/`r43` all still pin the October `nightly-df3bd094`
base — so the playbook can vendor the two files over the image's copies
instead of rebuilding:

- `config/ansible/admin/files/ds41-moet-encoder/` holds them verbatim,
  pinned to upstream `e07cf4be9f` (2026-12-07, the last commit touching
  either file); the README there records the sha256s.
- `admin/install-deepseek-v41-moet.yml` installs them to
  `/home/dev/lib/ds41-moet-encoder` when `ds41_moet_encoder_override: true`
  (default false), and the quadlet bind-mounts both files read-only over
  `/usr/local/lib/python3.12/dist-packages/vllm/tokenizers/`.
- Rollback is the host-var plus `systemctl --user restart ds41-moet`; the
  image is unchanged.
- The gate for the swap is the acceptance probe,
  `contrib/inference special <model>`: it sends a message containing the
  image-start spelling, must exit 1 on the old encoder (400) and exit 0 on
  the new one, and redacts the literal from all output. A plain chat plus one
  tool call on 1017 afterwards is the regression check that the unchanged
  path stayed byte-identical.

## Boot and recovery

The runtime spec is a Quadlet, `templates/ds41-moet.container.j2`, installed
to the dev user's `~/.config/containers/systemd/ds41-moet.container`. Quadlet
turns it into a user unit whose ExecStart is
`podman run --rm --replace`, so every start builds the container fresh from
the spec:

- no stale container record to reconcile — the failure mode after an unclean
  shutdown (`podman start` fails with "no such exit code") cannot occur;
- `--rm` means a crashed engine's container is removed, and the exit status
  is what `[Service] Restart=always` acts on;
- `StartLimitBurst=6` per hour bounds a crash loop instead of retrying
  forever.

Run it as the owning user: `systemctl --user start|restart|status ds41-moet`.
The distro runs the container without a login session, so linger must stay
enabled for dev (`loginctl enable-linger dev`, which the play ensures); that
user manager is also what gives rootless Podman a delegated cgroup subtree. A
root system unit cannot supervise a rootless container this way — that is why
the earlier `systemd-run --scope` wrapper is gone (the scope survived behind
Podman's pause process and every later start failed with a duplicate
transient unit).

Quadlet is a separate binary from podman: `admin/build-podman.yml` builds
`podman`, `quadlet` and `rootlessport` with `BINDIR=/usr/bin` (quadlet embeds
that path into generated units), and `admin/install-podman.yml` installs
`/usr/libexec/podman/quadlet` plus the podman-{system,user}-generator
symlinks. Without them a `.container` file is silently ignored.

## Files added

- `config/ansible/admin/install-deepseek-v41-flash.yml` — playbook
- `config/ansible/admin/templates/ds41-setup.sh.j2` — image pull + checkpoint stage/verify
- `config/ansible/admin/templates/ds41-start.sh.j2` — manual container launch/update
- `config/ansible/admin/templates/ds41-flash.service.j2` — systemd boot-start unit
- `config/ansible/admin/install-deepseek-v41-moet.yml` — MoET recipe playbook (also installs the KV cache pruner and its timer)
- `config/ansible/admin/templates/ds41-moet-setup.sh.j2` — MoET image/checkpoint staging and JIT cache seeding
- `config/ansible/admin/templates/ds41-moet.container.j2` — MoET Quadlet (the runtime spec)
- `config/ansible/admin/files/ds41-moet-kvcache-prune.py` — filesystem KV tier pruner
- `config/ansible/admin/files/ds41-moet-encoder/` — vendored post-2026-11-28
  prompt encoder (see "Prompt-encoder override" under the MoET deploy
  checklist)

## Scheduler fairness

Chunked prefill shares the engine step with decode. If generation slows while
a long prefill is active, see
[prefill-decode-fairness.md](prefill-decode-fairness.md). The R36 fork exposes
`--prefill-compute-share`, `--prefill-schedule-interval`,
`--long-prefill-token-threshold`, and `--max-parallel-prefills`; its defaults
leave them off. Long-lived requests can also fill every `MAX_NUM_SEQS` slot while
KV usage stays low, which is an admission-queue problem, not a prefill-compute
problem. Bound `MAX_NUM_SEQS` by worst-case KV (`KV pool / MAX_MODEL_LEN`) and
prefer a gateway per-user concurrency cap over a manual ACL deny.

With our 512K cap and 4.7M-token KV pool the worst-case bound is ~9 slots.
The R38/KK qualification's 32 slots pairs with a 131,072-token cap
(32 × 128K ≈ 4.2M ≈ pool); at 512K those slots could demand ~16M tokens.
Keep 4 slots at the 512K cap, or drop the cap to 128K if 32-slot
concurrency is wanted.

### Qualified fairness settings

Benchmarked with the `inference fairness` prefill-containment benchmark
(two cold prefills, generations fully inside them):

```
MAX_NUM_BATCHED_TOKENS=8192
--long-prefill-token-threshold 4096
--prefill-compute-share 0.2
```

These are the `ds41-start.sh` defaults. Measured against the unqualified
baseline (`MAX_NUM_BATCHED_TOKENS=4096`, both fairness flags off):

- waiting generation requests are admitted during long prefills (TTFT 13.5 s
  vs 22 s when queued behind two ~98k-token prefills); the unqualified config
  starves them entirely because a long prefill chunk consumes the whole
  4096-token step budget;
- decode holds 0.71× of baseline throughput and p50 inter-token latency is
  unchanged (0.84×) during full prefill overlap;
- prefill rate stays near baseline (~6700 vs ~7450 tok/s);
- the residual cost is decode tail latency: p95 ITL up to 2.4× baseline while
  a 4096-token chunk is in flight (sub-second stalls). Smaller caps (2048/1024)
  shrink the stalls but cut prefill throughput to 4.1k/2.4k tok/s; 4096 was
  chosen because admission stalls dominate user pain.

Both halves matter: without the cap, an 8192-token chunk consumes the whole
step and reintroduces admission starvation; without the compute share, admitted
decodes collapse to ~1.7 tok/s while a prefill is active. The container env
vars `PREFILL_COMPUTE_SHARE`/`PREFILL_SCHEDULE_INTERVAL` in the R36 image are
inert — pass the CLI flags.

## Deploy checklist

1. In private host_vars, set `ds41_enabled: true` and `ds41_gpus: "<4 CDI indices>"` on the target node.
2. Run the playbook. It installs the setup/launch scripts and the systemd unit, and enables the unit.
3. On the host, as dev: `~/bin/ds41-setup.sh --download` (~510 GB transfer).
4. `~/bin/ds41-setup.sh` to verify revision + config.
5. Start it with `sudo systemctl start ds41-flash` (TP4, disk Engram, port 9218). Use `~/bin/ds41-start.sh` only to recreate/update the container definition.
6. Qualify: `/health`, `/v1/models`, arithmetic smoke, image smoke, ≥100K needle test, tool-call smoke.
7. Soak overnight; check for silent-corruption signatures (the V4.1 SM120 field reports flag FP8 KV scale-layout corruption at ≥100K as the killer).
8. Register with gateway (playbook second play does this on the storage leader) and alert-audit.

## Rollback

The service unit manages the standalone container (`ds41-flash` on port 9218). Existing
`deepseek-v4-flash` (r16) and `deepseek-v4-flash-infernal` (r10) are
untouched. To remove: `sudo systemctl disable --now ds41-flash && podman rm ds41-flash`.
