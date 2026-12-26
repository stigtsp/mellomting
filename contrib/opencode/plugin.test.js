// node --test contrib/opencode/plugin.test.js
import { test } from "node:test"
import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { setImmediate } from "node:timers/promises"
import plugin from "./index.js"

const edgeList = JSON.parse(readFileSync(new URL("../shared/testdata/models.json", import.meta.url), "utf8"))

// A stand-in for opencode's plugin context, recording what the plugin
// registers: the editors behave as opencode's do for these calls.
function fakeContext(options, credential, env = {}) {
  const integrations = new Map()
  const providers = new Map()
  const transforms = { integration: [], provider: [] }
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
          active: async (id) => {
            if (credential.value) return { id: "c1" }
            const names = integrations.get(id)?.methods.find((method) => method.type === "env")?.names ?? []
            const name = names.find((name) => env[name])
            return name ? { id: "env", name } : undefined
          },
          resolve: async (connection) => connection.id === "env" ? { type: "key", key: env[connection.name] } : credential.value,
        },
      },
      provider: {
        transform: async (fn) => {
          transforms.provider.push(fn)
          runProviders()
        },
        reload: async () => runProviders(),
      },
    },
  }
}

test("the plugin offers /connect, then registers the edge's models with the connected key", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] })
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
    // Let the initial credential check schedule the next poll.
    await setImmediate()
    assert.equal(seen.length, 0, "listed models with no key connected")
    assert.equal(f.providers.size, 0)

    credential.value = { type: "key", key: "sk-test" }
    t.mock.timers.tick(7000)
    await setImmediate()
    assert.deepEqual(seen[0], { url: "http://localhost:8080/v1/models", auth: "Bearer sk-test" })
    const rec = f.providers.get("mellomting-home")
    assert.equal(rec.provider.package, "@opencode/ai/providers/openai-compatible")
    assert.deepEqual(rec.provider.settings, { baseURL: "http://localhost:8080/v1", provider: "mellomting-home", apiKey: "" })
    assert.deepEqual([...rec.models.keys()].sort(), ["bad-window", "clef-flash", "d3-9b-16k:latest", "glm-5.3-flash", "qwen3.8-flash-next"])
    const qwen = rec.models.get("qwen3.8-flash-next")
    assert.deepEqual(qwen.capabilities, { tools: true, input: ["text", "image"], output: ["text"] })
    assert.equal(qwen.limit.context, 262144)
    // A model that reasons offers thinking on and off under /effort; one
    // that does not offers nothing.
    assert.deepEqual(qwen.variants, [
      { id: "none", body: { chat_template_kwargs: { enable_thinking: false } } },
      { id: "thinking", body: { chat_template_kwargs: { enable_thinking: true } } },
    ])
    assert.equal(rec.models.get("glm-5.3-flash").variants, undefined)
    const clef = rec.models.get("clef-flash")
    assert.equal(clef.type, "decision")
    assert.equal(clef.package, "@opencode/ai/providers/openai-compatible/decisions")
  } finally {
    stop()
  }
})

test("the plugin registers native environment auth for only the configured edge", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] })
  const seen = []
  t.mock.method(globalThis, "fetch", async (url, init) => {
    seen.push({ url, auth: init.headers.Authorization })
    return new Response(JSON.stringify(edgeList))
  })
  const credential = { value: undefined }
  const env = { MELLOMTING_API_KEY: "injected-placeholder" }
  const f = fakeContext({ edges: [
    { baseURL: "https://edge.example", apiKeyEnv: "MELLOMTING_API_KEY" },
    { baseURL: "https://other.example" },
  ] }, credential, env)
  const stop = await plugin.setup(f.ctx)
  try {
    await setImmediate()
    assert.deepEqual(f.integrations.get("mellomting-edge_example").methods, [
      { type: "key", label: "edge.example API key" },
      { type: "env", names: ["MELLOMTING_API_KEY"] },
    ])
    assert.deepEqual(seen, [{ url: "https://edge.example/v1/models", auth: "Bearer injected-placeholder" }])
    assert.equal(f.providers.get("mellomting-edge_example").provider.settings.apiKey, "")
    assert.equal(f.providers.has("mellomting-other_example"), false)
    delete env.MELLOMTING_API_KEY
    t.mock.timers.tick(30_000)
    await setImmediate()
    assert.equal(seen.length, 1)
    assert.equal(f.providers.has("mellomting-edge_example"), false)
  } finally {
    stop()
  }
})
