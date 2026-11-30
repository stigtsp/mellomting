# Coding agent integrations

Lists a Mellomting edge's models in a coding agent, with what `/v1/models`
reports of each (see [Model metadata](../docs/OPERATIONS.md#model-metadata)):
context window, output cap, tool calling, image input, and a thinking
switch for models that reason. New models appear without editing the
agent's config.

| Agent | What is installed | Key stored by |
|-------|-------------------|---------------|
| [opencode](https://opencode.ai) v2 | plugin, from this repository | `/connect` |
| [pi](https://pi.dev) | extension (pi package), with `pi install` | `/login` |
| [maki](https://maki.sh) | Lua package in maki's package directory | `maki auth login` |

## Install

```sh
npx github:stigtsp/mellomting --agent opencode https://edge.example
npx github:stigtsp/mellomting --agent maki https://edge.example
pi install git:github.com/stigtsp/mellomting
```

Nothing here asks for the API key; each agent's own login stores it, and
the installer says which command that is.

- **opencode**: adds the plugin to `~/.config/opencode/opencode.json`.
  opencode installs it from GitHub on its next start. Run `/connect`, choose
  the edge (`edge.example` here) and paste your key.
- **pi**: needs no installer. In pi, run `/mellomting https://edge.example`
  (it takes the installer's `--name`, `--id` and `--insecure`), then
  `/login`, choose the edge and paste your key; no restart. `/mellomting`
  alone lists the edges, and `/mellomting remove <id or host>` removes one.
  The list is kept in `mellomting.json` in `~/.pi/agent` (or
  `PI_CODING_AGENT_DIR`). Update with
  `pi update git:github.com/stigtsp/mellomting`.
- **maki**: writes a package to
  `~/.local/share/maki/site/pack/mellomting/start/mellomting`, with a
  `plugin.toml` that lets it reach exactly the listed edges. Run
  `maki auth login mellomting-edge_example` and paste your key. Run the
  installer again after updating this repository; it copies the plugin.

A settings file that is not plain JSON (opencode allows comments) is left
alone, and the entry to add is printed instead. Files the installer
rewrites keep a `.bak` copy.

To try a checkout before pushing it: for opencode, run the installer from
it with `--source "$PWD"`; for pi, `pi install "$PWD"`; maki always uses the
copy the installer writes. Switching back means removing that entry
(`pi remove "$PWD"`), or the agent loads both.

## Ids and several edges

Run the installer again for each further edge (in pi, `/mellomting`
again):

```sh
npx github:stigtsp/mellomting --agent opencode https://work.example --name Work
```

Each edge is its own provider, with its own key stored under the edge's
id. The id is the edge's host, with any port other than the default, and
`.` and `:` spelled `_`: `https://edge.example` is `edge_example`, and
`http://127.0.0.1:8080` is `127_0_0_1_8080`. The provider is
`mellomting-<id>`, so a model is `mellomting-edge_example/<model>`; the
prefix keeps an edge from ever taking the id, and so the stored key, of a
provider the agent already has. The agent shows the host as written, or
`--name`. Changing an edge's id later means logging in to it again.

Adding a host already listed, with or without `/v1`, updates that edge. `--id` names an edge yourself; naming one already
listed replaces it. An id is lower-case letters, digits, `-` and `_`.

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
  `reasoning`. opencode has no such switch for discovered models.
- opencode re-reads the model list every 30 seconds; pi when it refreshes
  its catalog (restart it if a new model is missing); maki when the model
  picker opens.

`server.models_compat` is not needed with these integrations.

## Layout

`shared/edges.js` holds what every integration needs: the edge list, its
checks, the edge flags, and the mapping from model cards. The opencode
plugin, the pi extension (`pi/provider.js`, `pi/command.js` for
`/mellomting`) and the installer import it. The maki plugin is Lua and
ports the card mapping; its tests run it against the same
`shared/testdata` and compare with the JavaScript.

## Test

```sh
node --test contrib/
```

The maki tests run with `lua` or `luajit` on `PATH` and are skipped
without.
