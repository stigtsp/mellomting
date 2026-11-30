// node --test contrib/opencode/
import { test } from "node:test"
import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import plugin from "./index.js"

const edgeList = JSON.parse(readFileSync(new URL("../shared/testdata/models.json", import.meta.url), "utf8"))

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
