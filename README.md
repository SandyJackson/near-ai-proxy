<img src="assets/icon.svg" width="64" height="64" alt="">

# near-ai-proxy

A local OpenAI-compatible proxy to [NEAR AI Cloud](https://docs.near.ai/) confidential inference. Before a prompt leaves your machine it verifies that NEAR's gateway and the model run in attested TEEs, and it end-to-end encrypts every request to the attested model key. Point any OpenAI-compatible agent at `http://127.0.0.1:3302/v1`.

It is modelled on [tinfoil-proxy](https://github.com/tinfoilsh/tinfoil-proxy) and built on NEAR's [inference SDK](https://github.com/nearai/inference-sdk) (Go).

## What it checks

For every allowlisted model, at startup and again before each verification expires (default every 48 of 60 minutes):

1. **Gateway**: Intel TDX quote, with TLS pinned to the attested key.
2. **Model replicas**: TDX quote, NVIDIA GPU confidential-computing evidence, and the signed Compose Manager deployment log.
3. **Image provenance**: Sigstore attestations showing that the model node's inference proxy (`nearaidev/vllm-proxy-rs`) and Compose Manager images were built by NEAR's GitHub workflows (`nearai/inference-proxy`, `nearai/compose-manager`). Results are cached on disk by deployment for 7 days.
4. **End-to-end encryption (E2EE v4)**: request and response bodies are encrypted to the attested model key, so NEAR's gateway sees only ciphertext plus metadata (model name, stream flag, sizes, timing).
5. **Receipts**: when enabled, after each successful completion with a completion ID is relayed, the TEE-signed receipt over the request and response hashes is verified and logged.

If any check fails, requests are refused (fail closed), except that `-provenance=log` (`NEAR_PROXY_PROVENANCE=log`) logs provenance failures without blocking.

## Usage

```sh
mise install          # Go 1.27, pinned in mise.toml
go build -o bin/near-ai-proxy .

export NEARAI_API_KEY=sk-...        # or NEARAI_API_KEY_FILE=/path/to/key
export GITHUB_TOKEN=$(gh auth token) # optional; avoids GitHub API rate limits on a cold cache
./bin/near-ai-proxy
```

Then configure your agent:

- Base URL: `http://127.0.0.1:3302/v1`
- API key: anything (the proxy uses its own key)
- Model: `z-ai/glm-5.3-flash`

Other commands:

```sh
./bin/near-ai-proxy verify      # verify and print the verification document; no API key needed
./bin/near-ai-proxy serve -h    # all flags and their environment variables
./bin/near-ai-proxy version
```

Endpoints:

| Endpoint | Purpose |
| --- | --- |
| `POST /v1/chat/completions` | Forwarded, streaming or not, with tool calls |
| `GET /v1/models` | The allowlisted models |
| `GET /verification-document` | Current verification state per model |
| `GET /healthz` | 200 when every model has a current verification, else 503 |

Everything else returns 404. Requests with a non-loopback `Host` header, a foreign `Origin` (or `Sec-Fetch-Site: cross-site`), or a non-`application/json` `Content-Type` on chat completions are refused, blocking DNS-rebinding and cross-origin requests from web pages.

## Limits and trust assumptions

- **Chat Completions only.** E2EE does not cover the Responses API, Anthropic Messages, or multipart uploads, and the proxy refuses rather than downgrade. Recent Codex CLI defaults and Claude Code therefore won't work.
- **NEAR "Confidential TEE" models only.** Incognito (OpenAI, Anthropic, Gemini, Grok) and third-party-attested models are not allowlisted.
- **Plaintext exists inside the model CVM.** E2EE ends in the inference proxy, and the inference engine in the same CVM sees plaintext. NEAR deploys services into model CVMs after boot. The live log for `glm-5.3-flash` shows about 70 deployment actions, including test relays and an OpenTelemetry collector. Provenance covers the inference-proxy and Compose Manager images, not every container that shares the CVM. NEAR documents this: [cvm-compose-files known gaps](https://github.com/nearai/cvm-compose-files).
- **Inference-proxy deployment selection is a heuristic.** The SDK checks only the latest `compose_up` action, which on live nodes is often an unrelated utility. This proxy instead checks the latest deployment of a `proxy-*` service. On shared nodes that may be another model's proxy, so the check may not establish provenance for the proxy serving the requested model.
- **No forward secrecy.** Model keys are long-lived and shared across replicas.
- **Receipts can't block delivery.** They are verified after the response has been relayed, and failures are logged.

## Development

```sh
go vet ./... && go test ./...
NEAR_PROXY_LIVE=1 NEARAI_API_KEY=sk-... go test ./internal/trust -run TestLive   # live smoke test
```

The spec is [#1](https://github.com/SandyJackson/near-ai-proxy/issues/1).
