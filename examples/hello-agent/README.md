# hello-agent

The smallest complete hiveD Agent: a Run that calls a real MCP tool through
the Keeper's Tool Broker and answers with what the tool returned. It is also
what the acceptance test (`make test-acceptance`) runs first.

| File | What it is |
|---|---|
| `hello.yaml` | the Colony `demo`, the MCP Tool `hello-tools` and the Agent `hello` |
| `version-fake.yaml` | an AgentVersion on the built-in `fake` model, which needs no model at all |
| `version-ollama.yaml` | the same on a local model served by Ollama |
| `fake-script.json` | what the fake model answers: call `greet`, then repeat its greeting |
| `tools/` | the MCP server `hello-tools`, with the tools `greet` and `sleep` |
| `Dockerfile` | its image |

## Run it

Start the compose stack with Cells (see `deploy/compose/README.md`) and add
the tool server and the fake script to the Keeper. The acceptance test's
overlay does exactly that, so the shortest path is to use it and keep the
stack afterwards:

```sh
HIVED_ACCEPTANCE_KEEP=1 HIVED_ACCEPTANCE_RUN=TestHelloAgent make test-acceptance
export HIVED_TOKEN="$(cat .gocache/acceptance/token)"
```

Then, with the stack running:

```sh
hived apply -f examples/hello-agent/hello.yaml
hived apply -f examples/hello-agent/version-fake.yaml
hived --colony demo run hello --name hello-1 --input '{"name":"colony"}'
hived --colony demo get run hello-1      # SUCCEEDED, output "Hello, colony!"
hived --colony demo logs hello-1         # the Drone's log
```

The Agent is allowed only the `greet` tool of the server
(`tools[].config.tools`); the model sees it as `hello-tools__greet`.

To use a real model, apply `version-ollama.yaml` instead and point the Keeper
at Ollama with `HIVED_MODEL_BASE_URL=http://<host>:11434/v1` and
`HIVED_MODEL_PROVIDER=ollama`. The model must support tool calls.

## The fake script

`HIVED_MODEL_FAKE_SCRIPT` names a JSON file of scripted replies for the
`fake` model. It is either a list, used for every model name, or an object
keyed by the AgentVersion's `spec.model.name`, with `"*"` for any other name.
The reply is chosen by how many assistant messages the request already holds,
so a resumed Run gets the same continuation; past the end it answers `done`.

Each reply has `content` or `tool_calls` (`name`, `arguments` as a JSON
string), and optionally `delay_ms` (at most 60000) to make it slow. In
`content` and `arguments`, `{{tool.<path>}}` is replaced with a field of the
latest tool result, such as `{{tool.structuredContent.greeting}}` for an MCP
tool or `{{tool.run}}` for the child Run that `spawn_run` started.
