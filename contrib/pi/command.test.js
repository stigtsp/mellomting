import { test } from "node:test"
import assert from "node:assert/strict"
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { runCommand, words } from "./command.js"

// pi stands in as the set of registered provider ids.
function setup(t) {
  const dir = mkdtempSync(path.join(tmpdir(), "mellomting-pi-"))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const file = path.join(dir, "agent", "mellomting.json")
  const providers = new Map()
  const calls = []
  const run = (line) =>
    runCommand(line, {
      file,
      register: (e) => (calls.push(["register", e.providerID]), providers.set(e.providerID, e)),
      unregister: (id) => (calls.push(["unregister", id]), providers.delete(id)),
    })
  return { file, providers, calls, run, read: () => JSON.parse(readFileSync(file, "utf8")) }
}

test("words keeps a quoted name whole", () => {
  assert.deepEqual(words(' https://a.example  --name "Home lab" '), ["https://a.example", "--name", "Home lab"])
  assert.deepEqual(words(undefined), [])
})

test("adding an edge writes the list and registers its provider at once", (t) => {
  const { providers, run, read } = setup(t)
  assert.match(run(""), /no edges yet/)
  assert.match(run("https://edge.example"), /run \/login, choose edge.example/)
  assert.deepEqual([...providers.keys()], ["mellomting-edge_example"])
  assert.deepEqual(read(), { baseURL: "https://edge.example" })
  run('http://127.0.0.1:8080 --insecure --name "Local"')
  assert.deepEqual(read(), { edges: [{ baseURL: "https://edge.example" }, { baseURL: "http://127.0.0.1:8080", name: "Local", insecure: true }] })
  assert.deepEqual([...providers.keys()], ["mellomting-edge_example", "mellomting-127_0_0_1_8080"])
  assert.equal(run("list"), "mellomting-edge_example  https://edge.example/v1\nmellomting-127_0_0_1_8080  http://127.0.0.1:8080/v1")
})

test("re-adding a host replaces its provider; a host whose id is taken is refused", (t) => {
  const { providers, calls, run, read } = setup(t)
  run("https://edge.example")
  calls.length = 0
  run("https://edge.example/v1 --name Edge")
  assert.deepEqual(calls, [["unregister", "mellomting-edge_example"], ["register", "mellomting-edge_example"]])
  assert.equal(providers.get("mellomting-edge_example").name, "Edge")
  assert.deepEqual(read(), { baseURL: "https://edge.example/v1", name: "Edge" })
  run("https://other.example --id lab_example")
  assert.throws(() => run("https://lab.example"), /already https:\/\/other.example/)
  assert.throws(() => run("http://lab.example"), /plain http/)
  assert.equal(read().edges.length, 2)
  // An --id given by hand replaces the edge that has it.
  calls.length = 0
  run("https://lab.example --id lab_example")
  assert.deepEqual(calls, [["unregister", "mellomting-lab_example"], ["register", "mellomting-lab_example"]])
  assert.equal(providers.get("mellomting-lab_example").host, "lab.example")
})

test("removing an edge by id or host unregisters it", (t) => {
  const { providers, run, read } = setup(t)
  run("https://edge.example")
  run("https://lab.example --id lab")
  assert.match(run("remove edge.example"), /removed edge.example/)
  assert.deepEqual([...providers.keys()], ["mellomting-lab"])
  assert.deepEqual(read(), { id: "lab", baseURL: "https://lab.example" })
  run("remove lab")
  assert.deepEqual(read(), { edges: [] })
  assert.throws(() => run("remove nope"), /no edge nope/)
  assert.throws(() => run("remove"), /usage/)
})

test("a list that is not JSON is refused, not overwritten", (t) => {
  const { file, run } = setup(t)
  run("https://edge.example")
  writeFileSync(file, "{ nope")
  assert.throws(() => run("https://lab.example"), SyntaxError)
  assert.equal(readFileSync(file, "utf8"), "{ nope")
})

test("adding an environment-authenticated edge saves only the variable name", (t) => {
  const { providers, run, read } = setup(t)
  assert.match(run("https://edge.example --api-key-env MELLOMTING_API_KEY"), /set MELLOMTING_API_KEY/)
  assert.deepEqual(read(), { baseURL: "https://edge.example", apiKeyEnv: "MELLOMTING_API_KEY" })
  assert.equal(providers.get("mellomting-edge_example").apiKeyEnv, "MELLOMTING_API_KEY")
})
