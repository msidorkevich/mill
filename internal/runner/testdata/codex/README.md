# codex exec --json fixtures

`exec-with-schema.jsonl` is the event stream of `codex exec --json --output-schema <file>`
from codex-cli 0.172.0. It has one JSON event per line:

1. `thread.started`: the session starts; `thread_id` names it.
2. `turn.started`: the model begins a turn.
3. `item.completed` with a `reasoning` item: a reasoning summary.
4. `item.started` with a `command_execution` item: the agent runs a shell command
   (`command`, here through `/bin/zsh -lc`); `status` is `in_progress`.
5. `item.completed` with the same `command_execution` item: the command finished, with its
   `aggregated_output` and `exit_code`.
6. `item.completed` with an `agent_message` item: the agent's answer. With an output schema
   its `text` is the JSON document (here the verdict).
7. `turn.completed`: the turn ends; `usage` holds its token counts. `input_tokens` includes
   `cached_input_tokens`; `output_tokens` excludes `reasoning_output_tokens` when present.

Failures arrive as `{"type":"error","message":...}` and
`{"type":"turn.failed","error":{"message":...}}`.
