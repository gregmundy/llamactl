# Context budget: parser limits and allocation evidence

Background for the trained-context capping added in v1.9.3 (issue #8, PR #9). The README has the user-facing summary.

## GGUF parsing rules

- For GGUF v2/v3, only `<general.architecture>.context_length` for the declared architecture counts, in any key order, including unfamiliar architectures.
- Signed and unsigned 8/16/32/64-bit integers from 1 through 16,777,216 tokens are accepted. The upper bound is a sanity check, not a model limit.
- Missing, invalid or unreadable metadata gives an unknown limit.
- Header reads stop at 64 MiB, more than 10,000 entries, or arrays nested 8 levels deep.

## Allocation check

Verified in a direct isolated CPU control on Linux x86_64 with `llama-server` b13358 (commit `08c00f2be`), outside llamactl. Flags were `-ngl 0 -np 1 -t 1 --verbosity 4` with `-c 256` then `-c 512`. Paired values follow that order.

| File | Trained tokens | Allocation `n_ctx` | `/props` `default_generation_settings.n_ctx` | CPU KV (MiB) |
| --- | ---: | --- | --- | --- |
| stories260K.gguf | 2048 (`llama.context_length` u32 and `n_ctx_train`) | 256 / 512 | 256 / 512 | 0.16 / 0.31 |
| stories15M-q4_0.gguf | 128 | 256 / 512 | 128 / 128 | 1.69 / 3.38 |

The second model produced an overflow warning. Its slot stayed at 128 in both runs while KV doubled. On this build, slot size alone could underestimate allocation.
