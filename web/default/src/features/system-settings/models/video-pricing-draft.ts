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
import { splitExprVersion } from '@/features/pricing/lib/expr-syntax'
import {
  VIDEO_RESOLUTIONS,
  buildVideoUsageExpression,
  parseVideoUsagePricingRule,
  type VideoResolution,
  type VideoUsagePricing,
} from '@/features/pricing/lib/video-usage-pricing'

type RateFields = { input: string; output: string }

export type PricingTab =
  | 'per-token'
  | 'per-request'
  | 'tiered_expr'
  | 'actual-video'

export function expressionForPricingTab(
  tab: PricingTab,
  rawExpr: string,
  videoExpr: string | null
): string | null {
  if (tab === 'actual-video') return videoExpr
  if (tab === 'tiered_expr') return rawExpr.trim() ? rawExpr : null
  return ''
}

export type VideoPricingDraft = {
  sourceExpr: string
  source: VideoUsagePricing | null
  sourceSupportsOutputOnly: boolean
  samePrice: boolean
  rates: Record<VideoResolution, RateFields>
}

export function createVideoPricingDraft(sourceExpr: string): VideoPricingDraft {
  const rule = parseVideoUsagePricingRule(sourceExpr)
  const source = rule?.pricing ?? null
  const fields = (resolution: VideoResolution) => {
    const rate = source?.rates[resolution]
    return {
      input: rate?.input.toString() ?? '',
      output: rate?.output.toString() ?? '',
    }
  }
  return {
    sourceExpr,
    source,
    sourceSupportsOutputOnly: rule?.supportsOutputOnly ?? false,
    samePrice: source?.samePrice ?? false,
    rates: {
      '480P': fields('480P'),
      '720P': fields('720P'),
      '1080P': fields('1080P'),
    },
  }
}

export function editVideoRate(
  draft: VideoPricingDraft,
  resolution: VideoResolution,
  side: keyof RateFields,
  value: string
): VideoPricingDraft {
  const row = draft.samePrice
    ? { input: value, output: value }
    : { ...draft.rates[resolution], [side]: value }
  return { ...draft, rates: { ...draft.rates, [resolution]: row } }
}

export function parseVideoRate(value: string): number | null {
  const text = value.trim()
  if (!/^(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/.test(text)) return null
  const rate = Number(text)
  if (!Number.isFinite(rate * 1_000_000)) return null
  // A positive decimal outside floating-point range must never become free.
  if (rate === 0 && /[1-9]/.test(text.split(/[eE]/)[0])) return null
  return rate
}

export function videoPricingDraftExpression(
  draft: VideoPricingDraft
): string | null {
  const rates = { ...draft.source?.rates } as VideoUsagePricing['rates']
  let unchanged = draft.source?.samePrice === draft.samePrice
  for (const resolution of VIDEO_RESOLUTIONS) {
    const row = draft.rates[resolution]
    const input = parseVideoRate(row.input)
    const output = draft.samePrice ? input : parseVideoRate(row.output)
    if (input === null || output === null) return null
    rates[resolution] = { input, output }
    const original = draft.source?.rates[resolution]
    if (original?.input !== input || original?.output !== output)
      unchanged = false
  }
  // Only saving from the video form upgrades a recognized older template.
  if (unchanged && draft.sourceSupportsOutputOnly) return draft.sourceExpr
  const prefix = draft.source
    ? splitExprVersion(draft.sourceExpr.trim()).prefix
    : ''
  return (
    prefix +
    buildVideoUsageExpression({
      ...draft.source,
      samePrice: draft.samePrice,
      rates,
    })
  )
}
