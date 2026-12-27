import { test } from "node:test"
import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync, existsSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { fileURLToPath } from "node:url"
import { luaString, main, makiFiles, makiSlug, opencodeEdges, paths, piInstead, repo, sources, withPlugin } from "./install.js"

const lua = ["lua", "luajit"].find((bin) => spawnSync(bin, ["-v"]).status === 0)

// install runs the installer against a throwaway home and returns what it
// printed; dirs are the agent directories it may write.
function sandbox(t) {
  const root = mkdtempSync(path.join(tmpdir(), "mellomting-install-"))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const env = { XDG_CONFIG_HOME: path.join(root, "config"), XDG_DATA_HOME: path.join(root, "data") }
  const install = (...args) => {
    const lines = []
    const code = main(["node", "install.js", ...args], env, (l) => lines.push(l))
    return { code, lines }
  }
  return { env, p: paths(env), root, install, read: (f) => JSON.parse(readFileSync(f, "utf8")) }
}

test("repo recognises the same repository however it is spelled", () => {
  for (const s of ["github:stigtsp/mellomting", "github:stigtsp/mellomting#v0.1.0", "git+https://github.com/stigtsp/mellomting.git",
    "git+ssh://git@github.com/stigtsp/Mellomting.git#main", "git:github.com/stigtsp/mellomting", "git:github.com/stigtsp/mellomting@v1",
    "git:git@github.com:stigtsp/mellomting"])
    assert.equal(repo(s), "github:stigtsp/mellomting", s)
  assert.notEqual(repo("github:stigtsp/other"), repo(sources.opencode))
})

test("withPlugin keeps one entry, keeping an earlier spelling unless --source names another", (t) => {
  const pinned = { plugins: ["other", { package: "github:stigtsp/mellomting#abc", options: { baseURL: "https://a.example" } }] }
  const b = [{ baseURL: "https://b.example" }]
  assert.deepEqual(withPlugin(pinned, b).plugins, ["other", { package: "github:stigtsp/mellomting#abc", options: { baseURL: "https://b.example" } }])
  // A checkout, known by its package.json, replaces the GitHub entry and
  // is replaced by it in turn.
  const checkout = fileURLToPath(new URL("..", import.meta.url)).replace(/\/$/, "")
  const local = withPlugin(pinned, b, checkout)
  assert.deepEqual(local.plugins, ["other", { package: checkout, options: { baseURL: "https://b.example" } }])
  assert.deepEqual(withPlugin(local, b).plugins.at(-1).package, checkout)
  assert.deepEqual(withPlugin(local, b, sources.opencode).plugins, ["other", { package: sources.opencode, options: { baseURL: "https://b.example" } }])
  assert.deepEqual(opencodeEdges(local), b)
  // Another local plugin is left alone.
  const elsewhere = mkdtempSync(path.join(tmpdir(), "other-plugin-"))
  t.after(() => rmSync(elsewhere, { recursive: true, force: true }))
  writeFileSync(path.join(elsewhere, "package.json"), JSON.stringify({ name: "someone-else" }))
  assert.equal(withPlugin({ plugins: [elsewhere] }, b).plugins.length, 2)
})

test("--agent is required and must be one the installer knows", (t) => {
  const { install } = sandbox(t)
  assert.throws(() => install("https://edge.example"), /--agent must be opencode, maki or codex/)
  assert.throws(() => install("--agent", "goose", "https://edge.example"), /--agent must be/)
  assert.throws(() => install("--agent", "maki"), /usage/)
  assert.throws(() => install("--agent", "maki", "https://a.example", "https://b.example"), /usage/)
  assert.throws(() => install("--agent", "maki", "https://a.example", "--name"), /--name needs a value/)
  assert.throws(() => install("--agent", "opencode", "http://edge.example"), /plain http/)
})

test("opencode: the plugin entry holds the edge list, and a commented config is left alone", (t) => {
  const { p, install, read } = sandbox(t)
  assert.equal(install("--agent", "opencode", "https://edge.example").code, 0)
  assert.equal(install("--agent", "opencode", "https://work.example", "--name", "Work").code, 0)
  assert.deepEqual(read(p.opencode).plugins, [{ package: "github:stigtsp/mellomting",
    options: { edges: [{ baseURL: "https://edge.example" }, { baseURL: "https://work.example", name: "Work" }] } }])
  assert.ok(existsSync(p.opencode + ".bak"))
  writeFileSync(p.opencode, "{ // mine\n}")
  const { code, lines } = install("--agent", "opencode", "https://edge.example")
  assert.equal(code, 1)
  assert.match(lines.join("\n"), /not plain JSON/)
  assert.equal(readFileSync(p.opencode, "utf8"), "{ // mine\n}")
})

test("pi: nothing is written, and the pi route is printed", (t) => {
  const { root, install } = sandbox(t)
  const { code, lines } = install("--agent", "pi", "https://edge.example")
  assert.equal(code, 0)
  assert.deepEqual(lines, [piInstead])
  assert.match(piInstead, /pi install git:github.com\/stigtsp\/mellomting/)
  assert.equal(existsSync(path.join(root, "config")) || existsSync(path.join(root, "data")), false)
})

test("maki: the package is written with a manifest naming exactly the edges' hosts", (t) => {
  const { p, install } = sandbox(t)
  const { lines } = install("--agent", "maki", "https://edge.example")
  assert.match(lines.at(-1), /\n  maki auth login mellomting-edge-example\n/)
  install("--agent", "maki", "http://127.0.0.1:8080/v1", "--insecure")
  const file = (f) => readFileSync(path.join(p.maki, f), "utf8")
  assert.equal(file("lua/mellomting.lua"), readFileSync(new URL("./maki/mellomting.lua", import.meta.url), "utf8"))
  assert.match(file("plugin.toml"), /providers = \["mellomting-edge-example", "mellomting-127-0-0-1-8080"\]/)
  assert.match(file("plugin.toml"), /net_hosts = \["edge\.example:443", "127\.0\.0\.1:8080"\]/)
  assert.deepEqual(JSON.parse(file("edges.json")).edges.length, 2)
  // A host with - is kept apart from the one with . in its place.
  install("--agent", "maki", "https://edge-example")
  assert.match(file("plugin.toml"), /providers = \["mellomting-edge-example", "mellomting-127-0-0-1-8080", "mellomting-edge-example-[0-9a-f]{6}"\]/)
  // maki itself refuses plain http off loopback, so the installer does first.
  assert.throws(() => install("--agent", "maki", "http://edge.lan", "--insecure"), /only on loopback/)
})

test("the maki plugin entry is Lua that passes the edges through intact", { skip: !lua && "no lua on PATH" }, () => {
  const name = 'evil" }) os.exit(1) --\n\\x'
  const files = makiFiles([{ baseURL: "https://edge.example", name }])
  const script = `
package.loaded["mellomting"] = { setup = function(opts)
  for _, e in ipairs(opts.edges) do io.write(e.slug, "|", e.base_url, "|", e.name) end
end }
${files["plugin/mellomting.lua"]}`
  const out = spawnSync(lua, ["-"], { input: script, encoding: "utf8" })
  assert.equal(out.status, 0, out.stderr)
  assert.equal(out.stdout, `mellomting-edge-example|https://edge.example/v1|${name}`)
  assert.equal(spawnSync(lua, ["-e", `io.write(${luaString("tab\tnul\0é")})`], { encoding: "utf8" }).stdout, "tab\tnul\0é")
})

test("makiSlug gives names maki's slugify keeps, and keeps them apart", () => {
  assert.equal(makiSlug("mcbuildface_stig_io"), "mellomting-mcbuildface-stig-io")
  assert.equal(makiSlug("127_0_0_1_8080"), "mellomting-127-0-0-1-8080")
  assert.match(makiSlug("x_"), /^mellomting-x-[0-9a-f]{6}$/)
  assert.match(makiSlug("__1_8080"), /^mellomting-1-8080-[0-9a-f]{6}$/)
  // maki's slugify: other characters become one -, none at either end.
  for (const id of ["mcbuildface_stig_io", "a__b", "edge-lab_example", "home-lab", "x_", "a-b-"]) {
    const slug = makiSlug(id)
    assert.match(slug, /^[a-z0-9]+(-[a-z0-9]+)*$/, id)
  }
  // Ids that spelling _ as - would merge stay apart, and each is stable.
  const ids = ["a_b", "a-b", "a_b_c", "a-b_c", "a_b-c", "a-b-c", "a--b", "a__b", "a_b_", "1_8080", "__1_8080"]
  assert.equal(new Set(ids.map(makiSlug)).size, ids.length)
  assert.equal(makiSlug("a-b"), makiSlug("a-b"))
})

test("reinstalling from the same fork keeps earlier edges", (t) => {
  const { p, install, read } = sandbox(t)
  for (const host of ["one", "two"]) install("--agent", "opencode", "https://" + host, "--source", "github:example/fork")
  assert.deepEqual(read(p.opencode).plugins[0].options.edges.map(e => e.baseURL), ["https://one", "https://two"])
})

test("opencode persists the environment variable name and other installers refuse it", (t) => {
  const { p, install, read } = sandbox(t)
  const { code, lines } = install("--agent", "opencode", "https://edge.example", "--api-key-env", "MELLOMTING_API_KEY")
  assert.equal(code, 0)
  assert.match(lines.at(-1), /set MELLOMTING_API_KEY/)
  assert.match(lines.at(-1), /opencode plugin update/)
  assert.deepEqual(read(p.opencode).plugins[0].options, { baseURL: "https://edge.example", apiKeyEnv: "MELLOMTING_API_KEY" })
  for (const agent of ["maki", "codex"]) {
    assert.throws(() => install("--agent", agent, "https://edge.example", "--api-key-env", "MELLOMTING_API_KEY"), /--api-key-env requires --agent opencode/)
  }
})
