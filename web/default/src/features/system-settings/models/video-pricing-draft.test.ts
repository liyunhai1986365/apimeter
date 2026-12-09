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
import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  VIDEO_RESOLUTIONS,
  buildVideoUsageExpression,
  parseVideoUsagePricing,
  type VideoUsagePricing,
} from '@/features/pricing/lib/video-usage-pricing'
import {
  createVideoPricingDraft,
  editVideoRate,
  expressionForPricingTab,
  parseVideoRate,
  videoPricingDraftExpression,
} from './video-pricing-draft'

const original: VideoUsagePricing = {
  samePrice: false,
  unknownResolution: '720P',
  rates: {
    '480P': { input: 0, output: 0.075 },
    '720P': { input: 0.123, output: 0.456 },
    '1080P': { input: 0.341, output: 0.589 },
  },
}

describe('actual-video-seconds pricing form', () => {
  it('only allows a usable expression from the selected tab to be saved', () => {
    let draft = createVideoPricingDraft('')
    draft = editVideoRate(draft, '720P', 'input', '0.1')
    const incomplete = videoPricingDraftExpression(draft)
    const free = '  tier("free", p * 0)  '
    assert.equal(
      expressionForPricingTab('actual-video', free, incomplete),
      null
    )
    assert.equal(expressionForPricingTab('tiered_expr', '  ', incomplete), null)
    assert.equal(expressionForPricingTab('tiered_expr', free, incomplete), free)
    const complete = buildVideoUsageExpression(original)
    assert.equal(
      expressionForPricingTab('actual-video', '', complete),
      complete
    )
    assert.equal(expressionForPricingTab('tiered_expr', '', complete), null)
    assert.equal(expressionForPricingTab('per-request', '', incomplete), '')
    assert.equal(expressionForPricingTab('per-token', '', incomplete), '')
  })

  it('requires all selected fields before generating a price for a new or custom model', () => {
    for (const expr of ['', 'tier("custom", p * 4)']) {
      let draft = createVideoPricingDraft(expr)
      assert.equal(draft.source, null)
      assert.equal(videoPricingDraftExpression(draft), null)
      for (const resolution of VIDEO_RESOLUTIONS) {
        draft = editVideoRate(draft, resolution, 'input', '0')
        assert.equal(videoPricingDraftExpression(draft), null)
        draft = editVideoRate(draft, resolution, 'output', '.0275')
      }
      const saved = parseVideoUsagePricing(videoPricingDraftExpression(draft)!)
      assert.equal(saved?.samePrice, false)
      assert.deepEqual(saved?.rates['1080P'], { input: 0, output: 0.0275 })
      assert.equal(
        videoPricingDraftExpression(
          editVideoRate(draft, '1080P', 'output', '')
        ),
        null
      )
    }
  })

  it('upgrades the previous video template on an explicit video form save without changing prices', () => {
    const old = `v1:response("usage.duration") != nil || (response("usage.input_video_duration") != nil && response("usage.output_video_duration") != nil)
  ? tier("actual", 1000000.0 * float(response("usage.duration") ?? (float(response("usage.input_video_duration")) + float(response("usage.output_video_duration")))) * (get({"480": 0.04411764705882353, "720": 0.08823529411764706}, trimSuffix(upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")), "P")) ?? 0.17647058823529413))
  : tier("estimate", 1000000.0 * (float(param("parameters.duration") ?? -1) > 0 ? float(param("parameters.duration")) : 45) * (get({"480": 0.04411764705882353, "720": 0.08823529411764706}, trimSuffix(upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")), "P")) ?? 0.17647058823529413))`
    const draft = createVideoPricingDraft(old)
    assert.ok(draft.source)
    assert.equal(draft.sourceSupportsOutputOnly, false)
    const upgraded = videoPricingDraftExpression(draft)!
    assert.match(upgraded, /^v1:/)
    assert.notEqual(upgraded, old)
    const reopened = createVideoPricingDraft(upgraded)
    assert.equal(reopened.sourceSupportsOutputOnly, true)
    assert.deepEqual(reopened.source, draft.source)
    assert.equal(videoPricingDraftExpression(reopened), upgraded)
  })

  it('supports one rate per resolution when the same-price switch is checked', () => {
    let draft = { ...createVideoPricingDraft(''), samePrice: true }
    for (const resolution of VIDEO_RESOLUTIONS) {
      draft = editVideoRate(draft, resolution, 'input', '0.015')
    }
    const expr = videoPricingDraftExpression(draft)!
    const reopened = createVideoPricingDraft(expr)
    assert.equal(reopened.samePrice, true)
    assert.deepEqual(reopened.rates, draft.rates)
    assert.equal(reopened.rates['480P'].output, '0.015')
  })

  it('preserves the source expression until rate or basis changes, including its version and resolution fallback', () => {
    const expr =
      'v1:  ' +
      buildVideoUsageExpression(original).replaceAll('0.075', '0.075000')
    const draft = createVideoPricingDraft(expr)
    assert.equal(videoPricingDraftExpression(draft), expr)
    assert.equal(
      videoPricingDraftExpression(
        editVideoRate(draft, '720P', 'input', '.1230')
      ),
      expr
    )
    const edited = videoPricingDraftExpression(
      editVideoRate(draft, '720P', 'input', '4e-7')
    )!
    assert.match(edited, /^v1:/)
    assert.deepEqual(parseVideoUsagePricing(edited), {
      ...original,
      rates: { ...original.rates, '720P': { input: 4e-7, output: 0.456 } },
    })
    const shared = parseVideoUsagePricing(
      videoPricingDraftExpression({ ...draft, samePrice: true })!
    )
    assert.equal(shared?.samePrice, true)
    assert.equal(shared?.rates['480P'].output, 0)
  })

  it('rejects empty, negative, malformed, non-finite, and underflowing prices', () => {
    for (const value of [
      '',
      ' ',
      '-0.1',
      '.',
      '1e',
      'Infinity',
      'NaN',
      '1e999',
      '0x10',
      '1e-999',
    ]) {
      assert.equal(parseVideoRate(value), null, value)
    }
    assert.equal(parseVideoRate('0.0e-999'), 0)
    assert.equal(parseVideoRate(' 0.0123456789 '), 0.0123456789)
  })
})
