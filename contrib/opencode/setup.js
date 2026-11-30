#!/usr/bin/env node
// Adds the Mellomting plugin to opencode's user config:
//
//   npx github:stigtsp/mellomting https://edge.example
//
// It edits ~/.config/opencode/opencode.json only when that file is plain
// JSON, keeping a .bak copy; a file with comments is left alone and the
// entry to add is printed instead. The API key is not asked for: /connect
// in opencode stores it.

import { readFileSync, writeFileSync, existsSync, mkdirSync, copyFileSync, realpathSync } from "node:fs"
import { homedir } from "node:os"
import path from "node:path"
import { fileURLToPath } from "node:url"
import { edges } from "./models.js"

export function configPath(env = process.env) {
  const base = env.XDG_CONFIG_HOME || path.join(homedir(), ".config")
  return path.join(base, "opencode", "opencode.json")
}

// pluginSpec is where opencode installs the plugin from: the repository
// this package was installed from, as package.json names it.
export function pluginSpec() {
  const pkg = JSON.parse(readFileSync(new URL("../../package.json", import.meta.url), "utf8"))
  const url = typeof pkg.repository === "string" ? pkg.repository : pkg.repository?.url
  if (!url) throw new Error("package.json names no repository to install from; pass --source <spec>")
  return url
}

// withPlugin returns config with the edge added to the plugin's entry,
// replacing an edge with the same id; the entry is created if missing.
// One edge is written as { baseURL }, several as { edges: [...] }.
export function withPlugin(config, spec, edge) {
  const plugins = Array.isArray(config.plugins) ? config.plugins : []
  const same = (p) => (typeof p === "string" ? p : p?.package)?.split("#")[0] === spec.split("#")[0]
  const earlier = plugins.find(same)
  const old = earlier && typeof earlier === "object" ? earlier.options ?? {} : {}
  const known = Array.isArray(old.edges) ? old.edges : old.baseURL ? [{ id: old.id ?? "mellomting", ...old }] : []
  const id = edge.id ?? "mellomting"
  const list = [...known.filter((e) => (e.id ?? "mellomting") !== id), { ...edge, id }]
  const options =
    list.length === 1 && id === "mellomting"
      ? { baseURL: edge.baseURL, ...(edge.name ? { name: edge.name } : {}) }
      : { edges: list }
  return { ...config, plugins: [...plugins.filter((p) => !same(p)), { package: earlier?.package ?? spec, options }] }
}

// flag removes --name value from args and returns the value.
function flag(args, name) {
  const at = args.indexOf(name)
  return at >= 0 ? args.splice(at, 2)[1] : undefined
}

function main(argv) {
  const args = argv.slice(2)
  const source = flag(args, "--source")
  const id = flag(args, "--id")
  const name = flag(args, "--name")
  const raw = args[0]
  if (!raw || raw.startsWith("-")) {
    console.error("usage: npx github:stigtsp/mellomting https://edge.example [--id home --name Home] [--source <plugin spec>]")
    return 2
  }
  const baseURL = raw.replace(/\/+$/, "")
  const edge = { baseURL, ...(id ? { id } : {}), ...(name ? { name } : {}) }
  const spec = source ?? pluginSpec()
  const file = configPath()
  let config = {}
  if (existsSync(file)) {
    try {
      config = JSON.parse(readFileSync(file, "utf8"))
    } catch {
      console.log(`${file} is not plain JSON (comments?); add this to its "plugins" list yourself:\n`)
      console.log(JSON.stringify(withPlugin({}, spec, edge).plugins[0], null, 2))
      return 1
    }
  } else {
    mkdirSync(path.dirname(file), { recursive: true })
  }
  const next = withPlugin(config, spec, edge)
  edges(next.plugins.at(-1).options) // refuse an entry the plugin would refuse, before writing it
  if (existsSync(file)) copyFileSync(file, file + ".bak")
  writeFileSync(file, JSON.stringify(next, null, 2) + "\n")
  console.log(`added ${baseURL} to the Mellomting plugin in ${file}`)
  console.log(`start opencode, run /connect, choose ${name ?? id ?? "Mellomting"} and paste your API key`)
  return 0
}

// npx runs the script through a node_modules/.bin symlink.
if (process.argv[1] && fileURLToPath(import.meta.url) === realpathSync(process.argv[1])) {
  try {
    process.exitCode = main(process.argv)
  } catch (err) {
    console.error(`error: ${err.message}`)
    process.exitCode = 1
  }
}
