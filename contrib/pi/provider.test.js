import { test } from "node:test"
import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { edges } from "../shared/edges.js"
import { configPath, edgeProvider, piModel } from "./provider.js"

const models = readFileSync(new URL("../shared/testdata/models.json", import.meta.url), "utf8")
const [edge] = edges({ baseURL: "https://edge.example" })

// createProvider's options are what pi-ai builds the provider from; the
// stand-in returns them so the test can call the hooks pi would.
const piAI = { createProvider: (options) => options, openAICompletionsApi: () => "openai-completions-streams" }

test("piModel carries the window, cap, image input and thinking switch", () => {
  const qwen = piModel(edge, { id: "q", reasoning: true, vision: true, context: 262144, maxOutput: 32768 })
  assert.equal(qwen.provider, "mellomting-edge_example")
  assert.equal(qwen.baseUrl, "https://edge.example/v1")
  assert.deepEqual(qwen.input, ["text", "image"])
  assert.equal(qwen.contextWindow, 262144)
  assert.equal(qwen.maxTokens, 32768)
  assert.equal(qwen.compat.thinkingFormat, "chat-template")
  assert.deepEqual(qwen.compat.chatTemplateKwargs, { enable_thinking: { $var: "thinking.enabled" } })
  assert.equal(qwen.compat.supportsDeveloperRole, false)
  // Unknowns take pi's defaults; the cap never exceeds the window, and a
  // model that does not reason is not offered the switch.
  const small = piModel(edge, { id: "s", reasoning: false, vision: false, context: 8192 })
  assert.deepEqual(small.input, ["text"])
  assert.equal(small.maxTokens, 8192)
  assert.equal(small.compat.thinkingFormat, undefined)
  assert.equal(piModel(edge, { id: "u", reasoning: false, vision: false }).contextWindow, 128000)
})

test("the provider logs in with a secret prompt and lists the chat models with the stored key", async (t) => {
  const provider = edgeProvider(edge, piAI)
  assert.equal(provider.id, "mellomting-edge_example")
  assert.equal(provider.api, "openai-completions-streams")
  const prompts = []
  const credential = await provider.auth.apiKey.login({ prompt: async (p) => (prompts.push(p), " sk-test \n") })
  assert.deepEqual(credential, { type: "api_key", key: "sk-test" })
  assert.equal(prompts[0].type, "secret")
  assert.deepEqual(await provider.auth.apiKey.resolve({ credential }), { auth: { apiKey: "sk-test" }, source: "stored API key" })
  assert.equal(await provider.auth.apiKey.resolve({}), undefined)

  const seen = []
  t.mock.method(globalThis, "fetch", async (url, init) => (seen.push([url, init.headers.Authorization]), new Response(models)))
  const listed = await provider.fetchModels({ credential, allowNetwork: true })
  assert.deepEqual(seen, [["https://edge.example/v1/models", "Bearer sk-test"]])
  // The decision model is left out; pi cannot use it.
  assert.deepEqual(listed.map((m) => m.id), ["bad-window", "d3-9b-16k:latest", "glm-5.3-flash", "qwen3.8-flash-next"])
  await assert.rejects(provider.fetchModels({ allowNetwork: true }), /not logged in/)
  await assert.rejects(provider.fetchModels({ credential, allowNetwork: false }), /offline/)
  assert.equal(seen.length, 1)
})

test("the edge list sits in pi's agent directory", () => {
  assert.equal(configPath({ PI_CODING_AGENT_DIR: "/x" }), "/x/mellomting.json")
})

test("only an environment-authenticated edge asks pi to list models at startup", () => {
  const [configured] = edges({ baseURL: "https://edge.example", apiKeyEnv: "MELLOMTING_API_KEY" })
  assert.equal(edgeProvider(configured, piAI).getDefaultModelId(), undefined)
  assert.equal("getDefaultModelId" in edgeProvider(edge, piAI), false)
})

test("configured environment key works for discovery and inference without login", async (t) => {
  const envName = "MELLOMTING_TEST_API_KEY"
  const previous = process.env[envName]
  t.after(() => {
    if (previous === undefined) delete process.env[envName]
    else process.env[envName] = previous
  })
  delete process.env[envName]
  const [configured] = edges({ baseURL: "https://edge.example", apiKeyEnv: envName })
  const provider = edgeProvider(configured, piAI)
  const ctx = { env: async (name) => process.env[name] }
  const seen = []
  t.mock.method(globalThis, "fetch", async (url, init) => (seen.push([url, init.headers.Authorization]), new Response(models)))
  assert.equal(await provider.auth.apiKey.resolve({ ctx }), undefined)
  await assert.rejects(provider.fetchModels({ allowNetwork: true }), new RegExp(envName))
  process.env[envName] = "   "
  await assert.rejects(provider.fetchModels({ allowNetwork: true }), new RegExp(envName))
  assert.equal(seen.length, 0)

  process.env[envName] = "injected-placeholder"
  assert.deepEqual(await provider.auth.apiKey.resolve({ ctx }), { auth: { apiKey: "injected-placeholder" }, source: envName })
  assert.ok((await provider.fetchModels({ allowNetwork: true })).length)
  assert.deepEqual(seen, [["https://edge.example/v1/models", "Bearer injected-placeholder"]])
  const credential = { type: "api_key", key: "stored-key" }
  assert.equal((await provider.auth.apiKey.resolve({ ctx, credential })).auth.apiKey, "stored-key")
  await provider.fetchModels({ credential, allowNetwork: true })
  assert.equal(seen.at(-1)[1], "Bearer stored-key")
  assert.equal(await edgeProvider(edge, piAI).auth.apiKey.resolve({ ctx }), undefined)
  await assert.rejects(provider.fetchModels({ allowNetwork: false }), /offline/)
})
