# Golden fixtures: agent loop against scripted model APIs

Each directory is one scenario recorded from the reference harness (`FreeHand/src/freehand/runtime`) talking to the
scripted fake services in `FreeHand/tests` (`fakes.FakeResponses`, `fake_providers.FakeChat` / `FakeAnthropic`,
`fake_ws.FakeResponsesWS`). They are the expected-behavior reference for the agent loop, the wire formats and the
session files. No real model API is involved.

## Layout of a scenario

```
<scenario>/
  scenario.json            what the scenario does and how the harness was driven (headless run(), submit()s, run_turn())
                           plus the returned status / summary / exit code
  script.json              the fake service's script entries (as in the fake's docstring; callables are described)
  requests/NNN.json        body of the NNNth HTTP request the harness sent (exact JSON, key order kept)
  requests/NNN.http.json   its path and selected headers (accept, content-type, anthropic-version, user-agent, key)
  responses/NNN.json       what the fake answered to request NNN: {status, content_type, body} or {status,
                           content_type, sse: [{event, data}, ...]} (SSE events in send order)
  session/transcript.json, session/.state/meta.json, session/.state/transcript.last_good.json,
  session/log/journal.jsonl, session/log/result.md, session/log/outputs/*
```

WebSocket scenario (`steer_responses_ws`): `requests/NNN.ws_create.json` / `NNN.ws_steer.json` are the client's
`response.create` / `response.steer` messages; `responses/ws_frames.json` is every server frame in order.

## Scenarios

| scenario | formats | what |
|---|---|---|
| simple_{responses,chat,anthropic} | all 3 | headless, reply without tool call |
| bash_{responses,chat,anthropic} | all 3 | one bash call, then reply (chat: reasoning_content; anthropic: thinking + signature) |
| timeout_responses | responses | `sleep 30` with `timeout_s=1` → `[killed after 1s timeout]` |
| transcript_edit_responses | responses | model rewrites the first user message in transcript.json via bash |
| api_error_last_good_responses | responses | edit leaves an orphan `function_call_output`; HTTP 400 → last_good restored, retried (`max_turns=4`) |
| image_responses | responses | model appends an `input_image` to transcript.json; next request carries it |
| steer_responses_ws | responses (WebSocket) | message queued during a held response → `response.steer`, continuation |
| compaction_{responses,chat,anthropic} | all 3 | opt-in compaction (threshold 2000, keep 200) on a seeded history: summary call, then continuation |
| context_full_responses | responses | HTTP 400 `context_length_exceeded` → status `context_full` |
| interrupt_responses | responses | KeyboardInterrupt at the 2nd of two tool calls; `interrupted()`; next submit |

## Normalization (volatile fields)

All masking happens in `gen/record.py` (`make_masker`) before writing; the stored files are already normalized.

- JSON keys replaced by `"<key>"` wherever they occur: `ts`, `t0`, `t1`, `time`, `started`, `ended`, `mtime`
  (timestamps); `duration_s`, `latency_s`, `model_latency_s`, `elapsed_s`, `wall_s` (durations); `session_id`
  (uuid4); `src_hash` (hash of the runtime sources); `transcript_sha`, `sha` (depend on status lines with elapsed time).
- In every string:
  - session dir → `<SESSION>`, workdir → `<WORK>`, scratch root → `<TMP>`, reference checkout → `<REF>`;
  - `http://127.0.0.1:<port>` / `ws://…` → `<API>` (fake servers bind a random port);
  - `N.N min elapsed` in `[harness] turn …` status lines → `<ELAPSED> min elapsed`;
  - bash tail `[exit N, D.Ds]` → `[exit N, <DUR>s]`;
  - any 32-hex token → `<HEX32>` (the session id, e.g. `prompt_cache_key`);
  - `compaction-NNNN-xxxxxxxx.json` → `compaction-NNNN-<RAND8>.json` (the suffix is `uuid4().hex[:8]`; also applied
    to the archive file name under `session/log/outputs/`).
- Headers: API keys shown as `<KEY:last4>`; `Python/x.y` in user-agent → `Python/<V>`; `x-stainless-*` and other
  transport headers are dropped.
- Not masked (deterministic): token counts, costs, response ids from the fakes, signatures, call ids.

Comparing against these fixtures: apply the same masks to the candidate output, then compare JSON semantically
(request bodies) or byte-for-byte (session files).

## Regenerating

```
cd testdata/golden
uv run --project ../../../FreeHand python gen/record.py            # all scenarios, written here
uv run --project ../../../FreeHand python gen/record.py bash_chat  # one scenario
python gen/record.py --out /tmp/x                                  # elsewhere (path inside WSL on Windows)
```

`FREEHAND_REF` overrides the reference checkout location (default: `../../../FreeHand` from this directory).

Platform: recorded on Linux (WSL Ubuntu). The harness kills timed-out commands with `os.killpg` and runs
`bash -lc`; neither works natively on win32, so on Windows `record.py` re-executes itself inside WSL with
`uv run --project <ref>` (`UV_PROJECT_ENVIRONMENT=~/.fhgolden-venv`; uv taken from PATH or `~/.uvtool/bin/uv`;
`FHGOLDEN_WSL_DISTRO` selects the distro). No harness code is patched.

Generator-side adjustments (outside the harness): `LOGNAME`/`USER` are set to `golden` so the bash tool description
reads `as golden`; `FREEHAND_HOME` points at an empty scratch dir; session scratch is `/tmp/fhgolden/<scenario>`.
The fakes' `send_json` / `send_sse` / `_sse` / `_frame` helpers are wrapped only to record the bytes they send.
`ScriptedResponses` extends `FakeResponses` with `("error", status, payload)` entries (context_full, api_error).

Verification: two consecutive runs produce identical trees (`diff -r`) after normalization.
