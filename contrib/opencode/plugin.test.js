// node --test contrib/opencode/
import { test } from "node:test"
import assert from "node:assert/strict"
import { edgeURL, edges, toModels } from "./models.js"
import { withPlugin, configPath, repo } from "./setup.js"
import plugin, { readBounded } from "./index.js"

// An edge's answer, with an embedding and a decision model added.
const edgeList = {
  object: "list",
  data: [
    { id: "qwen3.8-flash-next", object: "model", owned_by: "mellomting", context_length: 262144,
      supported_parameters: ["tools", "reasoning"],
      architecture: { input_modalities: ["text", "image"], output_modalities: ["text"] } },
    { id: "glm-5.3-flash", object: "model", owned_by: "vllm", context_length: 262144, max_model_len: 262144, type: "generation" },
    { id: "d3-9b-16k:latest", object: "model", context_length: 16384, supported_parameters: [],
      architecture: { input_modalities: ["text", "image"], output_modalities: ["text"] } },
    { id: "embed-small", object: "model", type: "embedding" },
    { id: "nomic", object: "model", architecture: { input_modalities: ["text"], output_modalities: ["embeddings"] } },
    { id: "clef-flash", object: "model", type: "decision" },
    { id: "", object: "model" },
    { object: "model" },
    { id: "bad-window", context_length: -5 },
  ],
}

test("edgeURL accepts https and loopback http, with or without /v1", () => {
  assert.deepEqual(edgeURL("https://edge.example"), { root: "https://edge.example", api: "https://edge.example/v1" })
  assert.deepEqual(edgeURL("https://edge.example/v1/"), { root: "https://edge.example", api: "https://edge.example/v1" })
  assert.deepEqual(edgeURL("https://edge.example/llm/v1"), { root: "https://edge.example/llm", api: "https://edge.example/llm/v1" })
  assert.equal(edgeURL("http://127.0.0.1:8080").api, "http://127.0.0.1:8080/v1")
})

test("edgeURL refuses addresses the key must not go to", () => {
  for (const bad of [undefined, "", "edge.example", "http://edge.example", "ftp://edge.example",
    "https://user:pw@edge.example", "https://edge.example/?x=1", "https://edge.example/#f"])
    assert.throws(() => edgeURL(bad), undefined, String(bad))
})

test("toModels keeps chat and decision models with what the edge reports", () => {
  assert.deepEqual(toModels(edgeList), [
    { id: "bad-window", type: "chat", tools: false, vision: false, context: undefined },
    { id: "clef-flash", type: "decision", tools: false, vision: false, context: undefined },
    { id: "d3-9b-16k:latest", type: "chat", tools: false, vision: true, context: 16384 },
    { id: "glm-5.3-flash", type: "chat", tools: false, vision: false, context: 262144 },
    { id: "qwen3.8-flash-next", type: "chat", tools: true, vision: true, context: 262144 },
  ])
  for (const junk of [null, {}, { data: "x" }, { data: [null, 1, "s"] }]) assert.deepEqual(toModels(junk), [])
})

test("edges reads one edge or several, each with its own id", () => {
  assert.deepEqual(edges({ baseURL: "https://a.example" }).map((e) => [e.id, e.name, e.api]),
    [["mellomting", "Mellomting", "https://a.example/v1"]])
  assert.deepEqual(edges({ edges: [{ id: "home", baseURL: "https://a.example" }, { id: "work", name: "Work", baseURL: "https://b.example" }] })
    .map((e) => [e.id, e.name]), [["home", "home"], ["work", "Work"]])
  for (const bad of [{ edges: [] }, { edges: [{ baseURL: "https://a.example" }, { id: "b", baseURL: "https://b.example" }] },
    { edges: [{ id: "a", baseURL: "https://a.example" }, { id: "a", baseURL: "https://b.example" }] },
    { id: "Bad Id", baseURL: "https://a.example" }])
    assert.throws(() => edges(bad), undefined, JSON.stringify(bad))
})

test("withPlugin writes one edge plainly and grows into an edge list", () => {
  const spec = "github:stigtsp/mellomting"
  const first = withPlugin({ model: "x", plugins: ["other"] }, spec, { baseURL: "https://a.example" })
  assert.deepEqual(first, { model: "x", plugins: ["other", { package: spec, options: { baseURL: "https://a.example" } }] })
  // The same edge again replaces it; a pinned spec already in place is kept.
  const again = withPlugin({ plugins: [{ package: spec + "#v0.1.0", options: { baseURL: "https://a.example" } }] }, spec, { baseURL: "https://c.example" })
  assert.deepEqual(again.plugins, [{ package: spec + "#v0.1.0", options: { baseURL: "https://c.example" } }])
  const two = withPlugin(first, spec, { id: "work", name: "Work", baseURL: "https://b.example" })
  assert.equal(two.plugins.length, 2)
  assert.deepEqual(two.plugins[1].options, { edges: [
    { id: "mellomting", baseURL: "https://a.example" },
    { id: "work", name: "Work", baseURL: "https://b.example" }] })
  assert.doesNotThrow(() => edges(two.plugins[1].options))
  assert.equal(configPath({ XDG_CONFIG_HOME: "/x" }), "/x/opencode/opencode.json")
})

test("repo recognises the same repository however it is spelled", () => {
  for (const s of ["github:stigtsp/mellomting", "github:stigtsp/mellomting#v0.1.0",
    "git+https://github.com/stigtsp/mellomting.git", "git+ssh://git@github.com/stigtsp/Mellomting.git#main"])
    assert.equal(repo(s), "github:stigtsp/mellomting", s)
  const config = { plugins: [{ package: "git+https://github.com/stigtsp/mellomting.git", options: { baseURL: "https://a.example" } }] }
  assert.equal(withPlugin(config, "github:stigtsp/mellomting", { baseURL: "https://b.example" }).plugins.length, 1)
})

test("readBounded stops at the limit", async () => {
  assert.equal(await readBounded(new Response("x".repeat(10)), 10), "x".repeat(10))
  await assert.rejects(readBounded(new Response("x".repeat(11)), 10), /too large/)
})

// A stand-in for opencode's plugin context, recording what the plugin
// registers: the editors behave as opencode's do for these calls.
function fakeContext(options, credential) {
  const integrations = new Map()
  const providers = new Map()
  const transforms = { integration: [], provider: [] }
  const reloads = []
  const providerEditor = {
    get: (id) => providers.get(id),
    update: (id, fn) => {
      const rec = providers.get(id) ?? { provider: { id }, models: new Map() }
      fn(rec.provider)
      providers.set(id, rec)
    },
    models: {
      remove: (pid, mid) => providers.get(pid)?.models.delete(mid),
      update: (pid, mid, fn) => {
        const rec = providers.get(pid) ?? { provider: { id: pid }, models: new Map() }
        providers.set(pid, rec)
        const model = rec.models.get(mid) ?? { id: mid, limit: {} }
        fn(model)
        rec.models.set(mid, model)
      },
    },
  }
  const runProviders = () => {
    providers.clear()
    transforms.provider.forEach((fn) => fn(providerEditor))
  }
  return {
    providers,
    integrations,
    reloads,
    ctx: {
      options,
      integration: {
        transform: async (fn) => {
          transforms.integration.push(fn)
          fn({
            update: (id, f) => {
              const i = integrations.get(id) ?? { id, name: id, methods: [] }
              f(i)
              integrations.set(id, i)
            },
            method: { update: ({ integrationID, method }) => integrations.get(integrationID).methods.push(method) },
          })
        },
        connection: {
          active: async () => (credential.value ? { id: "c1" } : undefined),
          resolve: async () => credential.value,
        },
      },
      provider: {
        transform: async (fn) => {
          transforms.provider.push(fn)
          runProviders()
        },
        reload: async () => {
          reloads.push(Date.now())
          runProviders()
        },
      },
    },
  }
}

test("the plugin offers /connect, then registers the edge's models with the connected key", async (t) => {
  const seen = []
  t.mock.method(globalThis, "fetch", async (url, init) => {
    seen.push({ url, auth: init.headers.Authorization })
    return new Response(JSON.stringify(edgeList), { headers: { "Content-Type": "application/json" } })
  })
  const credential = { value: undefined }
  const f = fakeContext({ baseURL: "https://edge.example/v1" }, credential)
  const stop = await plugin.setup(f.ctx)
  try {
    assert.deepEqual(f.integrations.get("mellomting").methods, [{ type: "key", label: "Mellomting API key" }])
    await new Promise((r) => setTimeout(r, 20))
    assert.equal(seen.length, 0, "listed models with no key connected")
    assert.equal(f.providers.size, 0)

    credential.value = { type: "key", key: "sk-test" }
    // The plugin looks again within seconds of /connect.
    const deadline = Date.now() + 7000
    while (f.providers.size === 0 && Date.now() < deadline) await new Promise((r) => setTimeout(r, 50))
    assert.deepEqual(seen[0], { url: "https://edge.example/v1/models", auth: "Bearer sk-test" })
    const rec = f.providers.get("mellomting")
    assert.equal(rec.provider.package, "@opencode/ai/providers/openai-compatible")
    assert.deepEqual(rec.provider.settings, { baseURL: "https://edge.example/v1", provider: "mellomting", apiKey: "" })
    assert.deepEqual([...rec.models.keys()].sort(), ["bad-window", "clef-flash", "d3-9b-16k:latest", "glm-5.3-flash", "qwen3.8-flash-next"])
    const qwen = rec.models.get("qwen3.8-flash-next")
    assert.deepEqual(qwen.capabilities, { tools: true, input: ["text", "image"], output: ["text"] })
    assert.equal(qwen.limit.context, 262144)
    const clef = rec.models.get("clef-flash")
    assert.equal(clef.type, "decision")
    assert.equal(clef.package, "@opencode/ai/providers/openai-compatible/decisions")
  } finally {
    stop()
  }
})
