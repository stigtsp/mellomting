// opencode plugin: the models Mellomting edges serve, with their context
// limits and capabilities, one opencode provider per edge. `/connect`
// offers each edge by name and stores its key; the plugin lists the edge's
// models with that key and keeps the list current.
//
// It uses only opencode's public plugin API, the same calls opencode's own
// local-server providers make, and has no dependencies.

import { edges, listModels } from "../shared/edges.js"

const pollMs = 30_000
// Until a key is connected there is nothing to list; look again sooner so
// the models appear soon after /connect.
const unconnectedPollMs = 5_000
const timeoutMs = 15_000

// The thinking switch, as opencode's own variants spell it for Qwen and GLM
// on an OpenAI-compatible server: chat_template_kwargs, which vLLM and
// SGLang hand to the chat template. Without a variant the server's default
// applies. Only for models the edge says reason, so /effort is not offered
// where it does nothing.
const thinkingVariants = [
  { id: "none", body: { chat_template_kwargs: { enable_thinking: false } } },
  { id: "thinking", body: { chat_template_kwargs: { enable_thinking: true } } },
]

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
  const providerID = edge.providerID
  const name = edge.name
  const state = { models: [], key: undefined, hash: "[]", failing: false }
  const stop = new AbortController()

  await ctx.integration.transform((editor) => {
    editor.update(providerID, (integration) => {
      integration.name = name
    })
    editor.method.update({ integrationID: providerID, method: { type: "key", label: `${name} API key` } })
    if (edge.apiKeyEnv) editor.method.update({ integrationID: providerID, method: { type: "env", names: [edge.apiKeyEnv] } })
  })

  await ctx.provider.transform((providers) => {
    if (state.models.length === 0) return
    for (const model of providers.get(providerID)?.models.values() ?? []) providers.models.remove(providerID, model.id)
    providers.update(providerID, (provider) => {
      provider.name = name
      provider.activation = "enabled"
      provider.integrationID = providerID
      provider.package = "@opencode/ai/providers/openai-compatible"
      // The key stays with the connection, which opencode applies to
      // requests itself: provider settings are visible to its clients.
      provider.settings = { baseURL: edge.api, provider: providerID, apiKey: "" }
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
        if (item.reasoning) model.variants = structuredClone(thinkingVariants)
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

  const list = (key) => listModels(edge, key, AbortSignal.any([stop.signal, AbortSignal.timeout(timeoutMs)]))

  const apply = async (models, key) => {
    if (stop.signal.aborted) return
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
  const loop = async () => {
    const connected = await refresh().catch(() => true)
    if (!stop.signal.aborted) timer = setTimeout(loop, connected ? pollMs : unconnectedPollMs)
  }
  loop()
  return () => {
    stop.abort()
    clearTimeout(timer)
  }
}
