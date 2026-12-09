/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { splitExprVersion } from './expr-syntax'

export const VIDEO_RESOLUTIONS = ['480P', '720P', '1080P'] as const
export type VideoResolution = (typeof VIDEO_RESOLUTIONS)[number]
export type VideoUsagePricing = {
  samePrice: boolean
  rates: Record<VideoResolution, { input: number; output: number }>
  // The older let-based formula charges 720P for an unrecognized resolution.
  // Missing resolution still defaults to 1080P for every supported formula.
  unknownResolution?: '720P'
}

const resolution =
  'upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P"))'
const requested = 'param("parameters.duration")'
const reserve = `float(${requested} ?? -1) > 0 ? float(${requested}) : 45`
const total = 'response("usage.duration")'
const input = 'response("usage.input_video_duration")'
const output = 'response("usage.output_video_duration")'
const hasSplit = `${output} != nil && (${input} != nil || ${total} != nil)`
const inputSeconds = `float(${input} ?? max(0, float(${total} ?? 0) - float(${output})))`
// A partial usage response can omit a zero input counter. Require a saved
// request and inspect both DashScope and generic video reference locations.
// File/link media and string-encoded metadata can refer to unreported video.
function onlyNonVideoMedia(path: string): string {
  const media = `param("${path}")`
  return `(${media} == nil || (type(${media}) == "array" && all(${media}, type(#) == "map" && .type in ["first_frame", "last_frame", "reference_image", "reference_audio"])))`
}

const noVideoInput = [
  '(param("input.prompt") != nil || param("prompt") != nil || param("input.media") != nil)',
  'type(param("metadata")) in ["nil", "map"]',
  'param("video") == nil',
  onlyNonVideoMedia('input.media'),
  onlyNonVideoMedia('metadata.input.media'),
].join(' && ')
const billedSeconds = `${total} != nil
  ? tier("actual", float(${total}))
  : ${input} != nil && ${output} != nil
    ? tier("actual", float(${input}) + float(${output}))
    : tier("estimate", ${reserve})`

function rateSelector(
  direction: 'input' | 'output',
  fallback: VideoResolution
): string {
  const second = fallback === '720P' ? '1080P' : '720P'
  const prices = `{"480": @${direction}480P, "${second.slice(0, -1)}": @${direction}${second}}`
  return `(get(${prices}, trimSuffix(${resolution}, "P")) ?? @${direction}${fallback})`
}

function videoTemplate(
  samePrice: boolean,
  fallback: VideoResolution,
  supportsOutputOnly = true
): string {
  const outputRate = rateSelector('output', fallback)
  const estimate = `tier("estimate", 1000000.0 * (${reserve}) * ${outputRate})`
  const partialUsage = supportsOutputOnly
    ? `${output} != nil && ${noVideoInput}
    ? tier("actual", 1000000.0 * float(${output}) * ${outputRate})
    : ${estimate}`
    : estimate
  if (samePrice) {
    const hasTotal = `${total} != nil || (${input} != nil && ${output} != nil)`
    const seconds = `float(${total} ?? (float(${input}) + float(${output})))`
    return `${hasTotal}
  ? tier("actual", 1000000.0 * ${seconds} * ${outputRate})
  : ${partialUsage}`
  }
  return `${hasSplit}
  ? tier("actual", 1000000.0 * (
      ${inputSeconds} * ${rateSelector('input', fallback)} +
      float(${output}) * ${outputRate}))
  : ${partialUsage}`
}

function validRate(value: number): boolean {
  return Number.isFinite(value) && value >= 0
}

function rateLiteral(price: number): string {
  // Expr parses bare integer literals as machine integers.
  return price > Number.MAX_SAFE_INTEGER ? price.toExponential() : String(price)
}

export function buildVideoUsageExpression(config: VideoUsagePricing): string {
  const prices: Record<string, string> = {}
  for (const resolution of VIDEO_RESOLUTIONS) {
    const row = config.rates[resolution]
    if (!validRate(row.output) || (!config.samePrice && !validRate(row.input)))
      return ''
    prices[`input${resolution}`] = rateLiteral(row.input)
    prices[`output${resolution}`] = rateLiteral(row.output)
  }
  return videoTemplate(
    config.samePrice,
    config.unknownResolution ?? '1080P'
  ).replace(/@(\w+)/g, (_, key: string) => prices[key])
}

function legacyTemplate(samePrice: boolean, useLet: boolean): string {
  if (!useLet) {
    const factor = `(${resolution} in ["480", "480P"] ? 1 : ${resolution} in ["720", "720P"] ? 2 : 4)`
    const seconds = samePrice
      ? billedSeconds
      : `${hasSplit}
      ? tier("actual", float(${output}) + @inputFactor * ${inputSeconds})
      : tier("estimate", ${reserve})`
    return `1000000 * @base * ${factor} * (${seconds})`
  }
  const prices = samePrice
    ? 'let price480 = @base;'
    : 'let inputPrice480 = @inputBase; let outputPrice480 = @base;'
  const settlement = samePrice
    ? `let billedSeconds = totalSeconds ?? (inputSeconds != nil && outputSeconds != nil ? float(inputSeconds) + float(outputSeconds) : nil);
       billedSeconds != nil
         ? tier("actual", scale * float(billedSeconds) * price480)
         : tier("estimate", scale * reservedSeconds * price480)`
    : `outputSeconds != nil && (inputSeconds != nil || totalSeconds != nil)
         ? tier("actual", scale * (float(inputSeconds ?? max(0, float(totalSeconds ?? 0) - float(outputSeconds))) * inputPrice480 + float(outputSeconds) * outputPrice480))
         : tier("estimate", scale * reservedSeconds * outputPrice480)`
  return `let yuanPerDollar = @exchange;
    ${prices}
    let requested = float(${requested} ?? -1);
    let reservedSeconds = requested > 0 ? requested : 45;
    let resolution = ${resolution};
    let factor = resolution in ["480", "480P"] ? 1 : (resolution in ["1080", "1080P"] ? 4 : 2);
    let outputSeconds = ${output};
    let inputSeconds = ${input};
    let totalSeconds = ${total};
    let scale = factor * 1000000.0 / yuanPerDollar;
    ${settlement}`
}

// Compare whole tokens so formatting can change but quoted paths, operators,
// ordering, tier labels and the fallback must match. Only @slots accept numbers.
function tokenize(expr: string): string[] {
  return (
    expr.match(
      /"(?:[^"\\]|\\.)*"|@?[a-zA-Z_]\w*|\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|\?\?|!=|&&|\|\||[^\s]/g
    ) ?? []
  )
}

function matchTemplate(
  template: string[],
  tokens: string[]
): Record<string, number> | null {
  if (template.length !== tokens.length) return null
  const values: Record<string, number> = {}
  for (let i = 0; i < template.length; i += 1) {
    const expected = template[i]
    if (!expected.startsWith('@')) {
      if (expected !== tokens[i]) return null
      continue
    }
    const key = expected.slice(1)
    if (!/^(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(tokens[i]))
      return null
    const value = Number(tokens[i])
    if (!validRate(value) || (key in values && values[key] !== value))
      return null
    values[key] = value
  }
  return values
}

const templates = [true, false].flatMap((samePrice) =>
  (['1080P', '720P'] as const).flatMap((fallback) => [
    {
      samePrice,
      fallback,
      legacy: false,
      supportsOutputOnly: true,
      tokens: tokenize(videoTemplate(samePrice, fallback)),
    },
    {
      samePrice,
      fallback,
      legacy: false,
      supportsOutputOnly: false,
      tokens: tokenize(videoTemplate(samePrice, fallback, false)),
    },
    {
      samePrice,
      fallback,
      legacy: true,
      supportsOutputOnly: false,
      tokens: tokenize(legacyTemplate(samePrice, fallback === '720P')),
    },
  ])
)

export function parseVideoUsagePricingRule(expr: string): {
  pricing: VideoUsagePricing
  supportsOutputOnly: boolean
} | null {
  if (!expr.includes('"usage.SR"')) return null
  const { prefix, body } = splitExprVersion(expr.trim())
  if (prefix && prefix !== 'v1:') return null
  const tokens = tokenize(body)
  for (const template of templates) {
    const prices = matchTemplate(template.tokens, tokens)
    if (!prices) continue

    const rates = {} as VideoUsagePricing['rates']
    for (const resolution of VIDEO_RESOLUTIONS) {
      let output = prices[`output${resolution}`]
      let input = prices[`input${resolution}`]
      if (template.legacy) {
        const factor = { '480P': 1, '720P': 2, '1080P': 4 }[resolution]
        output = (prices.base / (prices.exchange ?? 1)) * factor
        input =
          prices.inputBase != null
            ? (prices.inputBase / prices.exchange) * factor
            : output * prices.inputFactor
      }
      if (template.samePrice) input = output
      if (!validRate(output) || !validRate(input)) return null
      rates[resolution] = { input, output }
    }
    const pricing: VideoUsagePricing = {
      samePrice: template.samePrice,
      rates,
      ...(template.fallback === '720P' && {
        unknownResolution: template.fallback,
      }),
    }
    return { pricing, supportsOutputOnly: template.supportsOutputOnly }
  }
  return null
}

export function parseVideoUsagePricing(expr: string): VideoUsagePricing | null {
  return parseVideoUsagePricingRule(expr)?.pricing ?? null
}
