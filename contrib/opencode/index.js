// opencode plugin: the models Mellomting edges serve, with their context
// limits and capabilities, one opencode provider per edge. `/connect`
// offers each edge by name and stores its key; the plugin lists the edge's
// models with that key and keeps the list current.
//
// It uses only opencode's public plugin API, the same calls opencode's own
// local-server providers make, and has no dependencies.

import { edges, toModels } from "./models.js"

const pollMs = 30_000
// Until a key is connected there is nothing to list; look again sooner so
// the models appear soon after /connect.
const unconnectedPollMs = 5_000
const timeoutMs = 15_000
const maxBodyBytes = 4 << 20

export default {
  id: "mellomting",
  setup: async (ctx) => {
    const stops = []
    for (const edge of edges(ctx.options)) stops.push(await serve(ctx, edge))
    return () => stops.forEach((stop) => stop())
  },
}

// serve registers one edge as a provider and keeps its model list current;
// it returns the function that stops it.
async function serve(ctx, edge) {
  const providerID = edge.id
  const name = edge.name
  const state = { models: [], key: undefined, hash: "[]", failing: false }

  await ctx.integration.transform((editor) => {
    editor.update(providerID, (integration) => {
      integration.name = name
    })
    editor.method.update({ integrationID: providerID, method: { type: "key", label: `${name} API key` } })
  })

  await ctx.provider.transform((providers) => {
    if (state.models.length === 0) return
    for (const model of providers.get(providerID)?.models.values() ?? []) providers.models.remove(providerID, model.id)
    providers.update(providerID, (provider) => {
      provider.name = name
      provider.activation = "enabled"
      provider.integrationID = providerID
      provider.package = "@opencode/ai/providers/openai-compatible"
      provider.settings = { baseURL: edge.api, provider: providerID, apiKey: state.key ?? "" }
    })
    for (const item of state.models) {
      providers.models.update(providerID, item.id, (model) => {
        model.modelID = item.id
        model.name = item.id
        model.capabilities = {
          tools: item.tools,
          input: ["text", ...(item.vision ? ["image"] : [])],
          output: ["text"],
        }
        if (item.context) model.limit.context = item.context
        if (item.type !== "decision") return
        // Decision models answer on the edge's /v1/systemone.
        model.type = "decision"
        model.package = "@opencode/ai/providers/openai-compatible/decisions"
        model.capabilities.output = ["decision"]
      })
    }
  })

  const connectedKey = async () => {
    const connection = await ctx.integration.connection.active(providerID)
    if (!connection) return undefined
    const credential = await ctx.integration.connection.resolve(connection)
    return credential?.type === "key" && credential.key ? credential.key : undefined
  }

  const list = async (key) => {
    const response = await fetch(edge.api + "/models", {
      headers: { Accept: "application/json", Authorization: `Bearer ${key}` },
      redirect: "error",
      signal: AbortSignal.timeout(timeoutMs),
    })
    if (!response.ok) throw new Error(`${edge.api}/models answered ${response.status}`)
    const text = await response.text()
    if (text.length > maxBodyBytes) throw new Error(`${edge.api}/models answer too large`)
    return toModels(JSON.parse(text))
  }

  const apply = async (models, key) => {
    const hash = JSON.stringify(models)
    if (hash === state.hash && key === state.key) return
    state.models = models
    state.key = key
    state.hash = hash
    await ctx.provider.reload()
  }

  // Keeps the last list through an outage rather than dropping the
  // models, and warns once per outage. The key is never logged.
  const refresh = async () => {
    const key = await connectedKey()
    if (!key) {
      await apply([], undefined)
      return false
    }
    try {
      await apply(await list(key), key)
      state.failing = false
    } catch (cause) {
      if (!state.failing) console.warn(`mellomting: cannot list models from ${edge.api}: ${cause?.message ?? cause}`)
      state.failing = true
    }
    return true
  }

  let timer
  let stopped = false
  const loop = async () => {
    const connected = await refresh().catch(() => true)
    if (!stopped) timer = setTimeout(loop, connected ? pollMs : unconnectedPollMs)
  }
  loop()
  return () => {
    stopped = true
    clearTimeout(timer)
  }
}
