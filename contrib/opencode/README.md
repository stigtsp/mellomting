# opencode plugin

Lists a Mellomting edge's models in opencode v2 with their context limits,
tool calling, image input and decision type, as `/v1/models` reports them
(see [Model metadata](../../docs/OPERATIONS.md#model-metadata)). New models
appear without editing opencode's config.

## Install

```sh
npx github:stigtsp/mellomting https://edge.example
```

That adds the plugin to `~/.config/opencode/opencode.json`, keeping a `.bak`
copy. A config with comments is left alone and the entry is printed for you
to add:

```json
{
  "plugins": [
    { "package": "github:stigtsp/mellomting", "options": { "baseURL": "https://edge.example" } }
  ]
}
```

Then start opencode, run `/connect`, choose the edge (`edge.example`
here) and paste your API key. The models your key may use appear within
seconds. Pin a commit or tag with `github:stigtsp/mellomting#<ref>`.

## Ids and several edges

Each edge is its own provider in opencode, with its own `/connect` key
stored under the edge's id. The id is the edge's host, with any port other
than the default, and `.` and `:` spelled `_`: `https://edge.example` is
`edge_example`, and `http://127.0.0.1:8080` is `127_0_0_1_8080`.
`/connect` shows the host as written. Changing an edge's id later means
connecting it again.

Run the installer again for each further edge:

```sh
npx github:stigtsp/mellomting https://work.example --name Work
```

The config then lists them:

```json
{ "package": "github:stigtsp/mellomting",
  "options": { "edges": [
    { "baseURL": "https://edge.example" },
    { "name": "Work", "baseURL": "https://work.example" } ] } }
```

Running it again for a host already listed, with or without `/v1`, updates
that edge. `--id` names an edge yourself; naming one already listed
replaces it. An id is lower-case letters, digits, `-` and `_`.

In opencode the provider is `mellomting-<id>`, so a model is referred to
as `mellomting-edge_example/<model>`. The prefix keeps an edge from ever
taking the id, and so the stored key, of a provider opencode already has.

## Behaviour

- The key is stored by opencode and sent only to `baseURL`, which must be
  https. Plain http, localhost included, needs `--insecure`, which writes
  `"insecure": true` on that edge; the key then crosses the network
  unencrypted.
- The model list is re-read every 30 seconds; through an outage the last list
  stays, with one warning.
- Embedding models are left out. Decision models are sent to the edge's
  `/v1/systemone`.
- `name` sets what opencode calls the provider (default: the host).

`server.models_compat` is not needed with the plugin.

## Test

```sh
node --test contrib/opencode/
```
