// What the opencode plugin needs from a Mellomting edge, kept free of
// opencode's API so it can be tested on its own.

// The longest model list read: the edge bounds its own, this only stops a
// misconfigured URL from feeding opencode an unbounded one.
export const maxModels = 1024

// edgeURL checks the configured edge address and returns its origin and
// any path prefix, without a trailing /v1. The key is sent to this
// address, so plain http is accepted only when insecure says so, loopback
// included: whether a local hop is safe is the operator's call to write
// down, not one to infer from the address.
export function edgeURL(raw, insecure = false) {
  if (typeof raw !== "string" || raw === "") throw new Error("options.baseURL is required, e.g. https://edge.example")
  let url
  try {
    url = new URL(raw)
  } catch {
    throw new Error(`options.baseURL is not a URL: ${raw}`)
  }
  // Checked first, so no message below repeats a password.
  if (url.username || url.password || url.search || url.hash)
    throw new Error("options.baseURL must not carry credentials, a query or a fragment")
  if (url.protocol === "http:" && !insecure)
    throw new Error(`${raw} is plain http, which sends the key unencrypted; use https, or set insecure (--insecure)`)
  if (url.protocol !== "https:" && url.protocol !== "http:") throw new Error(`${raw} is not an http or https URL`)
  const prefix = url.pathname.replace(/\/+$/, "").replace(/\/v1$/, "")
  return { root: url.origin + prefix, api: url.origin + prefix + "/v1" }
}

// An id is letters, digits, - and _: opencode would take any string, but
// the id is also a config key and the first half of a provider/model
// reference, where a dot or colon gains nothing and risks a misreading.
const idPattern = /^[a-z0-9_-]{1,255}$/

// defaultID is an edge's id when none is given: its host and any port
// other than the default, with . and : spelled _, so edge.example.org is
// "edge_example_org" and 127.0.0.1:8080 is "127_0_0_1_8080". A host name
// holds no _, so two hosts never share an id.
export function defaultID(baseURL) {
  let url
  try {
    url = new URL(baseURL)
  } catch {
    return "edge"
  }
  const id = url.host.toLowerCase().replace(/[[\]]/g, "").replace(/[.:]/g, "_")
  return idPattern.test(id) ? id : "edge"
}

// defaultName is what opencode calls an edge when no name is given: its
// host as written, which a name may spell and an id may not; or the id
// when one was given.
function defaultName(baseURL, id) {
  return id === defaultID(baseURL) ? new URL(baseURL).host : id
}

// edges reads the plugin's options: one edge as { baseURL, id, name,
// insecure }, or several as { edges: [...] }. Each becomes its own opencode provider with
// its own /connect key, stored under its id, so ids must differ and should
// not change.
//
// The provider and integration are named mellomting-<id>, never the bare
// id. A bare id could name a provider opencode already has (together,
// say, from together.example), and the plugin would then send the key
// connected for that provider to the edge. No list of opencode's providers
// is complete enough to refuse those; the prefix keeps clear of all of
// them.
export function edges(options) {
  const list = Array.isArray(options?.edges) ? options.edges : [options ?? {}]
  if (list.length === 0) throw new Error("options.edges is empty")
  const seen = new Set()
  return list.map((edge, i) => {
    const url = edgeURL(edge?.baseURL, edge?.insecure === true)
    const id = edge.id ?? defaultID(edge.baseURL)
    if (typeof id !== "string" || !idPattern.test(id))
      throw new Error(`edge ${i + 1}: id must be lower-case letters, digits, - and _, e.g. "home_lab"`)
    if (seen.has(id)) throw new Error(`edge ${i + 1}: id "${id}" is used twice; give one edge another id`)
    seen.add(id)
    const name = typeof edge.name === "string" && edge.name !== "" ? edge.name : defaultName(edge.baseURL, id)
    return { id, providerID: `mellomting-${id}`, name, ...url }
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
