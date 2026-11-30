// pi extension: the models Mellomting edges serve, with their context
// windows, output caps, image input and thinking switch, one pi provider
// per edge. /login offers each edge by name and stores its key; the edge
// list is in <agent dir>/mellomting.json, which the installer writes.
//
// pi resolves this import to the pi-ai it bundles; nothing is installed.

import { readFileSync } from "node:fs"
import { createProvider, openAICompletionsApi } from "@earendil-works/pi-ai"
import { edges } from "../shared/edges.js"
import { configPath, edgeProvider } from "./provider.js"

export default function (pi) {
  const file = configPath()
  let options
  try {
    options = JSON.parse(readFileSync(file, "utf8"))
  } catch (err) {
    throw new Error(`mellomting: cannot read ${file} (run the installer with --agent pi): ${err.message}`)
  }
  for (const edge of edges(options)) pi.registerProvider(edgeProvider(edge, { createProvider, openAICompletionsApi }))
}
