// /mellomting in pi: lists, adds and removes edges, keeping the edge list
// file and pi's registered providers in step. Kept apart from index.js so
// it runs under node --test without pi.

import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs"
import path from "node:path"
import { edgeFromArgs, edgeList, edgeOptions, edges, withEdge } from "../shared/edges.js"

export const usage = "/mellomting https://edge.example [--name Name] [--id id] [--api-key-env VAR] [--insecure], /mellomting remove <id or host>, or /mellomting to list"

// words splits a command line on spaces, keeping "double quoted" words
// whole, so --name "Home lab" is one name.
export function words(line) {
  return [...String(line ?? "").matchAll(/"([^"]*)"|(\S+)/g)].map((m) => m[1] ?? m[2])
}

// readEdges is the list in file, empty when there is none yet.
export function readEdges(file) {
  if (!existsSync(file)) return []
  return edgeList(JSON.parse(readFileSync(file, "utf8")))
}

function writeEdges(file, list) {
  mkdirSync(path.dirname(file), { recursive: true })
  writeFileSync(file, JSON.stringify(edgeOptions(list), null, 2) + "\n")
}

const checked = (list) => (list.length ? edges(edgeOptions(list)) : [])

// runCommand carries out one /mellomting line and returns what to tell the
// user. register and unregister change pi's providers, which pi applies at
// once after startup. The file is written before pi is told, so a list pi
// would refuse is never saved.
export function runCommand(line, { file, register, unregister }) {
  const args = words(line)
  const known = readEdges(file)
  const before = checked(known)

  if (args.length === 0 || (args.length === 1 && args[0] === "list")) {
    if (before.length === 0) return `no edges yet; add one: ${usage}`
    return before.map((e) => `${e.providerID}  ${e.api}`).join("\n")
  }

  if (args[0] === "remove") {
    if (args.length !== 2) throw new Error(`usage: ${usage}`)
    const at = before.findIndex((e) => e.id === args[1] || e.host === args[1])
    if (at < 0) throw new Error(`no edge ${args[1]}; /mellomting lists them`)
    writeEdges(file, known.filter((_, i) => i !== at))
    unregister(before[at].providerID)
    return `removed ${before[at].name}; its key stays stored until /logout`
  }

  const { edge, explicit } = edgeFromArgs(args)
  const list = withEdge(known, edge, explicit)
  const after = checked(list)
  // withEdge appends the edge it was given, under whatever id it settled.
  const added = after.at(-1)
  writeEdges(file, list)
  for (const e of before) if (e.providerID === added.providerID || !after.some((a) => a.providerID === e.providerID)) unregister(e.providerID)
  register(added)
  return added.apiKeyEnv
    ? `added ${added.name}; set ${added.apiKeyEnv} or run /login`
    : `added ${added.name}; run /login, choose ${added.name} and paste your API key`
}
