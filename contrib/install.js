#!/usr/bin/env node
// Sets up a coding agent to use a Mellomting edge:
//
//   npx github:stigtsp/mellomting --agent opencode|maki https://edge.example
//
// Running it again adds another edge, or updates one already listed. It
// never asks for the API key: each agent's own login stores it.
//
//   opencode  adds the plugin to opencode.json
//   maki      writes a package into maki's package directory, with a
//             plugin.toml that lets it reach exactly the listed edges
//
// pi needs no installer: `pi install` fetches the package and its
// /mellomting command adds edges, so --agent pi says that instead.
//
// A settings file that is not plain JSON (opencode allows comments) is
// left alone and the entry to add is printed instead. Files it rewrites
// keep a .bak copy.

import { createHash } from "node:crypto"
import { copyFileSync, existsSync, mkdirSync, readFileSync, realpathSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import path from "node:path"
import { fileURLToPath } from "node:url"
import { edgeFromArgs, edgeList, edgeOptions, edges, withEdge } from "./shared/edges.js"

// Where opencode installs the code from, and where pi does. Written here
// rather than read from package.json, whose repository field npm rewrites
// on install.
export const sources = {
  opencode: "github:stigtsp/mellomting",
  pi: "git:github.com/stigtsp/mellomting",
}

// paths is where each agent keeps what the installer writes, following
// each agent's own directory conventions.
export function paths(env = process.env) {
  const home = homedir()
  const config = env.XDG_CONFIG_HOME || path.join(home, ".config")
  const data = env.XDG_DATA_HOME || path.join(home, ".local", "share")
  return {
    opencode: path.join(config, "opencode", "opencode.json"),
    // A package placed by hand; "core" is maki's own and never scanned.
    maki: path.join(data, "maki", "site", "pack", "mellomting", "start", "mellomting"),
  }
}

// repo reduces a package spec to the repository it names, however it is
// spelled (github:, git:github.com/, git+https://github.com/...git, with
// or without a #ref or pi's @ref), so an entry written before is
// recognised.
export function repo(spec) {
  return String(spec)
    .split("#")[0]
    .replace(/^(git\+)?(https?|ssh):\/\/(git@)?github\.com\//, "github:")
    .replace(/^git:(git@)?github\.com[:/]/, "github:")
    .replace(/^(github:[^/@]+\/[^/@]+)@.*$/, "$1")
    .replace(/\.git$/, "")
    .toLowerCase()
}

const entryPackage = (p) => (typeof p === "string" ? p : (p?.package ?? p?.source))

// The package name a checkout of this repository has in package.json.
const packageName = "mellomting-agents"

// ours says whether an opencode plugin entry is this plugin: from GitHub
// in any spelling, from source, or from a local checkout of it. A checkout
// is known by its package.json rather than its path, so another local
// plugin is never taken for this one and overwritten.
export function ours(entry, source) {
  const spec = entryPackage(entry)
  if (typeof spec !== "string") return false
  if (repo(spec) === repo(sources.opencode) || (source !== undefined && repo(spec) === repo(source))) return true
  if (!path.isAbsolute(spec)) return false
  try {
    return JSON.parse(readFileSync(path.join(spec, "package.json"), "utf8")).name === packageName
  } catch {
    return false
  }
}

// withPlugin returns opencode's config with one plugin entry holding the
// edge list, so a switch between GitHub and a checkout never leaves
// opencode loading both. source, when given, is where the entry installs
// from; otherwise an entry already there keeps its spelling and any
// pinned ref.
export function withPlugin(config, list, source) {
  const plugins = Array.isArray(config.plugins) ? config.plugins : []
  const earlier = plugins.find((p) => ours(p, source))
  const pkg = source ?? entryPackage(earlier) ?? sources.opencode
  return { ...config, plugins: [...plugins.filter((p) => !ours(p, source)), { package: pkg, options: edgeOptions(list) }] }
}

// opencodeEdges is the edge list in opencode's config, if any.
export function opencodeEdges(config) {
  const entry = (Array.isArray(config.plugins) ? config.plugins : []).find((p) => ours(p))
  return edgeList(typeof entry === "object" ? entry.options : undefined)
}

// luaString quotes s for Lua source. Names come from the command line, so
// every byte that could end the string or the line is escaped, and so is
// every byte outside printable ASCII: Lua strings are bytes, and a decimal
// escape per UTF-8 byte rebuilds them exactly.
export function luaString(s) {
  return `"${[...Buffer.from(String(s), "utf8")]
    .map((b) => (b === 0x22 || b === 0x5c || b < 0x20 || b > 0x7e ? `\\${String(b).padStart(3, "0")}` : String.fromCharCode(b)))
    .join("")}"`
}

// makiHost is the net_hosts pattern for an edge: its host and port, so the
// grant covers that one service.
function makiHost(edge) {
  const url = new URL(edge.root)
  return `${url.hostname}:${url.port || (url.protocol === "https:" ? "443" : "80")}`
}

// slugify is maki's own (maki-config providers.rs): lower case, every run
// of other characters one -, none at either end. maki's auth login passes
// the provider it is given through it before looking it up, so a provider
// whose name slugify would change can be registered but never logged in
// to.
function slugify(s) {
  return s
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, "-")
    .replace(/^-|-$/g, "")
}

// makiSlug is an edge's provider name in maki, which slugify leaves alone.
// Where slugify only spells each _ as -, no two ids share the result, and
// that is the name. Where it would also drop or merge characters (an id
// with -, from a host such as edge-lab.example or an --id such as
// home-lab, or with __, as IPv6 gives) the result could be another id's,
// so the name gains a hash of the id. Each name depends on its own edge
// alone, so adding an edge never renames another and strands its key.
export function makiSlug(id) {
  const slug = slugify(`mellomting-${id}`)
  if (!id.includes("-") && slug === `mellomting-${id.replaceAll("_", "-")}`) return slug
  return `${slug}-${createHash("sha256").update(id).digest("hex").slice(0, 6)}`
}

// makiFiles is what the installer writes into maki's package directory
// besides the module itself: the plugin entry with the edges, and the
// manifest granting the network to exactly their hosts.
export function makiFiles(list) {
  const checked = edges(edgeOptions(list))
  for (const edge of checked) {
    const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(new URL(edge.root).hostname)
    if (edge.root.startsWith("http:") && !loopback)
      throw new Error(`${edge.root}: maki allows plain http only on loopback; use https`)
  }
  // makiSlug keeps names apart, short of a host label that is exactly
  // another edge's hash; that would hand one edge the other's key, so it
  // is refused rather than trusted to chance.
  const slugs = new Map()
  for (const e of checked) {
    const slug = makiSlug(e.id)
    if (slugs.has(slug))
      throw new Error(`${e.root} and ${slugs.get(slug)} are both ${slug} in maki; give one --id`)
    slugs.set(slug, e.root)
  }
  const rows = checked
    .map((e) => `    { slug = ${luaString(makiSlug(e.id))}, name = ${luaString(e.name)}, base_url = ${luaString(e.api)} },`)
    .join("\n")
  const toml = (xs) => `[${xs.map((x) => JSON.stringify(x)).join(", ")}]`
  return {
    "plugin/mellomting.lua": `-- Written by the Mellomting installer; run it again to change the edges.\nrequire("mellomting").setup({\n  edges = {\n${rows}\n  },\n})\n`,
    "plugin.toml": `# Written by the Mellomting installer; run it again to change the edges.\nproviders = ${toml(checked.map((e) => makiSlug(e.id)))}\n\n[permissions]\nnet = true\nnet_hosts = ${toml([...new Set(checked.map(makiHost))])}\n`,
    "edges.json": JSON.stringify(edgeOptions(list), null, 2) + "\n",
  }
}

function readJSON(file) {
  if (!existsSync(file)) return { value: {}, exists: false }
  const text = readFileSync(file, "utf8")
  try {
    return { value: JSON.parse(text), exists: true }
  } catch {
    return { value: undefined, exists: true }
  }
}

function writeKeepingCopy(file, text) {
  mkdirSync(path.dirname(file), { recursive: true })
  if (existsSync(file)) copyFileSync(file, file + ".bak")
  writeFileSync(file, text)
}

const json = (value) => JSON.stringify(value, null, 2) + "\n"

// The agents: where each keeps its edge list, how it is written, and what
// to do next. read returns undefined for a file that is not plain JSON.
const agents = {
  opencode: {
    read(p) {
      const { value } = readJSON(p.opencode)
      return value === undefined ? undefined : opencodeEdges(value)
    },
    write(p, list, source) {
      const { value } = readJSON(p.opencode)
      writeKeepingCopy(p.opencode, json(withPlugin(value, list, source)))
      return [p.opencode]
    },
    manual: (list, source) => withPlugin({}, list, source).plugins[0],
    next: (edge) => `next, start opencode, run /connect, choose ${edge.name} and paste your API key`,
  },
  maki: {
    read(p) {
      const { value } = readJSON(path.join(p.maki, "edges.json"))
      return value === undefined ? undefined : edgeList(value)
    },
    write(p, list) {
      const files = {
        ...makiFiles(list),
        "lua/mellomting.lua": readFileSync(new URL("./maki/mellomting.lua", import.meta.url), "utf8"),
      }
      for (const [name, text] of Object.entries(files)) writeKeepingCopy(path.join(p.maki, name), text)
      return [p.maki]
    },
    manual: (list) => edgeOptions(list),
    next: (edge) => `next, store your API key for it, then start maki:\n\n  maki auth login ${makiSlug(edge.id)}\n`,
  },
}

// flag removes --name value from args and returns the value.
function flag(args, name) {
  const at = args.indexOf(name)
  return at >= 0 ? args.splice(at, 2)[1] : undefined
}

const usage =
  "usage: npx github:stigtsp/mellomting --agent opencode|maki https://edge.example [--id edge] [--name Edge] [--insecure] [--source <package>]"

export const piInstead = `pi needs no installer. In a shell: pi install ${sources.pi}
then in pi: /mellomting https://edge.example, and /login`

export function main(argv, env = process.env, log = console.log) {
  const args = argv.slice(2)
  const agentName = flag(args, "--agent")
  if (agentName === "pi") {
    log(piInstead)
    return 0
  }
  const agent = agents[agentName]
  if (!agent) throw new Error(`--agent must be opencode or maki (or pi, which needs no installer)\n${usage}`)
  const source = flag(args, "--source")
  let parsed
  try {
    parsed = edgeFromArgs(args)
  } catch (err) {
    throw new Error(`${err.message}\n${usage}`)
  }
  const { edge, explicit } = parsed
  const baseURL = edge.baseURL
  const p = paths(env)
  const known = agent.read(p)
  if (known === undefined) {
    log(`the ${agentName} settings file is not plain JSON (comments?); add this yourself:\n`)
    log(JSON.stringify(agent.manual([edge], source), null, 2))
    return 1
  }
  const list = withEdge(known, edge, explicit)
  const checked = edges(edgeOptions(list)) // refuse what the agent would refuse, before writing
  const written = agent.write(p, list, source)
  const added = checked.at(-1)
  log(`added ${baseURL} for ${agentName}: ${written.join(", ")}`)
  log(agent.next(added))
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
