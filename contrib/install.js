#!/usr/bin/env node
// Sets up a coding agent to use a Mellomting edge:
//
//   npx github:stigtsp/mellomting --agent opencode|pi|maki https://edge.example
//
// Running it again adds another edge, or updates one already listed. It
// never asks for the API key: each agent's own login stores it.
//
//   opencode  adds the plugin to opencode.json
//   pi        writes the edge list to mellomting.json in pi's agent
//             directory and runs `pi install` for the package, which pi
//             records in its settings.json
//   maki      writes a package into maki's package directory, with a
//             plugin.toml that lets it reach exactly the listed edges
//
// A settings file that is not plain JSON (opencode allows comments) is
// left alone and the entry to add is printed instead. Files it rewrites
// keep a .bak copy.

import { spawnSync } from "node:child_process"
import { copyFileSync, existsSync, mkdirSync, readFileSync, realpathSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import path from "node:path"
import { fileURLToPath } from "node:url"
import { configPath as piEdgesPath } from "./pi/provider.js"
import { defaultID, edgeList, edgeOptions, edges, withEdge } from "./shared/edges.js"

// Where opencode and pi install the code from. Written here rather than
// read from package.json, whose repository field npm rewrites on install.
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
  const piEdges = piEdgesPath(env)
  return {
    opencode: path.join(config, "opencode", "opencode.json"),
    piSettings: path.join(path.dirname(piEdges), "settings.json"),
    piEdges,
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

// withPlugin returns opencode's config with the plugin entry holding the
// edge list. An entry already there keeps its spelling and any pinned ref.
export function withPlugin(config, source, list) {
  const plugins = Array.isArray(config.plugins) ? config.plugins : []
  const same = (p) => typeof entryPackage(p) === "string" && repo(entryPackage(p)) === repo(source)
  const earlier = plugins.find(same)
  const pkg = entryPackage(earlier) ?? source
  return { ...config, plugins: [...plugins.filter((p) => !same(p)), { package: pkg, options: edgeOptions(list) }] }
}

// opencodeEdges is the edge list in opencode's config, if any.
export function opencodeEdges(config) {
  const entry = (Array.isArray(config.plugins) ? config.plugins : []).find(
    (p) => typeof entryPackage(p) === "string" && repo(entryPackage(p)) === repo(sources.opencode),
  )
  return edgeList(typeof entry === "object" ? entry.options : undefined)
}

// piHasPackage says whether pi's settings already list the package.
export function piHasPackage(settings, source) {
  const packages = Array.isArray(settings?.packages) ? settings.packages : []
  return packages.some((p) => typeof entryPackage(p) === "string" && repo(entryPackage(p)) === repo(source))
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
  const rows = checked
    .map((e) => `    { slug = ${luaString(e.providerID)}, name = ${luaString(e.name)}, base_url = ${luaString(e.api)} },`)
    .join("\n")
  const toml = (xs) => `[${xs.map((x) => JSON.stringify(x)).join(", ")}]`
  return {
    "plugin/mellomting.lua": `-- Written by the Mellomting installer; run it again to change the edges.\nrequire("mellomting").setup({\n  edges = {\n${rows}\n  },\n})\n`,
    "plugin.toml": `# Written by the Mellomting installer; run it again to change the edges.\nproviders = ${toml(checked.map((e) => e.providerID))}\n\n[permissions]\nnet = true\nnet_hosts = ${toml([...new Set(checked.map(makiHost))])}\n`,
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
      writeKeepingCopy(p.opencode, json(withPlugin(value, source ?? sources.opencode, list)))
      return [p.opencode]
    },
    manual: (list, source) => withPlugin({}, source ?? sources.opencode, list).plugins[0],
    next: (edge) => `start opencode, run /connect, choose ${edge.name} and paste your API key`,
  },
  pi: {
    read(p) {
      const { value } = readJSON(p.piEdges)
      return value === undefined ? undefined : edgeList(value)
    },
    // pi documents automatic installs only for project packages, so the
    // package is installed with pi's own command, which also records it.
    write(p, list, source, run, log) {
      writeKeepingCopy(p.piEdges, json(edgeOptions(list)))
      const from = source ?? sources.pi
      if (!piHasPackage(readJSON(p.piSettings).value, from)) {
        const result = run("pi", ["install", from], { stdio: "inherit" })
        if (result.error || result.status !== 0) log(`could not run pi install; run it yourself: pi install ${from}`)
      }
      return [p.piEdges]
    },
    manual: (list) => edgeOptions(list),
    next: (edge) => `start pi, run /login, choose ${edge.name} and paste your API key`,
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
    next: (edge) => `run maki auth login ${edge.providerID} and paste your API key, then start maki`,
  },
}

// flag removes --name value from args and returns the value.
function flag(args, name) {
  const at = args.indexOf(name)
  return at >= 0 ? args.splice(at, 2)[1] : undefined
}

// toggle removes --name from args and says whether it was there.
function toggle(args, name) {
  const at = args.indexOf(name)
  if (at >= 0) args.splice(at, 1)
  return at >= 0
}

const usage =
  "usage: npx github:stigtsp/mellomting --agent opencode|pi|maki https://edge.example [--id edge] [--name Edge] [--insecure] [--source <package>]"

export function main(argv, env = process.env, log = console.log, run = spawnSync) {
  const args = argv.slice(2)
  const agentName = flag(args, "--agent")
  const source = flag(args, "--source")
  const id = flag(args, "--id")
  const name = flag(args, "--name")
  const insecure = toggle(args, "--insecure")
  const raw = args[0]
  if (!raw || raw.startsWith("-") || args.length > 1) throw new Error(usage)
  const agent = agents[agentName]
  if (!agent) throw new Error(`--agent must be opencode, pi or maki\n${usage}`)
  const baseURL = raw.replace(/\/+$/, "")
  const edge = {
    baseURL,
    ...(id && id !== defaultID(baseURL) ? { id } : {}),
    ...(name ? { name } : {}),
    ...(insecure ? { insecure: true } : {}),
  }
  const p = paths(env)
  const known = agent.read(p)
  if (known === undefined) {
    log(`the ${agentName} settings file is not plain JSON (comments?); add this yourself:\n`)
    log(JSON.stringify(agent.manual([edge], source), null, 2))
    return 1
  }
  const list = withEdge(known, edge, id !== undefined)
  const checked = edges(edgeOptions(list)) // refuse what the agent would refuse, before writing
  const written = agent.write(p, list, source, run, log)
  const added = checked.find((e) => e.host === new URL(baseURL).host)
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
