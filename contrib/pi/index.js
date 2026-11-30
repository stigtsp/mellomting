// pi extension: the models Mellomting edges serve, with their context
// windows, output caps, image input and thinking switch, one pi provider
// per edge. /mellomting adds and removes edges, kept in
// <agent dir>/mellomting.json; /login offers each edge by name and stores
// its key.
//
// pi resolves this import to the pi-ai it bundles; nothing is installed.

import { createProvider, openAICompletionsApi } from "@earendil-works/pi-ai"
import { runCommand, readEdges, usage } from "./command.js"
import { configPath, edgeProvider } from "./provider.js"
import { edges, edgeOptions } from "../shared/edges.js"

export default function (pi) {
  const file = configPath()
  const register = (edge) => pi.registerProvider(edgeProvider(edge, { createProvider, openAICompletionsApi }))
  // A list that cannot be read or checked fails the load, rather than
  // leaving edges silently missing; none yet is the normal first start.
  let list
  try {
    list = readEdges(file)
  } catch (err) {
    throw new Error(`mellomting: cannot read ${file}: ${err.message}`)
  }
  if (list.length) for (const edge of edges(edgeOptions(list))) register(edge)

  pi.registerCommand("mellomting", {
    description: "Add, list or remove Mellomting edges",
    handler: async (args, ctx) => {
      try {
        const said = runCommand(args, { file, register, unregister: (id) => pi.unregisterProvider(id) })
        ctx.ui.notify(said, "info")
      } catch (err) {
        ctx.ui.notify(`mellomting: ${err.message}\nusage: ${usage}`, "error")
      }
    },
  })
}
