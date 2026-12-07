# MedGemma 2 26B-A4B on Apple silicon (llama.cpp)

Google's MedGemma 2, 26B-A4B variant: a Gemma 4 mixture-of-experts medical
model (26B total / ~4B active, 30 layers, 128 experts top-8, native vision,
128K validated context, thinking mode, tool calling). This setup serves it
with `llama-server` on Metal — the path used for a quality/conversation vibe
check rather than for the cluster's production gateway.

## Checkpoint

`ggml-org/medgemma-2-26B-A4B-it-GGUF` at a pinned revision. Two files:

| File | Size | Purpose |
|---|---|---|
| `medgemma-2-26B-A4B-it-Q8_0.gguf` | 26.9 GB | LM, Q8_0 |
| `mmproj-medgemma-2-26B-A4B-it-BF16.gguf` | 1.2 GB | vision projector |

The GGUF repo is ungated and upstream (ggml-org); the bf16 base
`google/medgemma-2-26B-A4B-it` is gated ("auto" — accept the Google Health AI
Developer Foundations terms), and those terms still apply to the conversion.

Q8_0 is the right default on a machine with this much unified memory: the
quantization loss is negligible, and because only ~4B parameters are active
per token the model is not bandwidth-starved enough for Q4 to be worth it.

## Why llama.cpp and not vLLM

vLLM has no Apple GPU backend, and the spillover-to-CPU path is far slower than
`llama-server` on Metal. llama.cpp has had the `gemma4` architecture since the
Gemma 4 release, the canonical Gemma 4 chat template is embedded in the GGUF,
and `--jinja` + `--reasoning-format` give the two behaviors that matter for a
medical assistant: tool calls and separated reasoning.

## Launch

```bash
llama-server \
  --model  medgemma-2-26B-A4B-it-Q8_0.gguf \
  --mmproj mmproj-medgemma-2-26B-A4B-it-BF16.gguf \
  --alias  medgemma-2-26b-a4b \
  --host 0.0.0.0 --port 9222 \
  --ctx-size 65536 --parallel 2 \
  --n-gpu-layers 999 --flash-attn on \
  --jinja --reasoning-format deepseek \
  --metrics --no-warmup
```

`--mmproj` is required for image input; without it the server still answers
text and rejects images. `--reasoning-format deepseek` moves the
`<|channel>thought` content into `message.reasoning_content`.

### Thinking is on by default

llama-server reports `chat template, thinking = 1` at startup even though the
canonical template's `enable_thinking` default is false. A request with a small
`max_tokens` can therefore return an empty `content` with the whole budget spent
in `reasoning_content`. Disable it per request with:

```json
{"chat_template_kwargs": {"enable_thinking": false}}
```

The variable name is `enable_thinking` — passing `{"thinking": false}` is
silently ignored.

## Measured (M3 Ultra, 80 GPU cores, 512 GB)

- Decode ~84 tok/s, prefill ~424 tok/s (317-token prompt, 900-token answer).
- RSS ~29 GB with a 65K window and two slots.
- Vision, thinking, and tool calling all verified from the GGUF: a public
  chest radiograph produced a methodical read with stated limitations, and a
  vitals tool was called with the correct arguments.

## Admin deployment

`macos/setup-medgemma.yml`, gated on the per-host `medgemma_enabled` var. It
downloads and sha256-verifies both files, renders `~dev/run-medgemma.sh`, and
loads `com.ycluster.medgemma2` as a LaunchDaemon (log:
`/opt/homebrew/var/log/medgemma2.log`). The same play registers the backend
with `local-ai-proxy` on the storage leader:

```bash
ycluster inference add http://<host>.xc:9222 medgemma-2-26b-a4b
```

The gateway health probe reads `/v1/models`, which `llama-server` answers; the
model shows up in `ycluster inference ls` / `status` like any other backend.

## Limitations

- Prometheus does not scrape it yet: the `vllm` and `sglang` discovery jobs
  select by `owned_by`, and llama.cpp reports `llamacpp`. `llama-server` does
  expose `/metrics` when started with `--metrics`.
- No continuous batching or prefix-cache parity with vLLM; `--parallel 2` is a
  fixed slot count.
- Single machine, no tensor parallelism — a 512 GB box is the only way to scale
  it out, and the model is a vibe-check/assistant deployment, not the
  production medical route.
