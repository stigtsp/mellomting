import { test } from "node:test"
import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync, existsSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { luaString, main, makiFiles, paths, piHasPackage, repo, sources, withPlugin } from "./install.js"

const lua = ["lua", "luajit"].find((bin) => spawnSync(bin, ["-v"]).status === 0)

// install runs the installer against a throwaway home and returns what it
// printed; dirs are the agent directories it may write.
function sandbox(t) {
  const root = mkdtempSync(path.join(tmpdir(), "mellomting-install-"))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const env = { XDG_CONFIG_HOME: path.join(root, "config"), XDG_DATA_HOME: path.join(root, "data"), PI_CODING_AGENT_DIR: path.join(root, "pi") }
  // Commands the installer runs are recorded, not run; status says how
  // each ends.
  const ran = []
  const runner = { status: 0 }
  const run = (cmd, args) => (ran.push([cmd, ...args]), runner)
  const install = (...args) => {
    const lines = []
    const code = main(["node", "install.js", ...args], env, (l) => lines.push(l), run)
    return { code, lines }
  }
  return { env, p: paths(env), install, ran, runner, read: (f) => JSON.parse(readFileSync(f, "utf8")) }
}

test("repo recognises the same repository however it is spelled", () => {
  for (const s of ["github:stigtsp/mellomting", "github:stigtsp/mellomting#v0.1.0", "git+https://github.com/stigtsp/mellomting.git",
    "git+ssh://git@github.com/stigtsp/Mellomting.git#main", "git:github.com/stigtsp/mellomting", "git:github.com/stigtsp/mellomting@v1",
    "git:git@github.com:stigtsp/mellomting"])
    assert.equal(repo(s), "github:stigtsp/mellomting", s)
  assert.notEqual(repo("github:stigtsp/other"), repo(sources.opencode))
})

test("withPlugin lists the package once, keeping an earlier spelling", () => {
  const pinned = { plugins: ["other", { package: "github:stigtsp/mellomting#abc", options: { baseURL: "https://a.example" } }] }
  assert.deepEqual(withPlugin(pinned, sources.opencode, [{ baseURL: "https://b.example" }]).plugins,
    ["other", { package: "github:stigtsp/mellomting#abc", options: { baseURL: "https://b.example" } }])
  assert.equal(piHasPackage({ packages: ["pi-skills"] }, sources.pi), false)
  assert.equal(piHasPackage({ packages: [{ source: "git:github.com/stigtsp/mellomting@v1" }] }, sources.pi), true)
  assert.equal(piHasPackage(undefined, sources.pi), false)
})

test("--agent is required and must be one the installer knows", (t) => {
  const { install } = sandbox(t)
  assert.throws(() => install("https://edge.example"), /--agent must be opencode, pi or maki/)
  assert.throws(() => install("--agent", "codex", "https://edge.example"), /--agent must be/)
  assert.throws(() => install("--agent", "pi"), /usage/)
  assert.throws(() => install("--agent", "pi", "https://a.example", "https://b.example"), /usage/)
  assert.throws(() => install("--agent", "pi", "http://edge.example"), /plain http/)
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

test("pi: the edges go to mellomting.json, and pi install runs while the package is not listed", (t) => {
  const { p, install, ran, runner, read } = sandbox(t)
  const { code, lines } = install("--agent", "pi", "https://edge.example")
  assert.equal(code, 0)
  assert.match(lines.at(-1), /run \/login, choose edge.example/)
  assert.deepEqual(ran, [["pi", "install", "git:github.com/stigtsp/mellomting"]])
  // Once pi lists it, it is not installed again.
  mkdirSync(path.dirname(p.piSettings), { recursive: true })
  writeFileSync(p.piSettings, JSON.stringify({ packages: ["git:github.com/stigtsp/mellomting"] }))
  install("--agent", "pi", "http://127.0.0.1:8080", "--insecure")
  assert.equal(ran.length, 1)
  assert.deepEqual(read(p.piEdges), { edges: [{ baseURL: "https://edge.example" }, { baseURL: "http://127.0.0.1:8080", insecure: true }] })
  // Without pi on PATH the command is printed for the user to run.
  writeFileSync(p.piSettings, "{}")
  runner.status = null
  runner.error = new Error("ENOENT")
  assert.match(install("--agent", "pi", "https://edge.example").lines.join("\n"), /run it yourself: pi install git:github.com\/stigtsp\/mellomting/)
})

test("maki: the package is written with a manifest naming exactly the edges' hosts", (t) => {
  const { p, install } = sandbox(t)
  const { lines } = install("--agent", "maki", "https://edge.example")
  assert.match(lines.at(-1), /maki auth login mellomting-edge_example/)
  install("--agent", "maki", "http://127.0.0.1:8080/v1", "--insecure")
  const file = (f) => readFileSync(path.join(p.maki, f), "utf8")
  assert.equal(file("lua/mellomting.lua"), readFileSync(new URL("./maki/mellomting.lua", import.meta.url), "utf8"))
  assert.match(file("plugin.toml"), /providers = \["mellomting-edge_example", "mellomting-127_0_0_1_8080"\]/)
  assert.match(file("plugin.toml"), /net_hosts = \["edge\.example:443", "127\.0\.0\.1:8080"\]/)
  assert.deepEqual(JSON.parse(file("edges.json")).edges.length, 2)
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
  assert.equal(out.stdout, `mellomting-edge_example|https://edge.example/v1|${name}`)
  assert.equal(spawnSync(lua, ["-e", `io.write(${luaString("tab\tnul\0é")})`], { encoding: "utf8" }).stdout, "tab\tnul\0é")
})
