// Runs the maki plugin's Lua under a stand-in for maki's API, with the
// edge answer the JavaScript is tested against, and checks the two agree.
// Skipped without a lua or luajit on PATH.
import { test } from "node:test"
import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { readFileSync } from "node:fs"
import { fileURLToPath } from "node:url"
import { toModels } from "../shared/edges.js"
import { luaString } from "../install.js"

const lua = ["lua", "luajit"].find((bin) => spawnSync(bin, ["-v"]).status === 0)
const models = JSON.parse(readFileSync(new URL("../shared/testdata/models.json", import.meta.url), "utf8"))
const dir = fileURLToPath(new URL(".", import.meta.url))

// luaValue writes a JSON value as a Lua literal.
function luaValue(v) {
  if (Array.isArray(v)) return `{${v.map(luaValue).join(", ")}}`
  if (v && typeof v === "object")
    return `{${Object.entries(v).map(([k, x]) => `[${luaString(k)}] = ${luaValue(x)}`).join(", ")}}`
  if (typeof v === "string") return luaString(v)
  return String(v)
}

// run executes body with the module loaded as M, a stand-in maki whose
// registrations land in `registered`, and the edge answer as `answer`.
function run(body) {
  const script = `
package.path = ${luaString(dir + "?.lua")} .. ";" .. package.path
local registered, store = {}, {}
maki = { provider = {
  register = function(spec) table.insert(registered, spec) end,
  auth = { get = function(slug) return store[slug] end, set = function(slug, v) store[slug] = v end },
} }
local M = require("mellomting")
local answer = ${luaValue(models)}
local function show(v) if v == nil then return "nil" end return tostring(v) end
${body}`
  const out = spawnSync(lua, ["-"], { input: script, encoding: "utf8" })
  assert.equal(out.status, 0, out.stderr)
  return out.stdout.trim().split("\n")
}

test("to_models agrees with toModels on the shared edge answer", { skip: !lua && "no lua on PATH" }, () => {
  const rows = run(`for _, r in ipairs(M.to_models(answer)) do
    print(table.concat({ r.id, show(r.context_window), show(r.max_output_tokens), show(r.supports_vision), show(r.supports_thinking), r.tier }, "|"))
  end`)
  const expected = toModels(models)
    .filter((m) => m.type === "chat")
    .map((m) => [m.id, m.context ?? "nil", m.maxOutput ?? "nil", m.vision, m.reasoning, "strong"].join("|"))
  assert.deepEqual(rows, expected)
  assert.deepEqual(run(`print(#M.to_models(nil), #M.to_models({}), #M.to_models({ data = "x" }), #M.to_models({ data = { 1, "s" } }))`),
    ["0\t0\t0\t0"])
})

test("setup registers each edge with a login that stores the key it then sends", { skip: !lua && "no lua on PATH" }, () => {
  const out = run(`
M.setup({ edges = { { slug = "mellomting-edge_example", name = "edge.example", base_url = "https://edge.example/v1" } } })
local spec = registered[1]
print(#registered, spec.slug, spec.display_name, spec.codec, spec.base_url, spec.family)
local ctx = { slug = spec.slug }
print("before", show(next(spec.auth(ctx, "resolve"))))
spec.login({ slug = spec.slug, print = function() end, prompt = function(p) print("secret", show(p.secret)) return "  sk-test \\n" end })
print("after", spec.auth(ctx, "resolve").headers.authorization)
local listed = spec.list_models({ get_json = function(path) print("get", path) return answer end })
print("listed", #listed)
local _, err = spec.list_models({ get_json = function() return nil, "boom" end })
print("error", err)
local on = spec.build_body(ctx, {}, "q", { thinking = "high", model_info = { thinking = true } })
local off = spec.build_body(ctx, { chat_template_kwargs = { x = 1 } }, "q", { model_info = { thinking = true } })
local plain = spec.build_body(ctx, {}, "g", { thinking = "high", model_info = { thinking = false } })
print("thinking", show(on.chat_template_kwargs.enable_thinking), show(off.chat_template_kwargs.enable_thinking), show(off.chat_template_kwargs.x), show(plain.chat_template_kwargs))
`)
  assert.deepEqual(out, [
    "1\tmellomting-edge_example\tedge.example\topenai\thttps://edge.example/v1\tgeneric",
    "before\tnil",
    "secret\ttrue",
    "after\tBearer sk-test",
    "get\t/models",
    "listed\t4",
    "error\tboom",
    "thinking\ttrue\tfalse\t1\tnil",
  ])
})
