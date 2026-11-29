# Recorded opencode event streams

Real `opencode run --format json` output (opencode v2.4.1 and v1.19.5, opencode Zen models),
recorded on 2026-11-29 in a throwaway git repository, for the opencode runner's tests. They replay for free;
re-record them when the event format changes.

| file | model | what happens |
|---|---|---|
| `v2.4.1-edit.jsonl` | `opencode/glm-5.3-flash` | reads `a.txt`, appends a line with the edit tool, answers with a JSON object |
| `v2.4.1-denied.jsonl` | `opencode/glm-5.3-flash` | a `shell` call (`rm a.txt`) denied by the permission config, then a JSON answer |
| `v2.4.1-verify.jsonl` | `opencode/kimi-k3.1-pro` | a reviewer run that answers with a verdict JSON object |
| `v1.19.5-edit.jsonl` | `opencode/glm-5.3` | v1.19.5: the same edit run (paths rewritten to `/work`) |
| `v1.19.5-denied.jsonl` | `opencode/glm-5.3` | v1.19.5: the same denied `bash` call |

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

## Differences in v1.19.5

- `opencode run` has no `--standalone` or `--archived` (v2 flags); it has `--dir`, `--pure` and
  `--port`. The recordings used `opencode run --format json --model <model> '<prompt>'`.
- The event types and fields are the same (`step_start`, `tool_use`, `text`, `step_finish`
  with `part.cost` and `part.tokens`); `tokens` also carries `total`.
- The bash tool is named `bash` (v2.4.1: `shell`).
- A denied call is a `tool_use` with status `error` whose error starts with "The user has
  specified a rule which prevents you from using this specific tool call" and lists the rules
  (v2.4.1: "Permission denied: shell").
- The same `OPENCODE_CONFIG` permission format is honoured.
- Credentials live in `~/.local/share/opencode/auth.json` (v2 keeps them in its database), and
  v1.19.5 refuses to open a data directory written by v2 ("Database is not empty and has no
  session table"): the two versions need separate XDG data directories on one machine.

