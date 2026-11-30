-- maki plugin: the models Mellomting edges serve, with their context
-- windows, output caps, image input and thinking switch, one maki provider
-- per edge. `maki auth login mellomting-<id>` stores each edge's key.
--
-- The installer copies this module into maki's package directory and
-- writes the plugin entry that calls setup with the edges, and the
-- plugin.toml that lets the package reach exactly those hosts. to_models
-- ports toModels in contrib/shared/edges.js; both are tested against
-- contrib/shared/testdata/models.json.

local M = {}

-- The longest model list read: the edge bounds its own, this only stops a
-- misconfigured URL from feeding maki an unbounded one.
M.max_models = 1024

local function has(list, value)
  if type(list) ~= "table" then
    return false
  end
  for _, v in ipairs(list) do
    if v == value then
      return true
    end
  end
  return false
end

-- count is a positive whole number of tokens, or nil. JSON null decodes to
-- maki.NIL, which is not a number, so it comes out nil too.
local function count(n)
  if type(n) == "number" and n > 0 and n == math.floor(n) and n < 2 ^ 53 then
    return n
  end
  return nil
end

-- to_models maps a /v1/models answer to maki model rows. Embedding models
-- are left out, since maki would offer them as chat models, and so are
-- decision models, which maki has no use for. Unknown image input and
-- reasoning are taken as absent.
function M.to_models(body)
  local rows = {}
  if type(body) ~= "table" or type(body.data) ~= "table" then
    return rows
  end
  for i, card in ipairs(body.data) do
    if i > M.max_models then
      break
    end
    if type(card) == "table" and type(card.id) == "string" and card.id ~= "" and #card.id <= 256 then
      local arch = type(card.architecture) == "table" and card.architecture or {}
      local outputs = arch.output_modalities
      local embedding = card.type == "embedding"
        or (type(outputs) == "table" and has(outputs, "embeddings") and not has(outputs, "text"))
      if not embedding and card.type ~= "decision" then
        local reasoning = has(card.supported_parameters, "reasoning")
        table.insert(rows, {
          id = card.id,
          tier = "strong",
          context_window = count(card.context_length),
          max_output_tokens = count(card.max_output_tokens),
          supports_vision = has(arch.input_modalities, "image"),
          supports_thinking = reasoning,
          -- Handed back to build_body as opts.model_info.
          extra = { thinking = reasoning },
        })
      end
    end
  end
  table.sort(rows, function(a, b)
    return a.id < b.id
  end)
  return rows
end

-- with_thinking switches thinking in the chat template, which Qwen and GLM
-- on vLLM and SGLang read from chat_template_kwargs, for the models the
-- edge says reason. opts.thinking is nil when thinking is off.
function M.with_thinking(body, opts)
  local info = opts and opts.model_info
  if type(info) ~= "table" or info.thinking ~= true then
    return body
  end
  local kwargs = type(body.chat_template_kwargs) == "table" and body.chat_template_kwargs or {}
  kwargs.enable_thinking = opts.thinking ~= nil
  body.chat_template_kwargs = kwargs
  return body
end

local function stored_key(slug)
  local stored = maki.provider.auth.get(slug)
  if type(stored) == "table" and type(stored.key) == "string" and stored.key ~= "" then
    return stored.key
  end
  return nil
end

-- setup registers each edge, given as { slug, name, base_url }.
function M.setup(opts)
  for _, edge in ipairs(opts.edges) do
    maki.provider.register({
      slug = edge.slug,
      display_name = edge.name,
      codec = "openai",
      base_url = edge.base_url,
      family = "generic",

      -- Without a key the request goes out unauthenticated and the edge
      -- refuses it, as a built-in provider without one fails.
      auth = function(ctx)
        local key = stored_key(ctx.slug)
        if not key then
          return {}
        end
        return { headers = { authorization = "Bearer " .. key } }
      end,

      list_models = function(ctx)
        local body, err = ctx.get_json("/models")
        if err then
          return nil, err
        end
        return M.to_models(body)
      end,

      build_body = function(_, body, _, body_opts)
        return M.with_thinking(body, body_opts)
      end,

      login = function(ctx)
        local key = ctx.prompt({ label = edge.name .. " API key: ", secret = true })
        key = key and key:match("^%s*(.-)%s*$") or ""
        if key == "" then
          ctx.print("No key entered, nothing was stored.")
          return
        end
        maki.provider.auth.set(ctx.slug, { key = key })
        ctx.print("Stored your key for " .. edge.name .. ".")
      end,
    })
  end
end

return M
