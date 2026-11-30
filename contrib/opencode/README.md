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

Then start opencode, run `/connect`, choose Mellomting and paste your API key.
The models your key may use appear within seconds. Pin a release with
`github:stigtsp/mellomting#v0.1.0`.

## Several edges

Run the installer again with an id for each further edge:

```sh
npx github:stigtsp/mellomting https://work.example --id work --name Work
```

Each edge is its own provider in opencode with its own `/connect` key; the
config then lists them:

```json
{ "package": "github:stigtsp/mellomting",
  "options": { "edges": [
    { "id": "mellomting", "baseURL": "https://edge.example" },
    { "id": "work", "name": "Work", "baseURL": "https://work.example" } ] } }
```

An id must not be one opencode already uses for a provider, such as
`openai`.

## Behaviour

- The key is stored by opencode and sent only to `baseURL`, which must be
  https unless it is localhost.
- The model list is re-read every 30 seconds; through an outage the last list
  stays, with one warning.
- Embedding models are left out. Decision models are sent to the edge's
  `/v1/systemone`.
- `name` sets what opencode calls the provider (default "Mellomting", or
  the id).

`server.models_compat` is not needed with the plugin.

## Test

```sh
node --test contrib/opencode/
```
