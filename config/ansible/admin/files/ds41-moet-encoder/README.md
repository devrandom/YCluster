# Vendored DeepSeek V4.1 prompt encoder

`deepseek_v41.py` and `deepseek_v41_encoding.py` are vendored verbatim from
upstream vLLM at commit `e07cf4be9f4f1954597f6ec854f293f73e172d3a`
(2026-12-07, the last commit touching either file; `deepseek_v41.py`
sha256 `a65bb2ac…`, `deepseek_v41_encoding.py` sha256 `5f4aaa37…`).

They implement the post-2026-11-28 encoding contract
(`6cddaa4dd4`, "Align with `deepseek-recipe`: treat special tokens as plain
text when part of user messages"): added-token spellings in client text
encode as ordinary text, assistant content keeps the eight grounding tokens
special, and tool-call arguments go through the shared
`parse_tool_call_arguments` helper. The encoder that shipped in the deployed
image (vLLM nightly `df3bd094`, 2026-10-20) instead raises
`BadRequestError: Message text contains image special token …` for the same
input, which is why this override is required for
`DeepSeek-V4.1-Flash-1214`.

The files are model-agnostic and keep the 1017 behaviour on the no-special-
token path (same wrapper protocol, same `encode(prompt,
add_special_tokens=False)` call, new `encode_messages` parameters default to
the old rendering). See the "Prompt-encoder override" section of
`docs/inference/deepseek-v4.1-flash.md` and the acceptance probe
(`contrib/inference special <model>`) used to qualify the swap.
