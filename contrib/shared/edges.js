// What every agent integration needs from a Mellomting edge, kept free of
// any agent's API: the edge list, the model cards, and the checks on both.
// The opencode plugin, the pi extension and the installer import it; the
// maki plugin is Lua and ports toModels (contrib/maki/mellomting.lua),
// tested against the same testdata.

// The longest model list read: the edge bounds its own, this only stops a
// misconfigured URL from feeding an agent an unbounded one.
export const maxModels = 1024

// The largest model list read, in bytes, for the same reason.
export const maxBodyBytes = 4 << 20

// edgeURL checks the configured edge address and returns its origin and
// any path prefix, without a trailing /v1. The key is sent to this
// address, so plain http is accepted only when insecure says so, loopback
// included: whether a local hop is safe is the operator's call to write
// down, not one to infer from the address.
export function edgeURL(raw, insecure = false) {
  if (typeof raw !== "string" || raw === "") throw new Error("baseURL is required, e.g. https://edge.example")
  let url
  try {
    url = new URL(raw)
  } catch {
    throw new Error(`baseURL is not a URL: ${raw}`)
  }
  // Checked first, so no message below repeats a password.
  if (url.username || url.password || url.search || url.hash)
    throw new Error("baseURL must not carry credentials, a query or a fragment")
  if (url.protocol === "http:" && !insecure)
    throw new Error(`${raw} is plain http, which sends the key unencrypted; use https, or set insecure (--insecure)`)
  if (url.protocol !== "https:" && url.protocol !== "http:") throw new Error(`${raw} is not an http or https URL`)
  const prefix = url.pathname.replace(/\/+$/, "").replace(/\/v1$/, "")
  return { root: url.origin + prefix, api: url.origin + prefix + "/v1", host: url.host }
}

// An id is letters, digits, - and _: agents would take more, but the id
// is also a config key and the first half of a provider/model reference,
// where a dot or colon gains nothing and risks a misreading. maki's slug
// rules allow exactly these.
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

// defaultName is what an agent calls an edge when no name is given: its
// host as written, which a name may spell and an id may not; or the id
// when one was given.
function defaultName(baseURL, id) {
  return id === defaultID(baseURL) ? new URL(baseURL).host : id
}

// edgeList reads edge settings in either spelling: one edge as { baseURL,
// id, name, insecure, apiKeyEnv }, or several as { edges: [...] }.
export function edgeList(options) {
  if (Array.isArray(options?.edges)) return options.edges
  return options?.baseURL ? [options] : []
}

// edgeOptions is the reverse: one edge written plainly, several as a list.
export function edgeOptions(list) {
  return list.length === 1 ? { ...list[0] } : { edges: list }
}

// edgeFromArgs parses the edge flags shared by the installer and /mellomting.
// explicit says whether --id was given, for withEdge.
export function edgeFromArgs(words) {
  const args = [...words]
  const take = (name) => {
    const at = args.indexOf(name)
    if (at < 0) return undefined
    const value = args[at + 1]
    if (value === undefined || value.startsWith("--")) throw new Error(`${name} needs a value`)
    args.splice(at, 2)
    return value
  }
  const id = take("--id")
  const name = take("--name")
  const apiKeyEnv = take("--api-key-env")
  const at = args.indexOf("--insecure")
  const insecure = at >= 0
  if (insecure) args.splice(at, 1)
  if (args.length !== 1 || args[0].startsWith("-")) throw new Error("give one edge URL, e.g. https://edge.example")
  const baseURL = args[0].replace(/\/+$/, "")
  edgeURL(baseURL, insecure)
  return {
    edge: {
      baseURL,
      ...(id && id !== defaultID(baseURL) ? { id } : {}),
      ...(name ? { name } : {}),
      ...(insecure ? { insecure: true } : {}),
      ...(apiKeyEnv !== undefined ? { apiKeyEnv } : {}),
    },
    explicit: id !== undefined,
  }
}

// edges checks edge settings and returns each edge as an agent registers
// it. Each becomes its own provider with its own key, stored under its
// id, so ids must differ and should not change.
//
// The provider is named mellomting-<id>, never the bare id. A bare id
// could name a provider the agent already has (together, say, from
// together.example), and the integration would then send the key stored
// for that provider to the edge. No list of an agent's providers is
// complete enough to refuse those; the prefix keeps clear of all of them.
export function edges(options) {
  const list = edgeList(options)
  if (list.length === 0) throw new Error("no edge configured: give baseURL, or edges: [...]")
  const seen = new Set()
  return list.map((edge, i) => {
    const url = edgeURL(edge?.baseURL, edge?.insecure === true)
    const id = edge.id ?? defaultID(edge.baseURL)
    if (typeof id !== "string" || !idPattern.test(id))
      throw new Error(`edge ${i + 1}: id must be lower-case letters, digits, - and _, e.g. "home_lab"`)
    if (seen.has(id)) throw new Error(`edge ${i + 1}: id "${id}" is used twice; give one edge another id`)
    seen.add(id)
    const name = typeof edge.name === "string" && edge.name !== "" ? edge.name : defaultName(edge.baseURL, id)
    const apiKeyEnv = edge.apiKeyEnv
    if (apiKeyEnv !== undefined && (typeof apiKeyEnv !== "string" || !/^[A-Za-z_][A-Za-z0-9_]*$/.test(apiKeyEnv)))
      throw new Error("apiKeyEnv must be an environment variable name")
    return { id, providerID: `mellomting-${id}`, name, insecure: edge.insecure === true, apiKeyEnv, ...url }
  })
}

// withEdge returns list with edge added, replacing an edge with the same
// id; an id is written only where it differs from the one the host gives.
//
// Without an explicit id, an edge at an address already listed, http or
// https, keeps that entry's id, so a second run updates the edge rather
// than adding a second provider for it. Of several entries for one
// address, the one without an id of its own is updated. An edge at
// another address with the same id, such as a second path on one host, is
// refused rather than replaced unless explicit says the id was asked for.
export function withEdge(list, edge, explicit = false) {
  const idOf = (e) => e.id ?? defaultID(e.baseURL)
  const address = (e) => edgeURL(e.baseURL, true).root.replace(/^https?:/, "")
  if (!explicit) {
    const listed = list.filter((e) => address(e) === address(edge))
    const kept = listed.find((e) => idOf(e) === idOf(edge)) ?? listed[0]
    if (kept?.id !== undefined) edge = { ...edge, id: kept.id }
    const clash = list.find((e) => idOf(e) === idOf(edge) && address(e) !== address(edge))
    if (clash)
      throw new Error(`id "${idOf(edge)}" is already ${clash.baseURL}; pass --id to name this edge, or --id ${idOf(edge)} to replace that one`)
  }
  return [...list.filter((e) => idOf(e) !== idOf(edge)), edge]
}

// toModels maps a /v1/models answer to the models an agent registers:
// generation and decision models, with what the edge reports of each.
// Embedding models are left out, since an agent would offer them as chat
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
    // tools are assumed, agents' own default, since a coding model
    // without them is of little use and a refusal is visible. Unknown
    // image input and reasoning are not: an image sent to a text model is
    // lost silently, and a thinking switch a model ignores misleads.
    const params = Array.isArray(card.supported_parameters) ? card.supported_parameters : undefined
    const inputs = Array.isArray(card.architecture?.input_modalities) ? card.architecture.input_modalities : []
    const count = (n) => (Number.isSafeInteger(n) && n > 0 ? n : undefined)
    out.push({
      id: card.id,
      type: card.type === "decision" ? "decision" : "chat",
      tools: params ? params.includes("tools") : true,
      reasoning: params ? params.includes("reasoning") : false,
      vision: inputs.includes("image"),
      context: count(card.context_length),
      maxOutput: count(card.max_output_tokens),
    })
  }
  return out.sort((a, b) => a.id.localeCompare(b.id))
}

// readBounded reads a response body as text, failing once it passes
// limit bytes rather than holding whatever the server sends.
export async function readBounded(response, limit = maxBodyBytes) {
  const reader = response.body.getReader()
  const chunks = []
  let size = 0
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    size += value.byteLength
    if (size > limit) {
      await reader.cancel()
      throw new Error("model list too large")
    }
    chunks.push(value)
  }
  return Buffer.concat(chunks).toString("utf8")
}

// listModels reads an edge's model list with key. A redirect is refused,
// so the key goes nowhere but the edge.
export async function listModels(edge, key, signal) {
  const response = await fetch(edge.api + "/models", {
    headers: { Accept: "application/json", Authorization: `Bearer ${key}` },
    redirect: "error",
    signal,
  })
  if (!response.ok) throw new Error(`${edge.api}/models answered ${response.status}`)
  return toModels(JSON.parse(await readBounded(response)))
}
