import { Globe } from "lucide-react"
import openaiIcon from "@lobehub/icons-static-svg/icons/openai.svg"
import anthropicIcon from "@lobehub/icons-static-svg/icons/anthropic.svg"
import claudeIcon from "@lobehub/icons-static-svg/icons/claude-color.svg"
import googleIcon from "@lobehub/icons-static-svg/icons/google-color.svg"
import geminiIcon from "@lobehub/icons-static-svg/icons/gemini-color.svg"
import xaiIcon from "@lobehub/icons-static-svg/icons/xai.svg"
import grokIcon from "@lobehub/icons-static-svg/icons/grok.svg"
import deepseekIcon from "@lobehub/icons-static-svg/icons/deepseek-color.svg"
import alibabaIcon from "@lobehub/icons-static-svg/icons/alibabacloud-color.svg"
import qwenIcon from "@lobehub/icons-static-svg/icons/qwen-color.svg"
import zhipuIcon from "@lobehub/icons-static-svg/icons/zhipu-color.svg"
import zaiIcon from "@lobehub/icons-static-svg/icons/zai.svg"
import moonshotIcon from "@lobehub/icons-static-svg/icons/moonshot.svg"
import kimiIcon from "@lobehub/icons-static-svg/icons/kimi.svg"
import minimaxIcon from "@lobehub/icons-static-svg/icons/minimax-color.svg"
import tencentIcon from "@lobehub/icons-static-svg/icons/tencent-color.svg"
import hunyuanIcon from "@lobehub/icons-static-svg/icons/hunyuan-color.svg"
import bytedanceIcon from "@lobehub/icons-static-svg/icons/bytedance-color.svg"
import doubaoIcon from "@lobehub/icons-static-svg/icons/doubao-color.svg"
import volcengineIcon from "@lobehub/icons-static-svg/icons/volcengine-color.svg"
import baiduIcon from "@lobehub/icons-static-svg/icons/baidu-color.svg"
import huaweiIcon from "@lobehub/icons-static-svg/icons/huawei-color.svg"
import wenxinIcon from "@lobehub/icons-static-svg/icons/wenxin-color.svg"
import stepfunIcon from "@lobehub/icons-static-svg/icons/stepfun-color.svg"
import xiaomiIcon from "@lobehub/icons-static-svg/icons/xiaomimimo.svg"
import mistralIcon from "@lobehub/icons-static-svg/icons/mistral-color.svg"
import metaIcon from "@lobehub/icons-static-svg/icons/meta-color.svg"
import cohereIcon from "@lobehub/icons-static-svg/icons/cohere-color.svg"
import yiIcon from "@lobehub/icons-static-svg/icons/yi.svg"
import sparkIcon from "@lobehub/icons-static-svg/icons/spark-color.svg"
import baichuanIcon from "@lobehub/icons-static-svg/icons/baichuan-color.svg"
import sensenovaIcon from "@lobehub/icons-static-svg/icons/sensenova-color.svg"
import perplexityIcon from "@lobehub/icons-static-svg/icons/perplexity-color.svg"
import stabilityIcon from "@lobehub/icons-static-svg/icons/stability-color.svg"
import fluxIcon from "@lobehub/icons-static-svg/icons/flux.svg"
import nvidiaIcon from "@lobehub/icons-static-svg/icons/nvidia-color.svg"
import siliconflowIcon from "@lobehub/icons-static-svg/icons/siliconcloud-color.svg"
import openrouterIcon from "@lobehub/icons-static-svg/icons/openrouter.svg"
import microsoftIcon from "@lobehub/icons-static-svg/icons/microsoft-color.svg"
import azureIcon from "@lobehub/icons-static-svg/icons/azure-color.svg"
import awsIcon from "@lobehub/icons-static-svg/icons/aws.svg"
import bedrockIcon from "@lobehub/icons-static-svg/icons/bedrock-color.svg"
import vertexaiIcon from "@lobehub/icons-static-svg/icons/vertexai-color.svg"
import ollamaIcon from "@lobehub/icons-static-svg/icons/ollama.svg"
import groqIcon from "@lobehub/icons-static-svg/icons/groq.svg"
import togetherIcon from "@lobehub/icons-static-svg/icons/together-color.svg"
import fireworksIcon from "@lobehub/icons-static-svg/icons/fireworks-color.svg"
import deepinfraIcon from "@lobehub/icons-static-svg/icons/deepinfra-color.svg"
import antigravityIcon from "@lobehub/icons-static-svg/icons/antigravity-color.svg"
import { resolveModelVendor, type ModelVendorID } from "@/lib/model-vendors"
import { cn } from "@/lib/utils"

type VendorAsset = { source: string; monochrome?: boolean }

// Explicit local imports keep the registry exhaustive and usable without external image requests.
const vendorAssets: Record<ModelVendorID, VendorAsset> = {
  openai: { source: openaiIcon, monochrome: true },
  anthropic: { source: anthropicIcon, monochrome: true },
  claude: { source: claudeIcon },
  google: { source: googleIcon },
  gemini: { source: geminiIcon },
  xai: { source: xaiIcon, monochrome: true },
  grok: { source: grokIcon, monochrome: true },
  deepseek: { source: deepseekIcon },
  alibabacloud: { source: alibabaIcon },
  qwen: { source: qwenIcon },
  zhipu: { source: zhipuIcon },
  glm: { source: zhipuIcon },
  zai: { source: zaiIcon, monochrome: true },
  moonshot: { source: moonshotIcon, monochrome: true },
  // kimi-color has a white main glyph; the monochrome version works on both light and dark cards.
  kimi: { source: kimiIcon, monochrome: true },
  minimax: { source: minimaxIcon },
  tencent: { source: tencentIcon },
  hunyuan: { source: hunyuanIcon },
  bytedance: { source: bytedanceIcon },
  doubao: { source: doubaoIcon },
  volcengine: { source: volcengineIcon },
  baidu: { source: baiduIcon },
  huawei: { source: huaweiIcon },
  wenxin: { source: wenxinIcon },
  stepfun: { source: stepfunIcon },
  xiaomi: { source: xiaomiIcon, monochrome: true },
  mistral: { source: mistralIcon },
  meta: { source: metaIcon },
  cohere: { source: cohereIcon },
  yi: { source: yiIcon, monochrome: true },
  spark: { source: sparkIcon },
  baichuan: { source: baichuanIcon },
  sensenova: { source: sensenovaIcon },
  perplexity: { source: perplexityIcon },
  stability: { source: stabilityIcon },
  flux: { source: fluxIcon, monochrome: true },
  nvidia: { source: nvidiaIcon },
  siliconflow: { source: siliconflowIcon },
  openrouter: { source: openrouterIcon, monochrome: true },
  microsoft: { source: microsoftIcon },
  azure: { source: azureIcon },
  amazon: { source: awsIcon, monochrome: true },
  aws: { source: awsIcon, monochrome: true },
  bedrock: { source: bedrockIcon },
  vertexai: { source: vertexaiIcon },
  ollama: { source: ollamaIcon, monochrome: true },
  groq: { source: groqIcon, monochrome: true },
  together: { source: togetherIcon },
  fireworks: { source: fireworksIcon },
  deepinfra: { source: deepinfraIcon },
  antigravity: { source: antigravityIcon },
}

export function ModelVendorIcon({ vendor, className, theme = "auto" }: { vendor?: string | null; className?: string; theme?: "auto" | "light" }) {
  const meta = resolveModelVendor(vendor)
  const asset = meta && vendorAssets[meta.id]
  const classes = cn("size-4 shrink-0 object-contain", className)
  if (!asset) return <Globe aria-hidden="true" data-model-vendor="unknown" className={classes} />
  return <img src={asset.source} alt="" aria-hidden="true" data-model-vendor={meta.id} className={cn(classes, asset.monochrome && theme === "auto" && "dark:invert")} />
}
