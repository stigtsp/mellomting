import { test } from "node:test"
import assert from "node:assert/strict"
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { codexModels, profileNames, tomlString, withProvider, writeCodex } from "./codex.js"
import { main } from "./install.js"
import { edges } from "./shared/edges.js"

const [edge] = edges({ baseURL: "https://edge.example" })

test("tomlString escapes what TOML forbids in a basic string", () => {
  assert.equal(tomlString('a"b\\c\n\u007f'), '"a\\"b\\\\c\\n\\u007f"')
})

test("withProvider keeps the rest of config.toml and replaces only its own table", () => {
  const before = `model = "gpt-5"

[model_providers.mellomting-edge_example]
name = "old"
experimental_bearer_token = "old-key"

[projects."/home/a/src"]
trust_level = "trusted"
`
  const after = withProvider(before, edge, "new-key")
  assert.match(after, /^model = "gpt-5"\n/)
  assert.match(after, /\[projects\."\/home\/a\/src"\]\ntrust_level = "trusted"\n/)
  assert.doesNotMatch(after, /old-key/)
  assert.equal(after.match(/\[model_providers\.mellomting-edge_example\]/g).length, 1)
  assert.match(after, /experimental_bearer_token = "new-key"\n$/)
  assert.match(after, /wire_api = "responses"/)
  // Idempotent: a rerun with the same key changes nothing.
  assert.equal(withProvider(after, edge, "new-key"), after)
  // Another edge's table is left alone.
  const [other] = edges({ baseURL: "https://other.example" })
  assert.match(withProvider(after, other, "k2"), /experimental_bearer_token = "new-key"\n\n\[model_providers\.mellomting-other_example\]/)
})

test("withProvider writes a fresh config.toml", () => {
  assert.match(withProvider("", edge, "k"), /^\[model_providers\.mellomting-edge_example\]\n/)
})

test("profileNames spell what Codex refuses as - and keep clashing models apart", () => {
  const names = profileNames(edge, [{ id: "lab/qwen3.5" }, { id: "lab/qwen3-5" }, { id: "glm" }])
  assert.equal(names.get("glm"), "mt-edge_example-glm")
  const a = names.get("lab/qwen3.5")
  const b = names.get("lab/qwen3-5")
  assert.match(a, /^mt-edge_example-lab-qwen3-5-[0-9a-f]{6}$/)
  assert.notEqual(a, b)
  for (const n of names.values()) assert.match(n, /^[A-Za-z0-9_-]+$/)
})

test("codexModels keeps chat models with tools", () => {
  const got = codexModels([
    { id: "a", type: "chat", tools: true },
    { id: "b", type: "chat", tools: false },
    { id: "c", type: "decision", tools: true },
  ])
  assert.deepEqual(got.map((m) => m.id), ["a"])
})

test("writeCodex writes the key privately and replaces only its own stale profiles", (t) => {
  const home = mkdtempSync(path.join(tmpdir(), "mellomting-codex-"))
  t.after(() => rmSync(home, { recursive: true, force: true }))
  writeFileSync(path.join(home, "mt-edge_example-mine.config.toml"), 'model = "mine"\n') // not ours
  writeCodex(home, edge, "k", [{ id: "lab/a", type: "chat", tools: true, context: 32768 }, { id: "lab/b", type: "chat", tools: true }])
  assert.equal(statSync(path.join(home, "config.toml")).mode & 0o777, 0o600)
  const a = readFileSync(path.join(home, "mt-edge_example-lab-a.config.toml"), "utf8")
  assert.match(a, /model = "lab\/a"\nmodel_provider = "mellomting-edge_example"\nmodel_context_window = 32768\n/)
  assert.doesNotMatch(readFileSync(path.join(home, "mt-edge_example-lab-b.config.toml"), "utf8"), /model_context_window/)

  writeCodex(home, edge, "k", [{ id: "lab/a", type: "chat", tools: true }])
  assert.equal(existsSync(path.join(home, "mt-edge_example-lab-b.config.toml")), false, "a model the edge dropped loses its profile")
  assert.equal(existsSync(path.join(home, "mt-edge_example-mine.config.toml")), true, "a profile not ours stays")
  assert.equal(statSync(path.join(home, "config.toml.bak")).mode & 0o777, 0o600)
})

test("the installer reads the key, lists the models with it and prints the profiles", async (t) => {
  const root = mkdtempSync(path.join(tmpdir(), "mellomting-codex-"))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const env = { CODEX_HOME: path.join(root, "codex") }
  mkdirSync(env.CODEX_HOME)
  const lines = []
  let asked
  const code = await main(["node", "install.js", "--agent", "codex", "https://edge.example"], env, (l) => lines.push(l),
    async () => "secret", async (e, key) => {
      asked = { api: e.api, key }
      return [{ id: "lab/qwen3", type: "chat", tools: true, context: 131072 }]
    })
  assert.equal(code, 0)
  assert.deepEqual(asked, { api: "https://edge.example/v1", key: "secret" })
  assert.ok(lines.includes("  codex -p mt-edge_example-lab-qwen3"), lines.join("\n"))
  assert.match(readFileSync(path.join(env.CODEX_HOME, "config.toml"), "utf8"), /experimental_bearer_token = "secret"/)

  await assert.rejects(
    main(["node", "install.js", "--agent", "codex", "https://edge.example"], env, () => {}, async () => "", async () => []),
    /no API key/,
  )
})
