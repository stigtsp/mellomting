// What the opencode plugin needs from a Mellomting edge, kept free of
// opencode's API so it can be tested on its own.

// The longest model list read: the edge bounds its own, this only stops a
// misconfigured URL from feeding opencode an unbounded one.
export const maxModels = 1024

// edgeURL checks the configured edge address and returns its origin and
// any path prefix, without a trailing /v1. The key is sent to this
// address, so plain http is accepted only for loopback.
export function edgeURL(raw) {
  if (typeof raw !== "string" || raw === "") throw new Error("options.baseURL is required, e.g. https://edge.example")
  let url
  try {
    url = new URL(raw)
  } catch {
    throw new Error(`options.baseURL is not a URL: ${raw}`)
  }
  const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname)
  if (url.protocol !== "https:" && !(url.protocol === "http:" && loopback))
    throw new Error("options.baseURL must be https (plain http only for localhost)")
  if (url.username || url.password || url.search || url.hash)
    throw new Error("options.baseURL must not carry credentials, a query or a fragment")
  const prefix = url.pathname.replace(/\/+$/, "").replace(/\/v1$/, "")
  return { root: url.origin + prefix, api: url.origin + prefix + "/v1" }
}

// edges reads the plugin's options: one edge as { baseURL, name, id }, or
// several as { edges: [...] }. Each becomes its own opencode provider with
// its own /connect key, so ids must differ.
export function edges(options) {
  const list = Array.isArray(options?.edges) ? options.edges : [options ?? {}]
  if (list.length === 0) throw new Error("options.edges is empty")
  const seen = new Set()
  return list.map((edge, i) => {
    const id = edge?.id ?? (list.length === 1 ? "mellomting" : undefined)
    if (typeof id !== "string" || !/^[a-z0-9][a-z0-9-]{0,62}$/.test(id))
      throw new Error(`edge ${i + 1}: id must be lower-case letters, digits and -, e.g. "home"`)
    if (seen.has(id)) throw new Error(`edge ${i + 1}: id "${id}" is used twice`)
    seen.add(id)
    const name = typeof edge.name === "string" && edge.name !== "" ? edge.name : id === "mellomting" ? "Mellomting" : id
    return { id, name, ...edgeURL(edge.baseURL) }
  })
}

// toModels maps a /v1/models answer to the models opencode registers:
// generation and decision models, with what the edge reports of each.
// Embedding models are left out, since opencode would offer them as chat
// models. Anything malformed is skipped rather than guessed at.
export function toModels(body) {
  const data = body && Array.isArray(body.data) ? body.data.slice(0, maxModels) : []
  const out = []
  for (const card of data) {
    if (!card || typeof card.id !== "string" || card.id === "" || card.id.length > 256) continue
    const outputs = card.architecture?.output_modalities
    if (card.type === "embedding" || (Array.isArray(outputs) && outputs.includes("embeddings") && !outputs.includes("text")))
      continue
    // The edge leaves supported_parameters out when no server reported
    // capabilities, as vLLM does not; [] means it reported none. Unknown
    // tools are assumed, opencode's own default, since a coding model
    // without them is of little use and a refusal is visible. Unknown
    // image input is not: an image sent to a text model is lost silently.
    const params = Array.isArray(card.supported_parameters) ? card.supported_parameters : undefined
    const inputs = Array.isArray(card.architecture?.input_modalities) ? card.architecture.input_modalities : []
    const context = Number.isSafeInteger(card.context_length) && card.context_length > 0 ? card.context_length : undefined
    out.push({
      id: card.id,
      type: card.type === "decision" ? "decision" : "chat",
      tools: params ? params.includes("tools") : true,
      vision: inputs.includes("image"),
      context,
    })
  }
  return out.sort((a, b) => a.id.localeCompare(b.id))
}
