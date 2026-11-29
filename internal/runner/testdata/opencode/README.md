# Recorded opencode event streams

Real `opencode run --format json` output (opencode v2.4.1, opencode Zen models), recorded on
2026-11-29 in a throwaway git repository, for the opencode runner's tests. They replay for free;
re-record them when the event format changes.

| file | model | what happens |
|---|---|---|
| `v2.4.1-edit.jsonl` | `opencode/glm-5.3-flash` | reads `a.txt`, appends a line with the edit tool, answers with a JSON object |
| `v2.4.1-denied.jsonl` | `opencode/glm-5.3-flash` | a `shell` call (`rm a.txt`) denied by the permission config, then a JSON answer |
| `v2.4.1-verify.jsonl` | `opencode/kimi-k3.1-pro` | a reviewer run that answers with a verdict JSON object |

Recorded with `OPENCODE_CONFIG` pointing at:

```json
{"permission":{"edit":"allow","bash":{"*":"deny","cat *":"allow","ls *":"allow"},"webfetch":"deny"}}
```

and `opencode run --standalone --archived --format json --model <model> '<prompt>'`.

Event types seen: `step_start`, `tool_use` (`part.tool`, `part.state.status`
completed/error, `part.state.error`, `part.state.input`), `text` (`part.text`), and
`step_finish` (`part.reason` tool-calls/stop, `part.cost` in USD, `part.tokens` with `input`,
`output`, `reasoning`, `cache.read`, `cache.write`). The bash tool is named `shell` in events;
a denied call is a `tool_use` with status `error` and error `Permission denied: shell`. The
final answer is the last `text` part; there is no JSON-schema flag, so the prompt asks for the
JSON object.
