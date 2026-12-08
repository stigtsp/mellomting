// The Codex part of the installer. Codex has no plugin API for providers
// or models, and reads model lists only in its own catalog format, which
// carries a system prompt per model; so the installer writes what Codex
// reads instead: a provider table in config.toml, holding the edge's key,
// and one profile file per model, used with `codex -p <profile>`.
//
// The provider table is ours whole: from its header to the next table. A
// rerun replaces it and leaves every other line of config.toml as it was,
// including what Codex itself writes there. Profile files are ours when
// they start with our header and name the edge's provider.

import { createHash } from "node:crypto"
import { chmodSync, copyFileSync, existsSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import path from "node:path"

// codexHome is Codex's directory, which CODEX_HOME moves.
export function codexHome(env = process.env) {
  return env.CODEX_HOME || path.join(homedir(), ".codex")
}

// tomlString quotes s as a TOML basic string. TOML forbids control
// characters and DEL in one, which JSON.stringify leaves as they are.
export function tomlString(s) {
  return JSON.stringify(String(s)).replace(/[\u007f]/g, "\\u007f")
}

const escapeRe = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")

// providerTable is the edge's provider table. Codex accepts only the
// Responses API.
export function providerTable(edge, key) {
  return [
    `[model_providers.${edge.providerID}]`,
    "# Written by the Mellomting installer; run it again to change it.",
    `name = ${tomlString(edge.name)}`,
    `base_url = ${tomlString(edge.api)}`,
    `wire_api = "responses"`,
    `experimental_bearer_token = ${tomlString(key)}`,
  ].join("\n")
}

// withProvider returns config.toml's text with the edge's provider table
// in place of any earlier one.
export function withProvider(text, edge, key) {
  const id = escapeRe(edge.providerID)
  const header = new RegExp(`^\\s*\\[\\s*model_providers\\.(?:${id}|"${id}")\\s*\\]\\s*(#.*)?$`)
  const lines = text === "" ? [] : text.replace(/\n+$/, "").split("\n")
  const kept = []
  for (let i = 0; i < lines.length; i++) {
    if (!header.test(lines[i])) {
      kept.push(lines[i])
      continue
    }
    while (i + 1 < lines.length && !/^\s*\[/.test(lines[i + 1])) i++
  }
  while (kept.length > 0 && kept.at(-1).trim() === "") kept.pop()
  return (kept.length > 0 ? kept.join("\n") + "\n\n" : "") + providerTable(edge, key) + "\n"
}

const profileHeader = "# Written by the Mellomting installer; run it again to update it."

// profileNames gives each model its profile name: mt-<edge id>-<model>,
// with every run of characters a profile name may not hold (Codex takes
// letters, digits, _ and -) spelled -. Models that would share a name
// each gain a hash of their id.
export function profileNames(edge, models) {
  const slug = (m) => m.id.replace(/[^A-Za-z0-9_-]+/g, "-").replace(/^-+|-+$/g, "") || "model"
  const count = new Map()
  for (const m of models) count.set(slug(m), (count.get(slug(m)) ?? 0) + 1)
  return new Map(
    models.map((m) => {
      let name = `mt-${edge.id}-${slug(m)}`
      if (count.get(slug(m)) > 1) name += "-" + createHash("sha256").update(m.id).digest("hex").slice(0, 6)
      return [m.id, name]
    }),
  )
}

// codexModels are the models worth a profile: Codex works through tools,
// and sends only chat requests.
export function codexModels(models) {
  return models.filter((m) => m.type === "chat" && m.tools)
}

// profileText is one model's profile file.
export function profileText(edge, model) {
  return [
    profileHeader,
    `model = ${tomlString(model.id)}`,
    `model_provider = ${tomlString(edge.providerID)}`,
    ...(model.context ? [`model_context_window = ${model.context}`] : []),
  ].join("\n") + "\n"
}

// ownProfile says whether a profile file was written for this edge.
function ownProfile(text, edge) {
  return text.startsWith(profileHeader + "\n") && text.includes(`\nmodel_provider = ${tomlString(edge.providerID)}\n`)
}

// writeSecret writes a file only its owner can read, keeping a copy of
// the one it replaces, which holds the key as well.
function writeSecret(file, text) {
  mkdirSync(path.dirname(file), { recursive: true })
  if (existsSync(file)) {
    copyFileSync(file, file + ".bak")
    chmodSync(file + ".bak", 0o600)
  }
  writeFileSync(file, text, { mode: 0o600 })
  chmodSync(file, 0o600)
}

// writeCodex writes the edge's provider and its models' profiles into
// home, removes the profiles of models the edge no longer lists, and
// returns the profile names written.
export function writeCodex(home, edge, key, models) {
  const config = path.join(home, "config.toml")
  writeSecret(config, withProvider(existsSync(config) ? readFileSync(config, "utf8") : "", edge, key))
  const names = profileNames(edge, models)
  const wanted = new Set([...names.values()].map((n) => n + ".config.toml"))
  for (const f of readdirSync(home)) {
    if (!f.startsWith(`mt-${edge.id}-`) || !f.endsWith(".config.toml") || wanted.has(f)) continue
    if (ownProfile(readFileSync(path.join(home, f), "utf8"), edge)) rmSync(path.join(home, f))
  }
  for (const m of models) writeFileSync(path.join(home, names.get(m.id) + ".config.toml"), profileText(edge, m))
  return [...names.values()]
}
