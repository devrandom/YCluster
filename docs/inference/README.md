# Inference Setups

Per-model / per-hardware deployment runbooks for bringing up an inference
backend that the gateway (`local-ai-proxy`, see
[../operations/inference.md](../operations/inference.md)) can then route to.

Each file documents one verified-working stack: the image/runtime, the
checkpoint, the launch command, the non-obvious flags, and how to verify it
actually produces coherent output (not just a 200). Keep them
deployment-agnostic — no node names, IPs, or account specifics.

## Setups

- [MiniMax-M3 4-bit on RTX PRO 6000 / SM120](minimax-m3-nvfp4-sm120.md) —
  current prod (2026-07): stock vLLM 0.24 + MXFP4 checkpoint + EAGLE3
  spec-decode (117–169 tok/s single-stream), with one auto-derived 3-line
  clamp patch. Stock *NVFP4* paths remain broken on SM120 (MXFP4 is the
  format that works). The retired b12x NVFP4 stack is at
  [../archive/minimax-m3-b12x-stack.md](../archive/minimax-m3-b12x-stack.md).
  Background/investigation: [minimax-m3-design-2026-06.md](minimax-m3-design-2026-06.md)
  (superseded — documents the path that turned out not to work).
- [Nemotron-3 Nano Omni 30B-A3B (NVFP4) on RTX PRO 6000 / SM120](nemotron-3-nano-omni-nvfp4.md)
  — NVIDIA's first-party NVFP4 omni checkpoint on stock vLLM 0.20 (CUDA 13.0),
  TP=1 on a single 96 GB card, co-tenanted with MinerU on the same host/card by
  pinning MinerU to one host-visible GPU and running Nemotron at a lowered
  `--gpu-memory-utilization` so the two share one card without OOM.
- [Qwen3.8-27B abliterated (NVFP4) on RTX PRO 6000 / SM120](qwen38-abliterated-vllm.md)
  — refusal-abliterated Qwen3.8 variant, vendored vLLM 0.29 + FlashInfer image,
  TP=1 with a 64K served window, qwen3_coder tool calling, and the GDN/Mamba
  block limits that constrain `--max-num-seqs` and context length.
- [Inkling 2 Mini 26B-A5.4B (looped NVFP4/MXFP8) on RTX PRO 6000 / SM120](inkling-2-mini-sm120.md)
  — Thinking Machines' looped multimodal MoE on the pinned
  `lmsysorg/sglang:inkling-2-mini` image, TP1/EP1 on one 96 GB card
  (145.8 tok/s Balanced / 150.6 tok/s DSpark single-stream co-tenanted,
  262K context, image + tool use, correct 130K-token needle). Includes the
  KV-pool measurements, DSpark concurrency cap, and reasoning-effort caveat.
- [MedGemma 2 26B-A4B on Apple silicon (llama.cpp)](medgemma-2-26b-a4b-macos.md)
  — Google's Gemma 4 medical MoE (26B total / ~4B active, vision, thinking,
  tool calling) from the upstream ggml-org Q8_0 GGUF + BF16 mmproj, served by
  `llama-server` on Metal (~84 tok/s decode, 65K context). Covers the
  `enable_thinking` per-request toggle and the missing Prometheus discovery.

## Serving operations

- [Prefill/decode fairness on single-backend LLM servers](prefill-decode-fairness.md)
  — why generation slows while a prefill shares the engine step, why long
  requests can fill every admission slot, and which vLLM/SGLang/gateway controls
  apply. Includes the token-share-vs-compute-share measurement pitfall.

## Design / remediation notes

- [Reproducible build of the b12x SM120 vLLM image](b12x-reproducible-build-design-2026-06.md)
  — plan to replace the opaque prebuilt Docker Hub image with one built from
  pinned public sources and hosted in our registry.
- [GLM-5.2 NVFP4 on RTX PRO 6000 / SM120](glm-5.2-nvfp4-sm120-design-2026-06.md)
  — full 744B `nvidia/GLM-5.2-NVFP4` on the b12x stack (same image family as M3,
  stock tool calling), serving on the whole 8-GPU node at PP=2×TP=4 (~2.2×
  prefill vs flat TP=8 on this no-NVLink box). Includes the node-crash incident
  and the retired-REAP history.
- [DeepSeek-V4.1-Flash](deepseek-v4.1-flash.md)
  — new architecture (`deepseek_v41`) alongside the DS4 backend; TP4/DCP1,
  SSD Engram, ~510 GB checkpoint. The deployed backend is the 0xSero/sybil
  MoET recipe (`ds41-moet`), pooled across hosts under one
  `deepseek-v4_1-flash` gateway key: ~400-420 tok/s C1 decode and 17-18k
  tok/s cold prefill measured there, against 186-231 tok/s decode and
  1.5k-9.4k tok/s prefill on the retired Karmic Kraken profile.
- [GPU PCIe P2P: host IOMMU fix vs. 0xSero recipe](gpu-p2p-iommu.md)
  — how to check P2P capability and measure bandwidth, plus sanitized host
  profiles. The DS4.1 host is in the public 237→444 tok/s report's "before"
  state. Prefer 0xSero's recipe; use the all-passthrough host if IOMMU off is
  required. Tracks the unpublished codegen kernel and the Flare runtime too.
- [GLM-5.3-Flash on 2- or 4-GPU SM120 slices](glm-5.3-flash-deploy-2026-08.md)
  — 320B/18B hybrid KDA+sparse-MLA MoE (MIT weights). **Serving via Path A**
  (0xSero SGLang NVFP4 @ TP4/EP4 on 4 GPUs, 1M ctx, ~531 tok/s aggregate @conc 8),
  verified 2026-08-29. 2 GPUs ⇒ only EXL3 TR3 4-bpw fits (non-OSI checkpoint,
  262k ctx).
