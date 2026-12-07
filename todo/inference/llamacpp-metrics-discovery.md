# Scrape llama.cpp backends (MedGemma 2 on macOS)

`llama-server --metrics` exposes Prometheus metrics on the model port, but the
`vllm` and `sglang` discovery jobs in `monitoring/templates/prometheus-local.yml.j2`
select backends by `owned_by` from the gateway registry, and llama.cpp reports
`llamacpp`. So `medgemma-2-26b-a4b` is healthy in the gateway and invisible to
Prometheus (no `InferenceModelDown`, no KV/token series).

Options:

- Extend the admin API's `/api/prometheus/targets/<backend>` provider with a
  `llamacpp` selector and add a third scrape job. Cheapest if
  `llama-server`'s metric names are stable enough to be worth a dashboard.
- A static target for the known macOS hosts. Avoids touching the admin API but
  duplicates discovery.

Whichever lands, keep the gateway's `/v1/models` probe as the health source (it
already reports `state=healthy|down` per backend) and alert on that rather than
on scrape absence.
