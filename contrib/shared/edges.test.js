// node --test 'contrib/**/*.test.js'
import { test } from "node:test"
import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { defaultID, edgeFromArgs, edgeList, edgeOptions, edgeURL, edges, listModels, readBounded, toModels, withEdge } from "./edges.js"

// An edge's answer, with an embedding and a decision model added. The
// maki plugin's Lua port is tested against the same file.
const models = JSON.parse(readFileSync(new URL("./testdata/models.json", import.meta.url), "utf8"))

test("edgeURL accepts https, and http when insecure, with or without /v1", () => {
  assert.deepEqual(edgeURL("https://edge.example"), { root: "https://edge.example", api: "https://edge.example/v1", host: "edge.example" })
  assert.deepEqual(edgeURL("https://edge.example/v1/"), { root: "https://edge.example", api: "https://edge.example/v1", host: "edge.example" })
  assert.deepEqual(edgeURL("https://edge.example:8443/llm/v1"),
    { root: "https://edge.example:8443/llm", api: "https://edge.example:8443/llm/v1", host: "edge.example:8443" })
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
  assert.deepEqual(toModels(models), [
    { id: "bad-window", type: "chat", tools: true, reasoning: false, vision: false, context: undefined, maxOutput: undefined },
    { id: "clef-flash", type: "decision", tools: true, reasoning: false, vision: false, context: undefined, maxOutput: undefined },
    { id: "d3-9b-16k:latest", type: "chat", tools: false, reasoning: false, vision: true, context: 16384, maxOutput: undefined },
    { id: "glm-5.3-flash", type: "chat", tools: true, reasoning: false, vision: false, context: 262144, maxOutput: undefined },
    { id: "qwen3.8-flash-next", type: "chat", tools: true, reasoning: true, vision: true, context: 262144, maxOutput: 32768 },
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
  // The provider is never the bare id, which could be one of an agent's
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

test("readBounded stops at the limit", async () => {
  assert.equal(await readBounded(new Response("x".repeat(10)), 10), "x".repeat(10))
  await assert.rejects(readBounded(new Response("x".repeat(11)), 10), /too large/)
})

test("withEdge adds an edge, and updates one on a host already listed", () => {
  const first = withEdge([], { baseURL: "https://home.example" })
  assert.deepEqual(first, [{ baseURL: "https://home.example" }])
  // The same host again replaces the edge.
  assert.deepEqual(withEdge(first, { baseURL: "https://home.example/v1" }), [{ baseURL: "https://home.example/v1" }])
  // Another host, or another port, is another edge.
  const two = withEdge(first, { baseURL: "https://home.example:8443" })
  assert.deepEqual(edges(edgeOptions(two)).map((e) => e.id), ["home_example", "home_example_8443"])
  // An id given by hand that another host has is refused, unless it was asked for.
  assert.throws(() => withEdge(first, { id: "home_example", baseURL: "https://home.other.example" }),
    /already https:\/\/home.example/)
  assert.deepEqual(withEdge(first, { id: "home_example", baseURL: "https://home.other.example" }, true),
    [{ id: "home_example", baseURL: "https://home.other.example" }])
  // A host listed under an id given by hand keeps it when run again without one.
  const named = withEdge([], { id: "lab", baseURL: "https://lab.example" }, true)
  assert.deepEqual(withEdge(named, { baseURL: "https://lab.example/v1" }), [{ id: "lab", baseURL: "https://lab.example/v1" }])
  assert.deepEqual(edgeList(edgeOptions(two)), two)
  assert.deepEqual(edgeList(edgeOptions(first)), first)
  assert.deepEqual(edgeList(undefined), [])
})

test("withEdge keeps edges on one host apart", () => {
  const a = { baseURL: "https://gw.example/team-a" }
  const b = { baseURL: "https://gw.example/team-b", id: "team_b" }
  // A second path is another edge, and needs an id.
  assert.throws(() => withEdge([a], { baseURL: b.baseURL }), /already https:\/\/gw.example\/team-a; pass --id/)
  assert.deepEqual(withEdge([a], b, true), [a, b])
  // Running again for one leaves the other alone.
  assert.deepEqual(withEdge([a, b], { ...a, name: "A" }), [b, { ...a, name: "A" }])
  assert.deepEqual(withEdge([a, b], { baseURL: "https://gw.example/team-b/v1" }), [a, { baseURL: "https://gw.example/team-b/v1", id: "team_b" }])
  // One address under two ids: the plain entry is the one updated.
  const plain = { baseURL: "https://gw.example" }
  const work = { baseURL: "https://gw.example", id: "work" }
  assert.deepEqual(withEdge([work, plain], { ...plain, name: "A" }), [work, { ...plain, name: "A" }])
  // --id replaces an entry whose address is no longer accepted.
  assert.deepEqual(withEdge([{ baseURL: "https://gw.example?x=1", id: "work" }], work, true), [work])
  // Moving an edge to https updates it.
  assert.deepEqual(withEdge([{ baseURL: "http://gw.example", insecure: true, id: "lab" }], plain), [{ ...plain, id: "lab" }])
})

test("listModels sends the key to the edge and refuses a redirect", async (t) => {
  const seen = []
  t.mock.method(globalThis, "fetch", async (url, init) => {
    seen.push({ url, auth: init.headers.Authorization, redirect: init.redirect })
    return new Response(JSON.stringify(models))
  })
  const [edge] = edges({ baseURL: "https://edge.example" })
  assert.equal((await listModels(edge, "sk-test")).length, 5)
  assert.deepEqual(seen, [{ url: "https://edge.example/v1/models", auth: "Bearer sk-test", redirect: "error" }])
  t.mock.method(globalThis, "fetch", async () => new Response("no", { status: 401 }))
  await assert.rejects(listModels(edge, "sk-test"), /answered 401/)
})

test("environment credentials are explicitly configured per edge", () => {
  const { edge } = edgeFromArgs(["https://edge.example", "--api-key-env", "MELLOMTING_API_KEY"])
  assert.deepEqual(edge, { baseURL: "https://edge.example", apiKeyEnv: "MELLOMTING_API_KEY" })
  const checked = edges({ edges: [edge, { baseURL: "https://other.example" }] })
  assert.equal(checked[0].apiKeyEnv, "MELLOMTING_API_KEY")
  assert.equal(checked[1].apiKeyEnv, undefined)
  for (const apiKeyEnv of ["", "secret-value", "KEY=value", "${KEY}", null, 12]) {
    assert.throws(() => edges({ baseURL: "https://edge.example", apiKeyEnv }), /environment variable name/)
  }
  assert.throws(() => edgeFromArgs(["https://edge.example", "--api-key-env"]), /needs a value/)
})
