// node --test contrib/opencode/
import { test } from "node:test"
import assert from "node:assert/strict"
import { defaultID, edgeURL, edges, toModels } from "./models.js"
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
  // Plain http only when asked for, to any host.
  assert.equal(edgeURL("http://127.0.0.1:8080", true).api, "http://127.0.0.1:8080/v1")
  assert.equal(edgeURL("http://edge.lan", true).api, "http://edge.lan/v1")
})

test("edgeURL refuses addresses the key must not go to", () => {
  for (const bad of [undefined, "", "edge.example", "edge.example:8080", "http://edge.example", "http://127.0.0.1:8080",
    "http://localhost:8080", "ftp://edge.example", "https://user:pw@edge.example", "https://edge.example/?x=1",
    "https://edge.example/#f"])
    assert.throws(() => edgeURL(bad), undefined, String(bad))
  assert.throws(() => edgeURL("ftp://edge.example", true), /not an http or https URL/)
  // No message repeats a password, whatever else is wrong with the URL.
  for (const withPassword of ["http://u:hunter2@edge.example", "ftp://u:hunter2@edge.example"])
    assert.throws(() => edgeURL(withPassword), (err) => !err.message.includes("hunter2"))
  assert.throws(() => edges({ baseURL: "http://127.0.0.1:8080", insecure: "yes" }), /plain http/)
})

test("toModels keeps chat and decision models with what the edge reports", () => {
  assert.deepEqual(toModels(edgeList), [
    { id: "bad-window", type: "chat", tools: true, vision: false, context: undefined },
    { id: "clef-flash", type: "decision", tools: true, vision: false, context: undefined },
    { id: "d3-9b-16k:latest", type: "chat", tools: false, vision: true, context: 16384 },
    { id: "glm-5.3-flash", type: "chat", tools: true, vision: false, context: 262144 },
    { id: "qwen3.8-flash-next", type: "chat", tools: true, vision: true, context: 262144 },
  ])
  for (const junk of [null, {}, { data: "x" }, { data: [null, 1, "s"] }]) assert.deepEqual(toModels(junk), [])
})

test("an edge's id defaults to its host and port", () => {
  assert.equal(defaultID("https://edge.example.org"), "edge_example_org")
  assert.equal(defaultID("https://GPU_Box.example/v1"), "gpu_box_example")
  assert.equal(defaultID("https://edge.example:443"), "edge_example")
  assert.equal(defaultID("https://edge.example:8443"), "edge_example_8443")
  assert.equal(defaultID("http://localhost:8080"), "localhost_8080")
  assert.equal(defaultID("http://127.0.0.1:8080/v1"), "127_0_0_1_8080")
  assert.equal(defaultID("http://[::1]:8080"), "__1_8080")
})

test("edges reads one edge or several, each with its own id", () => {
  assert.deepEqual(edges({ baseURL: "https://home.example" }).map((e) => [e.id, e.providerID, e.name, e.api]),
    [["home_example", "mellomting-home_example", "home.example", "https://home.example/v1"]])
  assert.deepEqual(edges({ baseURL: "http://127.0.0.1:8080", insecure: true }).map((e) => [e.id, e.name]), [["127_0_0_1_8080", "127.0.0.1:8080"]])
  assert.deepEqual(edges({ id: "lab", baseURL: "https://127.0.0.1:8443" }).map((e) => [e.id, e.name]), [["lab", "lab"]])
  assert.deepEqual(edges({ edges: [{ baseURL: "https://llm.a.example" }, { baseURL: "https://llm.b.example" }] })
    .map((e) => e.id), ["llm_a_example", "llm_b_example"])
  // The provider is never the bare id, which could be one of opencode's
  // own and would be handed that provider's key.
  assert.deepEqual(edges({ id: "together", baseURL: "https://t.example" }).map((e) => e.providerID), ["mellomting-together"])
  for (const bad of [{ edges: [] },
    { edges: [{ baseURL: "https://a.example" }, { baseURL: "https://a.example/v1" }] },
    { edges: [{ id: "a", baseURL: "https://a.example" }, { id: "a", baseURL: "https://b.example" }] },
    { id: "Bad Id", baseURL: "https://a.example" }, { id: "a.b", baseURL: "https://a.example" },
    { id: "x".repeat(256), baseURL: "https://a.example" }])
    assert.throws(() => edges(bad), undefined, JSON.stringify(bad))
  assert.deepEqual(edges({ edges: [{ baseURL: "https://a-b.example" }, { baseURL: "https://a.b.example" }] })
    .map((e) => e.id), ["a-b_example", "a_b_example"])
})

test("withPlugin writes one edge plainly and grows into an edge list", () => {
  const spec = "github:stigtsp/mellomting"
  const first = withPlugin({ model: "x", plugins: ["other"] }, spec, { baseURL: "https://home.example" })
  assert.deepEqual(first, { model: "x", plugins: ["other", { package: spec, options: { baseURL: "https://home.example" } }] })
  // The same host again replaces the edge; a pinned spec already in place is kept.
  const again = withPlugin({ plugins: [{ package: spec + "#v0.1.0", options: { baseURL: "https://home.example" } }] }, spec,
    { baseURL: "https://home.example/v1" })
  assert.deepEqual(again.plugins, [{ package: spec + "#v0.1.0", options: { baseURL: "https://home.example/v1" } }])
  // Another host, or another port, is another edge.
  const two = withPlugin(first, spec, { baseURL: "https://home.example:8443" })
  assert.deepEqual(edges(two.plugins[1].options).map((e) => e.id), ["home_example", "home_example_8443"])
  // An id given by hand that another host has is refused, unless it was asked for.
  assert.throws(() => withPlugin(first, spec, { id: "home_example", baseURL: "https://home.other.example" }),
    /already https:\/\/home.example/)
  const moved = withPlugin(first, spec, { id: "home_example", baseURL: "https://home.other.example" }, true)
  assert.deepEqual(moved.plugins[1].options, { id: "home_example", baseURL: "https://home.other.example" })
  // A host listed under an id given by hand keeps it when run again without one.
  const named = withPlugin({}, spec, { id: "lab", baseURL: "https://lab.example" }, true)
  const rerun = withPlugin(named, spec, { baseURL: "https://lab.example/v1" })
  assert.deepEqual(rerun.plugins[0].options, { id: "lab", baseURL: "https://lab.example/v1" })
  assert.equal(configPath({ XDG_CONFIG_HOME: "/x" }), "/x/opencode/opencode.json")
})

test("repo recognises the same repository however it is spelled", () => {
  for (const s of ["github:stigtsp/mellomting", "github:stigtsp/mellomting#v0.1.0",
    "git+https://github.com/stigtsp/mellomting.git", "git+ssh://git@github.com/stigtsp/Mellomting.git#main"])
    assert.equal(repo(s), "github:stigtsp/mellomting", s)
  const config = { plugins: [{ package: "git+https://github.com/stigtsp/mellomting.git", options: { baseURL: "https://a.example" } }] }
  assert.equal(withPlugin(config, "github:stigtsp/mellomting", { baseURL: "https://a.example/v1" }).plugins.length, 1)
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
  const f = fakeContext({ id: "home", name: "Home", baseURL: "http://localhost:8080/v1", insecure: true }, credential)
  const stop = await plugin.setup(f.ctx)
  try {
    assert.deepEqual(f.integrations.get("mellomting-home").methods, [{ type: "key", label: "Home API key" }])
    await new Promise((r) => setTimeout(r, 20))
    assert.equal(seen.length, 0, "listed models with no key connected")
    assert.equal(f.providers.size, 0)

    credential.value = { type: "key", key: "sk-test" }
    // The plugin looks again within seconds of /connect.
    const deadline = Date.now() + 7000
    while (f.providers.size === 0 && Date.now() < deadline) await new Promise((r) => setTimeout(r, 50))
    assert.deepEqual(seen[0], { url: "http://localhost:8080/v1/models", auth: "Bearer sk-test" })
    const rec = f.providers.get("mellomting-home")
    assert.equal(rec.provider.package, "@opencode/ai/providers/openai-compatible")
    assert.deepEqual(rec.provider.settings, { baseURL: "http://localhost:8080/v1", provider: "mellomting-home", apiKey: "" })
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
