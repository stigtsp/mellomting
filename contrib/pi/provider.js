// The pi provider for one Mellomting edge. pi-ai's createProvider and
// openAICompletionsApi are passed in rather than imported, so this runs
// under node --test without pi; index.js passes the real ones.

import { homedir } from "node:os"
import path from "node:path"
import { listModels } from "../shared/edges.js"

// configPath is the edge list's file, in pi's own agent directory, which
// PI_CODING_AGENT_DIR moves. The installer writes it.
export function configPath(env = process.env) {
  return path.join(env.PI_CODING_AGENT_DIR || path.join(homedir(), ".pi", "agent"), "mellomting.json")
}

const timeoutMs = 15_000

// pi's defaults for what a card leaves out.
const defaultContext = 128_000
const defaultMaxTokens = 16_384

// piModel maps one edge model to pi's model shape.
export function piModel(edge, model) {
  const contextWindow = model.context ?? defaultContext
  return {
    id: model.id,
    name: model.id,
    api: "openai-completions",
    provider: edge.providerID,
    baseUrl: edge.api,
    reasoning: model.reasoning,
    input: model.vision ? ["text", "image"] : ["text"],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: Math.min(model.maxOutput ?? defaultMaxTokens, contextWindow),
    compat: {
      // vLLM, SGLang and Ollama all take a system message; not all take
      // the developer role pi otherwise sends to reasoning models.
      supportsDeveloperRole: false,
      supportsReasoningEffort: false,
      // The edge enforces its output cap on either field; this one every
      // backend reads.
      maxTokensField: "max_tokens",
      supportsUsageInStreaming: true,
      // Qwen and GLM switch thinking in the chat template, which vLLM and
      // SGLang take as chat_template_kwargs. Only for models the edge
      // says reason, so the switch is not offered where it does nothing.
      ...(model.reasoning
        ? { thinkingFormat: "chat-template", chatTemplateKwargs: { enable_thinking: { $var: "thinking.enabled" } } }
        : {}),
    },
  }
}

// edgeProvider builds the provider for edge. /login asks for the key as a
// secret and pi stores it. An edge can also name an environment variable.
export function edgeProvider(edge, { createProvider, openAICompletionsApi }) {
  return createProvider({
    id: edge.providerID,
    name: edge.name,
    baseUrl: edge.api,
    auth: {
      apiKey: {
        name: `${edge.name} API key`,
        async login(interaction) {
          const key = await interaction.prompt({ type: "secret", message: `${edge.name} API key` })
          return { type: "api_key", key: key.trim() }
        },
        async resolve({ credential, ctx }) {
          if (credential?.key) return { auth: { apiKey: credential.key }, source: "stored API key" }
          const key = edge.apiKeyEnv && await ctx.env(edge.apiKeyEnv)
          return key ? { auth: { apiKey: key }, source: edge.apiKeyEnv } : undefined
        },
      },
    },
    models: [],
    // Without /login nothing has cached the model list, and pi -p fetches
    // one at startup only for a provider that has this hook. The edge
    // recommends no model, so pi takes the saved default or the first.
    ...(edge.apiKeyEnv ? { getDefaultModelId: () => undefined } : {}),
    // Decision models are left out: pi has no use for /v1/systemone.
    async fetchModels({ credential, allowNetwork, signal }) {
      if (!allowNetwork) throw new Error("offline")
      const key = credential?.key || (edge.apiKeyEnv && process.env[edge.apiKeyEnv])
      if (!key?.trim()) throw new Error(edge.apiKeyEnv
        ? `no API key for ${edge.name}; set ${edge.apiKeyEnv} or run /login`
        : `not logged in to ${edge.name}; run /login`)
      const signals = [AbortSignal.timeout(timeoutMs), ...(signal ? [signal] : [])]
      const models = await listModels(edge, key, AbortSignal.any(signals))
      return models.filter((m) => m.type === "chat").map((m) => piModel(edge, m))
    },
    api: openAICompletionsApi(),
  })
}
