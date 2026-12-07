// Display metadata only: aliases must never change API platform values or account/group eligibility.
const tones = {
  green: { light: "border-emerald-200 bg-emerald-50 text-emerald-700", dark: "dark:border-emerald-800/70 dark:bg-emerald-950/30 dark:text-emerald-400" },
  orange: { light: "border-orange-200 bg-orange-50 text-orange-700", dark: "dark:border-orange-800/70 dark:bg-orange-950/30 dark:text-orange-400" },
  blue: { light: "border-blue-200 bg-blue-50 text-blue-700", dark: "dark:border-blue-800/70 dark:bg-blue-950/30 dark:text-blue-400" },
  violet: { light: "border-violet-200 bg-violet-50 text-violet-700", dark: "dark:border-violet-800/70 dark:bg-violet-950/30 dark:text-violet-400" },
  rose: { light: "border-rose-200 bg-rose-50 text-rose-700", dark: "dark:border-rose-800/70 dark:bg-rose-950/30 dark:text-rose-400" },
  neutral: { light: "border-zinc-300 bg-zinc-100 text-zinc-800", dark: "dark:border-zinc-600 dark:bg-zinc-800 dark:text-zinc-100" },
} as const

type VendorTone = { readonly light: string; readonly dark: string }
type VendorDefinition = {
  id: string
  label: string
  aliases: readonly string[]
  tone: VendorTone
}

export const modelVendors = [
  { id: "openai", label: "OpenAI", aliases: ["open ai", "chatgpt"], tone: tones.green },
  { id: "anthropic", label: "Anthropic", aliases: [], tone: tones.orange },
  { id: "claude", label: "Claude", aliases: ["claude ai"], tone: tones.orange },
  { id: "google", label: "Google", aliases: ["谷歌"], tone: tones.blue },
  { id: "gemini", label: "Gemini", aliases: ["google gemini"], tone: tones.blue },
  { id: "xai", label: "xAI", aliases: ["x.ai"], tone: tones.neutral },
  { id: "grok", label: "Grok", aliases: ["xai grok"], tone: tones.neutral },
  { id: "deepseek", label: "DeepSeek", aliases: ["deep seek", "深度求索"], tone: tones.blue },
  { id: "alibabacloud", label: "阿里云", aliases: ["alibaba", "aliyun", "alibaba cloud", "阿里巴巴", "阿里云百炼", "百炼", "dashscope"], tone: tones.orange },
  { id: "qwen", label: "Qwen", aliases: ["通义", "通义千问", "千问", "tongyi", "qwq"], tone: tones.violet },
  { id: "zhipu", label: "智谱 AI", aliases: ["zhipu ai", "智谱", "智谱ai", "智谱清言", "bigmodel"], tone: tones.blue },
  { id: "glm", label: "GLM", aliases: ["chatglm", "chat glm"], tone: tones.blue },
  { id: "zai", label: "Z.ai", aliases: ["z.ai", "z ai"], tone: tones.neutral },
  { id: "moonshot", label: "月之暗面", aliases: ["moonshot ai", "月之暗面ai"], tone: tones.neutral },
  { id: "kimi", label: "Kimi", aliases: ["kimi ai"], tone: tones.neutral },
  { id: "minimax", label: "MiniMax", aliases: ["mini max", "稀宇", "稀宇科技", "海螺", "海螺ai", "hailuo"], tone: tones.rose },
  { id: "tencent", label: "腾讯", aliases: ["腾讯云", "tencent cloud"], tone: tones.blue },
  { id: "hunyuan", label: "混元", aliases: ["腾讯混元", "tencent hunyuan"], tone: tones.blue },
  { id: "bytedance", label: "字节跳动", aliases: ["byte dance", "字节"], tone: tones.blue },
  { id: "doubao", label: "豆包", aliases: ["字节豆包"], tone: tones.blue },
  { id: "volcengine", label: "火山引擎", aliases: ["volcano engine", "火山方舟", "volcengine ark"], tone: tones.blue },
  { id: "baidu", label: "百度", aliases: ["百度云", "baidu cloud", "千帆", "百度千帆", "qianfan"], tone: tones.blue },
  { id: "huawei", label: "华为", aliases: ["华为云", "huawei cloud", "huaweicloud", "pangu", "pan-gu", "盘古"], tone: tones.rose },
  { id: "wenxin", label: "文心一言", aliases: ["ernie", "文心", "百度文心"], tone: tones.blue },
  { id: "stepfun", label: "阶跃星辰", aliases: ["step fun", "step"], tone: tones.blue },
  { id: "xiaomi", label: "小米", aliases: ["mimo", "xiaomi mimo", "小米mimo"], tone: tones.neutral },
  { id: "mistral", label: "Mistral", aliases: ["mistral ai", "mistralai"], tone: tones.orange },
  { id: "meta", label: "Meta", aliases: ["meta ai", "llama"], tone: tones.blue },
  { id: "cohere", label: "Cohere", aliases: [], tone: tones.green },
  { id: "yi", label: "零一万物", aliases: ["01ai", "01.ai", "lingyiwanwu", "zeroone"], tone: tones.blue },
  { id: "spark", label: "讯飞星火", aliases: ["iflytek", "iflytek spark", "sparkdesk", "讯飞", "科大讯飞", "星火"], tone: tones.blue },
  { id: "baichuan", label: "百川智能", aliases: ["baichuan ai", "百川"], tone: tones.orange },
  { id: "sensenova", label: "商汤日日新", aliases: ["sensetime", "商汤", "日日新"], tone: tones.violet },
  { id: "perplexity", label: "Perplexity", aliases: ["perplexity ai"], tone: tones.green },
  { id: "stability", label: "Stability AI", aliases: ["stability ai", "stable diffusion"], tone: tones.violet },
  { id: "flux", label: "Black Forest Labs", aliases: ["blackforestlabs", "black forest labs", "bfl"], tone: tones.neutral },
  { id: "nvidia", label: "NVIDIA", aliases: ["英伟达", "nvidia nim"], tone: tones.green },
  { id: "siliconflow", label: "硅基流动", aliases: ["silicon flow", "siliconcloud", "silicon cloud"], tone: tones.violet },
  { id: "openrouter", label: "OpenRouter", aliases: ["open router"], tone: tones.neutral },
  { id: "microsoft", label: "Microsoft", aliases: ["微软"], tone: tones.blue },
  { id: "azure", label: "Azure", aliases: ["azure openai", "azure ai", "微软云"], tone: tones.blue },
  { id: "amazon", label: "Amazon", aliases: ["亚马逊"], tone: tones.orange },
  { id: "aws", label: "AWS", aliases: ["amazon web services", "亚马逊云"], tone: tones.orange },
  { id: "bedrock", label: "Amazon Bedrock", aliases: ["amazon bedrock", "aws bedrock"], tone: tones.orange },
  { id: "vertexai", label: "Vertex AI", aliases: ["vertex ai", "google vertex ai", "google vertex"], tone: tones.blue },
  { id: "ollama", label: "Ollama", aliases: [], tone: tones.neutral },
  { id: "groq", label: "Groq", aliases: [], tone: tones.orange },
  { id: "together", label: "Together AI", aliases: ["together ai", "togetherai"], tone: tones.blue },
  { id: "fireworks", label: "Fireworks AI", aliases: ["fireworks ai", "fireworksai"], tone: tones.rose },
  { id: "deepinfra", label: "DeepInfra", aliases: ["deep infra"], tone: tones.blue },
  { id: "antigravity", label: "Antigravity", aliases: ["google antigravity"], tone: tones.blue },
] as const satisfies readonly VendorDefinition[]

export type ModelVendorID = (typeof modelVendors)[number]["id"]
export type ModelVendor = { readonly id: ModelVendorID; readonly label: string; readonly tone: VendorTone }

function vendorKey(value: string): string {
  return value.normalize("NFKC").trim().toLowerCase().replace(/[\s._-]+/g, "")
}

const vendorsByAlias = new Map<string, ModelVendor>()
for (const vendor of modelVendors) {
  for (const alias of [vendor.id, vendor.label, ...vendor.aliases]) vendorsByAlias.set(vendorKey(alias), vendor)
}

// Match explicit provider names only. An OpenAI-compatible platform remains OpenAI even if
// account names, group descriptions or model names happen to mention another vendor.
export function resolveModelVendor(value: string | null | undefined): ModelVendor | undefined {
  return value ? vendorsByAlias.get(vendorKey(value)) : undefined
}
