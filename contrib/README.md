# Coding agent integrations

`GET /v1/models` lists the public models your Mellomting key can use.
When the proxy reports them, the client also gets context and output limits,
tool support, input modalities, and reasoning support. See [Model metadata](../docs/OPERATIONS.md#model-metadata).

| Agent | What is installed | Key stored by |
|-------|-------------------|---------------|
| [opencode](https://opencode.ai) v2 | plugin, from this repository | `/connect` |
| [pi](https://pi.dev) | extension (pi package), with `pi install` | `/login` |
| [maki](https://maki.sh) | Lua package in maki's package directory | `maki auth login` |
| [Claude Code](#claude-code) | no installer | `ANTHROPIC_AUTH_TOKEN` in the environment |
| [Codex](#codex) | provider and a profile per model, in `~/.codex` | the installer, in `config.toml` |

Use your proxy's address in place of `https://edge.example`.

## opencode

```sh
npx github:stigtsp/mellomting --agent opencode https://edge.example
opencode
```

In opencode, run `/connect`, choose `edge.example` and paste your key. The
models are listed under `mellomting-edge_example`.

The installer adds the plugin, with the edge list, to
`~/.config/opencode/opencode.json` (`XDG_CONFIG_HOME` moves it), and
opencode fetches the plugin from GitHub on its next start. A config that
is not plain JSON (opencode allows comments) is left alone, and the entry
to add is printed instead; a rewritten config keeps a `.bak` copy.

Another edge, or a change to one: run the installer again.

```sh
npx github:stigtsp/mellomting --agent opencode https://work.example --name Work
```

## pi

```sh
pi install git:github.com/stigtsp/mellomting
pi
```

In pi:

```text
/mellomting https://edge.example
/login
```

Choose `edge.example` at `/login` and paste your key; the models appear in
`/model` under `mellomting-edge_example`, with no restart. `/mellomting`
takes `--name`, `--id` and `--insecure` like the installer, alone lists
the edges, and `/mellomting remove edge_example` removes one. The list is
kept in `~/.pi/agent/mellomting.json` (`PI_CODING_AGENT_DIR` moves it).

Update with `pi update git:github.com/stigtsp/mellomting`.

## Environment credentials (pi and opencode)

If a launcher or sandbox provides the key in an environment variable, name
that variable when adding the edge. For pi, run:

```text
/mellomting https://edge.example --api-key-env MELLOMTING_API_KEY
```

For opencode:

```sh
npx github:stigtsp/mellomting --agent opencode https://edge.example --api-key-env MELLOMTING_API_KEY
```

Set the variable in the agent's environment (in the server process for
opencode). The configuration stores the variable name as `apiKeyEnv`.
Saved logins take precedence. Log out of a saved account to switch an edge
to environment authentication.

For unattended pi, write the edge to `mellomting.json` and choose the model
in `settings.json`, both in pi's agent directory:

```json
{ "baseURL": "https://edge.example", "apiKeyEnv": "MELLOMTING_API_KEY" }
```

```json
{ "defaultProvider": "mellomting-edge_example", "defaultModel": "lab/coder" }
```

`pi -p` then lists the edge's models on its first run. `--model` is not
enough on that run: pi looks the name up before it fetches the list.

opencode keeps the plugin version it first installed, and a version without
`apiKeyEnv` ignores it without an error. If you already use the plugin, run
`opencode plugin update`. An entry pinned to a commit or tag needs a newer
ref instead.

## maki

```sh
npx github:stigtsp/mellomting --agent maki https://edge.example
maki auth login mellomting-edge-example
maki
```

`maki auth login` asks for the key without echoing it. In maki the
provider is `mellomting-edge-example`, with `-` where the other agents
have `_`: `maki auth login` rewrites the name it is given that way before
looking it up. An edge whose id has a `-` (a host such as
`edge-lab.example`) gets a short hash on its maki name, so it never
becomes another edge's; the installer prints the name to log in with.

The installer writes a package to
`~/.local/share/maki/site/pack/mellomting/start/mellomting`
(`XDG_DATA_HOME` moves it), with a `plugin.toml` that lets it reach
exactly the listed edges. Run the installer again to add an edge, or after
updating this repository, since it copies the plugin; rewritten files keep
a `.bak` copy.

## Claude Code

Choose a model with tool support on a backend that serves
[Anthropic Messages](../docs/COMPATIBILITY.md#claude-code).
Set `API_KEY` to a Mellomting client key. Replace the host and `lab/coder`
below. Claude Code appends `/v1/messages` to the base URL.

```sh
export ANTHROPIC_BASE_URL=https://edge.example
export ANTHROPIC_AUTH_TOKEN="$API_KEY"
export ANTHROPIC_MODEL=lab/coder
export ANTHROPIC_DEFAULT_HAIKU_MODEL="$ANTHROPIC_MODEL"
export ANTHROPIC_DEFAULT_SONNET_MODEL="$ANTHROPIC_MODEL"
export ANTHROPIC_DEFAULT_OPUS_MODEL="$ANTHROPIC_MODEL"
claude
```

The last three settings direct background tasks and model aliases to
the same public model. Avoid setting a conflicting `ANTHROPIC_API_KEY`.

## Codex

Choose a model with tool support on a backend that streams
[Responses](../docs/COMPATIBILITY.md#codex). Install the provider once
and run one of the profiles it prints. This example uses the public
model `lab/coder` on an edge with the ID `edge`.

```sh
npx github:stigtsp/mellomting --agent codex https://edge.example --id edge
codex -p mt-edge-lab-coder
```

### Using `codex --oss`

The same installation works with `--oss`. Give `--local-provider` the
provider ID and `-m` the public model name, keeping any namespace.

```sh
codex --oss --local-provider mellomting-edge -m lab/coder
```

To run just `codex --oss`, set these top-level keys in
`~/.codex/config.toml` before the first table. Update existing keys in
place. The `model` setting also changes the default outside OSS mode.

```toml
oss_provider = "mellomting-edge"
model = "lab/coder"
```

Custom provider IDs worked with Codex CLI 0.177.4. If your version
only accepts `ollama` or `lmstudio`, use the generated profile.

### What the installer writes

- The installer asks for the key (without echo; or pipe it in), lists the
  edge's models with it, and writes it into `~/.codex/config.toml` as the
  provider's `experimental_bearer_token`. The file is made 0600, and so is
  the `.bak` copy of the one it replaces.
- Each chat model with tools gets a profile,
  `~/.codex/mt-<id>-<model>.config.toml`, with its context window; the
  installer prints their names. Models added to the edge later need the
  installer run again, which also removes the profiles of models it no
  longer lists.
- The provider table is the installer's, from its header to the next
  table; everything else in `config.toml` is left as it was.

`CODEX_HOME` moves `~/.codex`.

## Trying a checkout

To try changes before pushing them, from the checkout:

```sh
node contrib/install.js --agent opencode https://edge.example --source "$PWD"
pi remove git:github.com/stigtsp/mellomting && pi install "$PWD"
node contrib/install.js --agent maki https://edge.example
node contrib/install.js --agent codex https://edge.example --id edge
```

For opencode, `--source` replaces the plugin entry rather than adding a
second; switch back with `--source github:stigtsp/mellomting`. pi keeps
both entries if you skip the `pi remove`, and loads both; switch back with
`pi remove "$PWD"` and `pi install git:github.com/stigtsp/mellomting`.
maki always runs the copy the installer writes.

## Ids and several edges

Each edge is its own provider, with its own key stored under the edge's
id. The id is the edge's host, with any port other than the default, and
`.` and `:` spelled `_`: `https://edge.example` is `edge_example`, and
`http://127.0.0.1:8080` is `127_0_0_1_8080`. The provider is
`mellomting-<id>`, so a model is `mellomting-edge_example/<model>`; the
prefix keeps an edge from ever taking the id, and so the stored key, of a
provider the agent already has. The agent shows the host as written, or
`--name`. Changing an edge's id later means logging in to it again.

Adding an address already listed, with or without `/v1`, updates that edge;
another path on its host is another edge, which needs an `--id` when the
host's own is taken.
`--id` names an edge yourself; naming one already listed replaces it. An id
is lower-case letters, digits, `-` and `_`.

## Behaviour

- The key is sent only to the edge, which must be https. Plain http,
  localhost included, needs `--insecure`, which writes `"insecure": true`
  on that edge; the key then crosses the network unencrypted. maki allows
  plain http only on loopback.
- Embedding models are left out. Decision models are offered only by
  opencode, which sends them to the edge's `/v1/systemone`.
- A model whose server reports no capabilities (vLLM reports none) is
  offered tools, as the agents assume by default.
- The thinking switch is sent as `chat_template_kwargs.enable_thinking`,
  which Qwen and GLM read on vLLM and SGLang, to models whose card lists
  `reasoning`. In opencode it is the `none` and `thinking` variants under
  `/effort`; without one the server's default applies.
- opencode re-reads the model list every 30 seconds; pi when it refreshes
  its catalog (restart it if a new model is missing); maki when the model
  picker opens.
- None of them needs `server.models_compat`.

## Layout

`shared/edges.js` holds what every integration needs: the edge list, its
checks, the edge flags, and the mapping from model cards. The opencode
plugin, the pi extension (`pi/provider.js`, `pi/command.js` for
`/mellomting`) and the installer import it. The maki plugin is Lua and
ports the card mapping; its tests run it against the same
`shared/testdata` and compare with the JavaScript.

## Test

```sh
node --test 'contrib/**/*.test.js'
```

The maki tests run with `lua` or `luajit` on `PATH` and are skipped
without.
