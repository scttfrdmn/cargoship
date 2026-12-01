# Execution contexts

A CargoShip **context** records the operational mode the tool runs in. It never
changes which commands are available: `cargoship help` and shell completion list
every command in every context. Most users stay in `local` and never think about
it. The current context is cached in `~/.cargoship-context` and persists between
sessions.

## The two contexts

| Context | Purpose |
|---------|---------|
| `local` | Local filesystem operations and archive creation (the default). |
| `repl` | Interactive shell mode with command discovery. |

The `agent` context was removed along with the agent/controller runtime in
v0.20.0 ([#340](https://github.com/scttfrdmn/cargoship/issues/340)); it filtered
to commands that no longer exist. The `controller` context was removed at the
same time. If either is still cached in your `~/.cargoship-context`, run
`cargoship context reset`.

## Managing the context

```bash
cargoship context                    # show current context
cargoship context list               # list available contexts
cargoship context switch repl        # switch and cache a new context
cargoship context show               # show current context with details
cargoship context reset              # back to the default (local)
```

`context switch` writes the choice to `~/.cargoship-context`, so it sticks across
sessions until you switch again or `reset`.

## Overriding for a single command

Use the global `--context` flag to override the cached context for one invocation
without changing the stored default:

```bash
cargoship --context repl <command>
```

The flag isn't saved: the next command without it runs in the stored context.
`cargoship --context repl context show` reports both. An unknown context is a
usage error (exit 2) for the `context` commands; other commands log it and run
in the stored context.

`cargoship shell` (with no S3 URL) runs its session in the `repl` context in the
same way, without saving it. A `context switch` typed in the shell is saved.

No environment variable selects a context.

## See also

- Reference: [Configuration & context commands](/reference/commands/config).
